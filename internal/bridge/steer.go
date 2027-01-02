package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

const goalSteerReceiptGrace = time.Second

type steerRequest struct {
	inboxID, rootID, generation int64
	turn, clientID, admission   uint64
}

type deferredSteer struct {
	input   incoming
	prompt  string
	text    string
	owner   steerRequest
	retry   bool
	epoch   uint64
	session string
}

type steerFence struct {
	active, settled, terminalSeen bool
	goal                          *goalRoot
	run                           *nativeRun
	revision, admission           uint64
	terminal                      terminalResult
	notice                        string
	probeCancel                   context.CancelFunc
	probeResults                  chan steerProbeResult
	nextProbe                     time.Time
	receiptDeadline               time.Time
}

type steerProbeResult struct {
	client                  *omp.Client
	generation, rootID      int64
	turn, revision          uint64
	settled                 bool
	goalSession, goalStatus string
	goalSupported           bool
	goalCompleted           bool
	loopDisabled            bool
	err                     error
}

func (w *worker) pendingInputFull() bool {
	waiting := len(w.queue)
	if waiting != 0 && w.queue[0].busyRetries != 0 {
		// The retry keeps the active root's slot. It stays at the head so
		// /queue can still cancel it, even after the idle probe succeeds.
		waiting--
	}
	// Count only local Tan reservations. Submitted jobs have their own
	// native concurrency limit and must not consume waiting capacity.
	for _, r := range w.tan.jobs {
		if r.cancel == nil {
			waiting++
		}
	}
	return waiting+len(w.steers)+len(w.deferredSteers) >= w.b.cfg.QueueCapacity
}

func (w *worker) canSteer() bool {
	// Guidance must not overtake an earlier, queued Plan mode change.
	for i := range w.queue {
		if w.queuePlanChoice(w.queue[i]) != "" {
			return false
		}
	}
	goal := w.steerFence.goal
	return !w.loopRunning() && w.controlOp != controlAbort && w.taskActive() && w.activeInputKind != queuedNativeCommand &&
		w.runtime == runtimeConnected && w.client != nil &&
		(goal == nil || goal.started && !w.steerFence.goalSteeringClosed())
}

func (f *steerFence) goalSteeringClosed() bool {
	return f.goal != nil && (f.goal.completedAt != 0 || f.goal.runEnded || f.goal.pausing || f.goal.steeringClosed || !f.receiptDeadline.IsZero())
}

func (w *worker) routePrompt(in incoming, text string) {
	w.requeueClosedGoalSteers()
	// A call already in flight may finish the root during a pause. Keep new
	// messages in the ordinary queue rather than tying them to that root.
	if !w.pause.blocked() && w.canSteer() {
		w.steer(in, text)
		return
	}
	w.enqueuePrompt(in, text)
}

func (w *worker) steer(in incoming, text string) {
	client := w.client
	if w.rejectUnsupportedSlash(client.CommandCatalog(), text, in.id) {
		return
	}
	if w.pendingInputFull() {
		w.say(w.tr(i18n.Msg.Queue.Full))
		w.mark(in.id, "cancelled")
		return
	}
	prompt := preparePromptText(in.msg, text)
	// Leave room for streamingBehavior on the already conservative prompt frame budget.
	if _, fits := promptInlineCount(prompt, nil, client.FrameLimit()-len(`,"streamingBehavior":"steer"`)); !fits {
		w.say(w.tr(i18n.Msg.PromptExceedsOmpRPCFrameLimitNoTaskSubmitted))
		w.mark(in.id, "failed")
		return
	}
	if w.steeringBlocked() || len(w.deferredSteers) != 0 {
		catalog := client.CommandCatalog()
		w.deferredSteers = append(w.deferredSteers, deferredSteer{
			input: in, prompt: prompt, text: text, epoch: catalog.Epoch, session: w.sessionID,
			owner: steerRequest{rootID: w.active, generation: w.binding.Generation, turn: w.turn, clientID: client.ID()},
		})
		return
	}
	w.submitSteer(in, prompt)
}

func (w *worker) submitSteer(in incoming, prompt string) {
	if managedCommand(prompt, w.b.bot.Username) {
		w.mark(in.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.ManagedDirect))
		return
	}
	client := w.client
	id := client.ReserveRequestID()
	if err := w.b.db.Submit(in.id, in.msg.MessageID); err != nil {
		w.b.fail(err)
		w.cancel()
		return
	}
	w.supersedePreview(in.msg.MessageID)
	w.steerFence.active = true
	w.steerFence.settled = false
	w.steerFence.revision++
	w.steerFence.admission++
	w.cancelSteerProbe()
	w.steerFence.receiptDeadline = time.Time{}
	if w.steers == nil {
		w.steers = make(map[string]steerRequest)
	}
	request := steerRequest{inboxID: in.id, rootID: w.active, generation: w.binding.Generation, turn: w.turn, clientID: client.ID(), admission: w.steerFence.admission}
	w.steers[id] = request
	w.log.LogAttrs(context.Background(), slog.LevelInfo, "steer submitted", slog.String("event", "steer_submit"), slog.Int64("inbox_id", in.id), slog.Int64("root_inbox_id", w.active), slog.Bool("request_id_valid", true), slog.Int64("generation", w.binding.Generation), slog.Uint64("turn", w.turn), slog.Uint64("client_id", client.ID()))
	w.startOperation("steer", client, func(ctx context.Context) (json.RawMessage, error) {
		return client.CallWithID(ctx, id, "prompt", map[string]any{"message": prompt, "streamingBehavior": "steer"})
	}, w.active, "", id)
}

func (w *worker) steeringBlocked() bool {
	// Reader-ahead events must reach the worker before guidance can cross the
	// native Ask or terminal boundary, even when input is handled first.
	return w.pause.blocked() || w.askBlocksSteering() || w.rpcOperationActive || len(w.rpcOperations) != 0 || w.controlOp == controlAbort || w.client.BufferedOutput()
}

func (w *worker) askBlocksSteering() bool {
	if w.ask != nil || w.askSending != 0 {
		return true
	}
	// A written UI response is not proof that native Ask has removed its
	// cooperative steering listener. Wait for its tool_execution_end event.
	for _, tool := range w.progress.ActiveTools {
		if tool.Name == "ask" {
			return true
		}
	}
	return false
}

func (w *worker) requeueClosedGoalSteers() {
	if len(w.deferredSteers) == 0 || !w.steerFence.goalSteeringClosed() {
		return
	}
	for _, request := range w.deferredSteers {
		if !w.currentSteer(request.owner) {
			w.mark(request.input.id, store.InboxCancelled)
			continue
		}
		in := request.input
		// The inbox ID orders admission across both queues, including explicit
		// follow-ups queued while this text was waiting to steer. It is still
		// pending, so do not check capacity again or format the reply twice.
		at := len(w.queue)
		for i, q := range w.queue {
			if q.id > in.id {
				at = i
				break
			}
		}
		w.queue = slices.Insert(w.queue, at, queued{
			id: in.id, user: in.msg.From.ID, replyTo: in.msg.MessageID,
			text: request.prompt, displayText: request.text,
		})
	}
	w.deferredSteers = nil
}

// Only a busy retry of the very same inbox can advance guidance to a new
// turn. The normal dispatch check still fences the client, session and epoch.
func (w *worker) prepareTaskSteers(q queued) {
	if q.busyRetries == 0 {
		w.cancelDeferredSteers()
		return
	}
	for i := range w.deferredSteers {
		r := &w.deferredSteers[i]
		if r.retry && r.owner.rootID == q.id && r.owner.turn == w.turn {
			r.owner.turn++
		}
	}
}

func (w *worker) cancelDeferredSteers() {
	w.requeueClosedGoalSteers()
	notify := false
	for _, request := range w.deferredSteers {
		w.mark(request.input.id, store.InboxCancelled)
		notify = notify || request.retry
	}
	w.deferredSteers = nil
	if notify && w.ctx.Err() == nil {
		w.say(w.tr(i18n.Msg.SteeringFailedCurrentTaskMayNotIncludeInstruction))
	}
}

func (w *worker) dispatchDeferredSteers() {
	w.requeueClosedGoalSteers()
	for len(w.deferredSteers) != 0 {
		request := w.deferredSteers[0]
		if request.retry {
			// Do not dispatch, or classify an owner as stale, between attempts.
			waiting := !w.taskActive() && len(w.queue) != 0 && w.queue[0].id == request.owner.rootID
			if waiting || w.pendingSubmission != nil {
				return
			}
		}
		ownerCurrent := w.currentSteer(request.owner)
		current := ownerCurrent
		if current {
			catalog := w.client.CommandCatalog()
			current = w.sessionID == request.session && catalog.Epoch == request.epoch && catalog.SessionID == request.session
		}
		if current && w.steeringBlocked() {
			return
		}
		w.deferredSteers[0] = deferredSteer{}
		w.deferredSteers = w.deferredSteers[1:]
		if len(w.deferredSteers) == 0 {
			w.deferredSteers = nil
		}
		if !current {
			w.mark(request.input.id, store.InboxCancelled)
			if request.retry {
				w.say(w.tr(i18n.Msg.SteeringFailedCurrentTaskMayNotIncludeInstruction))
			}
			if w.research.root && ownerCurrent {
				// The owner survived, but its native session/epoch did not. No
				// steer callback will wake settlement after this cancellation,
				// and a replacement session cannot confirm the old root.
				w.retireResearch(w.tr(i18n.Msg.AutoresearchSettlementCouldNotConfirmedTaskOutcomeUncertainWill))
				return
			}
			continue
		}
		w.submitSteer(request.input, request.prompt)
		return
	}
}

func (w *worker) currentSteer(r steerRequest) bool {
	return w.client != nil && r.rootID == w.active && r.generation == w.binding.Generation && r.turn == w.turn && r.clientID == w.client.ID()
}

func (w *worker) finishSteer(id string, state store.InboxState) bool {
	r, ok := w.steers[id]
	if !ok || !w.currentSteer(r) {
		return false
	}
	if err := w.b.db.FinishSubmitted(r.inboxID, state); err != nil {
		w.b.fail(err)
		w.cancel()
		return false
	}
	delete(w.steers, id)
	w.log.LogAttrs(context.Background(), slog.LevelInfo, "steer completed", slog.String("event", "steer_complete"), slog.String("result", string(state)), slog.Int64("inbox_id", r.inboxID), slog.Int64("root_inbox_id", r.rootID), slog.Int64("generation", r.generation), slog.Uint64("turn", r.turn), slog.Uint64("client_id", r.clientID))
	return true
}

func (w *worker) steerOperationFinished(result operationResult) {
	id, _ := result.meta.(string)
	r, ok := w.steers[id]
	if !ok || !w.currentSteer(r) || result.clientID != r.clientID {
		return
	}
	if result.err != nil {
		state := store.InboxUncertain
		if omp.ClassifyError(result.err) == "rejected" {
			state = store.InboxFailed
		}
		if !w.finishSteer(id, state) {
			return
		}
		if state == store.InboxUncertain {
			w.retireTaskRuntime(w.tr(i18n.Msg.SteeringOutcomeUncertainWillNotReplayedAutomatically))
		} else {
			w.say(w.tr(i18n.Msg.SteeringFailedCurrentTaskMayNotIncludeInstruction))
			w.maybeFinishSteeredRoot()
		}
		return
	}
	var response struct {
		AgentInvoked *bool `json:"agentInvoked"`
	}
	if json.Unmarshal(result.data, &response) == nil && response.AgentInvoked != nil && !*response.AgentInvoked {
		if w.finishSteer(id, store.InboxDone) {
			w.probeSteeredQuiescence()
			w.maybeFinishSteeredRoot()
		}
		return
	}
	if w.steerFence.goal != nil {
		// Acknowledging a steer does not resolve its ticket, but it does let
		// a settlement probe safely run after the steer has reached native.
		w.maybeFinishSteeredRoot()
	}
}

func (w *worker) steerResult(e rpcEvent) bool {
	r, ok := w.steers[e.ID]
	if !ok {
		return false
	}
	if !w.currentSteer(r) {
		return true
	}
	state := store.InboxUncertain
	switch e.Status {
	case "completed":
		state = store.InboxDone
	case "aborted":
		state = store.InboxCancelled
	case "error":
		state = store.InboxFailed
	}
	if !w.finishSteer(e.ID, state) {
		return true
	}
	// Goal roots need a fresh native goal snapshot, even if the steer yielded settled.
	if w.steerFence.goal == nil && (r.admission == w.steerFence.admission || e.SessionSettled != nil && !*e.SessionSettled) {
		w.steerFence.settled = e.SessionSettled != nil && *e.SessionSettled
	}
	if state == store.InboxFailed {
		w.say(w.tr(i18n.Msg.SteeringFailedCurrentTaskMayNotIncludeInstruction))
	} else if state == store.InboxUncertain {
		w.retireTaskRuntime(w.tr(i18n.Msg.SteeringOutcomeUncertainWillNotReplayedAutomatically))
		return true
	}
	w.maybeFinishSteeredRoot()
	return true
}

func (w *worker) newSteeredRun() {
	if !w.steerFence.active {
		return
	}
	w.steerFence.revision++
	w.steerFence.settled = false
	w.steerFence.terminalSeen = false
	w.steerFence.notice = ""
	if w.steerFence.goal != nil {
		w.steerFence.receiptDeadline = time.Time{}
	}
	w.cancelSteerProbe()
}

func (w *worker) deferSteeredTerminal(e rpcEvent) {
	if w.managedRun() {
		w.steerFence.revision++
		w.steerFence.settled = false
		w.steerFence.receiptDeadline = time.Time{}
		w.cancelSteerProbe()
	}
	w.steerFence.terminalSeen = true
	w.steerFence.terminal = w.terminalState(e)
	w.steerFence.notice = ""
	if w.steerFence.terminal == terminalUncertain {
		w.steerFence.notice = w.terminalFailureNotice(e)
	}
	w.maybeFinishSteeredRoot()
}

// A managed run can look idle while native is waiting for a UI response.
// Check at probe admission, result delivery and final settlement alike.
func (w *worker) managedSettlementBlocked() bool {
	return w.managedRun() && (w.controlOp == controlAbort || w.pendingNativeUI())
}

func (w *worker) maybeFinishSteeredRoot() {
	if w.research.root {
		return
	}
	fence := &w.steerFence
	w.requeueClosedGoalSteers()
	if !fence.active || !fence.terminalSeen || w.replyStatus.pending != nil || w.managedSettlementBlocked() {
		return
	}
	if fence.goal != nil && !fence.goal.accepted {
		return
	}
	if !fence.settled || len(w.steers) != 0 {
		w.probeSteeredQuiescence()
		return
	}
	if goal := fence.goal; goal != nil {
		if goal.pausing {
			return
		}
		if goal.status == "active" {
			w.pauseQuiescentGoal(goal)
			return
		}
		goal.steeringClosed = true
		w.requeueClosedGoalSteers()
		if !goal.started {
			w.finishLocalCommandSubmission()
			if goal.status == "budget-limited" {
				w.say(w.tr(i18n.Msg.GoalStoppedContinuing, goal.status))
			} else {
				w.say(w.tr(i18n.Msg.GoalNoRun))
			}
			return
		}
		status := goal.status
		if goal.dropped {
			// Native clears the goal snapshot after publishing its drop event.
			status = "dropped"
		}
		if fence.terminal == terminalDone && status != "" && status != "complete" {
			w.say(w.tr(i18n.Msg.GoalStoppedContinuing, menuText(status, 40)))
		}
	}
	switch fence.terminal {
	case terminalDone:
		if !w.hasAssistantBody() {
			w.finishUncertain(w.tr(i18n.Msg.OmpEndedWithoutConfirmedTextResultTaskOutcomeUncertain))
		} else {
			w.finishReplyWithStatus(false)
		}
	case terminalCancelled:
		w.finishCancelled(w.tr(i18n.Msg.TaskCancelledBeforeCompletion))
	case terminalUncertain:
		w.finishUncertain(fence.notice)
	}
	if w.active == 0 {
		w.clearSteerFence()
	}
}

func (w *worker) cancelSteerProbe() {
	if w.steerFence.probeCancel != nil {
		w.steerFence.probeCancel()
		w.steerFence.probeCancel = nil
	}
}

func (w *worker) clearSteerFence() {
	w.cancelSteerProbe()
	w.steerFence = steerFence{}
}

func (w *worker) probeSteeredQuiescence() {
	w.probeSteeredQuiescenceAt(time.Now())
}

func (w *worker) steeredProbeReady(now time.Time) bool {
	if w.research.root {
		return false
	}
	fence := &w.steerFence
	if !fence.active || w.client == nil || fence.settled || fence.probeCancel != nil || !fence.terminalSeen || w.replyStatus.pending != nil {
		return false
	}
	if goal := fence.goal; goal != nil && (!goal.accepted || goal.pausing) || w.managedSettlementBlocked() {
		return false
	}
	if len(w.steers) != 0 && (fence.goal == nil || w.rpcOperationActive || len(w.rpcOperations) != 0 || now.Before(fence.receiptDeadline)) {
		return false
	}
	return !now.Before(fence.nextProbe)
}

func (w *worker) probeSteeredQuiescenceAt(now time.Time) {
	if !w.steeredProbeReady(now) {
		return
	}
	fence := &w.steerFence
	if fence.probeResults == nil {
		fence.probeResults = make(chan steerProbeResult, 1)
	}
	ctx, cancel := context.WithTimeout(w.ctx, idleProbeTimeout)
	fence.probeCancel = cancel
	result := steerProbeResult{client: w.client, generation: w.binding.Generation, rootID: w.active, turn: w.turn, revision: fence.revision}
	goalProbe := fence.goal != nil
	loopProbe := w.loopRunning()
	if goalProbe {
		result.goalCompleted = fence.goal.completedAt != 0
	}
	results := fence.probeResults
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		raw, err := result.client.Call(ctx, "get_state", nil)
		result.err = err
		if err == nil {
			if loopProbe {
				idle, settled, pending := rpcIdleState(raw)
				result.settled = idle && settled && !pending
				result.loopDisabled, _ = nativeRunAllowed(raw, "loop")
			} else if goalProbe {
				idle, settled, pending := rpcIdleState(raw)
				result.settled = idle && settled && !pending
				session, goal, supported := readGoalState(raw)
				result.goalSession, result.goalSupported = session, supported
				if goal != nil {
					result.goalStatus = goal.Status
				}
			} else {
				var state struct {
					Settled *bool `json:"isSettled"`
				}
				result.settled = json.Unmarshal(raw, &state) == nil && state.Settled != nil && *state.Settled
			}
		}
		select {
		case results <- result:
		case <-w.ctx.Done():
		}
	}()
}

func (w *worker) steeredQuiescenceFinished(result steerProbeResult) {
	defer w.beginConsumerPhase("result", "steered_quiescence_finished").end()
	fence := &w.steerFence
	if w.replyStatus.pending != nil || !fence.active || w.client != result.client || w.binding.Generation != result.generation || w.turn != result.turn || w.active != result.rootID || fence.revision != result.revision {
		return
	}
	select {
	case raw, ok := <-result.client.Events():
		w.cancelSteerProbe()
		if !ok {
			w.failed()
		} else {
			w.event(raw)
		}
		return
	default:
	}
	if result.client.BufferedOutput() {
		w.cancelSteerProbe()
		return
	}
	w.cancelSteerProbe()
	if w.managedSettlementBlocked() {
		return
	}
	now := time.Now()
	if goal := fence.goal; goal != nil {
		if (goal.completedAt != 0) != result.goalCompleted {
			return
		}
		if !w.goalSessionCurrent(goal.session, goal.epoch) || result.err == nil && (!result.goalSupported || result.goalSession != goal.session) {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
			return
		}
		// A timed-out read can mean native is still busy. It cannot start
		// or satisfy the ticket receipt grace period.
		if errors.Is(result.err, context.DeadlineExceeded) {
			fence.receiptDeadline = time.Time{}
			return
		}
		if result.err != nil {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
			return
		}
		goal.status = result.goalStatus
		if !result.settled {
			fence.receiptDeadline = time.Time{}
		} else if len(w.steers) != 0 {
			if !fence.goalSteerReceiptsExpired(now) {
				w.requeueClosedGoalSteers()
				return
			}
			// Retire the source of any late tickets before dispatching another
			// root. Native idle and a completed goal can still confirm the
			// answer independently of the missing guidance receipts.
			keepAnswer := goal.started && (goal.completedAt != 0 || goal.status == "complete") &&
				fence.terminal == terminalDone && w.hasAssistantBody()
			w.retireSteeredRuntime(w.tr(i18n.Msg.SteeringOutcomeUncertainWillNotReplayedAutomatically), keepAnswer)
			return
		}
	}
	if result.err != nil {
		w.retireTaskRuntime(w.tr(i18n.Msg.SteeringStateCouldNotConfirmedTaskOutcomeUncertainWill))
		return
	}
	if w.loopRunning() {
		if !result.settled {
			fence.nextProbe = now.Add(time.Second)
			return
		}
		// Even a settled but paused loop would capture the next queued input.
		if !result.loopDisabled || !w.goalSessionCurrent(fence.run.session, fence.run.epoch) {
			w.retireTaskRuntime(w.tr(i18n.Msg.NativeRunFailed))
			return
		}
	}
	if result.settled {
		fence.settled = true
		w.maybeFinishSteeredRoot()
	} else if fence.goal == nil {
		fence.nextProbe = now.Add(stuckTaskQuietPeriod)
	}
}

// Advance the grace period only on a fresh, valid native idle snapshot. The
// next probe cannot start before the deadline while receipts are outstanding.
func (f *steerFence) goalSteerReceiptsExpired(now time.Time) bool {
	if f.receiptDeadline.IsZero() {
		f.receiptDeadline = now.Add(goalSteerReceiptGrace)
	}
	return !now.Before(f.receiptDeadline)
}

func (w *worker) settleOutstandingSteers() bool {
	for id, r := range w.steers {
		if err := w.b.db.FinishSubmitted(r.inboxID, store.InboxUncertain); err != nil {
			w.b.fail(err)
			w.cancel()
			return false
		}
		delete(w.steers, id)
		w.log.LogAttrs(context.Background(), slog.LevelInfo, "steer completed", slog.String("event", "steer_complete"), slog.String("result", "uncertain"), slog.Int64("inbox_id", r.inboxID), slog.Int64("root_inbox_id", r.rootID), slog.Int64("generation", r.generation), slog.Uint64("turn", r.turn), slog.Uint64("client_id", r.clientID))
	}
	return true
}

func (w *worker) stopSteeredRoot() {
	w.retireTaskRuntime(w.tr(i18n.Msg.SteeringInterruptedTaskOutcomeUncertainWillNotReplayedAutomatically))
}

func (w *worker) retireTaskRuntime(notice string) {
	w.retireSteeredRuntime(notice, false)
}

func (w *worker) retireSteeredRuntime(notice string, keepGoalAnswer bool) {
	if w.research.root {
		w.retireResearch(notice)
		return
	}
	w.releaseRuntimeWithReason(true, "failure")
	w.endControlOperation()
	w.completeSessionOperation()
	if w.ctx.Err() != nil || !w.settleOutstandingSteers() {
		return
	}
	if w.taskActive() {
		if keepGoalAnswer {
			w.finishReplyWithStatus(false)
			w.say(notice)
			return
		}
		if !w.finishUncertain(notice) {
			return
		}
	} else {
		w.cancelHostRequests()
		w.clearTaskConfirmations()
		w.say(notice)
	}
	w.clearSteerFence()
}

func (w *worker) steeredTick(now time.Time) {
	// Yielded goals and loops may get no further events. Let the dedicated
	// probe's nextProbe deadline govern retries, not the watchdog's quiet period.
	if !w.managedRun() && (w.lastActivity.IsZero() || now.Sub(w.lastActivity) < stuckTaskQuietPeriod) {
		return
	}
	w.probeSteeredQuiescenceAt(now)
}
