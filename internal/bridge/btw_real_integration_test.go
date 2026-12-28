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

func TestRealOMPBtwCompatibility(t *testing.T) {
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
	provider := &realOMPProvider{root: make(chan struct{}), errors: make(chan string, 1)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveBtwSmoke(ctx, provider, w, r)
	}))
	t.Cleanup(server.Close)
	models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-smoke-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Local BTW smoke model","reasoning":true,"input":["text"],"contextWindow":128000,"maxTokens":4096}]}}}`, server.URL+"/v1")
	requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
	nativeConfig := filepath.Join(root, "native.yml")
	// Request native suggestions in the isolated profile, independent of the
	// default (off in OMP 19.8.10, on in 19.8.11).
	requireStoreOK(t, os.WriteFile(nativeConfig, []byte(`{"modelRoles":{"default":"openai/gpt-5"},"btw":{"inject":true},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`), 0600))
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

	input := func(id int64, text string) { nativeInput(t, w, id, text, false) }
	// Observe the native partial answer before cancelling. The provider never
	// finishes that request, so a successful cancellation cannot race a stop.
	var partial bool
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
			case result := <-w.sendResults:
				w.preparedSend(result)
			case result := <-w.steerFence.probeResults:
				w.steeredQuiescenceFinished(result)
			case result := <-w.btw.result:
				w.btwFinished(result)
			case result := <-w.btw.preview:
				w.btwPreviewFinished(result)
			case now := <-tick.C:
				w.steeredTick(now)
				w.btwTick(now)
			case event, ok := <-events:
				if !ok {
					t.Fatalf("native RPC stream closed during %s", phase)
				}
				var frame struct{ Type, Delta string }
				if json.Unmarshal(event, &frame) == nil && frame.Type == "btw_delta" && frame.Delta != "" && provider.count() == 4 {
					partial = true
				}
				w.ingestEvent(event)
			case <-ctx.Done():
				t.Fatalf("real OMP context ended during %s", phase)
			case <-timer.C:
				t.Fatalf("timeout during %s: provider_calls=%d active=%d btw_active=%t", phase, provider.count(), w.active, w.btw.active != nil)
			}
			w.dispatch()
		}
	}
	input(1, "/new "+workspace)
	until("startup", func() bool { return w.nativeCatalog.cancel == nil })
	if w.client == nil {
		t.Fatal("isolated native BTW runtime failed to start")
	}
	input(100, "smoke main root")
	until("main stream", func() bool { return w.stream.Len() > 0 && !w.rpcOperationActive })
	client, rootID, turn, owner := w.client, w.rootRequestID, w.turn, w.owner
	input(101, "/followup smoke queued prompt")
	assertRoot := func() {
		t.Helper()
		if w.client != client || rootID == "" || w.rootRequestID != rootID || w.turn != turn || w.owner != owner || w.active != 100 || !w.busy ||
			queueState(t, w, 100) != "submitted" || queueState(t, w, 101) != "pending" || len(w.queue) != 1 {
			t.Fatal("BTW changed the streaming main root or released its queue")
		}
	}
	// Private topic posts can implicitly reply to a creation service message
	// with its own message ID, not the thread ID.
	side := update(102, w.key.thread, "/btw smoke side question")
	side.Message.Chat.Type = "private"
	side.Message.ReplyToMessage = &telegram.Message{
		MessageID: 5, MessageThreadID: w.key.thread, Chat: side.Message.Chat, From: side.Message.From,
		ForumTopicCreated: &telegram.ForumTopicCreated{Name: "test"},
	}
	// A suggestion can be the entire answer. The native terminal field, not
	// the presence of XML in streamed text, must produce the action buttons.
	askSide := func(u telegram.Update, suggestion string) int64 {
		t.Helper()
		raw, err := json.Marshal(u)
		requireStoreOK(t, err)
		requireStoreOK(t, db.Accept(u.UpdateID, raw))
		w.handle(incoming{id: u.UpdateID, msg: u.Message})
		w.dispatch()
		until("side answer", func() bool { return w.btw.active == nil && queueState(t, w, u.UpdateID) == "done" })
		assertRoot()
		deliverReplies(t, w)
		if !fake.has(11, "<pre>"+suggestion+"</pre>") || fake.has(11, "&lt;inject") {
			t.Fatal("native BTW suggestion was not shown as a separate instruction")
		}
		mid, send := btwTestButton(t, fake, 0, 0)
		_, dismiss := btwTestButton(t, fake, 0, 1)
		if !strings.HasSuffix(send, ":send") || !strings.HasSuffix(dismiss, ":close") {
			t.Fatal("native BTW suggestion did not offer send and close actions")
		}
		btwClick(t, w, u.UpdateID+1, owner, mid, dismiss)
		assertRoot()
		return mid
	}
	mid := askSide(side, "side-complete")
	// A verbatim marker refers to the follow-up, not the topic's first question.
	follow := update(104, w.key.thread, "/btw smoke side follow-up")
	follow.Message.ReplyToMessage = btwMessage(w, mid)
	askSide(follow, "smoke side follow-up")
	input(106, "/btw smoke slow question")
	until("side stream", func() bool { return partial && w.btw.active != nil })
	input(107, "/btw cancel")
	until("side cancellation", func() bool { return w.btw.active == nil && queueState(t, w, 107) == "done" })
	assertRoot()
	history, err := client.BtwHistory(ctx)
	requireStoreOK(t, err)
	if len(history) != 2 || history[0].ID == history[1].ID ||
		history[0].Question != "smoke slow question" || history[0].Status != "cancelled" || history[0].Answer != "side-partial" ||
		history[1].Question != "smoke side question" || history[1].Status != "complete" || history[1].Answer != "<inject>side-complete</inject>" ||
		len(history[1].FollowUps) != 1 || history[1].Latest().Question != "smoke side follow-up" || history[1].Latest().Status != "complete" || history[1].Latest().Answer != "<inject/>" {
		t.Fatal("native BTW history lost the completed answer or the cancelled partial answer")
	}
	close(provider.root)
	until("main and queued replies", func() bool { return queueState(t, w, 100) == "done" && queueState(t, w, 101) == "done" })
	if w.client != client || provider.count() != 5 || researchBody(t, w, 100) != "root-complete" || researchBody(t, w, 101) != "queued-complete" {
		t.Fatal("BTW polluted the main replies, replayed work or replaced the native session")
	}
}

func serveBtwSmoke(ctx context.Context, p *realOMPProvider, w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		p.serve(w, r)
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
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&request) != nil || request.Model != "gpt-5" || !request.Stream {
		p.reject(w, "unexpected BTW provider request")
		return
	}
	p.mu.Lock()
	p.calls++
	stage := p.calls
	p.mu.Unlock()
	var user string
	var rootAnswer, sideContext bool
	for _, m := range request.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		text := realOMPContentText(m.Content)
		if m.Role == "user" {
			user = text
		} else if strings.Contains(text, "root-complete") {
			rootAnswer = true
		}
		sideContext = sideContext || strings.Contains(text, "smoke side ") || strings.Contains(text, "smoke slow question") || strings.Contains(text, "side-complete") || strings.Contains(text, "side-partial")
	}
	want := [...]string{"smoke main root", "smoke side question", "smoke side follow-up", "smoke slow question", "smoke queued prompt"}
	if stage > len(want) || !strings.Contains(user, want[stage-1]) {
		p.reject(w, "BTW provider work was duplicated, lost or reordered")
		return
	}
	if stage == 5 && (!rootAnswer || sideContext) {
		p.reject(w, "queued prompt lost the main reply or inherited private BTW context")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(text string, finish any) {
		chunk := map[string]any{"id": fmt.Sprintf("btw-%d", stage), "object": "chat.completion.chunk", "created": 1, "model": "gpt-5",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": text}, "finish_reason": finish}}}
		data, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		w.(http.Flusher).Flush()
	}
	switch stage {
	case 1:
		emit("root-", nil)
		select {
		case <-p.root:
		case <-r.Context().Done():
			return
		case <-ctx.Done():
			return
		}
		emit("complete", nil)
	case 2:
		emit("<inject>side-", nil)
		emit("complete</inject>", nil)
	case 3:
		emit("<inject/>", nil)
	case 4:
		emit("side-partial", nil)
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
		return
	case 5:
		emit("queued-complete", nil)
	}
	emit("", "stop")
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}
