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
	"strings"
	"sync"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

func TestRealOMPReviewCompatibility(t *testing.T) {
	binary := realOMPBinary(t)
	for _, scenario := range []string{"uncommitted", "cancel", "stop"} {
		t.Run(scenario, func(t *testing.T) {
			root, err := filepath.Abs(t.TempDir())
			requireStoreOK(t, err)
			for _, name := range []string{"home", "agent", "workspace", "sessions", "data", "tmp"} {
				requireStoreOK(t, os.MkdirAll(filepath.Join(root, name), 0700))
			}
			workspace := filepath.Join(root, "workspace")
			realReviewGit(t, workspace, "init", "-q")
			realReviewGit(t, workspace, "config", "user.email", "review-test@example.invalid")
			realReviewGit(t, workspace, "config", "user.name", "Review Integration Test")
			file := filepath.Join(workspace, "review-marker.txt")
			requireStoreOK(t, os.WriteFile(file, []byte("committed baseline\n"), 0600))
			realReviewGit(t, workspace, "add", "review-marker.txt")
			realReviewGit(t, workspace, "commit", "-qm", "baseline")
			requireStoreOK(t, os.WriteFile(file, []byte("uncommitted review marker\n"), 0600))
			t.Setenv("HOME", filepath.Join(root, "home"))
			t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(root, "agent"))
			t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
			t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
			environment, err := omp.NewEnvironment("allowlist", []string{"HOME", "PI_CODING_AGENT_DIR", "TMPDIR", "PATH"}, nil)
			requireStoreOK(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			t.Cleanup(cancel)

			harness := &realOMPProvider{changed: make(chan struct{}, 1), errors: make(chan string, 1)}
			provider := &realReviewProvider{harness: harness}
			server := httptest.NewServer(http.HandlerFunc(provider.serve))
			t.Cleanup(server.Close)
			models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-review-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Local review model","reasoning":true,"input":["text"],"contextWindow":128000,"maxTokens":4096,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"compat":{"supportsReasoningEffort":true}}]}}}`, server.URL+"/v1")
			requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
			nativeConfig := filepath.Join(root, "native.yml")
			requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"modelRoles":{"default":"openai/gpt-5"},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"contextPromotion":{"enabled":false},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`), 0600))
			args := []string{"--config", nativeConfig, "--session-dir", filepath.Join(root, "sessions"),
				"--no-title", "--no-lsp", "--no-skills", "--no-rules"}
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
				cancel()
				w.background.Wait()
				w.drainMediaResults()
				http.DefaultTransport = oldTransport
				requireStoreOK(t, db.Close())
			})
			nativeInput(t, w, 1, "/new "+workspace, false)
			realOMPUntil(t, w, harness, func() bool { return w.nativeCatalog.cancel == nil })
			if w.client == nil {
				t.Fatal("native review runtime failed to start")
			}
			clientID := w.client.ID()
			nativeInput(t, w, 2, "/review", false)
			realOMPUntil(t, w, harness, func() bool { return realReviewMenuVisible(fake) || provider.count() != 0 })
			p := w.pendingSubmission
			if p == nil || !p.uiObserved || w.active != 2 || provider.count() != 0 {
				t.Fatal("Review Mode was not presented during prompt admission")
			}
			_, acknowledged := p.cutoff.Sequence()
			if acknowledged {
				t.Fatal("expected interactive Review Mode before the wire ACK")
			}
			text, rows := pickerView(t, fake)
			if !strings.Contains(text, "Review Mode") || len(rows) == 0 {
				t.Fatalf("Review Mode selection missing: %q", text)
			}
			if scenario == "stop" {
				stale := askTestButton(t, fake, "Review uncommitted changes")
				// A read queued behind admission must not prevent Stop either.
				nativeInput(t, w, 3, "/status", false)
				nativeInput(t, w, 4, "/stop", false)
				if w.client != nil || w.pendingSubmission != nil || w.taskActive() || w.pendingNativeUI() || queueState(t, w, 2) != "uncertain" {
					t.Fatal("Stop remained queued behind the Review Mode dialog")
				}
				askTestCallback(w, 7, stale)
				if provider.count() != 0 || w.client != nil {
					t.Fatal("stale Review Mode button ran the stopped task")
				}
				return
			}
			selection := "Review uncommitted changes"
			if scenario == "cancel" {
				selection = "Cancel"
			}
			data := askTestButton(t, fake, selection)
			askTestCallback(w, 7, data)
			w.dispatch()
			realOMPUntil(t, w, harness, func() bool {
				if scenario == "cancel" {
					return !w.taskActive() && w.pendingSubmission == nil
				}
				return queueState(t, w, 2) == "done" && !w.taskActive() && provider.count() == 1
			})
			if w.client == nil || w.client.ID() != clientID || w.active != 0 || w.taskActive() {
				t.Fatalf("review task ownership leaked after %s: active=%d task=%t client_changed=%t", scenario, w.active, w.taskActive(), w.client == nil || w.client.ID() != clientID)
			}
			if scenario == "cancel" {
				if provider.count() != 0 {
					t.Fatalf("cancelled Review Mode reached local model %d times", provider.count())
				}
				state := queueState(t, w, 2)
				if state != "cancelled" || strings.Contains(nativeOutputs(t, w), "uncertain") {
					t.Fatalf("confirmed review cancellation reported as %s", state)
				}
				return
			}
			if provider.count() != 1 || queueState(t, w, 2) != "done" || !strings.Contains(researchBody(t, w, 2), "real review result") {
				t.Fatalf("uncommitted review attribution: calls=%d state=%s body=%q", provider.count(), queueState(t, w, 2), researchBody(t, w, 2))
			}
			request := provider.request(0)
			if !strings.Contains(request, "Review uncommitted changes") && !strings.Contains(strings.ToLower(request), "uncommitted") {
				t.Fatal("local model request did not contain the uncommitted review selection")
			}
			if !strings.Contains(request, "uncommitted review marker") {
				t.Fatal("local model request did not include the isolated workspace diff")
			}
			t.Logf("/review uncommitted: Review Mode appeared before prompt ACK; selected uncommitted changes; local model call attributed to task 2, body=%q", researchBody(t, w, 2))
		})
	}
}

func realReviewMenuVisible(fake *fakeHTTP) bool {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, message := range fake.messages {
		text, _ := message["text"].(string)
		if strings.Contains(text, "Review Mode") {
			return true
		}
	}
	return false
}

type realReviewProvider struct {
	mu       sync.Mutex
	requests []string
	harness  *realOMPProvider
}

func (p *realReviewProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func (p *realReviewProvider) request(i int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i < 0 || i >= len(p.requests) {
		return ""
	}
	return p.requests[i]
}

func (p *realReviewProvider) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-5","object":"model","created":1,"owned_by":"review-test"}]}`)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		p.harness.reject(w, "unexpected local review provider endpoint")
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
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "gpt-5" || !req.Stream {
		p.harness.reject(w, "unexpected local review provider request")
		return
	}
	var user strings.Builder
	for _, m := range req.Messages {
		if m.Role == "user" {
			user.WriteString(realOMPContentText(m.Content))
		}
	}
	p.mu.Lock()
	p.requests = append(p.requests, user.String())
	p.mu.Unlock()
	p.harness.mu.Lock()
	p.harness.calls++
	p.harness.mu.Unlock()
	select {
	case p.harness.changed <- struct{}{}:
	default:
	}
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := map[string]any{"id": "review-real", "object": "chat.completion.chunk", "created": 1, "model": "gpt-5", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "real review result"}, "finish_reason": nil}}}
	data, _ := json.Marshal(chunk)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	chunk["choices"] = []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}
	data, _ = json.Marshal(chunk)
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
}

func realReviewGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + filepath.Join(filepath.Dir(dir), "home"), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}
