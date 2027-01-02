package bridge

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

// Like BTW, a tangent belongs to the session, not the turn. Only the actor
// changes jobs; delivery and RPC goroutines return their original job identity.
type tanState struct {
	jobs       map[int64]*tanJob
	results    chan tanResult
	next       int
	setup      *tanSetup
	subscribed *omp.Client
	seen       map[string]bool
	naming     *tanJob
}

type tanSetup struct {
	scope  btwScope
	cancel context.CancelFunc
	lookup bool
}

type tanJob struct {
	scope                                btwScope
	inbox, user, replyTo                 int64
	work, token                          string
	number                               int
	started                              time.Time
	action                               *finalActionDispatch
	firstEvent                           atomic.Uint64
	cancel                               context.CancelFunc
	accepted, stopping, cancelling, live bool
	agent                                string
	ended                                string
	endedAt                              time.Time
	missingSince                         time.Time
	unconfirmed                          bool
	tools                                *int
	previewID                            int64
	previewBusy, suppressed              bool
	lastPreview                          time.Time
}

type tanResult struct {
	job                                 *tanJob
	setup                               *tanSetup
	preview                             *previewResult
	cancelReply, cancelled, beforeStart bool
	ack                                 json.RawMessage
	err                                 error
}

func (w *worker) tanCount() int { return len(w.tan.jobs) }

func (w *worker) handleTan(in incoming, work string) {
	if work == "" {
		w.mark(in.id, store.InboxDone)
		w.say(w.commandUsage("tan"))
		return
	}
	reject := func(text string) {
		w.mark(in.id, store.InboxCancelled)
		w.say(text)
	}
	if w.sessionOperationActive() || w.controlOp == controlAbort || w.plan.reset || w.researchRestorePending() {
		reject(w.tr(i18n.Msg.OmpSessionOperationStillLoadingWaitFinish))
		return
	}
	if w.pendingInputFull() {
		reject(w.tr(i18n.Msg.Queue.Full))
		return
	}
	client, err := w.ensureRuntime()
	if err != nil {
		reject(w.errorText(err))
		return
	}
	w.checkTanScope()
	catalog := client.CommandCatalog()
	if catalog.State != omp.CatalogUnknown && !catalog.HasBuiltinCommand("tan") {
		reject(w.tr(i18n.Tan.Unavailable))
		return
	}
	// Before binding, only the assignment identifies a job. Neither the
	// submitter nor the local number establishes native dispatch order.
	for _, r := range w.tan.jobs {
		if r.agent == "" && r.work == work {
			reject(w.tr(i18n.Tan.Ambiguous))
			return
		}
	}
	if w.tan.results == nil {
		w.tan.results = make(chan tanResult)
		w.tan.jobs = make(map[int64]*tanJob)
		w.tan.seen = make(map[string]bool)
	}
	w.holdFinalAction()
	w.tan.next++
	r := &tanJob{scope: w.btwScope(), inbox: in.id, user: in.msg.From.ID, replyTo: in.msg.MessageID,
		work: work, token: rand.Text(), number: w.tan.next, action: w.finalAction}
	w.tan.jobs[in.id] = r
	w.touchActivity()
	w.prepareTans()
}

func tanCatalogCurrent(s btwScope) bool {
	c := s.client.CommandCatalog()
	return c.Epoch == s.epoch && c.SessionID == s.session
}

func (w *worker) checkTanScope() {
	for _, r := range w.tan.jobs {
		if r.scope != w.btwScope() || !tanCatalogCurrent(r.scope) || w.ctx.Err() != nil {
			w.resetTan()
		}
		break // All jobs share one runtime and session.
	}
}

// Join cold discovery without blocking the actor. Subscribe once per client,
// before writing any /tan prompt, so a short-lived clone cannot escape it.
func (w *worker) prepareTans() {
	if w.tan.setup != nil || w.tanCount() == 0 {
		return
	}
	s := w.btwScope()
	catalog := s.client.CommandCatalog()
	lookup := catalog.State == omp.CatalogUnknown
	if !lookup && (!catalog.HasBuiltinCommand("tan") || !tanCatalogCurrent(s)) {
		w.rejectPendingTans()
		return
	}
	if !lookup && w.tan.subscribed == s.client {
		// Only this stage is serial. The local number selects the next
		// submission, never the owner of an anonymous native refusal.
		if r := w.tan.naming; r != nil {
			if r.unconfirmed {
				// An uncertain dispatch can still produce a late refusal.
				w.rejectPendingTans()
			}
			return
		}
		for w.ctx.Err() == nil {
			var next *tanJob
			for _, r := range w.tan.jobs {
				if r.cancel == nil && (next == nil || r.number < next.number) {
					next = r
				}
			}
			if next == nil {
				return
			}
			w.submitTan(next)
			if w.tan.naming != nil {
				return
			}
		}
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	setup := &tanSetup{s, cancel, lookup}
	w.tan.setup = setup
	w.tanCall(func() tanResult {
		defer cancel()
		if lookup {
			_, err := s.client.RefreshCommandCatalog(ctx)
			return tanResult{setup: setup, err: err}
		}
		data, err := s.client.Call(ctx, "set_subagent_subscription", map[string]any{"level": "progress"})
		return tanResult{setup: setup, ack: data, err: err}
	})
}

func (w *worker) tanCall(call func() tanResult) {
	results := w.tan.results
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		result := call()
		select {
		case results <- result:
		case <-w.ctx.Done():
		}
	}()
}

func (w *worker) rejectPendingTans() {
	for _, r := range w.tan.jobs {
		if r.cancel == nil {
			w.withdrawTan(r)
			w.say(w.tr(i18n.Tan.Unavailable))
		}
	}
}

func (w *worker) withdrawTan(r *tanJob) {
	delete(w.tan.jobs, r.inbox)
	cancelled := w.mark(r.inbox, store.InboxCancelled)
	if cancelled {
		w.releaseFinalAction(r.action)
	}
}

func (w *worker) submitTan(r *tanJob) {
	defer w.withFinalAction(r.action)()
	if !w.consumeFinalAction() {
		delete(w.tan.jobs, r.inbox)
		return
	}
	if err := w.b.db.Submit(r.inbox, r.replyTo); err != nil {
		w.b.fail(err)
		w.cancel()
		return
	}
	w.tan.naming = r
	r.started = time.Now()
	ctx, cancel := context.WithTimeout(w.ctx, 30*time.Second)
	r.cancel = cancel
	client := r.scope.client
	w.tanCall(func() tanResult {
		defer cancel()
		data, _, err := client.CallGuarded(ctx, client.ReserveRequestID(), "prompt", map[string]any{"message": "/tan " + r.work}, func() error {
			c := client.CommandCatalog()
			if c.Epoch != r.scope.epoch || c.SessionID != r.scope.session || !c.HasBuiltinCommand("tan") {
				return errControlWithdrawn
			}
			r.firstEvent.Store(client.QueuedEventSequence() + 1)
			return nil
		})
		return tanResult{job: r, ack: data, err: err}
	})
}

func (w *worker) tanFinished(result tanResult) {
	w.checkTanScope()
	if setup := result.setup; setup != nil {
		if setup != w.tan.setup {
			return
		}
		w.tan.setup = nil
		if !setup.lookup {
			var sub struct{ Level string }
			if result.err != nil || json.Unmarshal(result.ack, &sub) != nil || sub.Level != "progress" {
				w.rejectPendingTans()
				return
			}
			w.tan.subscribed = setup.scope.client
		} else if setup.scope.client.CommandCatalog().State == omp.CatalogUnknown {
			w.rejectPendingTans()
			return
		}
		w.prepareTans()
		return
	}
	r := result.job
	if w.tan.jobs[r.inbox] != r {
		if p := result.preview; p != nil && p.err == nil {
			w.queueKeyboardCleanup(p.id)
			w.cleanupCompletedProgress(r.inbox)
		}
		return
	}
	if p := result.preview; p != nil {
		r.previewBusy = false
		r.suppressed = p.err != nil
		r.previewID = p.id
		if r.ended != "" {
			w.queueKeyboardCleanup(p.id)
		}
		return
	}
	if result.cancelReply {
		r.cancelling = false
		if result.cancelled {
			w.endTan(r, tanStopped())
		} else if result.beforeStart && r.ended == "" {
			// The transcript dispatch can precede registry admission. A
			// negative reply then proves no cancellation was performed.
			if r.live {
				w.cancelTan(r)
			}
		} else if r.ended == "" {
			r.stopping = false
			w.say(w.tanHeader(r, i18n.Tan.StopFailed, time.Now()))
		}
		return
	}
	// A prompt ACK cannot revoke an observed assignment. After a possible
	// write, keep the same inbox and Stop intent for late dispatch evidence.
	r.accepted = result.err == nil && localControlAck(result.ack)
	if r.accepted || r.agent != "" {
		return
	}
	if r.firstEvent.Load() == 0 || errors.Is(result.err, errControlWithdrawn) || errors.Is(result.err, omp.ErrRequestTooLarge) || omp.ClassifyError(result.err) == "rejected" {
		w.endTan(r, tanOutcome{store.InboxCancelled, i18n.Tan.Failed, w.tr(i18n.Tan.Unavailable)})
		w.tanDispatched(r)
	}
}

func (w *worker) tanDispatched(r *tanJob) {
	if w.tan.naming == r {
		w.tan.naming = nil
		w.prepareTans()
	}
}

func (w *worker) stopTans() {
	w.checkTanScope()
	if w.tan.setup != nil {
		w.tan.setup.cancel()
		w.tan.setup = nil
	}
	for _, r := range w.tan.jobs {
		if r.cancel == nil {
			w.withdrawTan(r)
		} else {
			w.cancelTan(r)
		}
	}
}

func (w *worker) cancelTan(r *tanJob) {
	r.stopping = true
	if r.agent == "" || r.cancelling || r.ended != "" {
		return
	}
	r.cancelling = true
	client, id, live := r.scope.client, r.agent, r.live
	w.tanCall(func() tanResult {
		ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
		defer cancel()
		data, _, err := client.CallGuarded(ctx, client.ReserveRequestID(), "cancel_subagent", map[string]any{"subagentId": id}, func() error {
			if !tanCatalogCurrent(r.scope) {
				return errControlWithdrawn
			}
			return nil
		})
		var ack struct{ Cancelled *bool }
		known := err == nil && json.Unmarshal(data, &ack) == nil && ack.Cancelled != nil
		return tanResult{job: r, cancelReply: true, cancelled: known && *ack.Cancelled, beforeStart: !live && known && !*ack.Cancelled}
	})
}

func (w *worker) resetTan() {
	if w.tan.setup != nil {
		w.tan.setup.cancel()
	}
	for _, r := range w.tan.jobs {
		if r.cancel == nil {
			w.withdrawTan(r)
		} else {
			w.endTan(r, tanUncertain())
		}
	}
	// Keep the channel reachable for late Telegram receipts, never for matching
	// native work on a replacement client.
	w.tan.setup = nil
	w.tan.subscribed = nil
	w.tan.naming = nil
	clear(w.tan.seen)
}
