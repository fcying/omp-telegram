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
	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

func TestRealOMPPlanReviewCompatibility(t *testing.T) {
	binary := realOMPBinary(t)
	root, err := filepath.Abs(t.TempDir())
	requireStoreOK(t, err)
	workspace := filepath.Join(root, "workspace")
	// Preview deliberately refuses sessions outside this workspace.
	sessions := filepath.Join(workspace, "sessions")
	for _, dir := range []string{sessions, filepath.Join(root, "home"), filepath.Join(root, "agent"), filepath.Join(root, "data"), filepath.Join(root, "tmp")} {
		requireStoreOK(t, os.MkdirAll(dir, 0700))
	}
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
	args := []string{"--config", nativeConfig, "--session-dir", sessions, "--no-title", "--no-lsp", "--no-skills", "--no-rules", "--no-extensions"}
	db, err := store.Open(filepath.Join(root, "data"))
	requireStoreOK(t, err)
	oldTransport := http.DefaultTransport
	fake := &fakeHTTP{}
	http.DefaultTransport = fake
	w := testWorker(t, &worker{
		b: testBridge(t, &Bridge{ctx: ctx, cfg: config.Config{
			OMP: binary, OMPArgs: [][]string{args}, OMPEnvironment: environment,
			AllowedUsers: []int64{7}, AllowedChats: []int64{-10},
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
	until := func(ready func() bool) { realOMPUntil(t, w, harness, ready) }
	nativeInput(t, w, 1, "/new "+workspace, false)
	until(func() bool { return w.nativeCatalog.cancel == nil })
	if w.client == nil || !w.client.CommandCatalog().HasBuiltinCommand("plan-review") || !planSessionLocal(sessions, w.binding.Session) {
		t.Fatal("expected an isolated session with the native plan-review builtin")
	}
	client := w.client
	// OMP can defer creating a session journal until the first assistant
	// message. Make it durable through the real agent, never a forged header.
	nativeInput(t, w, 2, "Create a session for the review.", false)
	until(func() bool { return queueState(t, w, 2) == "done" })
	if provider.count() != 1 {
		t.Fatal("failed to initialize the isolated session")
	}
	nativeInput(t, w, 3, "/plan on", false)
	until(func() bool { return !w.controlInProgress() && len(w.queue) == 0 })
	if !w.plan.tracked || queueState(t, w, 3) != "done" {
		t.Fatal("native Plan mode was not confirmed")
	}
	nativeInput(t, w, 4, "/plan_review", false)
	until(func() bool { return !w.taskActive() && !w.rpcOperationActive && len(w.queue) == 0 })
	if !strings.Contains(nativeOutputs(t, w), "No plan to review yet.") || provider.count() != 1 {
		t.Fatal("empty plan did not produce a local refusal")
	}
	writeReviewPlan(t, w.binding.Session)
	for i, decision := range []string{planRefine, planApprove} {
		id := int64(10 + 3*i)
		nativeInput(t, w, id, "/plan_review", true)
		until(func() bool { return reviewVisible(w) && w.pendingSubmission == nil })
		if w.active != id || queueState(t, w, id) != "submitted" || provider.count() != 1 {
			t.Fatal("local command ACK released the root or ran the model")
		}
		planReviewButton(t, w, fake, id+1, w.tr(i18n.Msg.PlanPreviewSend))
		until(func() bool { return reviewVisible(w) })
		if !fake.has(11, "PRIVATE_REVIEW_TAIL") {
			t.Fatal("review showed only the shortened native title")
		}
		planReviewButton(t, w, fake, id+2, decision)
		until(func() bool {
			return !w.taskActive() && !w.rpcOperationActive && !w.pendingNativeUI() && !w.plan.refresh
		})
		state, err := w.call("get_state", nil)
		requireStoreOK(t, err)
		var snapshot struct {
			Planning *bool `json:"planModeEnabled"`
		}
		requireStoreOK(t, json.Unmarshal(state, &snapshot))
		if w.client != client || queueState(t, w, id) != "done" || snapshot.Planning == nil || *snapshot.Planning != (decision == planRefine) {
			t.Fatalf("unexpected native state after %s", decision)
		}
	}
	if provider.count() != 2 || strings.Count(provider.request(1), "PRIVATE_REVIEW_TAIL") != 1 ||
		strings.Count(researchBody(t, w, 13), "real review result") != 1 || strings.Count(nativeOutputs(t, w), "real review result") != 2 ||
		strings.Contains(nativeOutputs(t, w), "PRIVATE_REVIEW_TAIL") {
		t.Fatal("expected a single approved plan in the provider request and a single result on the approving root")
	}
}
