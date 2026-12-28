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

func TestRealOMPReloadCompatibility(t *testing.T) {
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
	t.Cleanup(cancel)

	provider := &realOMPProvider{errors: make(chan string, 1)}
	server := httptest.NewServer(http.HandlerFunc(provider.serveReload))
	t.Cleanup(server.Close)
	models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-reload-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Local reload model","reasoning":true,"input":["text"],"contextWindow":128000,"maxTokens":4096,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"compat":{"supportsReasoningEffort":true}}]}}}`, server.URL+"/v1")
	requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
	nativeConfig := filepath.Join(root, "native.yml")
	requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"modelRoles":{"default":"openai/gpt-5"},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`), 0600))
	extension := filepath.Join(root, "reload-probe.ts")
	writeReloadProbeExtension(t, extension, "v1")
	// --no-extensions limits discovery to explicit paths. --no-tools would also disable the probe.
	args := []string{"--config", nativeConfig, "--session-dir", filepath.Join(root, "sessions"),
		"--no-title", "--no-lsp", "--no-skills", "--no-rules", "--no-context-files", "--no-ui", "--no-extensions", "-e", extension}
	db, err := store.Open(filepath.Join(root, "data"))
	requireStoreOK(t, err)
	t.Cleanup(func() { requireStoreOK(t, db.Close()) })
	oldTransport := http.DefaultTransport
	http.DefaultTransport = &fakeHTTP{}
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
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
	})
	nativeInput(t, w, 1, "/new "+filepath.Join(root, "workspace"), false)
	realOMPUntil(t, w, provider, func() bool { return w.nativeCatalog.cancel == nil })
	if w.client == nil || !w.client.CommandCatalog().HasBuiltinCommand("reload") {
		t.Fatal("native startup did not expose /reload")
	}
	client, binding := w.client, w.binding
	run := func(id int64, text string, wantCalls int) {
		t.Helper()
		nativeInput(t, w, id, text, false)
		realOMPUntil(t, w, provider, func() bool {
			return queueState(t, w, id) == "done" && !w.taskActive() && !w.rpcOperationActive
		})
		if w.client != client || w.binding.Session != binding.Session || w.binding.SessionID != binding.SessionID {
			t.Fatalf("input %d replaced the native process or session", id)
		}
		if got := provider.count(); got != wantCalls {
			t.Fatalf("input %d: provider calls = %d, want %d", id, got, wantCalls)
		}
	}
	probe := func(id int64, call int, version string) {
		t.Helper()
		run(id, "reload probe", call)
		// Hooks compose. An old or duplicate handler would leave an extra suffix.
		if researchBody(t, w, id) != fmt.Sprintf("reply-%d:%s", call, version) {
			t.Fatalf("input %d: expected exactly one %s rewrite of reply %d", id, version, call)
		}
	}
	probe(2, 1, "v1")
	writeReloadProbeExtension(t, extension, "v2")
	run(3, "/reload keep", 1)
	probe(4, 2, "v2")

	// A local ACK alone cannot distinguish a failed reload from an ignored command.
	requireStoreOK(t, os.WriteFile(extension, []byte("export default function ("), 0600))
	run(5, "/reload", 2)
	realOMPUntil(t, w, provider, func() bool {
		return strings.Contains(nativeOutputs(t, w), filepath.Base(extension))
	})
	probe(6, 3, "v2")
}

func writeReloadProbeExtension(t *testing.T, path, marker string) {
	t.Helper()
	source := fmt.Sprintf(`import type { ExtensionAPI } from "@oh-my-pi/pi-coding-agent";
export default function (pi: ExtensionAPI): void {
  pi.on("assistant_message", event => ({
    content: event.message.content.map(block =>
      block.type === "text" ? { ...block, text: block.text + ":" + %q } : block,
    ),
  }));
}
`, marker)
	requireStoreOK(t, os.WriteFile(path, []byte(source), 0600))
}

func (p *realOMPProvider) serveReload(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		p.serve(w, r)
		return
	}
	var request struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "gpt-5" || !request.Stream {
		p.reject(w, "unexpected local reload provider request")
		return
	}
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"content":"reply-%d"},"finish_reason":"stop"}]}

data: [DONE]

`, call)
}
