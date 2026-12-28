package bridge

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

// Side questions belong to the native session, not the streaming root. A
// steering suggestion is the only operation that also needs the original root.
type btwScope struct {
	client     *omp.Client
	session    string
	generation int64
	epoch      uint64
}

func (w *worker) btwScope() btwScope {
	if w.client == nil {
		return btwScope{}
	}
	return btwScope{w.client, w.sessionID, w.binding.Generation, w.client.CommandCatalog().Epoch}
}

type btwState struct {
	active  *btwRequest
	result  <-chan btwResult
	preview <-chan btwPreviewResult
	links   []*btwLink
}

type btwRequest struct {
	scope                btwScope
	owner                steerRequest
	inbox, user, replyTo int64
	question, recordID   string
	page                 int
	cancel               context.CancelFunc
	accepted, cancelling bool
	turn                 int
	early                *omp.BtwFrame
	deltaID              string
	cancelThrough        uint64
	lastActivity         time.Time
	previewID            int64
	token, tail, shown   string
	suppressed           bool
}

type btwResult struct {
	record    omp.BtwRecord
	history   []omp.BtwRecord
	cancelled bool
	err       error
}

func (w *worker) handleBtw(in incoming, arg string) {
	user := in.msg.From.ID
	if arg == "cancel" {
		r := w.btw.active
		if r == nil || r.question == "" || user != r.user || r.scope != w.btwScope() {
			w.say(w.tr(i18n.Msg.BtwNotRunning))
		} else if w.consumeFinalAction() {
			w.cancelBtw(r)
		}
		w.mark(in.id, store.InboxDone)
		return
	}
	if w.btw.active != nil {
		w.say(w.tr(i18n.Msg.BtwBusy))
		w.mark(in.id, store.InboxCancelled)
		return
	}
	if w.sessionOperationActive() || w.controlOp == controlAbort || w.plan.reset {
		w.say(w.tr(i18n.Msg.OmpSessionOperationStillLoadingWaitFinish))
		w.mark(in.id, store.InboxCancelled)
		return
	}
	_, err := w.ensureRuntime()
	if err != nil {
		w.say(w.errorText(err))
		w.mark(in.id, store.InboxCancelled)
		return
	}
	r := &btwRequest{inbox: in.id, user: user, replyTo: in.msg.MessageID, question: arg, scope: w.btwScope()}
	// Private topics can attach a creation service message whose message ID
	// differs from the thread ID. Neither form of topic root is a BTW answer.
	reply := in.msg.ReplyToMessage
	thread := in.msg.MessageThreadID
	topicRoot := thread != 0 && reply != nil && (reply.ForumTopicCreated != nil || reply.MessageID == thread)
	if arg != "" && reply != nil && !topicRoot {
		link := w.btwReference(user, reply, false)
		if link == nil || link.recordID == "" {
			w.say(w.tr(i18n.Msg.BtwExpired))
			w.mark(in.id, store.InboxCancelled)
			return
		}
		r.recordID = link.recordID
	}
	if w.taskRunning() && w.owner == user && w.canSteer() {
		r.owner = steerRequest{rootID: w.active, turn: w.turn, generation: r.scope.generation, clientID: w.client.ID()}
	}
	w.beginBtw(r)
}

func (w *worker) beginBtw(r *btwRequest) {
	accepted := w.consumeFinalAction()
	if !accepted {
		return
	}
	var err error
	if r.question == "" {
		err = w.b.db.SubmitControl(r.inbox, r.replyTo)
	} else {
		err = w.b.db.Submit(r.inbox, r.replyTo)
	}
	if err != nil {
		w.b.fail(err)
		w.cancel()
		return
	}
	w.touchActivity()
	r.lastActivity = time.Now()
	r.token = rand.Text()
	w.btw.active = r
	// Only admission runs under the RPC deadline. Streaming uses the sole
	// worker event consumer and never occupies the main mutation lane.
	client, question, id := r.scope.client, r.question, r.recordID
	w.btwCall(r, func(ctx context.Context) btwResult {
		var result btwResult
		if question == "" {
			result.history, result.err = client.BtwHistory(ctx)
		} else {
			result.record, result.err = client.AskBtw(ctx, question, id)
		}
		return result
	})
}

func (w *worker) btwCall(r *btwRequest, call func(context.Context) btwResult) {
	ctx, cancel := context.WithTimeout(w.ctx, 30*time.Second)
	r.cancel = cancel
	result := make(chan btwResult, 1)
	w.btw.result = result
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		result <- call(ctx)
	}()
}

func (w *worker) cancelBtw(r *btwRequest) {
	if r.cancelling {
		return
	}
	r.cancelling = true
	if r.accepted {
		w.sendBtwCancel(r)
	}
}

func (w *worker) sendBtwCancel(r *btwRequest) {
	client, id := r.scope.client, r.recordID
	w.btwCall(r, func(ctx context.Context) btwResult {
		ok, err := client.CancelBtw(ctx, id)
		return btwResult{cancelled: ok, err: err}
	})
}

func (w *worker) btwFinished(result btwResult) {
	r := w.btw.active
	w.btw.result = nil
	if r == nil {
		return
	}
	if r.scope != w.btwScope() || w.ctx.Err() != nil {
		w.resetBtw()
		return
	}
	if r.accepted {
		if result.cancelled {
			w.endBtw(store.InboxCancelled, w.tr(i18n.Msg.BtwCancelled), nil)
			return
		}
		// A completed record can precede a negative cancel response on the
		// wire while the actor sees the response first. Drain that prefix via
		// the normal event loop, including any held main-prompt frames.
		r.cancelThrough = r.scope.client.QueuedEventSequence()
		if w.rpcEventsConsumed >= r.cancelThrough {
			w.endBtw(store.InboxUncertain, w.tr(i18n.Msg.BtwCancelUnconfirmed), nil)
		}
		return
	}
	if result.err != nil {
		if r.question == "" || omp.ClassifyError(result.err) == "rejected" {
			w.endBtw(store.InboxCancelled, w.tr(i18n.Msg.BtwUnavailable), nil)
		} else {
			w.endBtw(store.InboxUncertain, w.tr(i18n.Msg.BtwUncertain), nil)
		}
		return
	}
	if r.question == "" {
		w.showBtwHistory(r, result.history)
		return
	}
	r.accepted = true
	r.recordID = result.record.ID
	r.turn = len(result.record.FollowUps)
	if r.deltaID != r.recordID {
		r.tail = ""
	}
	if r.early != nil {
		frame := r.early
		r.early = nil
		if frame.Record.ID == r.recordID && len(frame.Record.FollowUps) == r.turn {
			w.btwTerminal(r, *frame)
			return
		}
	}
	if r.cancelling {
		w.sendBtwCancel(r)
	}
}

func (w *worker) btwEvent(raw []byte) {
	r := w.btw.active
	if r == nil || r.question == "" {
		return
	}
	if r.scope != w.btwScope() {
		w.resetBtw()
		return
	}
	var frame omp.BtwFrame
	err := json.Unmarshal(raw, &frame)
	if err != nil {
		return
	}
	if frame.RecordID != "" {
		if r.recordID != "" && frame.RecordID != r.recordID {
			return
		}
		r.lastActivity = time.Now()
		if !w.b.cfg.ProgressMessagesDisabled() && !r.suppressed {
			// Keep one bounded draft even if the admission result is still in
			// flight. Only a matching ACK makes it eligible for display.
			if r.deltaID != frame.RecordID {
				r.deltaID, r.tail = frame.RecordID, ""
			}
			r.tail += frame.Delta
			if len(r.tail) > 4*maxPreviewUnits {
				r.tail = strings.Clone(telegram.TailForTelegram(r.tail, maxPreviewUnits))
			}
		}
		return
	}
	latest := frame.Record.Latest()
	if latest.Status == "running" || latest.Question != r.question || r.recordID != "" && frame.Record.ID != r.recordID {
		return
	}
	// Actor selects are not wire-ordered. Hold at most one terminal frame
	// until the correlated RPC response identifies this record and turn.
	if !r.accepted {
		r.early = &frame
		return
	}
	if len(frame.Record.FollowUps) == r.turn {
		w.btwTerminal(r, frame)
	}
}

func (w *worker) endBtw(state store.InboxState, text string, link *btwLink) {
	r := w.btw.active
	r.cancel()
	w.btw.active, w.btw.result = nil, nil
	parts, truncated := w.boundedAssistantReplies(text)
	if link != nil {
		if truncated {
			link.buttons = nil
		}
		w.registerBtwLink(r, link, parts)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	switch state {
	case store.InboxDone:
		err = w.b.db.CompleteInboxWithReplies(ctx, r.inbox, w.key.chat, w.key.thread, parts)
	case store.InboxUncertain:
		err = w.b.db.CompleteInboxUncertainWithReplies(ctx, r.inbox, w.key.chat, w.key.thread, parts)
	case store.InboxCancelled:
		err = w.b.db.CompleteInboxCancelledWithReplies(ctx, r.inbox, w.key.chat, w.key.thread, parts)
	}
	if err != nil {
		w.b.fail(err)
		w.cancel()
		return
	}
	w.cleanupCompletedProgress(r.inbox)
}

func (w *worker) resetBtw() {
	if w.btw.active != nil {
		w.endBtw(store.InboxUncertain, w.tr(i18n.Msg.BtwUncertain), nil)
	}
	for _, link := range w.btw.links {
		w.forgetBtwLink(link)
	}
	w.btw.links = nil
}

// A preview has its own message and cancel token. It never replaces the
// main progress message or supplies text to the durable answer.
type btwPreviewResult struct {
	previewResult
	token string
}

func (w *worker) btwTick(now time.Time) {
	w.expireBtwLinks(now)
	r := w.btw.active
	if r == nil {
		return
	}
	if r.scope != w.btwScope() {
		w.resetBtw()
		return
	}
	if r.cancelling && w.btw.result == nil && w.rpcEventsConsumed >= r.cancelThrough {
		w.endBtw(store.InboxUncertain, w.tr(i18n.Msg.BtwCancelUnconfirmed), nil)
		return
	}
	if !r.accepted || r.cancelling {
		return
	}
	if now.Sub(r.lastActivity) >= 5*time.Minute {
		w.cancelBtw(r)
		return
	}
	if w.btw.preview != nil || w.b.cfg.ProgressMessagesDisabled() || r.suppressed {
		return
	}
	body := telegram.TailForTelegram(r.tail, maxPreviewUnits)
	if body == "" {
		body = w.tr(i18n.Msg.BtwRunning)
	}
	text := "**BTW**\n" + body
	if text == r.shown {
		return
	}
	result := make(chan btwPreviewResult, 1)
	w.btw.preview = result
	keyboard := &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{{{Text: w.tr(i18n.Msg.BtwCancel), CallbackData: btwPrefix + r.token + ":cancel"}}}}
	id, reply, token, inbox := r.previewID, r.replyTo, r.token, r.inbox
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
		defer cancel()
		p := previewResult{id: id, taskID: inbox, text: text, created: id == 0}
		if p.created {
			msg, err := w.b.tg.Send(ctx, w.key.chat, w.key.thread, text, telegram.SendOptions{ReplyToMessageID: reply, Keyboard: keyboard})
			p.id, p.err = msg.MessageID, err
		} else {
			p.err = w.b.tg.Edit(ctx, w.key.chat, id, text, keyboard)
		}
		result <- btwPreviewResult{p, token}
	}()
}

func (w *worker) btwPreviewFinished(p btwPreviewResult) {
	w.btw.preview = nil
	w.recordProgressMessage(p.previewResult)
	r := w.btw.active
	if r == nil || p.token != r.token {
		w.cleanupCompletedProgress(p.taskID)
		return
	}
	if p.err != nil {
		r.suppressed = true
		return
	}
	r.previewID, r.shown = p.id, p.text
}
