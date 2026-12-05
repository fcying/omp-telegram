package bridge

import "testing"

func TestGoalUpdatedTracksAnActiveGoal(t *testing.T) {
	w := testWorker(t, &worker{})
	w.goalUpdated(rpcEvent{State: []byte(`{"enabled":true,"goal":{"objective":"ship the fix","status":"active"}}`)})
	if !w.goal.active {
		t.Fatal("goal mode event did not mark the goal active")
	}
	if w.goal.objective != "ship the fix" || w.goal.status != "active" {
		t.Fatalf("goal = %+v", w.goal)
	}
}

func TestGoalUpdatedCompletionEndsTheDeferral(t *testing.T) {
	w := testWorker(t, &worker{})
	w.goal = goalState{active: true, objective: "x", turns: 3}
	w.goalUpdated(rpcEvent{State: []byte(`{"enabled":false,"goal":{"objective":"x","status":"complete"}}`)})
	if w.goal.active {
		t.Fatal("a completed goal must stop deferring terminal turns")
	}
	if w.goal.status != "complete" {
		t.Fatalf("status = %q", w.goal.status)
	}
}

func TestGoalUpdatedIgnoresEventsWithoutState(t *testing.T) {
	w := testWorker(t, &worker{})
	w.goal = goalState{active: true}
	w.goalUpdated(rpcEvent{})
	if !w.goal.active {
		t.Fatal("an event without state must not clear an active goal")
	}
}

func TestGoalDefersBelowTheTurnLimit(t *testing.T) {
	w := testWorker(t, &worker{})
	w.goal = goalState{active: true}
	for turn := 1; turn < maxGoalTurns; turn++ {
		if !w.goalDefersTerminal() {
			t.Fatalf("turn %d settled before the %d-turn limit", turn, maxGoalTurns)
		}
	}
	if w.goal.turns != maxGoalTurns-1 {
		t.Fatalf("turns = %d", w.goal.turns)
	}
}

func TestStartPendingGoalWithoutRuntimeLeavesItQueued(t *testing.T) {
	w := testWorker(t, &worker{})
	w.goal = goalState{pendingObjective: "x"}
	w.startPendingGoal()
	if w.goal.pendingObjective != "x" {
		t.Fatal("the objective must stay pending when no runtime is connected")
	}
}
