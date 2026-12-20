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
	"strconv"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

// This runs under the existing smoke-omp test name so older native binaries can
// continue to exercise the rest of the compatibility contract.
func realOMPSameAssistantBatch(t *testing.T, binary string) {
	for _, scenario := range []string{"success", "failure", "stop"} {
		t.Run(scenario, func(t *testing.T) {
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
			parts := regexp.MustCompile(`\b(\d+)\.(\d+)\.(\d+)\b`).FindStringSubmatch(string(output))
			if parts == nil {
				t.Fatal("OMP did not report a version")
			}
			major, _ := strconv.Atoi(parts[1])
			minor, _ := strconv.Atoi(parts[2])
			patch, _ := strconv.Atoi(parts[3])
			if major < 19 || major == 19 && (minor < 4 || minor == 4 && patch < 2) {
				t.Skip("same-message concurrent tool execution requires OMP 19.4.2 or later")
			}

			harness := &realOMPProvider{changed: make(chan struct{}, 1), errors: make(chan string, 1)}
			provider := &realOMPBatchProvider{harness: harness, scenario: scenario}
			server := httptest.NewServer(http.HandlerFunc(provider.serve))
			t.Cleanup(server.Close)
			models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-smoke-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Local smoke model","reasoning":true,"input":["text"],"contextWindow":128000,"maxTokens":4096,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"compat":{"supportsReasoningEffort":true}}]}}}`, server.URL+"/v1")
			requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
			nativeConfig := filepath.Join(root, "native.yml")
			requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"modelRoles":{"default":"openai/gpt-5"},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`), 0600))
			args := []string{"--config", nativeConfig, "--session-dir", filepath.Join(root, "sessions"), "--no-title", "--tools", "bash", "--no-lsp", "--no-extensions", "--no-skills", "--no-rules", "--no-ui"}
			db, err := store.Open(filepath.Join(root, "data"))
			requireStoreOK(t, err)
			oldTransport := http.DefaultTransport
			http.DefaultTransport = &fakeHTTP{}
			w := testWorker(t, &worker{
				b: testBridge(t, &Bridge{ctx: ctx, cfg: config.Config{
					OMP: binary, OMPArgs: [][]string{args}, OMPEnvironment: environment,
					DataDir: filepath.Join(root, "data"), WorkspaceRoot: filepath.Join(root, "workspace"), QueueCapacity: 4, ProgressMode: "off",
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
			workspace := filepath.Join(root, "workspace")
			requireStoreOK(t, os.WriteFile(filepath.Join(workspace, "artifact.txt"), []byte("old bytes\n"), 0600))
			hostSeen := false
			until := func(ready func() bool) { realOMPBatchUntil(t, w, harness, &hostSeen, ready) }
			nativeInput(t, w, 1, "/new "+workspace, false)
			until(func() bool { return w.nativeCatalog.cancel == nil })
			if w.client == nil {
				t.Fatal("native runtime failed to start")
			}
			nativeInput(t, w, 100, "batch smoke", false)
			until(func() bool {
				_, err := os.Stat(filepath.Join(workspace, "entered"))
				return err == nil && hostSeen
			})
			// A control operation must complete while the host tool is fenced; it
			// also gives the asynchronous attachment preparation a chance to run.
			nativeInput(t, w, 101, "/fast", false)
			deadline := time.Now().Add(300 * time.Millisecond)
			until(func() bool {
				return queueState(t, w, 101) == "done" && !w.controlInProgress() && time.Now().After(deadline)
			})
			assertNoDocument := func() {
				var count int
				requireStoreOK(t, db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE kind='document'").Scan(&count))
				if count != 0 {
					t.Fatalf("queued %d attachments before successful completion of the preceding tool", count)
				}
			}
			assertNoDocument()
			if scenario == "stop" {
				nativeInput(t, w, 102, "/stop", false)
				until(func() bool { return w.client == nil && !w.taskActive() && !w.rpcOperationActive })
				if queueState(t, w, 100) != "cancelled" {
					t.Fatal("stop did not cancel the original task")
				}
				assertNoDocument()
				return
			}
			requireStoreOK(t, os.WriteFile(filepath.Join(workspace, "release"), nil, 0600))
			until(func() bool { return queueState(t, w, 100) == "done" })
			if scenario == "failure" {
				assertNoDocument()
				return
			}
			var snapshot, state string
			var inbox, chat, thread int64
			requireStoreOK(t, db.DB.QueryRow("SELECT path,state,inbox_id,chat,thread FROM outbox WHERE kind='document'").Scan(&snapshot, &state, &inbox, &chat, &thread))
			if state != "pending" || inbox != 0 || chat != -10 || thread != 11 {
				t.Fatalf("attachment attributed incorrectly: state=%s inbox=%d chat=%d thread=%d", state, inbox, chat, thread)
			}
			contents, err := os.ReadFile(snapshot)
			requireStoreOK(t, err)
			if string(contents) != "completed bytes\n" {
				t.Fatalf("attachment did not snapshot completed tool output: %q", contents)
			}
		})
	}
}

type realOMPBatchProvider struct {
	harness  *realOMPProvider
	scenario string
}

func (p *realOMPBatchProvider) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-5","object":"model","created":1,"owned_by":"smoke"}]}`)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		p.harness.reject(w, "unexpected batch provider endpoint")
		return
	}
	var request struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "gpt-5" || !request.Stream {
		p.harness.reject(w, "unexpected batch provider request")
		return
	}
	hasBash, hasSend, bashResult, sendResult := false, false, false, false
	for _, tool := range request.Tools {
		hasBash = hasBash || tool.Function.Name == "bash"
		hasSend = hasSend || tool.Function.Name == "telegram_send"
	}
	for _, message := range request.Messages {
		bashResult = bashResult || message.Role == "tool" && message.ToolCallID == "call-batch-bash"
		sendResult = sendResult || message.Role == "tool" && message.ToolCallID == "call-batch-send"
	}
	p.harness.mu.Lock()
	p.harness.calls++
	stage := p.harness.calls
	p.harness.mu.Unlock()
	if !hasBash || !hasSend || stage > 2 || stage == 2 && (!bashResult || !sendResult) {
		p.harness.reject(w, "batch tools or their results missing, or provider work duplicated")
		return
	}
	select {
	case p.harness.changed <- struct{}{}:
	default:
	}
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(delta map[string]any, finish any) {
		chunk := map[string]any{"id": "batch-" + strconv.Itoa(stage), "object": "chat.completion.chunk", "created": 1, "model": "gpt-5", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		data, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		w.(http.Flusher).Flush()
	}
	if stage == 1 {
		command := "printf entered > entered; while [ ! -f release ]; do sleep 0.05; done; printf 'completed bytes\\n' > artifact.txt"
		if p.scenario == "failure" {
			command += "; exit 1"
		}
		arguments, _ := json.Marshal(map[string]string{"command": command})
		emit(map[string]any{"tool_calls": []any{
			map[string]any{"index": 0, "id": "call-batch-bash", "type": "function", "function": map[string]any{"name": "bash", "arguments": string(arguments)}},
			map[string]any{"index": 1, "id": "call-batch-send", "type": "function", "function": map[string]any{"name": "telegram_send", "arguments": `{"path":"artifact.txt","kind":"document","caption":"batch artifact"}`}},
		}}, nil)
		emit(map[string]any{}, "tool_calls")
	} else {
		emit(map[string]any{"content": "batch-complete"}, nil)
		emit(map[string]any{}, "stop")
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

func realOMPBatchUntil(t *testing.T, w *worker, provider *realOMPProvider, hostSeen *bool, ready func() bool) {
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
				t.Fatal("native RPC stream closed before batch contract completion")
			}
			var e struct {
				Type     string `json:"type"`
				ToolName string `json:"toolName"`
			}
			if json.Unmarshal(event, &e) == nil && e.Type == "host_tool_call" && e.ToolName == "telegram_send" {
				*hostSeen = true
			}
			w.ingestEvent(event)
		case <-w.ctx.Done():
			t.Fatal("real OMP batch smoke context ended")
		case <-timer.C:
			t.Fatalf("real OMP batch timed out: provider_calls=%d host_seen=%t active=%d", provider.count(), *hostSeen, w.active)
		}
		w.dispatch()
	}
}
