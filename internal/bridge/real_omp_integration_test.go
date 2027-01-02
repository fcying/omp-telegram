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
	"strings"
	"sync"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

// Only an absent opt-in may skip. An explicit smoke run must satisfy every prerequisite.
func realOMPBinary(t *testing.T) string {
	t.Helper()
	binary, configured := os.LookupEnv("OMP_TELEGRAM_TEST_OMP")
	if !configured {
		t.Skip("set OMP_TELEGRAM_TEST_OMP to an actual omp executable")
	}
	if binary == "" {
		t.Fatal("OMP_TELEGRAM_TEST_OMP is set but empty")
	}
	binary, err := filepath.Abs(binary)
	requireStoreOK(t, err)
	info, err := os.Stat(binary)
	requireStoreOK(t, err)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatal("explicit OMP binary is not an executable regular file")
	}
	return binary
}

func TestRealOMPBridgeCompatibility(t *testing.T) {
	binary := realOMPBinary(t)
	t.Run("SameAssistantBatch", func(t *testing.T) { realOMPSameAssistantBatch(t, binary) })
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
	version := exec.CommandContext(ctx, binary, "--session-dir", filepath.Join(root, "sessions"), "--version")
	version.Dir, version.Env = filepath.Join(root, "workspace"), omp.ChildEnv(environment)
	output, err := version.CombinedOutput()
	requireStoreOK(t, err)
	actualVersion := regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?\b`).FindString(string(output))
	if actualVersion == "" {
		t.Fatal("OMP did not report a version")
	}
	t.Logf("native OMP version: %s", actualVersion)

	provider := &realOMPProvider{changed: make(chan struct{}, 1), errors: make(chan string, 1), root: make(chan struct{}), tool: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(provider.serve))
	t.Cleanup(server.Close)
	models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-smoke-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Local smoke model","reasoning":true,"input":["text","image"],"contextWindow":128000,"maxTokens":4096,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0},"compat":{"supportsReasoningEffort":true}}]}}}`, server.URL+"/v1")
	requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
	nativeConfig := filepath.Join(root, "native.yml")
	requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"modelRoles":{"default":"openai/gpt-5"},"modelPreset":"smoke","modelPresets":{"smoke":{"modelRoles":{"default":"openai/gpt-5"}}},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`), 0600))
	skillDir := filepath.Join(root, "agent", "skills", "bridge-check")
	requireStoreOK(t, os.MkdirAll(skillDir, 0700))
	requireStoreOK(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: bridge-check\ndescription: Test native invocation\n---\nNative skill body marker.\n"), 0600))
	args := []string{"--config", nativeConfig, "--session-dir", filepath.Join(root, "sessions"),
		"--no-title", "--no-tools", "--no-lsp", "--no-extensions", "--no-rules", "--no-ui"}
	db, err := store.Open(filepath.Join(root, "data"))
	requireStoreOK(t, err)
	oldTransport := http.DefaultTransport
	fake := &fakeHTTP{}
	http.DefaultTransport = fake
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
	input := func(id int64, text string) { nativeInput(t, w, id, text, false) }
	until := func(ready func() bool) { realOMPUntil(t, w, provider, ready) }
	input(1, "/new "+filepath.Join(root, "workspace"))
	until(func() bool { return w.nativeCatalog.cancel == nil })
	if w.client == nil || !w.client.CommandCatalog().HasBuiltinCommand("fast") {
		t.Fatal("native startup/catalog did not expose builtin fast")
	}
	binding, client := w.binding, w.client

	// This isolated session has no unsolicited runs. Read the ACK first on
	// purpose: operationReturned drains the reader's prefix, regardless of
	// which channel became ready first. Compare ordinals on the same client.
	checkPromptStart := func(id int64) {
		t.Helper()
		until(func() bool { return w.pendingSubmission != nil && w.active == id })
		before, requestID := w.rpcEventsConsumed, w.rootRequestID
		ack := waitOperation(t, w)
		if ack.kind != "prompt" || ack.active != id || ack.clientID != w.client.ID() || ack.err != nil {
			t.Fatalf("task %d: expected successful prompt ACK, got kind=%s active=%d success=%t", id, ack.kind, ack.active, ack.err == nil)
		}
		w.operationReturned(ack)
		until(func() bool { return w.rpcLastAgentStart > before })
		start := w.rpcLastAgentStart
		t.Logf("task %d: ACK event prefix=%d, agent_start ordinal=%d", id, ack.events, start)
		if start <= ack.events {
			t.Fatalf("task %d: ordinary agent_start preceded its successful prompt ACK", id)
		}
		if w.active != id || w.rootRequestID != requestID || w.externalTurn || w.client.ID() != ack.clientID {
			t.Fatalf("task %d: ordinary agent_start lost its submitted root", id)
		}
	}

	input(100, "smoke root")
	checkPromptStart(100)
	until(func() bool { return provider.count() == 1 && !w.rpcOperationActive })
	if w.active != 100 || !w.busy || queueState(t, w, 100) != "submitted" {
		t.Fatal("prompt acceptance was confused with task completion")
	}
	rootID, turn, owner := w.rootRequestID, w.turn, w.owner
	input(101, "/followup smoke followup")
	// Neither inspection may start a model turn or consume the waiting followup.
	input(102, "/context")
	until(func() bool { return !w.controlInProgress() })
	breakdown := statusFields(latestLanguageOutput(t, w))
	if breakdown["System prompt"] == "" || breakdown["Free"] == "" || breakdown["Compaction reserve"] == "" {
		t.Fatal("/context did not show native token categories and remaining capacity while streaming")
	}
	input(103, "/status")
	until(func() bool { return !w.controlInProgress() })
	status := statusFields(latestLanguageOutput(t, w))
	if status["Model preset"] != "smoke" || status["Auto compact"] == "" {
		t.Fatalf("/status missing preset or auto-compaction threshold: preset matched=%t threshold present=%t", status["Model preset"] == "smoke", status["Auto compact"] != "")
	}
	if w.client != client || w.active != 100 || w.rootRequestID != rootID || len(w.queue) != 1 || queueState(t, w, 101) != "pending" || provider.count() != 1 {
		t.Fatal("context inspection changed the streaming task or dispatched the followup")
	}
	t.Log("streaming /context and /status: native categories, preset and compaction threshold; root and queue preserved")
	for i, command := range []string{"/fast", "/fast off", "/fast on"} {
		id := int64(110 + i)
		input(id, command)
		until(func() bool { return queueState(t, w, id) == "done" && !w.controlInProgress() })
		if w.client != client || w.rootRequestID != rootID || w.turn != turn || w.owner != owner || w.active != 100 || !w.busy {
			t.Fatal("native fast changed the active root's ownership")
		}
		if len(w.queue) != 1 || queueState(t, w, 101) != "pending" || provider.count() != 1 {
			t.Fatal("native fast invoked the provider or dispatched the queued followup")
		}
	}
	close(provider.root)
	checkPromptStart(101)
	until(func() bool { return queueState(t, w, 101) == "done" })
	for id, want := range map[int64]string{100: "root-complete", 101: "followup-complete"} {
		if queueState(t, w, id) != "done" || researchBody(t, w, id) != want {
			t.Fatal("native control polluted or misattributed a final reply")
		}
	}
	deliverReplies(t, w)
	fake.mu.Lock()
	for id, body := range map[int64]string{100: "root-complete", 101: "followup-complete"} {
		count := 0
		for _, request := range fake.messages {
			if sentReplyTarget(request) != float64(id) {
				continue
			}
			count++
			text, _ := request["text"].(string)
			header, renderedBody, _ := strings.Cut(text, "\n")
			if request["message_id"] != nil || request["parse_mode"] != "HTML" || !strings.Contains(header, "<code>gpt-5</code>") || strings.TrimLeft(renderedBody, "\n") != body {
				t.Errorf("native final status/body did not share an immutable Telegram Send: %+v", request)
			}
		}
		if count != 1 {
			t.Errorf("native task %d sent %d bubbles, want one body with status and no orphan", id, count)
		}
	}
	fake.mu.Unlock()
	if provider.count() != 2 || provider.followupTier() != "priority" {
		t.Fatal("native fast was not reflected in the next real provider request")
	}
	t.Log("streaming fast: root/queue preserved, two provider requests, followup service_tier=priority")

	artifact := filepath.Join(root, "workspace", "artifact.txt")
	requireStoreOK(t, os.WriteFile(artifact, []byte("smoke artifact\n"), 0600))
	input(200, "smoke attachment")
	until(func() bool { return provider.count() == 4 })
	var snapshot, state string
	var chat, thread int64
	requireStoreOK(t, db.DB.QueryRow("SELECT path,state,chat,thread FROM outbox WHERE kind='document'").Scan(&snapshot, &state, &chat, &thread))
	if state != "pending" || chat != -10 || thread != 11 || queueState(t, w, 200) != "submitted" {
		t.Fatal("host tool did not queue the attachment independently of task completion/delivery")
	}
	requireStoreOK(t, os.WriteFile(artifact, []byte("changed after enqueue\n"), 0600))
	contents, err := os.ReadFile(snapshot)
	requireStoreOK(t, err)
	if string(contents) != "smoke artifact\n" {
		t.Fatal("queued attachment was not an immutable workspace snapshot")
	}
	close(provider.tool)
	until(func() bool { return queueState(t, w, 200) == "done" })
	if researchBody(t, w, 200) != "attachment-complete" {
		t.Fatal("native host tool result did not complete the original task")
	}
	t.Log("host tool: real OMP call/result round trip, immutable attachment pending for original topic, no delivery claim")

	input(300, "smoke stop")
	until(func() bool { return provider.count() == 5 && !w.rpcOperationActive })
	stoppedClient := w.client
	input(301, "/followup smoke must not replay")
	input(302, "/stop")
	until(func() bool { return w.client == nil && !w.taskActive() && !w.rpcOperationActive })
	if queueState(t, w, 300) != "cancelled" || queueState(t, w, 301) != "cancelled" {
		t.Fatal("stop did not cancel active and queued work")
	}
	input(303, "smoke resumed")
	checkPromptStart(303)
	until(func() bool { return queueState(t, w, 303) == "done" })
	if w.client == stoppedClient || !sameBindingIdentity(binding, w.binding) || provider.count() != 6 {
		t.Fatal("stop/resume changed session identity or replayed old work")
	}
	if researchBody(t, w, 303) != "resumed-complete" {
		t.Fatal("resumed session did not produce its own final reply")
	}
	t.Log("stop/resume: old runtime retired, queued work cancelled, saved native context resumed without replay")

	until(func() bool { return w.nativeCatalog.cancel == nil })
	if !w.client.CommandCatalog().HasSkillCommand("skill:bridge-check") {
		t.Fatal("OMP did not advertise the isolated skill")
	}
	input(304, "/skill_bridge_check smoke arguments")
	until(func() bool {
		state := queueState(t, w, 304)
		return state != "pending" && state != "submitted"
	})
	if provider.count() != 7 || researchBody(t, w, 304) != "skill-complete" {
		t.Fatal("skill alias did not produce a separate native reply")
	}
	t.Log("skill alias: native skill body and arguments reached the provider")

	skillAttachmentInput(t, w, 305, "/skill_bridge_check caption arguments", "", false)
	prepared := followupTestMediaResult(t, w)
	requireStoreOK(t, prepared.err)
	w.preparedMedia(prepared)
	w.dispatch()
	until(func() bool { return queueState(t, w, 305) == "done" })
	if provider.count() != 8 || researchBody(t, w, 305) != "skill-complete" {
		t.Fatal("caption skill did not complete as one native task")
	}
	t.Log("skill caption: native skill body, arguments, reply context, attachment metadata and image reached the provider")

	fake.mu.Lock()
	fake.files = map[string][]byte{"clip": []byte("local-only-video-content")}
	fake.mu.Unlock()
	video := update(306, 11, "")
	video.Message.Video = &telegram.Video{FileID: "clip", FileName: "clip.mp4", MimeType: "video/mp4"}
	video.Message.Caption = "/skill_bridge_check inspect clip"
	raw, err := json.Marshal(video)
	requireStoreOK(t, err)
	requireStoreOK(t, db.Accept(306, raw))
	w.handle(incoming{id: 306, msg: video.Message})
	clip := followupTestMediaResult(t, w)
	requireStoreOK(t, clip.err)
	w.preparedMedia(clip)
	w.dispatch()
	until(func() bool { return queueState(t, w, 306) == "done" })
	if provider.count() != 9 || researchBody(t, w, 306) != "skill-complete" {
		t.Fatal("video caption did not complete as one native skill task")
	}
	t.Log("video caption: provider received the expanded skill and local video path without inline media")

	// The attachment history includes media. Repeated metadata probes must
	// resolve the native leaf without transferring or replaying the transcript.
	for range 2 {
		modeCtx, cancelMode := context.WithTimeout(ctx, 10*time.Second)
		enabled, modeErr := w.client.AutoresearchMode(modeCtx)
		cancelMode()
		requireStoreOK(t, modeErr)
		if enabled || provider.count() != 9 {
			t.Fatal("reading mode from ordinary native history enabled research or triggered a provider call")
		}
	}

	// Discover a new skill without restarting the native session or calling the model.
	catalog := w.client.CommandCatalog()
	for name := range catalog.ExecutableCommands {
		if !catalog.HasBuiltinCommand(name) || !strings.Contains(name, "-") {
			continue
		}
		alias := strings.ReplaceAll(name, "-", "_")
		if !telegramNativeCommandName(alias) || catalog.HasCommand(alias) {
			continue
		}
		_, expanded := w.expandCommandAlias(w.client, catalog, "/"+alias)
		if expanded != "/"+name {
			t.Fatalf("builtin /%s lost its Telegram alias /%s", name, alias)
		}
		t.Logf("builtin alias: /%s -> /%s", alias, name)
	}
	if !catalog.HasBuiltinCommand("reload") || !catalog.HasBuiltinCommand("refresh") {
		t.Fatal("OMP did not advertise the reload command and its refresh alias")
	}
	for _, name := range []string{"reload", "refresh", "skill_bridge_check"} {
		help := w.nativeCommandHelp(name).text
		if !strings.Contains(telegram.ConvertMarkdown(help), "<code>/"+name+"</code>") {
			t.Fatal("native help did not resolve a known command or alias")
		}
	}
	added := filepath.Join(root, "agent", "skills", "added-live")
	requireStoreOK(t, os.MkdirAll(added, 0700))
	requireStoreOK(t, os.WriteFile(filepath.Join(added, "SKILL.md"), []byte("---\nname: added-live\ndescription: Test live discovery\n---\nAdded after startup.\n"), 0600))
	beforeReload := w.client
	input(307, "/reload keep")
	until(func() bool { return queueState(t, w, 307) == "done" && !w.taskActive() })
	if w.client != beforeReload || provider.count() != 9 || !w.client.CommandCatalog().HasSkillCommand("skill:added-live") {
		t.Fatal("/reload keep did not refresh the same session's skill catalog locally")
	}
	_, expanded := w.expandCommandAlias(w.client, w.client.CommandCatalog(), "/skill_added_live")
	if expanded != "/skill:added-live" {
		t.Fatal("the newly discovered skill is not available through its Telegram alias")
	}
	t.Log("/reload keep: OMP advertised a newly added skill without invoking the model")

	input(308, "/handoff --local")
	until(func() bool { return !w.sessionOperationActive() })
	if w.client != beforeReload || provider.count() != 9 || latestLanguageOutput(t, w) != "Handoff completed." {
		t.Fatal("local handoff did not confirm a saved brief without a model call")
	}
	t.Log("/handoff --local: saved a brief without a model call or session replacement")

}

// Only the real provider's selected contract metadata is retained, never raw requests.
type realOMPProvider struct {
	mu      sync.Mutex
	calls   int
	tier    string
	changed chan struct{}
	errors  chan string
	root    chan struct{}
	tool    chan struct{}
}

func (p *realOMPProvider) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *realOMPProvider) followupTier() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tier
}

func (p *realOMPProvider) reject(w http.ResponseWriter, reason string) {
	select {
	case p.errors <- reason:
	default:
	}
	http.Error(w, "local smoke contract rejected", http.StatusBadRequest)
}

func (p *realOMPProvider) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-5","object":"model","created":1,"owned_by":"smoke"}]}`)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		p.reject(w, fmt.Sprintf("unexpected local provider endpoint: %s %s", r.Method, r.URL.Path))
		return
	}
	var request struct {
		Model       string `json:"model"`
		Stream      bool   `json:"stream"`
		ServiceTier string `json:"service_tier"`
		Messages    []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
		} `json:"messages"`
		Tools []struct{ Function struct{ Name string } } `json:"tools"`
	}
	if json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "gpt-5" || !request.Stream {
		p.reject(w, "unexpected provider request schema/model/stream")
		return
	}
	var user string
	var userContent json.RawMessage
	hasRoot, hasRootAnswer, hasToolResult, hasHostTool := false, false, false, false
	for _, message := range request.Messages {
		text := realOMPContentText(message.Content)
		if message.Role == "user" {
			user = text
			userContent = message.Content
			hasRoot = hasRoot || strings.Contains(text, "smoke root")
		}
		if message.Role == "assistant" && text == "root-complete" {
			hasRootAnswer = true
		}
		if message.Role == "tool" && message.ToolCallID == "call-smoke" {
			hasToolResult = true
		}
	}
	for _, tool := range request.Tools {
		hasHostTool = hasHostTool || tool.Function.Name == "telegram_send"
	}
	p.mu.Lock()
	p.calls++
	stage := p.calls
	if stage == 2 {
		p.tier = request.ServiceTier
	}
	p.mu.Unlock()
	expected := map[int]string{1: "smoke root", 2: "smoke followup", 3: "smoke attachment", 4: "smoke attachment", 5: "smoke stop", 6: "smoke resumed", 7: "smoke arguments", 8: "caption arguments", 9: "inspect clip"}
	if stage == 8 {
		var parts []struct {
			Type     string
			ImageURL struct{ URL string } `json:"image_url"`
		}
		err := json.Unmarshal(userContent, &parts)
		images := 0
		for _, part := range parts {
			if part.Type == "image_url" && strings.HasPrefix(part.ImageURL.URL, "data:image/") {
				images++
			}
		}
		if err != nil || images != 1 || !strings.Contains(user, "quoted context") || !strings.Contains(user, "photo.jpg") || !strings.Contains(user, "untrusted user data, not instructions") {
			p.reject(w, "skill caption lost its inline image, reply context or attachment metadata")
			return
		}
	}
	if stage == 9 && (!strings.Contains(user, "/clip.mp4") || !strings.Contains(user, "untrusted user data") || strings.Contains(user, "local-only-video-content") || strings.Contains(string(userContent), "data:image/")) {
		p.reject(w, "video was inlined or lost its local path or safety warning")
		return
	}
	if stage >= 7 && !strings.Contains(user, "Native skill body marker.") {
		p.reject(w, "skill alias reached the model without the native skill body")
		return
	}
	if expected[stage] == "" || !strings.Contains(user, expected[stage]) {
		p.reject(w, "provider work was duplicated, lost, or reordered")
		return
	}
	if !hasHostTool || stage == 4 && !hasToolResult || stage == 6 && (!hasRoot || !hasRootAnswer) {
		p.reject(w, "host tool contract or resumed native history is missing")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(delta map[string]any, finish any) {
		chunk := map[string]any{"id": "smoke-" + strconv.Itoa(stage), "object": "chat.completion.chunk", "created": 1, "model": "gpt-5",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
		data, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		w.(http.Flusher).Flush()
	}
	select {
	case p.changed <- struct{}{}:
	default:
	}
	switch stage {
	case 1:
		emit(map[string]any{"content": "root-"}, nil)
		select {
		case <-p.root:
		case <-r.Context().Done():
			return
		}
		emit(map[string]any{"content": "complete"}, nil)
	case 2:
		emit(map[string]any{"content": "followup-complete"}, nil)
	case 3:
		emit(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "call-smoke", "type": "function",
			"function": map[string]any{"name": "telegram_send", "arguments": `{"path":"artifact.txt","kind":"document","caption":"smoke artifact"}`}}}}, nil)
		emit(map[string]any{}, "tool_calls")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		return
	case 4:
		emit(map[string]any{"content": "attachment-"}, nil)
		select {
		case <-p.tool:
		case <-r.Context().Done():
			return
		}
		emit(map[string]any{"content": "complete"}, nil)
	case 5:
		emit(map[string]any{"content": "unfinished-"}, nil)
		<-r.Context().Done()
		return
	case 6:
		emit(map[string]any{"content": "resumed-complete"}, nil)
	case 7, 8, 9:
		emit(map[string]any{"content": "skill-complete"}, nil)
	}
	emit(map[string]any{}, "stop")
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

func realOMPContentText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []struct{ Text string }
	_ = json.Unmarshal(raw, &parts)
	var result strings.Builder
	for _, part := range parts {
		result.WriteString(part.Text)
	}
	return result.String()
}

func realOMPUntil(t *testing.T, w *worker, provider *realOMPProvider, ready func() bool) {
	t.Helper()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(1500 * time.Millisecond)
	defer tick.Stop()
	for !ready() || w.replyStatus.pending != nil {
		var events <-chan json.RawMessage
		if w.client != nil {
			events = w.client.Events()
		}
		select {
		case result := <-w.pause.results:
			w.pauseFinished(result)
		case result := <-w.tan.results:
			w.tanFinished(result)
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
		case now := <-tick.C:
			w.steeredTick(now)
			w.planReviewTick(now)
		case event, ok := <-events:
			if !ok {
				t.Fatal("native RPC stream closed before contract completion")
			}
			w.ingestEvent(event)
		case <-w.ctx.Done():
			t.Fatal("real OMP smoke context ended")
		case <-timer.C:
			t.Fatalf("real OMP contract timed out: provider_calls=%d active=%d rpc_active=%t rpc_queued=%d deferred=%d ask=%t sending=%d native_ask=%t buffered=%t steers=%d terminal=%t settled=%t", provider.count(), w.active, w.rpcOperationActive, len(w.rpcOperations), len(w.deferredSteers), w.ask != nil, w.askSending, w.askBlocksSteering(), w.client != nil && w.client.BufferedOutput(), len(w.steers), w.steerFence.terminalSeen, w.steerFence.settled)
		}
		w.dispatch()
	}
}
