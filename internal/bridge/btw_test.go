package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/telegram"
)

func fixtureBtw(cmd, resp map[string]any, emit func(any)) {
	question, _ := cmd["question"].(string)
	id, _ := cmd["recordId"].(string)
	turn := func(q, status, answer string) map[string]any {
		return map[string]any{"question": q, "status": status, "answer": answer}
	}
	record := func(status, answer string) map[string]any {
		if id == "" {
			return map[string]any{"id": "side", "question": question, "status": status, "answer": answer}
		}
		return map[string]any{"id": id, "question": "prior", "status": "complete", "answer": "earlier answer", "followUps": []any{turn(question, status, answer)}}
	}
	switch cmd["type"] {
	case "btw_cancel":
		resp["data"] = map[string]any{"cancelled": id == "side"}
		emit(resp)
	case "get_btw_history":
		var history []any
		for i := range 6 {
			history = append(history, map[string]any{"id": fmt.Sprintf("history-%d", i), "question": fmt.Sprintf("history question %d", i), "status": "complete", "answer": fmt.Sprintf("saved answer %d", i)})
		}
		history[0] = map[string]any{
			"id": "history-0", "question": "history question 0", "status": "interrupted", "answer": "PRIVATE draft",
			"followUps": []any{turn("retry", "interrupted", "PRIVATE follow-up"), turn("saved", "complete", "<inject/>")},
		}
		resp["data"] = map[string]any{"records": history}
		emit(resp)
	case "btw":
		if _, sent := cmd["inject"]; sent || question == "reject" {
			resp["success"], resp["error"] = false, "PRIVATE rejected"
			emit(resp)
			return
		}
		resp["data"] = map[string]any{"record": record("running", "")}
		emit(map[string]any{"type": "btw_record", "record": record("running", "")})
		emit(resp)
		if question == "hold" {
			return
		}
		final := map[string]any{"type": "btw_record", "record": record("complete", "answer to "+question+" in "+id)}
		switch question {
		case "suggest":
			final["record"] = record("complete", "Use this.\n<inject>correct direction</inject>")
			final["inject"] = "correct direction"
		case "empty self":
			final["record"] = record("complete", "Use this.\n<inject />")
			final["inject"] = question
		case "slash":
			final["inject"] = "/new foreign"
		case "no flag":
			final["record"] = record("complete", "<inject>not a suggestion</inject>")
		case "no empty flag":
			final["record"] = record("complete", "<inject/>")
		case "interrupted":
			final["record"] = record("interrupted", "PRIVATE partial")
		case "error":
			final["record"] = record("error", "PRIVATE partial")
			final["record"].(map[string]any)["error"] = "PRIVATE provider details"
		}
		emit(final)
	}
}

func btwTestWorker(t *testing.T, main bool) (*worker, *fakeHTTP) {
	t.Helper()
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 5
	w.b.bot.Username = "fixture_bot"
	command("/new " + t.TempDir())
	if main {
		command("wait")
		w.dispatch()
		waitSteerRootStart(t, w)
		waitSteerWorker(t, w, func() bool { return !w.rpcOperationActive && w.taskActive() })
	}
	return w, f
}

func btwMessage(w *worker, id int64) *telegram.Message {
	return &telegram.Message{MessageID: id, From: &w.b.bot, Chat: telegram.Chat{ID: w.key.chat}, MessageThreadID: w.key.thread}
}

func btwClick(t *testing.T, w *worker, id, owner, message int64, data string) {
	t.Helper()
	q := &telegram.CallbackQuery{ID: fmt.Sprint(id), From: telegram.User{ID: owner}, Message: btwMessage(w, message), Data: data}
	raw, err := json.Marshal(telegram.Update{UpdateID: id, CallbackQuery: q})
	requireStoreOK(t, err)
	requireStoreOK(t, w.b.db.Accept(id, raw))
	w.handle(incoming{id: id, callback: q})
}

func btwTestButton(t *testing.T, f *fakeHTTP, row, col int) (int64, string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.messages)
	if n == 0 {
		t.Fatal("no Telegram reply")
	}
	body, err := json.Marshal(f.messages[n-1]["reply_markup"])
	requireStoreOK(t, err)
	var keyboard telegram.Keyboard
	requireStoreOK(t, json.Unmarshal(body, &keyboard))
	if row >= len(keyboard.InlineKeyboard) || col >= len(keyboard.InlineKeyboard[row]) {
		t.Fatalf("missing BTW control on reply: %s", body)
	}
	return int64(n), keyboard.InlineKeyboard[row][col].CallbackData
}

func btwTestReply(t *testing.T, w *worker, id, replyID int64) {
	t.Helper()
	u := update(id, 11, "/btw explain")
	u.Message.ReplyToMessage = btwMessage(w, replyID)
	raw, err := json.Marshal(u)
	requireStoreOK(t, err)
	requireStoreOK(t, w.b.db.Accept(id, raw))
	w.handle(incoming{id: id, msg: u.Message})
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
}

func TestBtwTopicRootStartsNewQuestion(t *testing.T) {
	w, f := btwTestWorker(t, true)
	for _, tc := range []struct {
		id, rootID int64
		chatType   string
		created    *telegram.ForumTopicCreated
	}{
		{100, w.key.thread, "supergroup", nil},
		{102, 5, "private", &telegram.ForumTopicCreated{Name: "test"}},
	} {
		u := update(tc.id, w.key.thread, "/btw explain "+tc.chatType)
		u.Message.Chat.Type = tc.chatType
		u.Message.ReplyToMessage = &telegram.Message{
			MessageID: tc.rootID, MessageThreadID: w.key.thread, From: u.Message.From, Chat: u.Message.Chat,
			ForumTopicCreated: tc.created,
		}
		raw, err := json.Marshal(u)
		requireStoreOK(t, err)
		requireStoreOK(t, w.b.db.Accept(tc.id, raw))
		w.handle(incoming{id: tc.id, msg: u.Message})
		nativeUntil(t, w, func() bool { return w.btw.active == nil })
		deliverReplies(t, w)
		if queueState(t, w, tc.id) != "done" || !f.has(11, "answer to explain "+tc.chatType) || w.active != 2 || queueState(t, w, 2) != "submitted" {
			t.Fatalf("%s topic root did not start a separate side question during the main task", tc.chatType)
		}
	}
	// An explicit reply to an unknown answer must not silently start a new question.
	btwTestReply(t, w, 101, 99)
	if queueState(t, w, 101) != "cancelled" || !strings.Contains(nativeOutputs(t, w), w.tr(i18n.Msg.BtwExpired)) {
		t.Fatal("unknown BTW answer bypassed the reply ownership check")
	}
}

func TestBtwHistoryAndReply(t *testing.T) {
	w, f := btwTestWorker(t, false)
	nativeInput(t, w, 10, "/btw@fixture_bot why", false)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	deliverReplies(t, w)
	if !f.has(11, "answer to why") {
		t.Fatal("missing new side answer")
	}
	f.mu.Lock()
	messageID := int64(len(f.messages))
	f.mu.Unlock()
	btwTestReply(t, w, 11, messageID)
	if !strings.Contains(researchBody(t, w, 11), "answer to explain in side") {
		t.Fatal("reply did not continue the original topic")
	}
	nativeInput(t, w, 12, "/btw", false)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	deliverReplies(t, w)
	mid, next := btwTestButton(t, f, 1, 0)
	btwClick(t, w, 13, 7, mid, next)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	deliverReplies(t, w)
	if !f.has(11, "history question 5") {
		t.Fatal("history pagination lost later records")
	}
	mid, open := btwTestButton(t, f, 0, 0)
	btwClick(t, w, 14, 7, mid, open)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	deliverReplies(t, w)
	if !f.has(11, "saved answer 5") {
		t.Fatal("history selection did not open the saved topic")
	}
	f.mu.Lock()
	saved := int64(len(f.messages))
	f.mu.Unlock()
	btwTestReply(t, w, 15, saved)
	if !strings.Contains(researchBody(t, w, 15), "answer to explain in history-5") {
		t.Fatal("history reference did not resume by native ID")
	}
	w.releaseRuntime(true)
	if n := len(w.btw.links); n != 0 {
		t.Fatal("old session retained side references")
	}
	if w.taskActive() || len(w.queue) != 0 {
		t.Fatal("history entered the prompt lane")
	}
}

func TestBtwInterruptedReleasesSideQuestionAndShowsHistory(t *testing.T) {
	w, f := btwTestWorker(t, true)
	nativeInput(t, w, 10, "/btw interrupted", false)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	if queueState(t, w, 10) != "cancelled" || researchBody(t, w, 10) != "BTW interrupted." {
		t.Fatal("interruption did not settle the side question with its own notice")
	}
	nativeInput(t, w, 11, "/btw next", false)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	if !strings.Contains(researchBody(t, w, 11), "answer to next") || w.active != 2 || queueState(t, w, 2) != "submitted" {
		t.Fatal("interruption blocked the next question or settled the main task")
	}
	w.b.setLanguage(i18n.Chinese)
	nativeInput(t, w, 12, "/btw", false)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	deliverReplies(t, w)
	mid, open := btwTestButton(t, f, 0, 0)
	btwClick(t, w, 13, 7, mid, open)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	body := researchBody(t, w, 13)
	if strings.Count(body, "BTW 侧问已中断.") != 2 || strings.Contains(body, "PRIVATE") {
		t.Fatalf("expected a notice instead of each interrupted draft: %q", body)
	}
	deliverReplies(t, w)
	if !f.has(11, "&lt;inject/&gt;") || w.btw.links[len(w.btw.links)-1].buttons != nil {
		t.Fatal("history without a native suggestion hid a marker or offered to steer")
	}
}

func TestBtwButtonsInvalidatedDuringSend(t *testing.T) {
	for _, scenario := range []string{"runtime-reset", "root-ended", "cleanup-failed"} {
		t.Run(scenario, func(t *testing.T) {
			w, f := btwTestWorker(t, true)
			deliverReplies(t, w)
			nativeInput(t, w, 10, "/btw suggest", false)
			nativeUntil(t, w, func() bool { return w.btw.active == nil })
			started, resume := make(chan struct{}), make(chan struct{})
			f.mu.Lock()
			f.failKeyboardClear = scenario == "cleanup-failed"
			f.nextSend = func(ctx context.Context) {
				close(started)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}
			f.mu.Unlock()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- w.b.deliver(ctx) }()
			defer func() {
				cancel()
				requireStoreOK(t, <-done)
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("side answer was not sent")
			}
			mid, send := btwTestButton(t, f, 0, 0)
			if scenario == "root-ended" {
				w.turn++
				w.btwTick(time.Now())
			} else {
				w.resetBtw()
			}
			close(resume)
			waitFor(t, func() bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return len(f.keyboardClears) != 0
			})
			f.mu.Lock()
			cleared := f.keyboardClears[0]
			f.mu.Unlock()
			if cleared["chat_id"] != float64(w.key.chat) || cleared["message_id"] != float64(mid) {
				t.Fatalf("wrong keyboard target: %v", cleared)
			}
			var state string
			requireStoreOK(t, w.b.db.DB.QueryRow("SELECT state FROM outbox WHERE inbox_id=10").Scan(&state))
			if state != "done" {
				t.Fatalf("keyboard cleanup preceded delivery acknowledgement: %q", state)
			}
			btwClick(t, w, 11, 7, mid, send)
			if queueState(t, w, 11) != "cancelled" || w.steerFence.active {
				t.Fatal("late Telegram response revived an invalidated suggestion")
			}
		})
	}
}

func TestBtwSteerRequiresOriginalLiveOwner(t *testing.T) {
	for _, action := range []string{"send", "empty self", "close", "expired", "different-root", "no flag", "no empty flag", "slash"} {
		t.Run(action, func(t *testing.T) {
			w, f := btwTestWorker(t, true)
			question, guidance := "suggest", "correct direction"
			switch action {
			case "empty self":
				question, guidance = action, action
			case "no flag", "no empty flag", "slash":
				question, guidance = action, ""
			}
			nativeInput(t, w, 10, "/btw "+question, false)
			nativeUntil(t, w, func() bool { return w.btw.active == nil })
			deliverReplies(t, w)
			if w.active != 2 || w.steerFence.active || queueState(t, w, 2) != "submitted" {
				t.Fatal("side question altered the root without confirmation")
			}
			if guidance == "" {
				if len(w.btw.links) != 1 || w.btw.links[0].buttons != nil {
					t.Fatal("non-native or slash suggestion became actionable")
				}
				return
			}
			if !f.has(11, "<pre>"+guidance+"</pre>") || f.has(11, "&lt;inject") || strings.Count(researchBody(t, w, 10), guidance) != 1 {
				t.Fatal("guidance not displayed verbatim exactly once")
			}
			mid, send := btwTestButton(t, f, 0, 0)
			_, closeButton := btwTestButton(t, f, 0, 1)
			btwClick(t, w, 11, 8, mid, send)
			btwClick(t, w, 12, 7, mid+1, send)
			if queueState(t, w, 11) != "cancelled" || queueState(t, w, 12) != "cancelled" || w.steerFence.active {
				t.Fatal("foreign click or message accepted")
			}
			switch action {
			case "close":
				btwClick(t, w, 13, 7, mid, closeButton)
			case "expired":
				w.btwTick(time.Now().Add(11 * time.Minute))
			case "different-root":
				w.turn++
			case "send", "empty self":
				btwClick(t, w, 13, 7, mid, send)
				if queueState(t, w, 13) != "submitted" || !w.steerFence.active {
					t.Fatal("confirmed click did not own its steer")
				}
			}
			btwClick(t, w, 14, 7, mid, send)
			if queueState(t, w, 14) != "cancelled" || len(w.queue) != 0 {
				t.Fatal("stale click became a new task")
			}
			if action == "send" || action == "empty self" {
				nativeUntil(t, w, func() bool { return !w.taskActive() })
				if queueState(t, w, 13) != "done" || researchBody(t, w, 2) != "answer: "+guidance {
					t.Fatal("suggestion did not steer the same main task")
				}
			} else if w.steerFence.active {
				t.Fatal("closed or expired suggestion reached main task")
			}
		})
	}
}

func TestBtwNativeInjectMarkersAreRenderedSafely(t *testing.T) {
	for _, tc := range []struct {
		marker, inject string
		keep           bool
	}{
		{"<inject/>", "hold", false},
		{"<inject></inject>", "hold", false},
		{"<inject> \n</inject>", "hold", false},
		{"<inject/>", "", true},
		{"<inject></inject>", "", true},
		{"<inject/>", "different", true},
		{"<inject></inject>", "different", true},
		{"<inject>other</inject>", "different", true},
		{"<inject/ >", "hold", true},
		{"<inject/> in prose", "hold", true},
	} {
		t.Run(tc.marker+"/"+tc.inject, func(t *testing.T) {
			w, f := btwTestWorker(t, false)
			nativeInput(t, w, 10, "/btw hold", false)
			nativeUntil(t, w, func() bool { return w.btw.active != nil && w.btw.active.accepted })
			answer := "Use this.\n" + tc.marker
			frame, err := json.Marshal(map[string]any{
				"type": "btw_record", "inject": tc.inject,
				"record": map[string]any{"id": "side", "question": "hold", "status": "complete", "answer": answer},
			})
			requireStoreOK(t, err)
			w.event(frame)
			deliverReplies(t, w)
			body := researchBody(t, w, 10)
			if !strings.Contains(body, "Use this.") || strings.Contains(body, tc.marker) != tc.keep || f.has(11, "&lt;inject") != tc.keep {
				t.Fatalf("incorrect marker display: %q", body)
			}
			if strings.Contains(body, w.tr(i18n.Msg.BtwSuggestion)) != (tc.inject != "") ||
				tc.inject != "" && !f.has(11, "<pre>"+tc.inject+"</pre>") || w.btw.links[0].buttons != nil {
				t.Fatalf("incorrect suggestion without a live main task: %q", body)
			}
		})
	}
}

func TestBtwPreviewAndCancellationIsolated(t *testing.T) {
	w, f := btwTestWorker(t, true)
	w.b.cfg.ProgressMode = "summary"
	nativeInput(t, w, 10, "/btw hold", false)
	nativeUntil(t, w, func() bool { return w.btw.active != nil && w.btw.active.accepted })
	nativeInput(t, w, 11, "/btw another", false)
	if queueState(t, w, 11) != "cancelled" {
		t.Fatal("second side turn displaced the first")
	}
	w.event([]byte(`{"type":"btw_delta","recordId":"wrong","delta":"PRIVATE"}`))
	w.event([]byte(`{"type":"btw_delta","recordId":"side","delta":"side draft"}`))
	w.btwTick(time.Now())
	nativeUntil(t, w, func() bool { return w.btw.preview == nil })
	mid, cancel := btwTestButton(t, f, 0, 0)
	if !f.has(11, "side draft") || f.has(11, "PRIVATE") || w.previewID != 0 || w.stream.Len() != 0 {
		t.Fatal("wrong preview ownership")
	}
	btwClick(t, w, 12, 8, mid, cancel)
	if queueState(t, w, 12) != "cancelled" || w.btw.active.cancelling {
		t.Fatal("foreign cancel accepted")
	}
	btwClick(t, w, 13, 7, mid, cancel)
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	if queueState(t, w, 10) != "cancelled" || w.active != 2 || queueState(t, w, 2) != "submitted" || strings.Contains(nativeOutputs(t, w), "side draft") {
		t.Fatal("cancel settled the main turn or delivered a partial answer")
	}
}

func TestBtwPreviewBeforeAckAndCompletionBeforeCancel(t *testing.T) {
	w, f := btwTestWorker(t, false)
	w.b.cfg.ProgressMode = "summary"
	nativeInput(t, w, 10, "/btw hold", false)
	w.event([]byte(`{"type":"btw_delta","recordId":"other","delta":"PRIVATE"}`))
	w.event([]byte(`{"type":"btw_delta","recordId":"side","delta":"first words"}`))
	w.btwTick(time.Now())
	if w.btw.preview != nil {
		t.Fatal("preview sent before admission")
	}
	nativeUntil(t, w, func() bool { return w.btw.active != nil && w.btw.active.accepted })
	w.btwTick(time.Now())
	nativeUntil(t, w, func() bool { return w.btw.preview == nil })
	if !f.has(11, "first words") || f.has(11, "PRIVATE") {
		t.Fatal("early draft lost or mixed with another side question")
	}
}

func TestBtwCompletedOnWireBeforeCancelAck(t *testing.T) {
	w, _ := btwTestWorker(t, true)
	nativeInput(t, w, 10, "/btw hold", false)
	nativeUntil(t, w, func() bool { return w.btw.active != nil && w.btw.active.accepted })
	nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": json.RawMessage(`{"type":"btw_record","record":{"id":"side","question":"hold","status":"complete","answer":"already done"}}`)})
	// Resolve the cancellation before giving the worker its queued frames.
	w.btw.active.cancelling = true
	w.btwFinished(btwResult{cancelled: false})
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	if queueState(t, w, 10) != "done" || !strings.Contains(researchBody(t, w, 10), "already done") || w.active != 2 {
		t.Fatal("negative cancellation result discarded a completed answer")
	}
}

func TestBtwAckOrderingAndRuntimeRelease(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	nativeInput(t, w, 1, "/new "+t.TempDir(), false)
	nativeUntil(t, w, func() bool { return w.nativeCatalog.cancel == nil })
	nativeInput(t, w, 2, "/btw hold", false)
	if w.canReleaseRuntime() {
		t.Fatal("active side question allowed idle release")
	}
	frame := []byte(`{"type":"btw_record","record":{"id":"side","question":"hold","status":"complete","answer":"early result"}}`)
	w.event(frame)
	if queueState(t, w, 2) != "submitted" {
		t.Fatal("uncorrelated early record was delivered")
	}
	nativeUntil(t, w, func() bool { return w.btw.active == nil })
	w.event(frame)
	if len(researchReplies(t, w, 2)) != 1 || !strings.Contains(researchBody(t, w, 2), "early result") {
		t.Fatal("early terminal event was lost or duplicated")
	}
	nativeInput(t, w, 3, "/btw hold", false)
	w.releaseRuntime(true)
	w.event(frame)
	if queueState(t, w, 3) != "uncertain" || strings.Contains(researchBody(t, w, 3), "early result") {
		t.Fatal("stale event affected a released runtime")
	}
}

func TestBtwErrorsAreNotMainAnswers(t *testing.T) {
	w, _ := btwTestWorker(t, true)
	for i, question := range []string{"reject", "error"} {
		id := int64(10 + i)
		nativeInput(t, w, id, "/btw "+question, false)
		nativeUntil(t, w, func() bool { return w.btw.active == nil })
		if queueState(t, w, id) != "cancelled" || strings.Contains(nativeOutputs(t, w), "PRIVATE") || w.active != 2 || w.client == nil {
			t.Fatal("side failure contaminated the main turn")
		}
	}
}
