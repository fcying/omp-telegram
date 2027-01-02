package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/pathprobe"
	"omp-telegram/internal/telegram"
)

const (
	planApprove = "Approve and execute"
	planRefine  = "Refine plan"
	planMarker  = "[omp-plan:"
)

// This public nonce is unrelated to the callback token or plan contents. It
// survives Telegram's HTML conversion and can be recognized after a restart.
var planPreviewHeader = regexp.MustCompile(`^` + regexp.QuoteMeta(planMarker) + `[A-Z2-7]{26,}\] `)

// RPC v19.8.8 sends the first twelve lines in the title, not the complete
// plan. Neither that text nor a tool's arguments authorize a file read.
func (w *worker) beginPlanApproval(e rpcEvent) bool {
	if !isPlanApproval(e) {
		return false
	}
	w.beginAsk(e)
	return true
}

func isPlanApproval(e rpcEvent) bool {
	return e.Method == "select" && (e.PlanFilePath != "" || planOptions(e))
}

// Foreign approvals must never enter the deferred UI slot, even when a
// previous response write is pending. Leave native cancel events to applyUI.
func (w *worker) rejectForeignPlan(e rpcEvent) bool {
	if e.Type != "extension_ui_request" || !isPlanApproval(e) {
		return false
	}
	w.cancelForeignUI(e)
	return true
}

func (w *worker) cancelForeignUI(e rpcEvent) {
	if client, connected := w.runtimeClient(); connected {
		catalog := client.CommandCatalog()
		if w.registerUI(e.ID, catalog.SessionID) {
			a := &askRequest{client: client, generation: w.binding.Generation, session: w.sessionID,
				catalogEpoch: catalog.Epoch, id: e.ID, method: e.Method}
			w.sendAskResponse(a, map[string]any{"cancelled": true})
		}
	}
}

func planOptions(e rpcEvent) bool {
	return e.Approval && len(e.Options) == 2 && e.Options[0] == planApprove && e.Options[1] == planRefine
}

type planApproval struct {
	workspace, sessionFile, leaf string
	pages                        []string
	digest                       [sha256.Size]byte
	previewID                    int64
	controls                     <-chan int64
}

// OMP's plan-mode-approved template embeds the local URL and the complete
// approved file. Match the reviewed bytes without retaining a second copy.
func (p *planApproval) matchesExecution(text string) bool {
	if !strings.HasPrefix(text, "Plan approved.\n") {
		return false
	}
	_, rest, found := strings.Cut(text, "\n<plan path=\"local://"+p.leaf+"\">\n")
	if !found {
		return false
	}
	end := strings.LastIndex(rest, "\n</plan>\n")
	if end <= 0 {
		return false
	}
	// The renderer can reuse the file's final newline as the separator.
	// Check both exact byte ranges, never trim the reviewed content.
	body := []byte(rest[:end+1])
	return sha256.Sum256(body) == p.digest || sha256.Sum256(body[:end]) == p.digest
}

func (w *worker) planScope(a *askRequest) bool {
	return w.ask == a && w.askScope(a) && w.taskActive() && !w.uiStopped && w.ctx.Err() == nil && w.owner == a.user &&
		w.binding.Workspace == a.plan.workspace && w.binding.Session == a.plan.sessionFile && w.binding.SessionID == a.session &&
		w.binding.Bot == w.b.bot.ID && w.binding.Chat == w.key.chat && w.binding.Thread == w.key.thread &&
		w.b.cfg.Authorized(a.user, w.key.chat)
}

func (w *worker) startPlanReview(a *askRequest, e rpcEvent) {
	w.ask = a
	a.plan = &planApproval{workspace: w.binding.Workspace, sessionFile: w.binding.Session,
		leaf: planLeaf(w.binding.Session, e.PlanFilePath)}
	if !planOptions(e) || !w.planScope(a) || a.plan.leaf == "" {
		w.endAsk(true)
		w.say(w.tr(i18n.Msg.PlanPreviewFailed))
		return
	}
	if !planSessionLocal(a.plan.workspace, a.plan.sessionFile) {
		w.endAsk(true)
		w.say(w.tr(i18n.Msg.PlanPreviewOutside))
		return
	}
	w.renderPlan(a)
}

func (w *worker) planCallback(ctx context.Context, q *telegram.CallbackQuery, a *askRequest, action string) callbackResult {
	count := len(a.plan.pages)
	last := count > 0 && a.page == count-1
	valid := action == "cancel" || action == "view" && count == 0 || action == "next" && a.page+1 < count ||
		action == "previous" && a.page > 0 || last && (action == "approve" || action == "refine")
	if !valid || !w.planScope(a) || q.From.ID != a.user {
		_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.ActionExpired))
		return callbackDone
	}
	_ = w.b.tg.AnswerCallback(ctx, q.ID, w.tr(i18n.Msg.Received))
	if !w.planScope(a) {
		return callbackDone
	}
	switch action {
	case "cancel":
		w.endAsk(true)
	case "view", "approve":
		w.readPlan(a, action == "approve")
	case "refine":
		w.finishPlan(a, planRefine)
	case "previous":
		a.page--
		w.renderPlan(a)
	case "next":
		a.page++
		w.renderPlan(a)
	}
	return callbackDone
}

func (w *worker) finishPlan(a *askRequest, value string) {
	w.closePlanControls(a, w.tr(i18n.Msg.Selected, value))
	w.endAsk(false)
	w.sendAskResponse(a, map[string]any{"value": value})
}

// Claim the latest display once, before cancellation or a late result can
// schedule another edit. Only the controls carry a keyboard, never the body.
func (w *worker) closePlanControls(a *askRequest, receipt string) {
	a.plan.pages = nil
	controls := a.plan.controls
	if controls == nil {
		return
	}
	a.plan.controls = nil
	tg, chat := w.b.tg, w.key.chat
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		id := <-controls
		if id <= 0 {
			return
		}
		if receipt != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := tg.Edit(ctx, chat, id, receipt, &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{}})
			cancel()
			if err == nil {
				return
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tg.ClearKeyboard(ctx, chat, id); err != nil {
			logTelegramFailure(w.b.telegramLog, slog.LevelWarn, "plan_keyboard_cleanup_failed", "plan keyboard cleanup failed", err,
				slog.Int64("chat_id", chat), slog.Int64("message_id", id))
		}
	}()
}

type planRead struct {
	request *askRequest
	epoch   uint64
	approve bool
	valid   bool
	digest  [sha256.Size]byte
	pages   []string
}

// OMP reads the file again on approval. Recheck the complete bytes before
// handing back the choice; the public RPC has no atomic digest precondition.
func (w *worker) readPlan(a *askRequest, approve bool) {
	// A blocked syscall may outlive the worker. Capture only immutable inputs;
	// the probe owns every descriptor and cannot publish to the actor directly.
	workspace, file, session, leaf := a.plan.workspace, a.plan.sessionFile, a.session, a.plan.leaf
	w.startPlanRead(a, approve, func(ctx context.Context) []byte {
		return readSessionPlan(ctx, workspace, file, session, leaf)
	})
}

func (w *worker) startPlanRead(a *askRequest, approve bool, read func(context.Context) []byte) {
	w.invalidateAskInteraction(a)
	result := planRead{request: a, epoch: a.epoch, approve: approve}
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	a.cancel = cancel
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		body, err := pathprobe.Run(ctx, func() []byte { return read(ctx) })
		if err == nil && body != nil {
			result.digest = sha256.Sum256(body)
			result.valid = true
			if !approve {
				result.pages = planPages(string(body))
			}
		}
		select {
		case w.operations <- operationResult{kind: "plan_read", meta: result}:
		case <-w.ctx.Done():
		}
	}()
}

func (w *worker) planReadFinished(result planRead) {
	a := result.request
	if a.epoch != result.epoch || !w.planScope(a) {
		return
	}
	a.cancel = nil
	if result.approve {
		if !result.valid || result.digest != a.plan.digest {
			w.endAsk(true)
			w.say(w.tr(i18n.Msg.PlanPreviewChanged))
			return
		}
		w.finishPlan(a, planApprove)
		return
	}
	if len(result.pages) == 0 {
		w.endAsk(true)
		w.say(w.tr(i18n.Msg.PlanPreviewFailed))
		return
	}
	a.plan.pages, a.plan.digest = result.pages, result.digest
	w.renderPlan(a)
}

// Keep the payload out of the controls message: Telegram echoes that entire
// message on every callback. Publish a fresh token only after both calls succeed.
func (w *worker) renderPlan(a *askRequest) {
	w.invalidateAskInteraction(a)
	a.token = rand.Text()
	keyboard := &telegram.Keyboard{}
	add := func(label, action string) {
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, []telegram.Button{{Text: label, CallbackData: a.token + ":" + action}})
	}
	controls := w.tr(i18n.Msg.PlanPreviewPrompt)
	preview := ""
	if n := len(a.plan.pages); n == 0 {
		add(w.tr(i18n.Msg.PlanPreviewSend), "view")
	} else {
		controls = w.tr(i18n.Msg.PlanPreview) + " " + strings.TrimSpace(w.tr(i18n.Msg.Page, a.page+1, n))
		preview = planMarker + rand.Text() + "] " + controls + "\n" + a.plan.pages[a.page]
		if a.page > 0 {
			add(w.tr(i18n.Msg.Previous), "previous")
		}
		if a.page+1 < n {
			add(w.tr(i18n.Msg.Next), "next")
		} else {
			add(planApprove, "approve")
			add(planRefine, "refine")
		}
	}
	add(w.tr(i18n.Msg.Cancel), "cancel")
	result := askDisplay{request: a, epoch: a.epoch, token: a.token, messageID: a.messageID, previewID: a.plan.previewID}
	// Displays are serialized by the actor. Pass the final ID to cleanup
	// before publishing the result: shutdown can leave w.operations undrained.
	controlID := make(chan int64, 1)
	a.plan.controls = controlID
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	a.cancel = cancel
	tg, key := w.b.tg, w.key
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		show := func(id int64, text string, keyboard *telegram.Keyboard) (int64, error) {
			if id != 0 {
				return id, tg.Edit(ctx, key.chat, id, text, keyboard)
			}
			message, err := tg.Send(ctx, key.chat, key.thread, text, telegram.SendOptions{Keyboard: keyboard})
			if err == nil && message.MessageID <= 0 {
				err = errors.New("plan display missing message id")
			}
			return message.MessageID, err
		}
		var err error
		if preview != "" {
			creating := result.previewID == 0
			result.previewID, err = show(result.previewID, preview, nil)
			if creating && err == nil {
				w.b.previews.remember(key.chat, result.previewID)
			}
		}
		if err == nil {
			result.messageID, err = show(result.messageID, controls, keyboard)
		}
		controlID <- result.messageID
		select {
		case w.operations <- operationResult{kind: "ask_display", meta: result, err: err}:
		case <-w.ctx.Done():
		}
	}()
}

// Keep only recent identities, not preview text or button tokens. Replies may
// arrive after keyboard removal or even after successful Telegram deletion.
type previewMessage struct{ chat, id int64 }

type previewMessages struct {
	mu     sync.Mutex
	recent []previewMessage
	next   int
}

func (p *previewMessages) remember(chat, id int64) {
	const limit = 4096
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.recent) < limit {
		p.recent = append(p.recent, previewMessage{chat, id})
		return
	}
	p.recent[p.next] = previewMessage{chat, id}
	p.next = (p.next + 1) % limit
}

func (b *Bridge) knownPreview(chat, id int64) bool {
	if chat == 0 || id <= 0 {
		return false
	}
	p := &b.previews
	p.mu.Lock()
	known := slices.Contains(p.recent, previewMessage{chat, id})
	p.mu.Unlock()
	if known || b.db == nil {
		return known
	}
	// Active and not-yet-deleted progress messages survive a restart. On a
	// lookup failure, omit the bot quote rather than persist a possible copy.
	progress, err := b.db.IsProgressMessage(chat, id)
	return progress || err != nil
}

func progressMarkup(k *telegram.Keyboard) bool {
	if k != nil {
		for _, row := range k.InlineKeyboard {
			for _, button := range row {
				token, action, _ := strings.Cut(button.CallbackData, ":")
				if _, ok := progressStopTokenOwner(token); ok && (action == "0" || action == "followup") {
					return true
				}
			}
		}
	}
	return false
}

// Drop Telegram's copies of ephemeral bot text before inbox serialization.
// A manual quote is independent of the reply and can contain just a fragment.
func (b *Bridge) sanitizeInboxUpdate(u *telegram.Update) {
	m, _ := updateSender(*u)
	if m == nil {
		return
	}
	bot := b.bot.ID
	if q := u.CallbackQuery; q != nil && (m.From == nil || m.From.ID == bot) {
		token, _, _ := strings.Cut(q.Data, ":")
		if _, progress := progressStopTokenOwner(token); progress || progressMarkup(m.ReplyMarkup) {
			m.Text = ""
		}
	}
	// The newly decoded routing metadata itself never belongs in inbox.raw.
	external := m.ExternalReply
	m.ReplyMarkup, m.ExternalReply = nil, nil
	if r := m.ReplyToMessage; r != nil {
		keyboard := r.ReplyMarkup
		r.ReplyMarkup = nil
		if r.From != nil && r.From.ID == bot && (progressMarkup(keyboard) || planPreviewHeader.MatchString(r.Text) || b.knownPreview(m.Chat.ID, r.MessageID)) {
			m.ReplyToMessage, m.Quote = nil, nil
		}
	}
	if external != nil && m.Quote != nil && external.Origin.Type == "user" && external.Origin.SenderUser != nil && external.Origin.SenderUser.ID == bot {
		if planPreviewHeader.MatchString(m.Quote.Text) || external.Chat != nil && b.knownPreview(external.Chat.ID, external.MessageID) {
			m.Quote = nil
		}
	}
}
