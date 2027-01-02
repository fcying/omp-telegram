package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

func planReviewInvocation(text, bot string) bool {
	if !strings.HasPrefix(text, "/plan") {
		return false
	}
	name, _, foreign := parseSlashInvocation(text, bot)
	return !foreign && (name == "/plan_review" || name == "/plan-review")
}

// Both spellings are reserved, including during asynchronous discovery. In
// particular a file called plan_review cannot claim the Telegram shortcut.
func (w *worker) rejectUnavailableReview(catalog omp.CommandCatalog, text string, id int64) bool {
	if !planReviewInvocation(text, w.b.bot.Username) {
		return false
	}
	if w.sessionID != "" && catalog.SessionID == w.sessionID && catalog.HasBuiltinCommand("plan-review") &&
		(!strings.HasPrefix(text, "/plan_review") || !catalog.HasCommand("plan_review")) {
		return false
	}
	if w.rejectQueuedCommand(id) || w.mark(id, store.InboxCancelled) {
		w.say(w.tr(i18n.PlanReview.Unavailable))
	}
	return true
}

var errPlanReviewUnavailable = errors.New("native plan review unavailable before submission")

// RPC runs the review in the background. The local command and the later
// synthetic execution prompt are distinct; only the latter owns a turn.
// The writer reads only the immutable scope fields and publishes firstEvent.
type planReview struct {
	session        string
	epoch          uint64
	alias          bool
	firstEvent     *atomic.Uint64
	dialog         string
	decision       string
	approvedAfter  uint64
	approvedPlan   *planApproval
	prefixMessages int
	prefixAnswer   string
	waitSince      time.Time
	waitNotified   bool
	started        bool
	closed         bool
	failure        string
}

func (w *worker) beginPlanReviewRoot(p *pendingSubmission) *planReview {
	if p.q.kind != queuedNativeCommand || p.q.nativeName != "plan-review" {
		return nil
	}
	w.planReview = &planReview{session: p.q.nativeSession, epoch: w.rootEpoch, alias: p.q.commandAlias != "", firstEvent: &p.firstEvent}
	return w.planReview
}

func (r *planReview) available(client *omp.Client) bool {
	catalog := client.CommandCatalog()
	return catalog.SessionID == r.session && catalog.Epoch == r.epoch && catalog.HasBuiltinCommand("plan-review") &&
		(!r.alias || !catalog.HasCommand("plan_review"))
}

func (w *worker) planReviewSubmitted(p *pendingSubmission, result operationResult) bool {
	if result.err != nil {
		// A busy review must not turn into a review of some later plan.
		var rejection *omp.CommandRejection
		if p.uiObserved || !errors.Is(result.err, errPlanReviewUnavailable) && !errors.As(result.err, &rejection) {
			return false // The ordinary submission path retires uncertain work.
		}
		notice := i18n.PlanReview.Unavailable
		if omp.IsBusyRejection(result.err) {
			notice = i18n.PlanReview.Busy
		}
		if w.finishCancelled(w.tr(notice)) {
			for _, raw := range p.held {
				w.event(raw)
			}
		}
		return true
	}
	w.touchBinding()
	w.drainPromptEvents(p, result.events)
	w.settlePlanReview()
	return true
}

// Refine and dismissal produce no agent_end. Wait for both the response
// write (or native withdrawal) and command acceptance, in either order.
func (w *worker) settlePlanReview() {
	r := w.planReview
	if r == nil || !r.closed || w.pendingSubmission != nil || w.controlOp == controlAbort {
		return
	}
	if r.failure != "" {
		w.finishUncertain(r.failure)
	} else if r.decision == planRefine {
		w.finishLocalCommandSubmission()
	} else {
		w.finishCancelled("")
	}
}

// The background builtin can exit with only uncorrelated command_output,
// before showing a dialog or after approval. Neither the user's reading
// time nor a run ahead of the approved follow-up consumes this grace period.
const planReviewGrace = 10 * time.Second

func (w *worker) waitingForPlanReview(r *planReview) bool {
	return w.planReview == r && !r.started && !r.closed && w.pendingSubmission == nil &&
		(r.dialog == "" || r.decision == planApprove) && w.ask == nil && w.askSending == 0 &&
		!w.externalTurn && !w.compacting && !w.pause.blocked() && w.controlOp != controlAbort
}

func (w *worker) planReviewTick(now time.Time) {
	r := w.planReview
	if r == nil || r.started || r.waitNotified {
		return
	}
	if !w.waitingForPlanReview(r) {
		r.waitSince = time.Time{}
		return
	}
	if r.waitSince.IsZero() {
		r.waitSince = now
		return
	}
	client := w.client
	if now.Sub(r.waitSince) < planReviewGrace || client == nil || w.rpcOperationActive || len(w.rpcOperations) != 0 || client.BufferedOutput() {
		return
	}
	w.startOrderedOperation("plan_review_state", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		ctx, cancel := context.WithTimeout(ctx, idleProbeTimeout)
		defer cancel()
		return client.CallWithEventBoundary(ctx, "get_state", nil)
	}, w.active, "", r.waitSince)
}

func (w *worker) planReviewStateFinished(result operationResult) {
	// Generation, client, root and turn are fenced by operationFinished.
	// Drain the wire prefix before deciding that the dialog or run is missing.
	r := w.planReview
	if r == nil || result.cancelled {
		return
	}
	current := w.consumeRPCPrefix(w.client, result.events)
	if !current || !w.waitingForPlanReview(r) || !r.waitSince.Equal(result.meta.(time.Time)) || w.client.BufferedOutput() {
		return
	}
	r.waitSince = time.Time{}
	var state struct {
		runtimeActivity
		SessionID string
		Paused    bool
	}
	err := json.Unmarshal(result.data, &state)
	if result.err == nil && err == nil && state.SessionID == r.session {
		// Pending async work alone may be a detached Tan, not this review.
		if state.Paused || state.Streaming != nil && *state.Streaming || state.Compacting != nil && *state.Compacting || state.Queued != nil && *state.Queued > 0 {
			return
		}
	}
	// get_state does not fence the background builtin. Even an idle session
	// may still be restoring tools before submitting the approved directive.
	r.waitNotified = true
	w.say(w.tr(i18n.PlanReview.Unconfirmed))
}

// Only these uncorrelated command outputs identify a refused review. Other
// native output (including a late report from another command) is standalone.
func planReviewRefusal(text string) bool {
	text = strings.TrimSpace(text)
	switch text {
	case "Plan mode is not active.", "A plan review is already open.", "Plan review is not available in this mode.",
		"The agent is working. Wait for it to finish, or stop it, before reviewing the plan.":
		return true
	}
	return strings.HasPrefix(text, "No plan to review yet.")
}

// OMP 19.9.2 gives the synthetic follow-up no RPC request ID. Immediate
// execution is a synthetic developer message; queued execution can be an
// agent-attributed user message. User-authored copies are not evidence.
func (r *planReview) executionPrompt(raw json.RawMessage) bool {
	var m struct {
		Role, Attribution   string
		Synthetic, Steering bool
		Content             []struct{ Type, Text string }
	}
	err := json.Unmarshal(raw, &m)
	if err != nil || m.Attribution != "agent" || m.Steering || len(m.Content) != 1 || m.Content[0].Type != "text" {
		return false
	}
	if m.Role != "user" && !(m.Role == "developer" && m.Synthetic) {
		return false
	}
	return r.approvedPlan.matchesExecution(m.Content[0].Text)
}

// Return the event's effective pre-ACK classification and whether it was
// consumed. Never relax the foreign UI fence for another task or dialog.
func (w *worker) planReviewEvent(e rpcEvent, raw []byte, beforeAck bool) (bool, bool) {
	r := w.planReview
	first := r.firstEvent.Load()
	if first == 0 || w.rpcEventsConsumed < first {
		return beforeAck, false
	}
	if !w.goalSessionCurrent(r.session, r.epoch) {
		w.retireTaskRuntime(w.tr(i18n.Msg.AskUnconfirmed))
		return beforeAck, true
	}
	if e.Type == "prompt_result" && (e.ID == "" || e.ID == w.rootRequestID) {
		if !r.started && w.rootDropped(e) {
			r.closed = true
			if e.Status == "error" {
				r.failure = w.tr(i18n.Msg.NativeCommandFailedBeforeProducingConfirmedResultTaskOutcome)
			}
			w.settlePlanReview()
		}
		return beforeAck, true
	}
	if r.started {
		// Some hosts finish the synthetic turn before releasing the local
		// ACK. Keep its messages, but never admit another pre-ACK approval.
		if beforeAck && w.rejectForeignPlan(e) {
			return beforeAck, true
		}
		return false, false
	}
	if e.Type == "command_output" && r.dialog == "" && planReviewRefusal(e.Text) {
		r.closed = true
		w.settlePlanReview()
		return beforeAck, false
	}
	if e.Type == "extension_ui_request" {
		if e.Method == "cancel" && r.dialog != "" && e.TargetID == r.dialog {
			w.ui(e)
			r.closed = true
			w.settlePlanReview()
			return beforeAck, true
		}
		if goalInteractiveUI(e.Method) {
			// A local review can own precisely one plan select, never an
			// unrelated dialog, a replayed ID, or an external tool's approval.
			_, seen := w.uiSeen[e.ID]
			if !isPlanApproval(e) || seen || e.ID == "" || w.externalTurn || w.uiStopped || r.closed || r.dialog != "" {
				w.cancelForeignUI(e)
				return beforeAck, true
			}
			r.dialog = e.ID
			r.waitSince = time.Time{}
			r.waitNotified = false
			w.ui(e)
			return beforeAck, true
		}
	}
	if !r.closed && r.decision == planApprove && w.rpcEventsConsumed > r.approvedAfter {
		switch e.Type {
		case "agent_start":
			// Another run may start first. Keep using the external-turn path
			// until the approved directive itself has entered the transcript.
			r.waitSince = time.Time{}
			r.prefixMessages = 0
			r.prefixAnswer = ""
		case "message_start":
			// message_start clears the external candidate before message_end
			// can prove the directive. Carry it only across this one message.
			r.prefixAnswer = w.externalAssistant
		case "message_update", "tool_execution_start", "agent_end":
			r.prefixAnswer = ""
		case "message_end":
			if w.externalTurn && w.rpcLastAgentStart > r.approvedAfter && r.executionPrompt(e.Message) {
				r.started = true
				answer := w.externalAssistant
				if answer == "" {
					answer = r.prefixAnswer
				}
				w.deliverExternalAnswer(answer)
				r.prefixAnswer = ""
				w.externalTurn, w.externalAssistant = false, ""
				w.beginOwnedAgentTurn()
				// agent_end can repeat the entire run, including messages
				// before a queued follow-up. Never replay that prefix.
				w.assistantDelivery.messages = r.prefixMessages
				return false, false
			}
			r.prefixAnswer = ""
			r.prefixMessages++
		case "command_output":
			if strings.TrimSpace(e.Text) == "The plan was approved, but stopped before its work started." {
				r.closed = true
				w.settlePlanReview()
			}
		case "notice":
			var notice struct{ Source, Level string }
			if json.Unmarshal(raw, &notice) == nil && notice.Source == "plan" && notice.Level == "error" {
				// OMP resets its reference so a later prompt can carry the plan.
				w.clearQueue()
				r.closed = true
				r.failure = w.tr(i18n.PlanReview.ExecutionFailed)
				w.settlePlanReview()
				return beforeAck, true
			}
		}
	}
	if e.Type == "command_output" && !w.externalTurn && (r.dialog == "" || r.decision == planApprove) {
		// The builtin also uses this channel for arbitrary exceptions. Do
		// not classify the review by their text or publish raw diagnostics.
		w.nativeCommandOutput(terminalFailureDetail(e.Text))
		return beforeAck, true
	}
	// A turn starting before approval closes the native dialog; it is not
	// the execution turn, even if it started after the local command ACK.
	if e.Type == "agent_start" && r.dialog != "" && w.ask != nil && w.ask.id == r.dialog {
		w.endAsk(false)
		r.closed = true
		w.settlePlanReview()
	}
	return true, false
}
