package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

func TestRealOMPTanCompatibility(t *testing.T) {
	binary := realOMPBinary(t)
	root, err := filepath.Abs(t.TempDir())
	requireStoreOK(t, err)
	for _, name := range []string{"home", "agent", "workspace", "sessions", "data", "tmp"} {
		requireStoreOK(t, os.MkdirAll(filepath.Join(root, name), 0700))
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(root, "agent"))
	t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
	environment, err := omp.NewEnvironment("allowlist", []string{"HOME", "PI_CODING_AGENT_DIR", "TMPDIR", "PATH"}, nil)
	requireStoreOK(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	const mainPrompt = "smoke streaming parent"
	const work = "inspect the smoke fixture"
	const report = "detached-report-7b32"
	provider := &realOMPProvider{root: make(chan struct{}), errors: make(chan string, 1)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-5","object":"model"},{"id":"smoke-title","object":"model"}]}`)
			return
		}
		var request struct {
			Model    string
			Stream   bool
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&request) != nil || !request.Stream {
			provider.reject(w, "unexpected tan provider request")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(text string, finish any) {
			chunk := map[string]any{"id": "tan-smoke", "object": "chat.completion.chunk", "created": 1, "model": request.Model,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": text}, "finish_reason": finish}}}
			data, _ := json.Marshal(chunk)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		}
		// Native /tan names the clone separately. Only the clone's actual turn
		// can produce the report marker, never the name or the dispatch notice.
		switch request.Model {
		case "smoke-title":
			emit("<title>Fixture inspection</title>", nil)
		case "gpt-5":
			var user string
			for _, m := range request.Messages {
				if m.Role == "user" {
					user = realOMPContentText(m.Content)
				}
			}
			provider.mu.Lock()
			provider.calls++
			stage := provider.calls
			provider.mu.Unlock()
			switch {
			case stage == 1 && strings.Contains(user, mainPrompt):
				emit("parent-", nil)
				select {
				case <-provider.root:
				case <-r.Context().Done():
					return
				case <-ctx.Done():
					return
				}
				emit("complete", nil)
			case stage == 2 && strings.Contains(user, work):
				emit(report, nil)
			default:
				provider.reject(w, "tan work was lost, reordered or replayed")
				return
			}
		default:
			provider.reject(w, "unexpected tan provider model")
			return
		}
		emit("", "stop")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-smoke-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Local tan model","reasoning":true,"input":["text"],"contextWindow":128000,"maxTokens":4096},{"id":"smoke-title","name":"Local title model","reasoning":false,"input":["text"],"contextWindow":128000,"maxTokens":4096}]}}}`, server.URL+"/v1")
	requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
	nativeConfig := filepath.Join(root, "native.yml")
	requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"modelRoles":{"default":"openai/gpt-5","tiny":"openai/smoke-title"},"title":{"refreshOnReplan":false},"todo":{"enabled":false},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`), 0600))
	args := []string{"--config", nativeConfig, "--session-dir", filepath.Join(root, "sessions"),
		"--no-title", "--no-tools", "--no-lsp", "--no-extensions", "--no-skills", "--no-rules", "--no-ui"}
	workspace := filepath.Join(root, "workspace")
	db, err := store.Open(filepath.Join(root, "data"))
	requireStoreOK(t, err)
	oldTransport := http.DefaultTransport
	fake := &fakeHTTP{}
	http.DefaultTransport = fake
	w := testWorker(t, &worker{
		b: testBridge(t, &Bridge{ctx: ctx, cfg: config.Config{
			OMP: binary, OMPArgs: [][]string{args}, OMPEnvironment: environment,
			DataDir: filepath.Join(root, "data"), WorkspaceRoot: workspace, QueueCapacity: 4, ProgressMode: "off",
		}, db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}, slots: make(chan struct{}, 1)}),
		key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel, confirms: make(map[string]confirmation),
	})
	t.Cleanup(func() {
		w.teardownWorker(true)
		w.background.Wait()
		w.drainMediaResults()
		http.DefaultTransport = oldTransport
		requireStoreOK(t, db.Close())
	})

	until := func(phase string, ready func() bool) {
		t.Helper()
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for !ready() || w.replyStatus.pending != nil {
			var events <-chan json.RawMessage
			if w.client != nil {
				events = w.client.Events()
			}
			select {
			case reason := <-provider.errors:
				t.Fatal(reason)
			case result := <-w.nativeCatalog.results:
				w.commandCatalogFinished(result)
			case result := <-w.operations:
				w.operationReturned(result)
			case result := <-w.tan.results:
				w.tanFinished(result)
			case result := <-w.steerFence.probeResults:
				w.steeredQuiescenceFinished(result)
			case now := <-tick.C:
				w.steeredTick(now)
				w.tanTick(now)
			case event, ok := <-events:
				if !ok {
					t.Fatalf("native RPC stream closed during %s", phase)
				}
				w.ingestEvent(event)
			case <-ctx.Done():
				t.Fatalf("real OMP context ended during %s", phase)
			case <-timer.C:
				t.Fatalf("timeout during %s: provider_calls=%d active=%d tans=%d", phase, provider.count(), w.active, w.tanCount())
			}
			w.dispatch()
		}
	}
	nativeInput(t, w, 1, "/new "+workspace, false)
	until("startup", func() bool { return w.nativeCatalog.cancel == nil })
	if w.client == nil || !w.client.CommandCatalog().HasBuiltinCommand("tan") {
		t.Fatal("isolated native runtime did not advertise builtin /tan")
	}
	nativeInput(t, w, 100, mainPrompt, false)
	until("main stream", func() bool { return w.stream.Len() > 0 && !w.rpcOperationActive })
	client, rootID, turn, owner := w.client, w.rootRequestID, w.turn, w.owner
	nativeInput(t, w, 101, "/tan "+work, false)
	// The detached agent can finish before the parent yields. OMP can defer
	// inserting excluded transcript rows (including tan-result) to that yield.
	until("detached completion", func() bool {
		job := w.tan.jobs[101]
		return job != nil && job.ended == "completed" || strings.Contains(nativeOutputs(t, w), report)
	})
	if w.client != client || rootID == "" || w.rootRequestID != rootID || w.turn != turn || w.owner != owner || w.active != 100 || !w.busy || queueState(t, w, 100) != "submitted" {
		t.Fatal("tan changed or completed the streaming main task")
	}
	close(provider.root)
	until("main reply and detached report", func() bool { return queueState(t, w, 100) == "done" && !w.taskActive() && w.tanCount() == 0 })
	if provider.count() != 2 || researchBody(t, w, 100) != "parent-complete" || strings.Count(nativeOutputs(t, w), report) != 1 {
		t.Fatal("main completion replayed work, mixed the replies or duplicated the tan report")
	}
	deliverReplies(t, w)
	if !fake.has(w.key.thread, report) || queueState(t, w, 101) != "done" {
		t.Fatal("tan report was not delivered independently of the main reply")
	}
}
