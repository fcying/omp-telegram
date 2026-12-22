package bridge

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/telegram"
)

func planTestWorker(t *testing.T, body string) (*worker, *fakeHTTP, string) {
	t.Helper()
	workspace := t.TempDir()
	t.Setenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS", "enabled")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", workspace)
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	w.b.cfg.ProgressMode = "off"
	command("/new " + workspace)
	nativeCatalogReady(t, w)
	nativeInput(t, w, 100, "wait", false)
	researchBarrier(t, w)
	w.b.cfg.AllowedUsers = []int64{7, 8}
	w.b.cfg.AllowedChats = []int64{w.key.chat}
	file := filepath.Join(strings.TrimSuffix(w.binding.Session, ".jsonl"), "local", "auth-plan.md")
	requireStoreOK(t, os.MkdirAll(filepath.Dir(file), 0700))
	requireStoreOK(t, os.WriteFile(file, []byte(body), 0600))
	return w, f, file
}

func planTestEvent(id, file string) map[string]any {
	return map[string]any{
		"id": id, "method": "select", "approval": true, "planFilePath": file,
		"title":   "Approve plan \"auth\" and start implementation?\n\nPRIVATE_TITLE_EXCERPT\n...",
		"options": []string{"Approve and execute", "Refine plan"},
	}
}

func TestPlanPreviewOwnerMustReviewWholePlanBeforeDecision(t *testing.T) {
	body := "# PRIVATE_PLAN\n\n[hidden](tg://user?id=42)\n```\n```\n" + strings.Repeat("一行<>&\n", 1000) + strings.Repeat("𐀀", 2200) + "\nEND_OF_PLAN\n"
	w, f, file := planTestWorker(t, body)
	// OMP can prepend a title record to an existing session journal.
	journal, err := os.ReadFile(w.binding.Session)
	requireStoreOK(t, err)
	requireStoreOK(t, os.WriteFile(w.binding.Session, append([]byte("{\"type\":\"title\"}\n"), journal...), 0600))
	askTestEvent(t, w, planTestEvent("plan", file))
	view := askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend))
	token, _, _ := strings.Cut(view, ":")
	id := w.confirms[token].messageID
	for _, m := range []telegram.Message{
		{MessageID: id, Chat: telegram.Chat{ID: -10}, MessageThreadID: 12},
		{MessageID: id, Chat: telegram.Chat{ID: -20}, MessageThreadID: 11},
		{MessageID: id + 1, Chat: telegram.Chat{ID: -10}, MessageThreadID: 11},
	} {
		w.callback(&telegram.CallbackQuery{ID: "wrong-target", From: telegram.User{ID: 7}, Data: view, Message: &m})
	}
	askTestCallback(w, 8, view)
	askTestCallback(w, 7, token+":approve")
	askTestCallback(w, 7, token+":0")
	if len(askTestState(t, w)) != 0 || f.has(11, "PRIVATE_") {
		t.Fatal("an unreviewed or unauthorized plan was disclosed or answered")
	}
	askTestCallback(w, 7, view)
	askTestCallback(w, 7, view)
	askTestSettle(t, w)
	var got strings.Builder
	var previewID int64
	var approve string
	for page := range 10 {
		f.mu.Lock()
		index := len(f.messages) - 2
		message := f.messages[index]
		f.mu.Unlock()
		if message["chat_id"] != float64(-10) || message["reply_markup"] != nil {
			t.Fatal("plan body sent to wrong chat or included in callback message")
		}
		if page == 0 {
			previewID = int64(index + 1)
			if message["message_thread_id"] != float64(11) {
				t.Fatal("plan preview lost topic")
			}
		} else if message["message_id"] != float64(previewID) {
			t.Fatal("plan navigation edited a different message")
		}
		text := message["text"].(string)
		_, content, ok := strings.Cut(text, "<pre>")
		if !ok || !strings.HasSuffix(content, "</pre>") || strings.Contains(text, "<a ") {
			t.Fatal("untrusted plan was not a literal block")
		}
		part := html.UnescapeString(strings.TrimSuffix(content, "</pre>"))
		if utf16Length(part) > telegram.MaxMessageUTF16 {
			t.Fatal("plan page exceeds Telegram limit")
		}
		got.WriteString(part)
		controls, buttons := pickerView(t, f)
		if strings.Contains(controls, "PRIVATE_") || strings.Contains(controls, file) || len(buttons) == 0 {
			t.Fatal("controls exposed plan content or path")
		}
		if strings.Contains(part, "END_OF_PLAN") {
			approve = askTestButton(t, f, "Approve and execute")
			break
		}
		next := askTestButton(t, f, w.tr(i18n.Msg.Next))
		nextToken, _, _ := strings.Cut(next, ":")
		askTestCallback(w, 7, nextToken+":approve")
		askTestCallback(w, 7, nextToken+":refine")
		if len(askTestState(t, w)) != 0 {
			t.Fatal("forged early option answered the native approval")
		}
		askTestCallback(w, 7, next)
		askTestSettle(t, w)
		askTestCallback(w, 7, next)
	}
	if got.String() != body || approve == "" || strings.Contains(nativeOutputs(t, w), "PRIVATE_") {
		t.Fatal("plan was truncated, altered, or persisted")
	}
	askTestCallback(w, 7, approve)
	askTestCallback(w, 7, approve)
	responses := askTestState(t, w)
	if len(responses) != 1 || responses[0].ID != "plan" || responses[0].Value != "Approve and execute" || responses[0].Cancelled || responses[0].Confirmed != nil {
		t.Fatalf("explicit decision did not produce exactly one native select response: %+v", responses)
	}
}

func TestPlanPreviewRevalidatesBeforeApprovalAndRejectsStaleReads(t *testing.T) {
	for _, action := range []string{"edit", "replace", "native cancel", "refine", "display failure"} {
		t.Run(action, func(t *testing.T) {
			w, f, file := planTestWorker(t, "Reviewed version")
			askTestEvent(t, w, planTestEvent("p", file))
			if action == "display failure" {
				f.mu.Lock()
				f.failProgress = true
				f.mu.Unlock()
			}
			askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend)))
			askTestSettle(t, w)
			switch action {
			case "edit":
				requireStoreOK(t, os.WriteFile(file, []byte("Modified version"), 0600))
			case "replace":
				requireStoreOK(t, os.Remove(file))
				requireStoreOK(t, os.Symlink(w.binding.Session, file))
			case "native cancel":
				button := askTestButton(t, f, "Approve and execute")
				askTestCallback(w, 7, button)
				late := waitOperation(t, w)
				w.ui(rpcEvent{Method: "cancel", TargetID: "p"})
				askTestOpen(t, w, "other", askTestQuestion("question", "Next?", false, "OK"))
				w.operationReturned(late)
				askTestCallback(w, 7, button)
				if len(askTestState(t, w)) != 0 || w.ask == nil || w.ask.id != "other" {
					t.Fatal("late verification answered or displaced a newer UI")
				}
				return
			case "refine":
				askTestCallback(w, 7, askTestButton(t, f, "Refine plan"))
				responses := askTestState(t, w)
				if len(responses) != 1 || responses[0].Cancelled || responses[0].Value != "Refine plan" {
					t.Fatalf("refinement did not preserve the option: %+v", responses)
				}
				return
			}
			if action != "display failure" {
				askTestCallback(w, 7, askTestButton(t, f, "Approve and execute"))
			}
			responses := askTestState(t, w)
			if len(responses) != 1 || !responses[0].Cancelled || responses[0].Value != "" || w.ask != nil {
				t.Fatalf("unreviewable decision was not canceled: %+v", responses)
			}
		})
	}
}

func TestPlanPreviewRejectsTelegramNormalization(t *testing.T) {
	w, _, file := planTestWorker(t, "safe")
	for _, control := range []string{"\t", "\r", "\x1f", "\u2028", "\u2029", "\u202e", "\u033f"} {
		requireStoreOK(t, os.WriteFile(file, []byte("step one"+control+"step two"), 0600))
		if readSessionPlan(w.ctx, w.binding.Workspace, w.binding.Session, w.sessionID, filepath.Base(file)) != nil {
			t.Fatalf("accepted a plan containing %q", control)
		}
	}
}

func TestPlanPreviewRejectsSessionOutsideWorkspace(t *testing.T) {
	w, f, _ := askTestWorker(t)
	w.b.cfg.AllowedUsers = []int64{7}
	w.b.cfg.AllowedChats = []int64{w.key.chat}
	file := filepath.Join(strings.TrimSuffix(w.binding.Session, ".jsonl"), "local", "PLAN.md")
	askTestEvent(t, w, planTestEvent("outside-workspace", file))
	responses := askTestState(t, w)
	if len(responses) != 1 || !responses[0].Cancelled || f.has(11, w.tr(i18n.Msg.PlanPreviewSend)) || !strings.Contains(nativeOutputs(t, w), w.tr(i18n.Msg.PlanPreviewOutside)) {
		t.Fatal("session directory outside the workspace was trusted for preview")
	}
}

func TestPlanPreviewRefusesUnverifiableSessionHeader(t *testing.T) {
	w, f, file := planTestWorker(t, "PRIVATE_PLAN")
	header, err := os.ReadFile(w.binding.Session)
	requireStoreOK(t, err)
	for id, journal := range map[string]string{
		"different workspace": strings.Replace(string(header), w.binding.Workspace, t.TempDir(), 1),
		"different session":   strings.Replace(string(header), w.binding.SessionID, "other", 1) + "\n" + string(header),
		"too many records":    strings.Repeat("{\"type\":\"title\"}\n", 8) + string(header),
		"too many bytes":      strings.Repeat(" ", 1<<20) + string(header),
	} {
		requireStoreOK(t, os.WriteFile(w.binding.Session, []byte(journal), 0600))
		askTestEvent(t, w, planTestEvent(id, file))
		askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend)))
		responses := askTestState(t, w)
		last := responses[len(responses)-1]
		if !last.Cancelled || last.ID != id || f.has(11, "PRIVATE_PLAN") {
			t.Fatalf("%s did not prevent disclosure", id)
		}
	}
}

func TestPlanPreviewRejectsUntrustedPathsAndNonText(t *testing.T) {
	w, f, file := planTestWorker(t, "PRIVATE_PLAN")
	local := filepath.Dir(file)
	outside := filepath.Join(t.TempDir(), "PLAN.md")
	requireStoreOK(t, os.WriteFile(outside, []byte("PRIVATE_OTHER"), 0600))
	for id, path := range map[string]string{
		"outside": outside, "relative": "local://PLAN.md", "traversal": local + "/../local/auth-plan.md",
		"not-plan": filepath.Join(local, "secret.md"), "nested": filepath.Join(local, "sub", "PLAN.md"), "missing": "",
	} {
		askTestEvent(t, w, planTestEvent(id, path))
		responses := askTestState(t, w)
		if len(responses) == 0 || !responses[len(responses)-1].Cancelled || responses[len(responses)-1].ID != id {
			t.Fatalf("untrusted %s request not canceled", id)
		}
	}
	for _, mode := range []string{"hardlink", "symlink", "fifo", "directory", "oversize", "binary", "invalid", "swapped parent"} {
		requireStoreOK(t, os.Remove(file))
		switch mode {
		case "hardlink":
			requireStoreOK(t, os.Link(outside, file))
		case "symlink":
			requireStoreOK(t, os.Symlink(outside, file))
		case "fifo":
			requireStoreOK(t, syscall.Mkfifo(file, 0600))
		case "directory":
			requireStoreOK(t, os.Mkdir(file, 0700))
		case "oversize":
			requireStoreOK(t, os.WriteFile(file, []byte(strings.Repeat("a", maxPlanBytes+1)), 0600))
		case "binary":
			requireStoreOK(t, os.WriteFile(file, []byte("PRIVATE_BINARY\x00"), 0600))
		case "invalid":
			requireStoreOK(t, os.WriteFile(file, []byte{0xff}, 0600))
		case "swapped parent":
			requireStoreOK(t, os.Rename(local, local+"-moved"))
			requireStoreOK(t, os.Symlink(local+"-moved", local))
			requireStoreOK(t, os.WriteFile(file, []byte("PRIVATE_SWAPPED"), 0600))
		}
		askTestEvent(t, w, planTestEvent(mode, file))
		askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend)))
		responses := askTestState(t, w)
		last := responses[len(responses)-1]
		if last.ID != mode || !last.Cancelled || f.has(11, "PRIVATE_") {
			t.Fatalf("unsafe %s plan disclosed or left pending", mode)
		}
	}
}

func TestPlanPreviewRequiresTypedApprovalAndCurrentBinding(t *testing.T) {
	w, f, file := planTestWorker(t, "PRIVATE_PLAN")
	for _, id := range []string{"unflagged", "unsupported", "unauthorized"} {
		e := planTestEvent(id, file)
		switch id {
		case "unflagged":
			delete(e, "approval")
		case "unsupported":
			e["options"] = []string{"Allow once", "Deny"}
		case "unauthorized":
			w.b.cfg.AllowedUsers = []int64{8}
		}
		askTestEvent(t, w, e)
		responses := askTestState(t, w)
		if len(responses) == 0 || !responses[len(responses)-1].Cancelled || responses[len(responses)-1].ID != id {
			t.Fatalf("%s request not canceled", id)
		}
	}
	w.b.cfg.AllowedUsers = []int64{7}
	askTestEvent(t, w, planTestEvent("active", file))
	view := askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend))
	w.binding.Generation++
	askTestCallback(w, 7, view)
	w.binding.Generation--
	original := w.binding.Session
	w.binding.Session = filepath.Join(t.TempDir(), "another.jsonl")
	askTestCallback(w, 7, view)
	w.binding.Session = original
	if len(askTestState(t, w)) != 3 || f.has(11, "PRIVATE_") {
		t.Fatal("a stale generation or replaced session disclosed plan content")
	}
	askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.Cancel)))
	if responses := askTestState(t, w); len(responses) != 4 || !responses[3].Cancelled {
		t.Fatalf("cancel before disclosure did not dismiss the approval: %+v", responses)
	}
}

func TestPlanPreviewDoesNotCaptureOrdinarySelect(t *testing.T) {
	w, f, _ := planTestWorker(t, "PRIVATE_PLAN")
	askTestEvent(t, w, map[string]any{"method": "select", "id": "tool", "approval": true, "title": "Approve plan?", "options": []string{"Allow once", "Deny"}})
	askTestCallback(w, 7, askTestButton(t, f, "Allow once"))
	if responses := askTestState(t, w); len(responses) != 1 || responses[0].Value != "Allow once" {
		t.Fatalf("ordinary tool approval changed: %+v", responses)
	}
}

func TestPlanPreviewRepliesDoNotCopyBodyIntoInbox(t *testing.T) {
	w, f, file := planTestWorker(t, "PRIVATE_PLAN")
	askTestEvent(t, w, planTestEvent("review", file))
	askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend)))
	askTestSettle(t, w)
	f.mu.Lock()
	text := f.messages[len(f.messages)-2]["text"].(string)
	f.mu.Unlock()
	preview := strings.NewReplacer("<pre>", "", "</pre>", "").Replace(text)
	if !strings.Contains(preview, "PRIVATE_PLAN") || strings.Contains(preview, w.ask.token) {
		t.Fatal("missing preview or disclosed control token")
	}
	for _, tc := range []struct {
		author int64
		text   string
		strip  bool
	}{
		{99, preview, true},
		{7, preview, false},
		{99, "[plan] deployment steps\nPRIVATE_PLAN", false},
		{99, "[omp-plan:notes] PRIVATE_PLAN", false},
	} {
		u := update(120, 11, "my feedback")
		u.Message.ReplyToMessage = &telegram.Message{Text: tc.text, From: &telegram.User{ID: tc.author}}
		u.Message.Quote = &telegram.TextQuote{Text: "PRIVATE_PLAN"}
		w.b.sanitizeInboxUpdate(&u)
		raw, err := json.Marshal(u)
		requireStoreOK(t, err)
		if u.Message.Text != "my feedback" || strings.Contains(string(raw), "PRIVATE_PLAN") == tc.strip ||
			(u.Message.ReplyToMessage == nil) != tc.strip || (u.Message.Quote == nil) != tc.strip {
			t.Fatalf("reply or manual quote incorrectly handled for author %d, preview=%t", tc.author, tc.strip)
		}
	}
}

func TestProgressReplyInboxAndPrompts(t *testing.T) {
	f, db, send := setupBridge(t)
	data := testPNG(t)
	f.mu.Lock()
	f.files = map[string][]byte{"current-photo": data}
	f.mu.Unlock()
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	for i, tc := range []struct {
		input string
		photo bool
		quote bool
	}{
		{"direct reply", false, false}, {"selected text", false, true},
		{"direct photo", true, false}, {"selected photo", true, true},
	} {
		id := int64(i + 2)
		u := update(id, 11, tc.input)
		var reply telegram.Message
		requireStoreOK(t, json.Unmarshal([]byte(`{"message_id":51,"from":{"id":99,"is_bot":true},"text":"PRIVATE_TODO and PRIVATE_TOOL","reply_markup":{"inline_keyboard":[[{"text":"Other"}],[{"text":"Stop","callback_data":"stop-8-0123456789abcdef01234567:0"}]]}}`), &reply))
		u.Message.ReplyToMessage = &reply
		if tc.quote {
			u.Message.Quote = &telegram.TextQuote{Text: "PRIVATE_TOOL", IsManual: true, Position: 17}
		}
		want := "answer: " + tc.input
		if tc.photo {
			u.Message.Text, u.Message.Caption = "", tc.input
			u.Message.Photo = []telegram.PhotoSize{{FileID: "current-photo", Width: 8, Height: 8, FileSize: int64(len(data))}}
			want = "image=8x8; Telegram attachment:\n" + tc.input
		}
		send(u)
		waitInputDone(t, db, id)
		var raw string
		requireStoreOK(t, db.DB.QueryRow("SELECT raw FROM inbox WHERE id=?", id).Scan(&raw))
		if strings.Contains(raw, "PRIVATE_") || strings.Contains(raw, "stop-8-") || !strings.Contains(raw, tc.input) {
			t.Fatalf("%s: progress content persisted or user input lost", tc.input)
		}
		waitFor(t, func() bool { return f.has(11, want) })
		if f.has(11, "PRIVATE_") || f.has(11, replyContextStart) {
			t.Fatalf("%s: temporary reply forwarded as model context", tc.input)
		}
	}
}

func TestPreviewReplyIdentityAndClearedKeyboard(t *testing.T) {
	w, f, file := planTestWorker(t, "PRIVATE_PLAN")
	askTestEvent(t, w, planTestEvent("view", file))
	askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend)))
	askTestSettle(t, w)
	previewID := w.ask.plan.previewID
	requireStoreOK(t, w.b.db.SetProgressMessage(w.active, -10, 551))
	w.b.previews.remember(-10, 552)
	const token = "stop-7-0123456789abcdef01234567:followup"
	for _, tc := range []struct {
		name       string
		id, author int64
		button     string
		strip      bool
	}{
		{"persisted progress", 551, 99, "", true}, {"recent progress", 552, 99, "", true},
		{"other chat", 553, 99, "", false}, {"followup", 554, 99, token, true},
		{"user", 555, 7, token, false}, {"another bot", 556, 88, token, false},
		{"ordinary bot", 557, 99, "other:0", false}, {"invalid token", 558, 99, "stop-7-short:0", false},
	} {
		u := update(123, 11, "feedback")
		w.b.previews.remember(-20, tc.id)
		r := &telegram.Message{From: &telegram.User{ID: tc.author}, MessageID: tc.id, Text: "original"}
		if tc.button != "" {
			r.ReplyMarkup = &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{{{CallbackData: tc.button}}}}
		}
		u.Message.ReplyToMessage, u.Message.Quote = r, &telegram.TextQuote{Text: "original", IsManual: true}
		w.b.sanitizeInboxUpdate(&u)
		if (u.Message.ReplyToMessage == nil) != tc.strip || (u.Message.Quote == nil) != tc.strip || strings.Contains(preparePromptText(u.Message, "feedback"), "original") == tc.strip {
			t.Fatalf("%s: misclassified reply", tc.name)
		}
	}
	for _, tc := range []struct {
		name             string
		id, author, chat int64
		quote            string
		strip            bool
	}{
		{"plan fragment", previewID, 99, -10, "PRIVATE_PLAN", true},
		{"progress fragment", 551, 99, -10, "PRIVATE_TODO", true},
		{"header only", 0, 99, 0, "[omp-plan:ABCDEFGHIJKLMNOPQRSTUVWXYZ] PRIVATE_PLAN", true},
		{"user", previewID, 7, -10, "ordinary", false},
		{"other chat", previewID, 99, -20, "ordinary", false},
		{"ordinary bot", 900, 99, -10, "ordinary", false},
	} {
		u := update(124, 22, "feedback")
		requireStoreOK(t, json.Unmarshal([]byte(`{"external_reply":{"origin":{"type":"user","sender_user":{"id":99,"is_bot":true}},"chat":{"id":-10},"message_id":1}}`), u.Message))
		x := u.Message.ExternalReply
		x.Origin.SenderUser.ID, x.Chat.ID, x.MessageID = tc.author, tc.chat, tc.id
		u.Message.Quote = &telegram.TextQuote{Text: tc.quote, IsManual: true}
		w.b.sanitizeInboxUpdate(&u)
		raw, err := json.Marshal(u)
		requireStoreOK(t, err)
		if strings.Contains(string(raw), tc.quote) == tc.strip || strings.Contains(preparePromptText(u.Message, "feedback"), tc.quote) == tc.strip {
			t.Fatalf("%s: misclassified external quote", tc.name)
		}
	}
}

func TestProgressCallbackInboxPreservesRoutingWithoutBotText(t *testing.T) {
	_, db, send := setupBridge(t)
	const token = "stop-7-0123456789abcdef01234567"
	for i, data := range []string{token + ":0", token + ":followup", "stop-7-short:0", "other:followup"} {
		id := int64(i + 1)
		q := &telegram.CallbackQuery{ID: "button", From: telegram.User{ID: 8}, Data: data,
			Message: &telegram.Message{MessageID: 45, MessageThreadID: 11, Chat: telegram.Chat{ID: -10},
				From: &telegram.User{ID: 99, IsBot: true}, Text: "PRIVATE_TODO"}}
		send(telegram.Update{UpdateID: id, CallbackQuery: q})
		var raw []byte
		waitFor(t, func() bool { return db.DB.QueryRow("SELECT raw FROM inbox WHERE id=?", id).Scan(&raw) == nil })
		var got telegram.Update
		requireStoreOK(t, json.Unmarshal(raw, &got))
		m, user := updateSender(got)
		if got.UpdateID != id || got.CallbackQuery == nil || got.CallbackQuery.ID != q.ID || got.CallbackQuery.Data != data ||
			user != 8 || m == nil || m.MessageID != 45 || m.Chat.ID != -10 || m.MessageThreadID != 11 || m.From == nil || m.From.ID != 99 {
			t.Fatal("callback routing or identity lost in the inbox")
		}
		if strings.HasPrefix(data, token) {
			if m.Text != "" || strings.Contains(string(raw), "PRIVATE_TODO") {
				t.Fatal("progress callback persisted the bot's live text")
			}
		} else if m.Text != q.Message.Text {
			t.Fatal("unrelated callback message was stripped")
		}
	}
}

func TestPlanPreviewForeignRequestsNeverOwnTheNextApproval(t *testing.T) {
	w, f, file := planTestWorker(t, "PRIVATE_PLAN")
	process := func(e map[string]any, beforeAck bool) {
		e["type"] = "extension_ui_request"
		raw, err := json.Marshal(e)
		requireStoreOK(t, err)
		w.processEvent(raw, beforeAck)
	}
	// Do not drain the first response write. A second foreign request must
	// not take the single deferred slot needed by the subsequent real plan.
	process(planTestEvent("early", file), true)
	w.externalTurn = true
	process(planTestEvent("external", ""), false)
	process(planTestEvent("early", file), false)
	if w.ask != nil || f.has(11, w.tr(i18n.Msg.PlanPreviewSend)) {
		t.Fatal("foreign approval borrowed the current task owner")
	}
	w.externalTurn = false
	process(planTestEvent("mine", file), false)
	responses := askTestState(t, w)
	seen := map[string]bool{}
	for _, r := range responses {
		if !r.Cancelled || seen[r.ID] || r.ID != "early" && r.ID != "external" {
			t.Fatalf("wrong native cancellation: %+v", responses)
		}
		seen[r.ID] = true
	}
	if !seen["early"] || !seen["external"] || w.ask == nil || w.ask.id != "mine" || w.ask.plan == nil {
		t.Fatal("foreign approval displaced the current review")
	}
	askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend)))
	askTestSettle(t, w)
	button := askTestButton(t, f, planApprove)
	process(map[string]any{"method": "cancel", "targetId": "mine"}, true)
	askTestCallback(w, 7, button)
	if w.ask != nil || len(askTestState(t, w)) != 2 {
		t.Fatal("native cancel did not revoke the approval or sent a second response")
	}
}

func TestPlanPreviewBlockedReadDeadlineAndShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := testWorker(t, &worker{ctx: ctx})
			started, release := make(chan struct{}), make(chan struct{})
			w.startPlanRead(&askRequest{}, true, func(context.Context) []byte {
				close(started)
				<-release // A syscall cannot observe cancellation.
				return []byte("late approval")
			})
			<-started
			if shutdown {
				cancel()
			} else {
				time.Sleep(5 * time.Second)
			}
			done := make(chan struct{})
			go func() { w.background.Wait(); close(done) }()
			synctest.Wait()
			select {
			case <-done:
			default:
				close(release)
				t.Fatal("worker still waiting for blocked plan I/O")
			}
			if !shutdown {
				result := <-w.operations
				if result.kind != "plan_read" || result.meta.(planRead).valid {
					t.Fatal("deadline did not fail review closed")
				}
			}
			close(release)
			synctest.Wait()
			if !shutdown && len(w.operations) != 0 {
				t.Fatal("late probe published a second approval result")
			}
		})
	}
}

func TestPlanPreviewReceiptTimeoutStillClearsKeyboard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := testWorker(t, &worker{b: &Bridge{tg: newTestTelegram(t)}, key: target{chat: -10}})
		f := &fakeHTTP{}
		old := http.DefaultTransport
		defer func() { http.DefaultTransport = old }()
		http.DefaultTransport = consumerDiagnosticHTTP{roundTrip: func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/editMessageText") {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return f.RoundTrip(r)
		}}
		ids := make(chan int64, 1)
		ids <- 97
		start := time.Now()
		w.closePlanControls(&askRequest{plan: &planApproval{controls: ids}}, "receipt")
		w.background.Wait()
		if time.Since(start) != 5*time.Second {
			t.Fatal("receipt edit did not exhaust its deadline")
		}
		assertKeyboardClears(t, f, 97)
	})
}

func TestPlanPreviewShutdownClearsAcceptedControls(t *testing.T) {
	for _, phase := range []string{"late", "buffered", "known", "finished"} {
		t.Run(phase, func(t *testing.T) {
			w, f, file := planTestWorker(t, "PRIVATE_PLAN")
			var id int64
			accepted, release := make(chan struct{}), make(chan struct{})
			if phase == "late" {
				// Hold the decoded response until after the actor drains its results.
				f.mu.Lock()
				f.sendResponses = map[int64][]fakeHTTPResponse{w.key.chat: {{
					status: 200, body: `{"ok":true,"result":{"message_id":97}}`,
					onClose: func() { close(accepted); <-release },
				}}}
				f.mu.Unlock()
			}
			w.ui(rpcEvent{Method: "select", ID: "p", PlanFilePath: file, Approval: true, Options: []string{planApprove, planRefine}})
			switch phase {
			case "late":
				select {
				case <-accepted:
				case <-w.ctx.Done():
					close(release)
					t.Fatal("plan display not accepted")
				}
				id = 97
			case "buffered":
				result := waitOperation(t, w)
				id = result.meta.(askDisplay).messageID
				w.operations <- result
			default:
				askTestSettle(t, w)
				askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend)))
				askTestSettle(t, w)
				id = w.ask.messageID
				if phase == "finished" {
					askTestCallback(w, 7, askTestButton(t, f, planRefine))
				}
			}
			w.cancel()
			w.teardownWorker(true)
			w.drainForceReplyResults()
			close(release)
			w.background.Wait()
			if phase == "finished" {
				assertFinishedMenu(t, f, int(id), planRefine)
				assertKeyboardClears(t, f)
			} else {
				assertKeyboardClears(t, f, int(id))
			}
		})
	}
}

func TestPlanPreviewStopDuringStatusRevokesPendingApproval(t *testing.T) {
	for _, action := range []string{"command", "button"} {
		t.Run(action, func(t *testing.T) {
			w, f, file := planTestWorker(t, "reviewed")
			askTestEvent(t, w, planTestEvent("p", file))
			askTestCallback(w, 7, askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend)))
			askTestSettle(t, w)
			id := w.ask.messageID
			askTestCallback(w, 7, askTestButton(t, f, planApprove))
			late := waitOperation(t, w)
			if late.kind != "plan_read" || !late.meta.(planRead).approve || !late.meta.(planRead).valid {
				t.Fatal("expected successful plan verification awaiting actor delivery")
			}
			nativeInput(t, w, 101, "/status", false)
			if w.controlOp != controlStatus {
				t.Fatal("status lookup not pending")
			}
			if action == "command" {
				nativeInput(t, w, 102, "/stop", false)
			} else {
				w.stopActiveTask()
			}
			w.operationReturned(late)
			if !w.uiStopped || w.controlOp != controlAbort || w.askSending != 0 {
				t.Fatal("Stop failed to preempt status or late verification sent a decision")
			}
			waitKeyboardClears(t, f, int(id))
		})
	}
}
