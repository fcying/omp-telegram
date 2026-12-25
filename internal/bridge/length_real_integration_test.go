package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

// TestRealOMPLengthCompatibility exercises the native OMP retry path when each
// streamed tool call is cut off by the provider's length finish reason.
func TestRealOMPLengthCompatibility(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	version := exec.CommandContext(ctx, binary, "--session-dir", filepath.Join(root, "sessions"), "--version")
	version.Dir, version.Env = filepath.Join(root, "workspace"), omp.ChildEnv(environment)
	output, err := version.CombinedOutput()
	requireStoreOK(t, err)
	actualVersion := regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?\b`).FindString(string(output))
	if actualVersion == "" {
		t.Fatal("OMP did not report a version")
	}
	t.Logf("native OMP version: %s", actualVersion)

	provider := &lengthCompatibilityProvider{changed: make(chan struct{}, 1), errors: make(chan string, 1)}
	server := httptest.NewServer(http.HandlerFunc(provider.serve))
	t.Cleanup(server.Close)
	models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-length-test-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Local length test","reasoning":true,"input":["text"],"contextWindow":128000,"maxTokens":4096,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"compat":{"supportsReasoningEffort":true}}]}}}`, server.URL+"/v1")
	requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
	nativeConfig := filepath.Join(root, "native.yml")
	requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"modelRoles":{"default":"openai/gpt-5"},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`), 0600))
	args := []string{"--config", nativeConfig, "--session-dir", filepath.Join(root, "sessions"), "--no-title", "--no-tools", "--no-lsp", "--no-extensions", "--no-rules", "--no-ui"}
	db, err := store.Open(filepath.Join(root, "data"))
	requireStoreOK(t, err)
	oldTransport := http.DefaultTransport
	fake := &fakeHTTP{}
	http.DefaultTransport = fake
	w := testWorker(t, &worker{
		b: testBridge(t, &Bridge{ctx: ctx, cfg: config.Config{OMP: binary, OMPArgs: [][]string{args}, OMPEnvironment: environment,
			DataDir: filepath.Join(root, "data"), WorkspaceRoot: filepath.Join(root, "workspace"), QueueCapacity: 4, ProgressMode: "off"},
			db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}, slots: make(chan struct{}, 1)}),
		key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel, confirms: make(map[string]confirmation),
	})
	t.Cleanup(func() {
		w.teardownWorker(true)
		cancel()
		w.background.Wait()
		w.drainMediaResults()
		http.DefaultTransport = oldTransport
		requireStoreOK(t, db.Close())
	})

	until := func(ready func() bool) { lengthOMPUntil(t, w, provider, ready) }
	nativeInput(t, w, 1, "/new "+filepath.Join(root, "workspace"), false)
	until(func() bool { return w.nativeCatalog.cancel == nil })
	if w.client == nil {
		t.Fatal("native runtime failed to start")
	}
	nativeInput(t, w, 100, "keep this task despite truncated tool calls", false)
	until(func() bool {
		state := queueState(t, w, 100)
		return (state == "done" || state == "failed" || state == "uncertain") && w.replyStatus.pending == nil
	})

	calls := provider.count()
	body := researchBody(t, w, 100)
	owner, active := w.owner, w.active
	t.Logf("OMP %s length exhaustion: provider requests=%d, agent_end stopReason=%q, RPC events=%v, task state=%s, owner=%d, active=%d, final body=%q", actualVersion, calls, provider.terminalStopReason, provider.eventTypes, queueState(t, w, 100), owner, active, body)
	if calls < 2 {
		t.Fatalf("expected the native OMP length retry path to issue multiple requests; got %d", calls)
	}
	if active != 0 {
		t.Fatalf("finished length-retry task retained an active root: owner=%d active=%d", owner, active)
	}
	deliverReplies(t, w)
	fake.mu.Lock()
	replies := 0
	var rendered string
	for _, request := range fake.messages {
		if sentReplyTarget(request) == float64(100) {
			replies++
			rendered, _ = request["text"].(string)
			t.Logf("task 100 Telegram rendering: %q", rendered)
		}
	}
	fake.mu.Unlock()
	if replies != 1 {
		t.Errorf("length-retry task produced %d Telegram replies, want exactly one attributed reply", replies)
	}
	if provider.terminalStopReason != "length" {
		t.Errorf("agent_end stopReason = %q, want actual length terminal", provider.terminalStopReason)
	}
	const incompleteNotice = "omp stopped at the model output limit. The task may be incomplete and will not be replayed automatically."
	if queueState(t, w, 100) != "uncertain" || !strings.Contains(body, incompleteNotice) || !strings.Contains(rendered, "task may be incomplete") || !strings.Contains(rendered, "will not be replayed automatically") || strings.Contains(rendered, "partial text that must not be reported as a completed answer") {
		t.Errorf("length exhaustion was misreported as complete instead of exposing its unfinished terminal result: state=%s research=%q reply=%q", queueState(t, w, 100), body, rendered)
	}
}

type lengthCompatibilityProvider struct {
	mu                 sync.Mutex
	calls              int
	eventTypes         []string
	terminalStopReason string
	changed            chan struct{}
	errors             chan string
}

func (p *lengthCompatibilityProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *lengthCompatibilityProvider) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-5","object":"model","created":1,"owned_by":"local"}]}`)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		select {
		case p.errors <- fmt.Sprintf("unexpected provider endpoint %s %s", r.Method, r.URL.Path):
		default:
		}
		http.Error(w, "unexpected endpoint", http.StatusBadRequest)
		return
	}
	var request struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "gpt-5" || !request.Stream {
		select {
		case p.errors <- "unexpected model request":
		default:
		}
		http.Error(w, "unexpected request", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	p.calls++
	stage := p.calls
	p.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	toolFunction := map[string]any{"name": "telegram_send", "arguments": `{"path":"artifact.txt","kind":"document","caption":"truncated`}
	toolCall := map[string]any{"index": 0, "id": fmt.Sprintf("call-truncated-%d", stage), "type": "function", "function": toolFunction}
	choice := map[string]any{"index": 0, "delta": map[string]any{"content": "partial text that must not be reported as a completed answer", "tool_calls": []any{toolCall}}, "finish_reason": "length"}
	chunk := map[string]any{"id": fmt.Sprintf("length-%d", stage), "object": "chat.completion.chunk", "created": 1,
		"model": "gpt-5", "choices": []any{choice}}
	data, _ := json.Marshal(chunk)
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func lengthOMPUntil(t *testing.T, w *worker, provider *lengthCompatibilityProvider, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !ready() || w.replyStatus.pending != nil {
		var events <-chan json.RawMessage
		if w.client != nil {
			events = w.client.Events()
		}
		select {
		case reason := <-provider.errors:
			t.Fatal(reason)
		case <-provider.changed:
		case result := <-w.nativeCatalog.results:
			w.commandCatalogFinished(result)
		case result := <-w.operations:
			w.operationReturned(result)
		case result := <-w.sendResults:
			w.preparedSend(result)
		case result := <-w.steerFence.probeResults:
			w.steeredQuiescenceFinished(result)
		case <-tick.C:
			w.steeredTick(time.Now())
		case event, ok := <-events:
			if !ok {
				t.Fatal("native RPC stream closed during length compatibility test")
			}
			var metadata struct {
				Type     string `json:"type"`
				Messages []struct {
					Role       string `json:"role"`
					StopReason string `json:"stopReason"`
				} `json:"messages"`
			}
			if json.Unmarshal(event, &metadata) == nil && metadata.Type != "" {
				provider.mu.Lock()
				provider.eventTypes = append(provider.eventTypes, metadata.Type)
				if metadata.Type == "agent_end" {
					for _, message := range metadata.Messages {
						if message.Role == "assistant" {
							provider.terminalStopReason = message.StopReason
						}
					}
				}
				provider.mu.Unlock()
			}
			w.ingestEvent(event)
		case <-w.ctx.Done():
			t.Fatal("real OMP compatibility context ended")
		case <-timer.C:
			t.Fatalf("length retry timed out: requests=%d active=%d state=%s body=%q events=%v", provider.count(), w.active, queueState(t, w, 100), researchBody(t, w, 100), provider.eventTypes)
		}
		w.dispatch()
	}
}
