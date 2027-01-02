package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

// The pause belongs to a live process, not to a task or a saved session.
type pauseState struct {
	since    time.Time
	unknown  bool
	through  uint64
	revision uint32
	inbox    int64
	cancel   context.CancelFunc
	results  <-chan pauseResult
}

type pauseResult struct {
	client       *omp.Client
	guardEntered bool
	after        uint64
	through      uint64
	paused       bool
	observed     *bool
	rejected     bool
}

func (p *pauseState) active() bool  { return !p.since.IsZero() }
func (p *pauseState) blocked() bool { return p.active() || p.unknown || p.cancel != nil }

func (w *worker) resetPause() {
	if w.pause.cancel != nil {
		w.pause.cancel()
		w.mark(w.pause.inbox, store.InboxUncertain)
	}
	w.pause = pauseState{}
}

func (w *worker) applyPause(paused bool, through uint64) {
	if through < w.pause.through {
		return
	}
	w.pause.through = through
	if !w.pause.unknown && w.pause.active() == paused {
		return
	}
	w.pause.unknown = false
	w.pause.revision++
	w.touchActivity()
	if paused {
		w.pause.since = time.Now()
		w.stopTyping()
	} else {
		w.pause.since = time.Time{}
	}
}

func readPaused(raw []byte) *bool {
	var state struct{ Paused *bool }
	err := json.Unmarshal(raw, &state)
	if err != nil {
		return nil
	}
	return state.Paused
}

func (w *worker) pauseEvent(raw []byte) {
	paused := readPaused(raw)
	if paused != nil && w.rpcEventsConsumed > w.pause.through {
		w.applyPause(*paused, w.rpcEventsConsumed)
	}
}

func (w *worker) handlePause(in incoming, arg string) {
	desired := !w.pause.active()
	switch strings.ToLower(arg) {
	case "":
		if w.pause.unknown {
			w.mark(in.id, store.InboxCancelled)
			w.say(w.tr(i18n.Pause.Unconfirmed))
			return
		}
	case "on":
		desired = true
	case "off":
		desired = false
	default:
		w.mark(in.id, store.InboxCancelled)
		w.say(w.commandUsage("pause"))
		return
	}
	if w.pause.cancel != nil || w.controlOp == controlAbort {
		w.mark(in.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
		return
	}
	client, connected := w.runtimeClient()
	if !connected {
		w.mark(in.id, store.InboxCancelled)
		w.say(w.tr(i18n.Pause.Disconnected))
		return
	}
	consumed := w.consumeFinalAction()
	if !consumed {
		return
	}
	marked := w.mark(in.id, store.InboxSubmitted)
	if marked {
		w.startPause(client, in.id, desired)
	}
}

// set_paused must overtake commands waiting on a parked turn. A dedicated
// single-flight response channel also isolates results after process exit.
func (w *worker) startPause(client *omp.Client, inbox int64, desired bool) {
	ctx, cancel := context.WithCancel(w.ctx)
	results := make(chan pauseResult, 1)
	w.pause.cancel, w.pause.results, w.pause.inbox = cancel, results, inbox
	w.statusReleaseClientID = 0
	w.touchActivity()
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		result := pauseResult{client: client, paused: desired}
		writeCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		data, through, err := client.CallGuarded(writeCtx, client.ReserveRequestID(), "set_paused", map[string]any{"paused": desired}, func() error {
			// Zero is a valid boundary before the process emits its first event.
			result.guardEntered = true
			result.after = client.QueuedEventSequence()
			return nil
		})
		stop()
		var rejected *omp.CommandRejection
		result.rejected = errors.As(err, &rejected)
		if result.rejected || ctx.Err() != nil {
			results <- result
			return
		}
		observed := readPaused(data)
		if err != nil || observed == nil || *observed != desired {
			// Keep the same pending control through one bounded read. Never
			// retry a mutation whose outcome is unknown.
			readCtx, finish := context.WithTimeout(ctx, 5*time.Second)
			data, through, err = client.CallWithEventBoundary(readCtx, "get_state", nil)
			finish()
			observed = readPaused(data)
		}
		if err == nil {
			result.observed, result.through = observed, through
		}
		results <- result
	}()
}

func (w *worker) pauseFinished(result pauseResult) {
	if w.pause.cancel == nil || result.client != w.client {
		return
	}
	inbox := w.pause.inbox
	w.pause.cancel()
	w.pause.cancel, w.pause.results, w.pause.inbox = nil, nil, 0
	if result.rejected {
		w.mark(inbox, store.InboxCancelled)
		w.say(w.tr(i18n.Pause.Rejected))
		return
	}
	if result.observed != nil {
		w.applyPause(*result.observed, result.through)
	} else if result.guardEntered && w.pause.through <= result.after {
		// Neither a snapshot nor an event after the write established the
		// state. Ignore older buffered events and keep dispatch fenced.
		w.pause.through = result.after
		w.pause.unknown = true
		w.pause.revision++
	}
	// A read can reconcile the process state, but cannot prove that a
	// control that never reached the writer succeeded.
	if !result.guardEntered || w.pause.unknown {
		w.mark(inbox, store.InboxUncertain)
		w.say(w.tr(i18n.Pause.Unconfirmed))
		return
	}
	confirmed := w.pause.active() == result.paused
	if confirmed {
		w.mark(inbox, store.InboxDone)
	} else {
		w.mark(inbox, store.InboxUncertain)
	}
	if inbox != 0 || !confirmed {
		notice := i18n.Pause.Off
		if w.pause.active() {
			notice = i18n.Pause.On
		}
		w.say(w.tr(notice))
	}
}

func (w *worker) pauseButton(token string) telegram.Button {
	label := i18n.Pause.PauseButton
	if w.pause.active() || w.pause.unknown {
		label = i18n.Pause.ContinueButton
	}
	// Invalidate old clicks on every transition, including a full pause/resume cycle.
	return telegram.Button{Text: w.tr(label), CallbackData: token + ":p" + strconv.FormatUint(uint64(w.pause.revision), 36)}
}

func (w *worker) pauseCallback(q *telegram.CallbackQuery, token, index string, c confirmation) {
	client, connected := w.runtimeClient()
	valid := connected && w.previewStopToken == token && c.active == w.active && c.turn == w.turn && w.taskRunning() &&
		q.Message != nil && (c.messageID == 0 || q.Message.MessageID == c.messageID) &&
		index == "p"+strconv.FormatUint(uint64(w.pause.revision), 36)
	if !valid || w.pause.cancel != nil || w.controlOp == controlAbort {
		w.queueStopCallbackReply(q.ID, i18n.Msg.ActionExpired, 0)
		return
	}
	w.startPause(client, 0, !w.pause.active() && !w.pause.unknown)
	w.queueStopCallbackReply(q.ID, i18n.Msg.Received, 0)
}
