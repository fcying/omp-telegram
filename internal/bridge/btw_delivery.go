package bridge

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

const btwPrefix = "btw:"

// Only this small delivery receipt is shared with the outbox sender. The
// conversation, history and main-task ownership stay on the worker.
type btwDelivery struct {
	mu         sync.Mutex
	messages   []int64
	buttonID   int64
	keyboard   *telegram.Keyboard
	buttonText string
}

func (b *Bridge) btwDeliveryFor(o store.Output) *btwDelivery {
	v, _ := b.btwDeliveries.Load(o.InboxID)
	d, _ := v.(*btwDelivery)
	return d
}

func (d *btwDelivery) keyboardFor(text string) *telegram.Keyboard {
	d.mu.Lock()
	defer d.mu.Unlock()
	if text == d.buttonText {
		return d.keyboard
	}
	return nil
}

// If invalidation won the race, only the sender knows which keyboard to clear.
// Otherwise disableBtwButtons will see the message ID under the same lock.
func (d *btwDelivery) sent(id int64, buttons bool) (clearKeyboard bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.messages = append(d.messages, id)
	if !buttons {
		return false
	}
	if d.keyboard == nil {
		return true
	}
	d.buttonID = id
	d.buttonText = ""
	return false
}

func (d *btwDelivery) matches(id int64, buttons bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if buttons {
		return d.keyboard != nil && d.buttonID == id
	}
	return slices.Contains(d.messages, id)
}

type btwLink struct {
	scope           btwScope
	user, inbox     int64
	token, recordID string
	owner           steerRequest
	inject          string
	page            int
	records         []string
	buttons         *telegram.Keyboard
	expires         time.Time
	delivery        btwDelivery
}

func (w *worker) registerBtwLink(r *btwRequest, link *btwLink, parts []string) {
	link.scope, link.inbox, link.user, link.token = r.scope, r.inbox, r.user, r.token
	link.expires = time.Now().Add(10 * time.Minute)
	if link.buttons != nil {
		link.delivery.keyboard = link.buttons
		link.delivery.buttonText = parts[len(parts)-1]
	}
	// Publish before committing the outbox row: a sender may claim it immediately.
	w.b.btwDeliveries.Store(link.inbox, &link.delivery)
	const maxLinks = 32
	if len(w.btw.links) == maxLinks {
		w.forgetBtwLink(w.btw.links[0])
		w.btw.links = slices.Delete(w.btw.links, 0, 1)
	}
	w.btw.links = append(w.btw.links, link)
}

func (w *worker) disableBtwButtons(link *btwLink) {
	if link.buttons == nil {
		return
	}
	link.buttons, link.inject = nil, ""
	d := &link.delivery
	d.mu.Lock()
	d.keyboard, d.buttonText = nil, ""
	id := d.buttonID
	d.mu.Unlock()
	w.queueKeyboardCleanup(id)
}

func (w *worker) forgetBtwLink(link *btwLink) {
	w.b.btwDeliveries.Delete(link.inbox)
	w.disableBtwButtons(link)
}

func (w *worker) expireBtwLinks(now time.Time) {
	if len(w.btw.links) == 0 {
		return
	}
	scope := w.btwScope()
	w.btw.links = slices.DeleteFunc(w.btw.links, func(link *btwLink) bool {
		if link.scope != scope {
			w.forgetBtwLink(link)
			return true
		}
		if now.After(link.expires) || link.inject != "" && !w.currentSteer(link.owner) {
			w.disableBtwButtons(link)
		}
		return false
	})
}

func (w *worker) btwReference(user int64, msg *telegram.Message, buttons bool) *btwLink {
	if msg == nil || msg.MessageID <= 0 || msg.Chat.ID != w.key.chat || msg.From == nil || msg.From.ID != w.b.bot.ID {
		return nil
	}
	scope := w.btwScope()
	for _, link := range w.btw.links {
		if link.user == user && link.scope == scope && link.delivery.matches(msg.MessageID, buttons) {
			return link
		}
	}
	return nil
}

func (w *worker) btwTerminal(r *btwRequest, frame omp.BtwFrame) {
	turn := frame.Record.Latest()
	switch turn.Status {
	case "cancelled":
		w.endBtw(store.InboxCancelled, w.tr(i18n.Msg.BtwCancelled), nil)
	case "interrupted":
		w.endBtw(store.InboxCancelled, w.tr(i18n.Msg.BtwInterrupted), nil)
	case "error":
		w.endBtw(store.InboxCancelled, w.tr(i18n.Msg.BtwFailed), nil)
	case "complete":
		link := &btwLink{recordID: r.recordID}
		answer := strings.TrimSpace(turn.Answer)
		// Only the native parsed field can authorize offering guidance. Never
		// infer an action by parsing arbitrary assistant text or a live delta.
		inject := strings.TrimSpace(frame.Inject)
		// Only remove a marker when we can show the confirmed text in full.
		if inject != "" && utf16Length(inject) <= 3000 {
			answer = stripConfirmedBtwInject(answer, inject, turn.Question)
			answer += "\n\n**" + w.tr(i18n.Msg.BtwSuggestion) + "**" + literalBlock(inject)
			if r.owner.rootID != 0 && w.currentSteer(r.owner) && w.canSteer() && !strings.HasPrefix(inject, "/") {
				link.owner, link.inject = r.owner, inject
				link.buttons = &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{{
					{Text: w.tr(i18n.Msg.BtwSteer), CallbackData: btwPrefix + r.token + ":send"},
					{Text: w.tr(i18n.Msg.BtwClose), CallbackData: btwPrefix + r.token + ":close"},
				}}}
			}
		}
		if answer == "" {
			w.endBtw(store.InboxCancelled, w.tr(i18n.Msg.BtwFailed), nil)
			return
		}
		w.endBtw(store.InboxDone, "**BTW**\n"+strings.TrimSpace(answer), link)
	}
}

// OMP resolves an empty pair or <inject /> to the latest question. If we
// cannot match a trailing marker to the RPC suggestion, keep the answer intact.
func stripConfirmedBtwInject(answer, inject, question string) string {
	if body, ok := strings.CutSuffix(answer, "</inject>"); ok {
		if start := strings.LastIndex(body, "<inject>"); start >= 0 {
			inner := strings.TrimSpace(body[start+len("<inject>"):])
			if inner == inject || inner == "" && question == inject {
				return strings.TrimSpace(body[:start])
			}
		}
	}
	if body, ok := strings.CutSuffix(answer, "/>"); ok && question == inject {
		if before, ok := strings.CutSuffix(strings.TrimSpace(body), "<inject"); ok {
			return strings.TrimSpace(before)
		}
	}
	return answer
}

const btwPageSize = 5

func (w *worker) showBtwHistory(r *btwRequest, records []omp.BtwRecord) {
	if r.recordID != "" {
		for _, record := range records {
			if record.ID != r.recordID {
				continue
			}
			var body strings.Builder
			body.WriteString("**BTW**\n" + w.tr(i18n.Msg.BtwContinue))
			writeTurn := func(turn omp.BtwTurn) {
				body.WriteString("\n" + askLine(askLiteral(turn.Question, 4096)) + "\n")
				switch turn.Status {
				case "complete":
					body.WriteString(turn.Answer)
				case "cancelled":
					body.WriteString(w.tr(i18n.Msg.BtwCancelled))
				case "interrupted":
					body.WriteString(w.tr(i18n.Msg.BtwInterrupted))
				case "running":
					body.WriteString(w.tr(i18n.Msg.BtwRunning))
				case "error":
					body.WriteString(w.tr(i18n.Msg.BtwFailed))
				}
			}
			writeTurn(record.BtwTurn)
			for _, turn := range record.FollowUps {
				if body.Len() > maxFinalReplyBytes {
					break
				}
				writeTurn(turn)
			}
			w.endBtw(store.InboxDone, body.String(), &btwLink{recordID: record.ID})
			return
		}
		w.endBtw(store.InboxCancelled, w.tr(i18n.Msg.BtwExpired), nil)
		return
	}
	if len(records) == 0 {
		w.endBtw(store.InboxDone, w.tr(i18n.Msg.BtwEmpty), nil)
		return
	}
	pages := (len(records) + btwPageSize - 1) / btwPageSize
	page := min(r.page, pages-1)
	link := &btwLink{page: page}
	start := page * btwPageSize
	var options, controls []telegram.Button
	var lines []string
	prefix := btwPrefix + r.token + ":"
	for i, record := range records[start:min(start+btwPageSize, len(records))] {
		label := strconv.Itoa(start + i + 1)
		link.records = append(link.records, record.ID)
		lines = append(lines, label+". "+menuText(record.Question, 120))
		options = append(options, telegram.Button{Text: label, CallbackData: prefix + strconv.Itoa(i)})
	}
	if page > 0 {
		controls = append(controls, telegram.Button{Text: w.tr(i18n.Msg.Previous), CallbackData: prefix + "prev"})
	}
	if page+1 < pages {
		controls = append(controls, telegram.Button{Text: w.tr(i18n.Msg.Next), CallbackData: prefix + "next"})
	}
	controls = append(controls, telegram.Button{Text: w.tr(i18n.Msg.BtwClose), CallbackData: prefix + "close"})
	link.buttons = &telegram.Keyboard{InlineKeyboard: [][]telegram.Button{options, controls}}
	title := fmt.Sprintf("**%s** %d/%d", w.tr(i18n.Msg.BtwHistory), page+1, pages)
	w.endBtw(store.InboxDone, title+literalBlock(strings.Join(lines, "\n")), link)
}

func (w *worker) btwCallback(in incoming) {
	q := in.callback
	// A steer owns the callback inbox until its own prompt_result. Never let
	// the generic callback handler mark it done or fall back to a queued root.
	reject := func(reason i18n.Message) {
		w.mark(in.id, store.InboxCancelled)
		w.queueStopCallbackReply(q.ID, reason, 0)
	}
	token, action, ok := strings.Cut(strings.TrimPrefix(q.Data, btwPrefix), ":")
	msg := q.Message
	if !ok || msg == nil || msg.Chat.ID != w.key.chat || msg.MessageThreadID != w.key.thread || msg.From == nil || msg.From.ID != w.b.bot.ID {
		reject(i18n.Msg.ActionExpired)
		return
	}
	if action == "cancel" {
		r := w.btw.active
		if r == nil || r.token != token || r.user != q.From.ID || r.previewID != msg.MessageID || r.scope != w.btwScope() {
			reject(i18n.Msg.ActionExpired)
			return
		}
		w.cancelBtw(r)
		w.mark(in.id, store.InboxDone)
		w.queueStopCallbackReply(q.ID, i18n.Msg.Received, msg.MessageID)
		return
	}
	link := w.btwReference(q.From.ID, msg, true)
	if link == nil || link.token != token || time.Now().After(link.expires) {
		reject(i18n.Msg.ActionExpired)
		return
	}
	switch action {
	case "close":
		w.disableBtwButtons(link)
		w.mark(in.id, store.InboxDone)
	case "send":
		if link.inject == "" || !w.currentSteer(link.owner) || w.owner != link.user || !w.taskRunning() || !w.canSteer() || w.steerFence.terminalSeen {
			w.disableBtwButtons(link)
			reject(i18n.Msg.ActionExpired)
			return
		}
		if w.steeringBlocked() || w.pendingSubmission != nil || len(w.deferredSteers) != 0 || w.pendingInputFull() || w.client.QueuedEventSequence() != w.rpcEventsConsumed {
			reject(i18n.Msg.BtwRetrySteer)
			return
		}
		prompt := link.inject
		w.disableBtwButtons(link)
		w.submitSteer(incoming{id: in.id, msg: msg}, prompt)
		w.queueStopCallbackReply(q.ID, i18n.Msg.BtwAccepted, 0)
		return
	default:
		if len(link.records) == 0 {
			reject(i18n.Msg.ActionExpired)
			return
		}
		if w.btw.active != nil || w.sessionOperationActive() || w.controlOp == controlAbort {
			reject(i18n.Msg.BtwBusy)
			return
		}
		r := &btwRequest{inbox: in.id, user: link.user, replyTo: msg.MessageID, scope: link.scope}
		switch action {
		case "next":
			r.page = link.page + 1
		case "prev":
			r.page = max(0, link.page-1)
		default:
			index, err := strconv.Atoi(action)
			if err != nil || index < 0 || index >= len(link.records) {
				reject(i18n.Msg.ActionExpired)
				return
			}
			r.recordID = link.records[index]
		}
		w.disableBtwButtons(link)
		w.beginBtw(r)
	}
	w.queueStopCallbackReply(q.ID, i18n.Msg.Received, 0)
}
