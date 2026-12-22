package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

// Plan mode is a property of the live RPC process, not a resumable setting.
// Remember a possible entry before sending /plan so a crash during admission
// cannot make the next startup silently drop the user's planning constraint.
type planGuard struct {
	supported bool
	tracked   bool
	reset     bool
	announced bool // The current input already caused a durable reset notice.
	refresh   bool
	checked   time.Time
	retry     time.Time
}

// Only initialize after validating the new process's session identity. A
// pending choice takes precedence over any settings the new process reports.
func (w *worker) initRuntimePlan(snapshot omp.PlanSnapshot, resume bool) bool {
	// A changed wire type must not bypass the idle-release check.
	w.plan = planGuard{supported: snapshot.PlanModePresent}
	enabled := snapshot.PlanModeEnabled
	if resume && !w.notifyPlanReset() {
		return false
	}
	return enabled == nil || !*enabled || w.trackPlan(true)
}

func (w *worker) trackPlan(enabled bool) bool {
	if w.plan.reset || w.plan.tracked == enabled {
		return true
	}
	err := w.b.db.TrackPlan(w.binding, enabled)
	if err != nil {
		w.b.fail(err)
		w.cancel()
		return false
	}
	w.plan.tracked = enabled
	return true
}

func (w *worker) notifyPlanReset() bool {
	pending, enqueued, err := w.b.db.EnsurePlanReset(w.binding, w.tr(i18n.Msg.PlanReset))
	if err != nil {
		w.b.fail(err)
		w.cancel()
		return false
	}
	w.plan.reset = pending
	w.plan.announced = enqueued
	return true
}

func planChoice(text, bot string) string {
	if !strings.HasPrefix(text, "/plan") {
		return ""
	}
	cmd, tail, foreign := parseSlashInvocation(text, bot)
	if foreign || cmd != "/plan" {
		return ""
	}
	arg := slashCommandArguments(tail)
	switch {
	case strings.EqualFold(arg, "on"):
		return "/plan on"
	case strings.EqualFold(arg, "off"):
		return "/plan off"
	}
	return ""
}

// An advertised full name (e.g. plan:off) wins over builtin separators.
// Before discovery, conservatively fence any possible mode change.
func (w *worker) planCommand(q queued) bool {
	if !strings.HasPrefix(q.text, "/plan") {
		return false
	}
	if q.kind == queuedNativeCommand {
		return q.nativeName == "plan"
	}
	cmd, _, foreign := parseSlashInvocation(q.text, w.b.bot.Username)
	if foreign || cmd != "/plan" {
		return false
	}
	if w.client != nil && strings.HasPrefix(q.text, "/plan:") {
		name, _, known := advertisedCommand(w.client.CommandCatalog(), q.text, w.b.bot.Username)
		return !known || name == "plan"
	}
	return true
}

func (w *worker) queuePlanChoice(q queued) string {
	if !w.planCommand(q) {
		return ""
	}
	return planChoice(q.text, w.b.bot.Username)
}

// Automatic rejection of a mode choice also rejects the work queued behind
// it. Discovery may be resolving a non-head entry: keep its predecessors and
// drain from the tail, using normal cancellation for media and reservations.
func (w *worker) rejectQueuedCommand(id int64) bool {
	i := 0
	for i < len(w.queue) && w.queue[i].id != id {
		i++
	}
	if i == len(w.queue) {
		return false
	}
	if w.queuePlanChoice(w.queue[i]) != "" {
		for len(w.queue) > i+1 {
			w.cancelQueuedTask(w.queue[len(w.queue)-1].id)
		}
	}
	return w.cancelQueuedTask(id)
}

// Only a direct, explicit choice may clear the barrier. Neither an ordinary
// prompt nor a status snapshot implies consent to run with unrestricted tools.
func (w *worker) handlePlanChoice(in incoming, text string) {
	choice := planChoice(text, w.b.bot.Username)
	if choice != "" {
		w.clearQueue()
		w.beginNativeControl(in, choice)
		return
	}
	w.rejectPlanInput(in.id)
}

func (w *worker) rejectPlanInput(id int64) {
	w.mark(id, store.InboxCancelled)
	if !w.plan.announced {
		w.say(w.tr(i18n.Msg.PlanReset))
	}
}

func (w *worker) confirmPlanChoice(enabled bool) bool {
	err := w.b.db.TrackPlan(w.binding, enabled)
	if err != nil {
		w.b.fail(err)
		w.cancel()
		return false
	}
	w.plan.reset = false
	w.plan.tracked = enabled
	w.plan.refresh = false
	w.plan.checked = time.Time{}
	return true
}

type planCheck struct {
	activity time.Time
	release  bool
}

// Reconcile the marker after /plan or a decision. Sample independently before
// idle release. A pinned runtime needs no periodic keepalive.
func (w *worker) checkPlanState(now time.Time, release bool) {
	if w.plan.checked.Equal(w.lastActivity) || now.Before(w.plan.retry) {
		w.plan.refresh = false
		return
	}
	if w.rpcOperationActive || len(w.rpcOperations) != 0 || len(w.input) != 0 || w.client.BufferedOutput() {
		return
	}
	client := w.client
	w.startOrderedOperation("idle_plan", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		ctx, cancel := context.WithTimeout(ctx, idleProbeTimeout)
		defer cancel()
		return client.CallWithEventBoundary(ctx, "get_state", nil)
	}, 0, "", planCheck{activity: w.lastActivity, release: release})
}

func (w *worker) idlePlanFinished(result operationResult) {
	check := result.meta.(planCheck)
	if !check.activity.Equal(w.lastActivity) || w.taskActive() || w.client.BufferedOutput() || w.rpcEventsConsumed != result.events {
		return
	}
	// A superseded snapshot leaves refresh armed. Only the current result
	// can release a waiting research admission or reject it conservatively.
	w.plan.refresh = false
	var state struct {
		Session string `json:"sessionId"`
		Enabled *bool  `json:"planModeEnabled"`
	}
	err := json.Unmarshal(result.data, &state)
	if result.err != nil || result.cancelled || err != nil || state.Session != w.sessionID || state.Enabled == nil {
		w.plan.retry = time.Now().Add(stuckTaskQuietPeriod)
		return
	}
	if *state.Enabled {
		w.trackPlan(true)
		w.plan.checked = check.activity
		return
	}
	idle, settled, pending := rpcIdleState(result.data)
	if !idle || !settled || pending {
		w.plan.retry = time.Now().Add(stuckTaskQuietPeriod)
		return
	}
	cleared := w.trackPlan(false)
	if cleared && check.release && w.canReleaseRuntime() && len(w.input) == 0 && len(w.rpcOperations) == 0 && w.sessionDurable() {
		w.releaseRuntimeWithReason(true, "idle")
	}
}
