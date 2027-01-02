package bridge

import (
	"context"
	"fmt"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

const tanPrefix = "tan:"

func (w *worker) tanHeader(r *tanJob, status i18n.Message, now time.Time) string {
	if !r.endedAt.IsZero() {
		now = r.endedAt
	}
	elapsed := max(0, now.Sub(r.started)).Truncate(time.Second)
	return fmt.Sprintf("**Tan #%d · %s · %s**", r.number, w.tr(status), elapsed) + askLine(askLiteral(menuText(r.work, 96), 420))
}

func (w *worker) endTan(r *tanJob, outcome tanOutcome) {
	delete(w.tan.jobs, r.inbox)
	r.cancel()
	text := w.tanHeader(r, outcome.status, time.Now())
	if outcome.body != "" {
		text += "\n\n" + outcome.body
	}
	parts := taskReplies(w.b.language(), text, "", false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	complete := w.b.db.CompleteInboxWithReplies
	switch outcome.state {
	case store.InboxCancelled:
		complete = w.b.db.CompleteInboxCancelledWithReplies
	case store.InboxUncertain:
		complete = w.b.db.CompleteInboxUncertainWithReplies
	}
	if err := complete(ctx, r.inbox, w.key.chat, w.key.thread, parts); err != nil {
		w.b.fail(err)
		w.cancel()
		return
	}
	w.queueKeyboardCleanup(r.previewID)
	w.cleanupCompletedProgress(r.inbox)
}

func (w *worker) tanTick(now time.Time) {
	w.checkTanScope()
	for _, r := range w.tan.jobs {
		if r.firstEvent.Load() == 0 {
			continue
		}
		if r.ended != "" || r.agent == "" && !r.unconfirmed {
			// OMP may defer transcript rows for the entire main run. Do not
			// time out a live clone, including one behind the pause gate.
			if w.taskOrSessionBusy() || w.pause.blocked() {
				r.missingSince = time.Time{}
			} else if r.missingSince.IsZero() {
				r.missingSince = now
			} else if now.Sub(r.missingSince) > time.Minute && w.rpcEventsConsumed >= r.scope.client.QueuedEventSequence() {
				switch {
				case r.agent == "":
					// Main-turn idleness does not imply a detached agent has
					// exited. Keep its identity slot and any pending Stop.
					r.unconfirmed = true
					w.say(w.tanHeader(r, i18n.Tan.Awaiting, now))
					w.rejectPendingTans()
				case r.ended == "failed":
					w.endTan(r, tanOutcome{store.InboxCancelled, i18n.Tan.Failed, ""})
				default:
					w.endTan(r, tanUncertain())
				}
				continue
			}
		}
		if r.ended != "" || r.stopping || r.previewBusy || r.suppressed || w.b.cfg.ProgressMessagesDisabled() || now.Sub(r.lastPreview) < 3*time.Second {
			continue
		}
		status := i18n.Tan.Running
		if r.agent == "" && (!r.accepted || r.unconfirmed) {
			status = i18n.Tan.Awaiting
		} else if w.pause.active() {
			status = i18n.Pause.Paused
		}
		text := w.tanHeader(r, status, now)
		if r.tools != nil {
			text += "\n" + w.tr(i18n.Tan.Tools, *r.tools)
		}
		r.lastPreview, r.previewBusy = now, true
		keyboard := &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{{{Text: w.tr(i18n.Msg.Stop), CallbackData: tanPrefix + r.token}}}}
		id := r.previewID
		w.tanCall(func() tanResult {
			ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
			defer cancel()
			p := previewResult{id: id, taskID: r.inbox, created: id == 0}
			if p.created {
				msg, err := w.b.tg.Send(ctx, w.key.chat, w.key.thread, text, telegram.SendOptions{ReplyToMessageID: r.replyTo, Keyboard: keyboard})
				p.id, p.err = msg.MessageID, err
				// Record even a late send before handing back to an actor
				// that might already be draining its shutdown work.
				w.recordProgressMessage(p)
			} else {
				p.err = w.b.tg.Edit(ctx, w.key.chat, id, text, keyboard)
			}
			return tanResult{job: r, preview: &p}
		})
	}
}

func (w *worker) tanCallback(_ context.Context, q *telegram.CallbackQuery) bool {
	token, ok := strings.CutPrefix(q.Data, tanPrefix)
	if !ok {
		return false
	}
	w.checkTanScope()
	m := q.Message
	if m != nil && m.MessageID > 0 && m.From != nil && m.From.ID == w.b.bot.ID && m.Chat.ID == w.key.chat && m.MessageThreadID == w.key.thread {
		for _, r := range w.tan.jobs {
			if r.user == q.From.ID && r.token == token && r.previewID == m.MessageID && !r.stopping && r.ended == "" {
				w.cancelTan(r)
				w.queueStopCallbackReply(q.ID, i18n.Msg.Received, 0)
				return true
			}
		}
	}
	w.queueStopCallbackReply(q.ID, i18n.Msg.ActionExpired, 0)
	return true
}
