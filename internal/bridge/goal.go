package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
)

// maxGoalTurns bounds how many continuation turns one goal may drive. The goal
// driver itself only continues while the runtime still wants to; this is the
// bridge's own stop so a runtime that keeps returning turns without finishing
// the goal cannot hold the conversation busy forever.
const maxGoalTurns = 50

// goalState is the bridge's view of the runtime's goal mode.
//
// A goal is created once a task is already streaming, so goal mode attaches to
// that turn as a steer (the runtime schedules its own turn otherwise). From
// then on the runtime drives continuation turns; the bridge keeps the task
// open across them.
type goalState struct {
	pendingObjective string
	pendingInbox     int64
	active           bool
	objective        string
	status           string
	turns            int
}

type goalWire struct {
	Objective  string `json:"objective"`
	Status     string `json:"status"`
	TokensUsed *int64 `json:"tokensUsed"`
}

type goalModeWire struct {
	Enabled bool      `json:"enabled"`
	Goal    *goalWire `json:"goal"`
}

// handleGoalCommand routes /goal. Starting a goal submits the objective as an
// ordinary prompt so the task keeps every guarantee the bridge already has
// (queue, steering, settlement, delivery); status and off are ordinary controls.
func (w *worker) handleGoalCommand(in incoming, arg string) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "", "status":
		if !w.mark(in.id, "submitted") {
			return
		}
		defer w.mark(in.id, "done")
		if !w.consumeFinalAction() {
			return
		}
		w.goalStatus()
		return
	case "off", "drop":
		if !w.mark(in.id, "submitted") {
			return
		}
		defer w.mark(in.id, "done")
		if !w.consumeFinalAction() {
			return
		}
		w.goalDrop()
		return
	}
	w.goalStart(in, strings.TrimSpace(arg))
}

func (w *worker) goalStart(in incoming, objective string) {
	if objective == "" {
		w.say(w.tr(i18n.Msg.GoalUsage))
		w.mark(in.id, "cancelled")
		return
	}
	if w.taskActive() || w.controlInProgress() || w.sessionOperationActive() || len(w.queue) != 0 {
		w.say(w.tr(i18n.Msg.GoalIdleRequired))
		w.mark(in.id, "cancelled")
		return
	}
	if _, err := w.ensureRuntime(); err != nil {
		w.say(w.errorText(err))
		w.mark(in.id, "cancelled")
		return
	}
	w.goal = goalState{pendingObjective: objective, pendingInbox: in.id}
	w.routePrompt(in, objective)
}

// startPendingGoal runs when the objective's first turn starts streaming. Goal
// mode then injects itself into that turn instead of scheduling a turn of its
// own, which the bridge would not own.
func (w *worker) startPendingGoal() {
	objective := w.goal.pendingObjective
	if objective == "" || w.client == nil || w.active != w.goal.pendingInbox {
		return
	}
	w.goal.pendingObjective = ""
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	defer cancel()
	if _, err := w.client.Call(ctx, "goal", map[string]any{"op": "create", "objective": objective}); err != nil {
		w.goal = goalState{}
		w.say(fmt.Sprintf(w.tr(i18n.Msg.GoalCreateFailed), err.Error()))
		return
	}
	w.goal.active = true
	w.goal.objective = objective
	w.goal.status = "active"
	w.goal.turns = 0
}

func (w *worker) goalStatus() {
	client, err := w.ensureRuntime()
	if err != nil {
		w.say(w.errorText(err))
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()
	data, err := client.Call(ctx, "goal", map[string]any{"op": "get"})
	if err != nil {
		w.say(w.errorText(err))
		return
	}
	var mode goalModeWire
	if len(data) == 0 || json.Unmarshal(data, &mode) != nil || mode.Goal == nil || mode.Goal.Status == "" {
		w.say(w.tr(i18n.Msg.GoalStatusNone))
		return
	}
	turns := w.goal.turns
	if !w.goal.active {
		turns = 0
	}
	w.say(fmt.Sprintf(w.tr(i18n.Msg.GoalStatus), mode.Goal.Objective, mode.Goal.Status, turns))
}

func (w *worker) goalDrop() {
	client, err := w.ensureRuntime()
	if err != nil {
		w.say(w.errorText(err))
		return
	}
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()
	if _, err := client.Call(ctx, "goal", map[string]any{"op": "drop"}); err != nil {
		w.say(w.errorText(err))
		return
	}
	w.goal = goalState{}
	w.say(w.tr(i18n.Msg.GoalDropped))
}

// goalDefersTerminal reports whether this terminal turn must not settle the
// task because the runtime will drive another one. Bounded by maxGoalTurns.
func (w *worker) goalDefersTerminal() bool {
	if !w.goal.active {
		return false
	}
	w.goal.turns++
	if w.goal.turns >= maxGoalTurns {
		w.goal = goalState{}
		w.say(fmt.Sprintf(w.tr(i18n.Msg.GoalTurnLimit), maxGoalTurns))
		return false
	}
	return true
}

// goalUpdated tracks the runtime's goal mode. A goal that is no longer active
// ends the deferral: if this worker was waiting for a continuation that will
// never arrive, settle the task now instead of leaving it open.
func (w *worker) goalUpdated(e rpcEvent) {
	var mode goalModeWire
	if len(e.State) == 0 || json.Unmarshal(e.State, &mode) != nil {
		return
	}
	active := mode.Enabled && mode.Goal != nil && mode.Goal.Status == "active"
	if active {
		w.goal.active = true
		if mode.Goal != nil {
			w.goal.objective = mode.Goal.Objective
			w.goal.status = mode.Goal.Status
		}
		return
	}
	w.goal.active = false
	if mode.Goal != nil {
		w.goal.status = mode.Goal.Status
	}
	if !w.awaitingContinuation {
		return
	}
	w.clearAwaitingContinuation()
	if w.hasAssistantBody() {
		w.finishReplyWithStatus(false)
		return
	}
	w.finishUncertain(w.tr(i18n.Msg.OmpEndedWithoutConfirmedTextResultTaskOutcomeUncertain))
}
