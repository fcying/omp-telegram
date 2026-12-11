package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

type goalRoot struct {
	session, op, objective, id   string
	epoch                        uint64
	activated, accepted, started bool
	foreignRun                   bool
	completedAt                  uint64
	dropped                      bool
	pausing, steeringClosed      bool
	runEnded                     bool
	stopCutoff                   *omp.EventCutoff
	stopDeadline                 time.Time
	status                       string
}

type goalCommand struct {
	input                  incoming
	session, op, text      string
	epoch, catalogRevision uint64
	cancel                 context.CancelFunc
	dropID                 string
	dropEvent              uint64
	dropping               bool
}

type nativeGoal struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Objective string `json:"objective"`
}

func readGoalState(raw json.RawMessage) (session string, goal *nativeGoal, supported bool) {
	var state struct {
		Session string          `json:"sessionId"`
		Goal    json.RawMessage `json:"goal"`
	}
	if json.Unmarshal(raw, &state) != nil || len(state.Goal) == 0 {
		return "", nil, false
	}
	var mode *struct {
		Goal *nativeGoal `json:"goal"`
	}
	if json.Unmarshal(state.Goal, &mode) != nil {
		return "", nil, false
	}
	if mode != nil {
		return state.Session, mode.Goal, mode.Goal != nil && mode.Goal.Status != ""
	}
	return state.Session, nil, true
}

func goalOperation(arg string) string {
	switch strings.ToLower(arg) {
	case "", "status":
		return "get"
	case "off", "drop":
		return "drop"
	case "resume":
		return "resume"
	default:
		return "create"
	}
}

var errGoalResearchEnabled = errors.New("autoresearch enabled during goal preflight")
var errGoalScopeChanged = errors.New("native goal session changed before submission")
var errGoalPauseStale = errors.New("native goal settlement changed before pause")

func (w *worker) pendingNativeUI() bool {
	if w.ask != nil || w.askSending != 0 {
		return true
	}
	for _, c := range w.confirms {
		if c.action == "ui" {
			return true
		}
	}
	return false
}

func (w *worker) invalidateGoalSettlementForUI() {
	if w.steerFence.goal == nil || !w.pendingNativeUI() {
		return
	}
	if request := w.replyStatus.pending; request != nil {
		request.cancel()
		w.replyStatus.pending = nil
	}
	w.steerFence.revision++
	w.steerFence.settled = false
	w.steerFence.nextProbe = time.Time{}
	w.steerFence.receiptDeadline = time.Time{}
	w.cancelSteerProbe()
}

func (w *worker) goalMutationBlocked() bool {
	return w.sessionControlBusy() || w.taskActive() || w.steerFence.active || len(w.queue) != 0 ||
		w.research.disablePending || w.pendingNativeUI()
}

func (w *worker) handleGoalCommand(in incoming, arg string) {
	op := goalOperation(arg)
	blocked := w.controlInProgress() || w.sessionOperationActive()
	if op != "get" {
		blocked = blocked || w.goalMutationBlocked()
	}
	if blocked {
		w.mark(in.id, store.InboxCancelled)
		if op == "get" {
			w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
			return
		}
		w.say(w.tr(i18n.Msg.GoalIdleRequired))
		return
	}
	client, err := w.ensureRuntime()
	if err != nil {
		w.mark(in.id, store.InboxCancelled)
		w.say(w.errorText(err))
		return
	}
	queryCtx, cancel := context.WithCancel(w.ctx)
	c := &goalCommand{input: in, session: w.sessionID, op: op, text: arg, epoch: client.CommandCatalog().Epoch, cancel: cancel}
	w.goalCommand = c
	w.startOrderedOperation("goal_state", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		if err := queryCtx.Err(); err != nil {
			return nil, 0, err
		}
		if op != "get" {
			if client.CommandCatalog().State == omp.CatalogUnknown {
				if _, err := client.RefreshCommandCatalog(queryCtx); err != nil && client.CommandCatalog().State == omp.CatalogUnknown {
					return nil, 0, err
				}
			}
			catalog := client.CommandCatalog()
			c.catalogRevision = catalog.Revision
			if catalog.HasExtensionCommand("autoresearch") && catalog.HasExecutableCommand("autoresearch") {
				modeCtx, modeCancel := context.WithTimeout(queryCtx, 5*time.Second)
				defer modeCancel()
				enabled, err := client.AutoresearchMode(modeCtx)
				if err != nil {
					return nil, 0, err
				}
				if enabled {
					return nil, 0, errGoalResearchEnabled
				}
			}
		}
		return client.CallWithEventBoundary(queryCtx, "get_state", nil)
	}, 0, "", c)
}

// Pending status and admission requests have not changed native state.
func (w *worker) cancelGoalCommand() {
	c := w.goalCommand
	if c == nil {
		return
	}
	w.goalCommand = nil
	c.cancel()
	state := store.InboxCancelled
	if c.dropping {
		state = store.InboxUncertain
	}
	w.mark(c.input.id, state)
}

func (w *worker) goalCommandFinished(result operationResult) {
	c, _ := result.meta.(*goalCommand)
	if c == nil || w.goalCommand != c {
		return
	}
	client := w.client
	if client != nil && client.ID() == result.clientID && result.err == nil && !result.cancelled {
		if !w.consumeRPCPrefix(client, result.events) {
			if w.goalCommand == c {
				w.cancelGoalCommand()
			}
			return
		}
		if w.goalCommand != c {
			return
		}
	}
	w.goalCommand = nil
	if c.dropping && errors.Is(result.err, errGoalScopeChanged) {
		w.mark(c.input.id, store.InboxCancelled)
		w.releaseRuntimeWithReason(true, "failure")
		w.say(w.tr(i18n.Msg.GoalScopeChanged))
		return
	}
	if client == nil || client.ID() != result.clientID || w.binding.Generation != result.generation || !w.goalSessionCurrent(c.session, c.epoch) {
		if c.dropping {
			w.mark(c.input.id, store.InboxUncertain)
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		} else {
			w.mark(c.input.id, store.InboxCancelled)
		}
		return
	}
	if c.dropping {
		var ack struct {
			Goal json.RawMessage `json:"goal"`
		}
		switch {
		case errors.Is(result.err, omp.ErrRequestTooLarge):
			w.mark(c.input.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.PromptExceedsOmpRPCFrameLimitNoTaskSubmitted))
		case result.err != nil || result.cancelled || c.dropEvent == 0 || c.dropEvent > result.events || json.Unmarshal(result.data, &ack) != nil || string(ack.Goal) != "null":
			w.mark(c.input.id, store.InboxUncertain)
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		default:
			w.mark(c.input.id, store.InboxDone)
			w.touchBinding()
			w.say(w.tr(i18n.Msg.GoalDropped))
		}
		return
	}
	if errors.Is(result.err, errGoalResearchEnabled) {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalIdleRequired))
		return
	}
	session, goal, supported := readGoalState(result.data)
	if result.err != nil || result.cancelled || !supported || session != c.session {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalUnavailable))
		return
	}
	if c.op == "get" {
		if !w.consumeFinalAction() {
			return
		}
		if w.mark(c.input.id, store.InboxDone) {
			if goal == nil {
				w.say(w.tr(i18n.Msg.GoalNone))
			} else {
				w.say(w.tr(i18n.Msg.GoalStatus, menuText(goal.Status, 40), menuText(goal.Objective, 700)))
			}
		}
		return
	}
	idle, settled, pending := rpcIdleState(result.data)
	if !idle || !settled || pending || w.goalMutationBlocked() || w.rpcLastAgentStart > result.events ||
		client.CommandCatalog().Revision != c.catalogRevision {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalIdleRequired))
		return
	}
	if c.op == "drop" {
		if goal == nil {
			w.mark(c.input.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.GoalNone))
			return
		}
		if !w.consumeFinalAction() {
			return
		}
		if !w.mark(c.input.id, store.InboxSubmitted) {
			return
		}
		c.dropping, c.dropID = true, goal.ID
		w.goalCommand = c
		w.startOrderedOperation("goal_drop", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
			return callGoalInScope(ctx, client, c.session, c.epoch, map[string]any{"op": "drop"})
		}, 0, "", c)
		return
	}
	if c.op == "resume" && (goal == nil || goal.Status != "paused") {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalNotPaused))
		return
	}
	if c.op == "create" && goal != nil && goal.Status != "complete" && goal.Status != "dropped" {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalRejected))
		return
	}
	if !w.consumeFinalAction() {
		return
	}
	q := queued{id: c.input.id, user: c.input.msg.From.ID, replyTo: c.input.msg.MessageID}
	if !w.submit(q) {
		return
	}
	w.beginRootSubmission(q)
	// The admitted owner is goal, even if a previous branch left stale research mode cached.
	w.research.root = false
	root := &goalRoot{session: session, epoch: c.epoch, op: c.op, objective: c.text}
	if c.op == "resume" {
		root.objective, root.id = goal.Objective, goal.ID
	}
	w.steerFence = steerFence{active: true, goal: root}
	fields := map[string]any{"op": c.op}
	if c.op == "create" {
		fields["objective"] = c.text
	}
	w.startOrderedOperation("goal_start", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		return callGoalInScope(ctx, client, session, c.epoch, fields)
	}, q.id, "")
}

func callGoalInScope(ctx context.Context, client *omp.Client, session string, epoch uint64, fields map[string]any) (json.RawMessage, uint64, error) {
	catalog := client.CommandCatalog()
	if catalog.SessionID != session || catalog.Epoch != epoch {
		return nil, 0, errGoalScopeChanged
	}
	return client.CallWithEventBoundary(ctx, "goal", fields)
}

func (w *worker) goalSessionCurrent(session string, epoch uint64) bool {
	if session == "" || w.sessionID != session || w.client == nil {
		return false
	}
	catalog := w.client.CommandCatalog()
	return catalog.SessionID == session && catalog.Epoch == epoch
}

// The activation event precedes continuation and its ACK. Turns that happen
// between get_state and activation are not owned by this Telegram task.
func (w *worker) goalOwnsEvent(goal *goalRoot, e rpcEvent) bool {
	if goal.stopCutoff != nil {
		seq, seen := goal.stopCutoff.Sequence()
		if seen && w.rpcEventsConsumed > seq {
			_, tracked := w.steers[e.ID]
			return e.Type == "prompt_result" && tracked && w.goalSessionCurrent(goal.session, goal.epoch)
		}
	}
	if !w.goalSessionCurrent(goal.session, goal.epoch) {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return false
	}
	if e.Type == "goal_updated" {
		native := e.Goal
		if native == nil {
			return false
		}
		if !goal.activated && native.ID != "" && native.Objective == goal.objective && (goal.id == "" || native.ID == goal.id) &&
			(native.Status == "active" || goal.op == "resume" && native.Status == "budget-limited") {
			if goal.foreignRun {
				// Native can attach goal mode to a streaming run. Its output
				// cannot safely be attributed to this newly submitted task.
				w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
				return false
			}
			goal.id, goal.activated = native.ID, true
		}
		if goal.activated && native.ID != goal.id {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
			return false
		}
		if goal.activated && native.Status == "complete" && goal.completedAt == 0 {
			goal.completedAt = w.rpcEventsConsumed
		}
		if goal.activated && native.Status == "dropped" {
			goal.dropped = true
		}
		return false
	}
	// OMP owns the active session's lifecycle, including extension and background wakes.
	if goal.activated {
		switch e.Type {
		case "agent_start":
			goal.runEnded = false
		case "agent_end":
			goal.runEnded = e.IsTerminal == nil || *e.IsTerminal
		}
		return true
	}
	switch e.Type {
	case "agent_start":
		goal.foreignRun = true
	case "agent_end":
		if e.IsTerminal == nil || *e.IsTerminal {
			goal.foreignRun = false
		}
	case "extension_ui_request":
		if goalInteractiveUI(e.Method) {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		}
	case "host_tool_call":
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
	case "available_commands_update", "session_info_update", "thinking_level_changed":
		return true
	}
	return false
}

func goalInteractiveUI(method string) bool {
	switch method {
	case "ask", "form", "editor", "input", "confirm", "select":
		return true
	default:
		return false
	}
}

func (w *worker) goalStopAcknowledged(result operationResult) {
	goal, client := w.steerFence.goal, w.client
	if !w.consumeRPCPrefix(client, result.events) {
		if w.steerFence.goal == goal {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		}
		return
	}
	if len(w.steers) != 0 {
		// OMP reports withdrawn prompt tickets on the next macrotask. Wait
		// briefly for those correlated results, never for unrelated activity.
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
	waiting:
		for w.client == client && len(w.steers) != 0 {
			select {
			case raw, open := <-client.Events():
				if !open {
					break waiting
				}
				w.event(raw)
			case <-timer.C:
				break waiting
			case <-w.ctx.Done():
				return
			}
		}
	}
	if w.client == client {
		w.completeAbort(true, result.message)
	}
}

func (w *worker) goalStopTimedOut(now time.Time) {
	goal := w.steerFence.goal
	if goal == nil || goal.stopCutoff == nil || now.Before(goal.stopDeadline) {
		return
	}
	if _, seen := goal.stopCutoff.Sequence(); !seen {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
	}
}

func (w *worker) goalStarted(result operationResult) {
	goal := w.steerFence.goal
	if goal == nil {
		return
	}
	if errors.Is(result.err, omp.ErrRequestTooLarge) {
		w.finishCancelled(w.tr(i18n.Msg.PromptExceedsOmpRPCFrameLimitNoTaskSubmitted))
		return
	}
	if errors.Is(result.err, errGoalScopeChanged) {
		w.releaseRuntimeWithReason(true, "failure")
		w.endControlOperation()
		w.finishCancelled(w.tr(i18n.Msg.GoalScopeChanged))
		return
	}
	if !w.consumeRPCPrefix(w.client, result.events) {
		if w.steerFence.goal == goal {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		}
		return
	}
	if !goal.activated && w.goalSessionCurrent(goal.session, goal.epoch) {
		var reason i18n.Message
		switch {
		case errors.Is(result.err, omp.ErrGoalDisabled):
			reason = i18n.Msg.GoalDisabled
		case errors.Is(result.err, omp.ErrGoalPlanMode):
			reason = i18n.Msg.GoalPlanMode
		case errors.Is(result.err, omp.ErrGoalNoTools):
			reason = i18n.Msg.GoalNoTools
		}
		if reason != (i18n.Message{}) {
			w.finishCancelled(w.tr(reason))
			return
		}
	}
	var ack struct {
		Goal *nativeGoal `json:"goal"`
	}
	if result.err != nil || result.cancelled || !w.goalSessionCurrent(goal.session, goal.epoch) ||
		!goal.activated || json.Unmarshal(result.data, &ack) != nil || ack.Goal == nil || ack.Goal.ID != goal.id ||
		(ack.Goal.Status != "active" && (goal.op != "resume" || ack.Goal.Status != "budget-limited")) {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	goal.accepted = true
	if ack.Goal.Status == "budget-limited" {
		goal.steeringClosed = true
	}
	w.touchBinding()
	// With RPC continuation disabled or abandoned, creation may never start a run.
	if !goal.started {
		w.steerFence.terminalSeen = true
	}
	w.maybeFinishSteeredRoot()
}

// A fresh prompt can re-arm an active goal even after OMP reports it settled.
// Pause before handing the session back to the ordinary queue.
func (w *worker) pauseQuiescentGoal(goal *goalRoot) {
	goal.pausing = true
	client := w.client
	session, epoch, id, through := goal.session, goal.epoch, goal.id, w.rpcEventsConsumed
	w.startOrderedOperation("goal_pause", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		// Recheck on the mutation lane: queued controls or native wakes can
		// make the original idle snapshot stale before we get here.
		probeCtx, cancel := context.WithTimeout(ctx, idleProbeTimeout)
		raw, events, err := client.CallWithEventBoundary(probeCtx, "get_state", nil)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, events, errGoalPauseStale
		}
		if err != nil {
			return nil, events, err
		}
		idle, settled, pending := rpcIdleState(raw)
		nativeSession, native, supported := readGoalState(raw)
		if !supported || nativeSession != session {
			return nil, events, errGoalScopeChanged
		}
		// This guards already-observable changes, not an atomic native
		// compare-and-pause. In particular, never pause a known exiting goal.
		if !idle || !settled || pending || native == nil || native.ID != id || native.Status != "active" ||
			events != through || client.QueuedEventSequence() != events || client.BufferedOutput() {
			return nil, events, errGoalPauseStale
		}
		return callGoalInScope(ctx, client, session, epoch, map[string]any{"op": "pause"})
	}, w.active, "")
}

func (w *worker) goalPaused(result operationResult) {
	goal := w.steerFence.goal
	if goal == nil {
		return
	}
	stale := errors.Is(result.err, errGoalPauseStale)
	if result.cancelled || result.err != nil && !stale {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	consumed := w.consumeRPCPrefix(w.client, result.events)
	if !consumed || !w.goalSessionCurrent(goal.session, goal.epoch) {
		if w.steerFence.goal == goal {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		}
		return
	}
	if stale {
		goal.pausing = false
		w.steerFence.settled = false
		w.steerFence.nextProbe = time.Now().Add(stuckTaskQuietPeriod)
		return
	}
	var ack struct {
		Goal json.RawMessage `json:"goal"`
	}
	var native *nativeGoal
	if json.Unmarshal(result.data, &ack) != nil || json.Unmarshal(ack.Goal, &native) != nil {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	completed := goal.completedAt != 0 && goal.completedAt <= result.events
	switch {
	case native != nil && native.ID == goal.id && native.Status == "paused":
		goal.status = "paused"
	case completed && (native == nil || native.ID == goal.id && native.Status == "complete"):
		// A same-session wake completed the goal before the pause took effect.
		goal.status = "complete"
	default:
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	goal.pausing = false
	w.steerFence.settled = false
	w.steerFence.nextProbe = time.Time{}
	w.maybeFinishSteeredRoot()
}
