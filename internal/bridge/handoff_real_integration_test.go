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

func TestRealOMPHandoffCompatibility(t *testing.T) {
	binary := os.Getenv("OMP_TELEGRAM_TEST_OMP")
	if binary == "" {
		t.Skip("set OMP_TELEGRAM_TEST_OMP to an actual omp executable")
	}
	binary, err := filepath.Abs(binary)
	requireStoreOK(t, err)
	info, err := os.Stat(binary)
	requireStoreOK(t, err)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatal("explicit OMP binary is not an executable regular file")
	}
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
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	base := &realOMPProvider{changed: make(chan struct{}, 1), errors: make(chan string, 1)}
	rootRelease := make(chan struct{})
	requests := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-5","object":"model","created":1,"owned_by":"smoke"}]}`)
			return
		}
		var req struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "gpt-5" || !req.Stream {
			base.reject(w, "unexpected local provider request")
			return
		}
		var last string
		for _, m := range req.Messages {
			if m.Role == "user" {
				last = realOMPContentText(m.Content)
			}
		}
		isHandoff := strings.Contains(strings.ToLower(last), "handoff") && strings.Contains(last, "## Goal")
		mark := last
		if isHandoff {
			mark = "<handoff>"
		} else if strings.Contains(last, "seed-history task") {
			mark = "seed"
		} else if strings.Contains(last, "handoff root task") {
			mark = "root"
		} else if strings.Contains(last, "queued follow-up task") {
			mark = "followup"
		} else {
			base.reject(w, "unclassified provider user request")
			return
		}
		select {
		case requests <- mark:
		default:
		}
		select {
		case base.changed <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(content string, finish any, usage bool) {
			chunk := map[string]any{"id": "handoff-real", "object": "chat.completion.chunk", "created": 1, "model": "gpt-5", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": content}, "finish_reason": finish}}}
			if usage {
				chunk["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}
				tokens := 24000
				if mark == "seed" {
					tokens = 300
				}
				chunk["usage"] = map[string]any{"prompt_tokens": tokens, "completion_tokens": 8, "total_tokens": tokens + 8}
			}
			data, _ := json.Marshal(chunk)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
			w.(http.Flusher).Flush()
		}
		if isHandoff {
			emit("## Goal\nPreserve the queued task and its ownership.\n\n## Plan\nContinue the queued task after compaction.", "stop", false)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		if mark == "root" {
			emit("root-", nil, false)
			select {
			case <-rootRelease:
			case <-r.Context().Done():
				return
			}
			emit("complete", nil, false)
		} else if mark == "seed" {
			emit("seed-complete", nil, false)
		} else {
			emit("followup-complete", nil, false)
		}
		emit("", "stop", true)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-smoke-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Local handoff smoke model","reasoning":true,"input":["text"],"contextWindow":128000,"maxTokens":4096,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0}}]}}}`, server.URL+"/v1")
	requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
	nativeConfig := filepath.Join(root, "native.yml")
	requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"modelRoles":{"default":"openai/gpt-5"},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"contextPromotion":{"enabled":false},"compaction":{"enabled":true,"thresholdTokens":20000,"asyncEnabled":false,"keepRecentTokens":100,"methodOrder":["handoff"],"autoContinue":false},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`), 0600))
	args := []string{"--config", nativeConfig, "--session-dir", filepath.Join(root, "sessions"), "--no-title", "--no-tools", "--no-lsp", "--no-extensions", "--no-skills", "--no-rules", "--no-ui"}
	db, err := store.Open(filepath.Join(root, "data"))
	requireStoreOK(t, err)
	oldTransport := http.DefaultTransport
	fake := &fakeHTTP{}
	http.DefaultTransport = fake
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{ctx: ctx, cfg: config.Config{OMP: binary, OMPArgs: [][]string{args}, OMPEnvironment: environment, DataDir: filepath.Join(root, "data"), WorkspaceRoot: filepath.Join(root, "workspace"), QueueCapacity: 4, ProgressMode: "off"}, db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}, slots: make(chan struct{}, 1)}), key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel, confirms: make(map[string]confirmation)})
	defer func() {
		w.teardownWorker(true)
		cancel()
		w.background.Wait()
		w.drainMediaResults()
		http.DefaultTransport = oldTransport
		requireStoreOK(t, db.Close())
	}()
	var compactionActions []string
	var compactionStarts, compactionEnds int
	until := func(ready func() bool) {
		t.Helper()
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		for !ready() || w.replyStatus.pending != nil {
			var events <-chan json.RawMessage
			if w.client != nil {
				events = w.client.Events()
			}
			select {
			case reason := <-base.errors:
				t.Fatal(reason)
			case <-base.changed:
			case result := <-w.nativeCatalog.results:
				w.commandCatalogFinished(result)
			case result := <-w.operations:
				w.operationReturned(result)
			case result := <-w.sendResults:
				w.preparedSend(result)
			case event, ok := <-events:
				if !ok {
					t.Fatal("OMP RPC stream closed")
				}
				var meta struct {
					Type   string `json:"type"`
					Action string `json:"action"`
				}
				if err := json.Unmarshal(event, &meta); err != nil {
					t.Fatal(err)
				}
				switch meta.Type {
				case "auto_compaction_start":
					compactionStarts++
					compactionActions = append(compactionActions, meta.Action)
				case "auto_compaction_end":
					compactionEnds++
					compactionActions = append(compactionActions, meta.Action)
				}
				w.ingestEvent(event)
			case <-timer.C:
				t.Fatalf("real handoff timed out: active=%d queued=%d", w.active, len(w.queue))
			}
			w.dispatch()
		}
	}
	nativeInput(t, w, 1, "/new "+filepath.Join(root, "workspace"), false)
	until(func() bool { return w.nativeCatalog.cancel == nil })
	if w.client == nil {
		t.Fatal("native runtime failed to start")
	}
	stateRaw, err := w.client.Call(ctx, "get_state", nil)
	requireStoreOK(t, err)
	var state struct {
		AutoCompactionEnabled *bool `json:"autoCompactionEnabled"`
	}
	requireStoreOK(t, json.Unmarshal(stateRaw, &state))
	if state.AutoCompactionEnabled == nil || !*state.AutoCompactionEnabled {
		t.Fatalf("get_state did not confirm automatic compaction enabled: %s", stateRaw)
	}

	nativeInput(t, w, 90, "seed-history task", false)
	until(func() bool { return queueState(t, w, 90) == "done" })
	nativeInput(t, w, 100, "handoff root task", false)
	until(func() bool { return w.stream.Len() > 0 && !w.rpcOperationActive && w.active == 100 })
	nativeInput(t, w, 101, "/followup queued follow-up task", false)
	until(func() bool { return queueState(t, w, 101) == "pending" })
	if w.active != 100 || len(w.queue) != 1 {
		t.Fatalf("followup not queued behind root: active=%d queued=%d", w.active, len(w.queue))
	}
	close(rootRelease)
	until(func() bool {
		return queueState(t, w, 100) == "done" && queueState(t, w, 101) == "done" && !w.taskActive()
	})
	var state100, state101 string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=100").Scan(&state100))
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=101").Scan(&state101))
	bodies := map[int64]string{100: researchBody(t, w, 100), 101: researchBody(t, w, 101)}
	var requestsSeen []string
	for len(requests) > 0 {
		requestsSeen = append(requestsSeen, <-requests)
	}
	if state100 != "done" || state101 != "done" || bodies[100] != "root-complete" || bodies[101] != "followup-complete" {
		t.Fatalf("queue settlement/ownership mismatch: inbox={%s,%s} bodies=%v", state100, state101, bodies)
	}
	if compactionStarts == 0 || compactionStarts != compactionEnds {
		t.Fatalf("unbalanced automatic compaction RPC events: starts=%d ends=%d", compactionStarts, compactionEnds)
	}
	for _, action := range compactionActions {
		if action != "handoff" {
			t.Fatalf("automatic compaction used unexpected method %q: actions=%v", action, compactionActions)
		}
	}
	handoffs := 0
	for _, request := range requestsSeen {
		if request == "<handoff>" {
			handoffs++
		}
	}
	if handoffs != compactionStarts {
		t.Fatalf("RPC handoff events=%d but real provider handoff requests=%d (%v)", compactionStarts, handoffs, requestsSeen)
	}
}
