package bridge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
)

func TestNativeRunRejectsEventAfterPreflightSnapshot(t *testing.T) {
	for _, input := range []string{"/loop 1 task", "/guided_goal task", "/goal task", "/goal resume"} {
		t.Run(input, func(t *testing.T) {
			mode := "running"
			if input == "/goal resume" {
				mode = "budget"
			}
			w, trace := goalFixture(t, mode)
			client := w.client
			nativeInput(t, w, 100, input, false)
			state := waitOperation(t, w)
			// The actor consumes a newer frame before handling the get_state result.
			nativeRPC(t, w, "fixture_goal_settled", nil)
			consumed := w.consumeRPCPrefix(client, client.QueuedEventSequence())
			if !consumed || w.rpcEventsConsumed <= state.events {
				t.Fatal("expected activity after the snapshot")
			}
			w.operationReturned(state)
			result := waitOperation(t, w)
			w.operationReturned(result)
			if result.err != errGoalPreflightChanged || w.client != client || queueState(t, w, 100) != "cancelled" || w.taskActive() || w.steerFence.active {
				t.Fatal("a stale native admission started work or retired a reusable runtime")
			}
			if researchTraceCount(trace, "goal", "create") != 0 || researchTraceCount(trace, "goal", "resume") != 0 {
				t.Fatal("a stale structured goal mutation reached OMP")
			}
			for _, text := range []string{"/loop 1 task", "/guided-goal task"} {
				if researchTraceCount(trace, "prompt", text) != 0 {
					t.Fatal("a stale prompt reached OMP")
				}
			}
		})
	}
}

func TestLoopShortcutStalePreflightRemainsRetryable(t *testing.T) {
	w, trace := goalFixture(t, "running")
	configureFinalActionFixture(w)
	const command = "/loop 1 retry"
	w.b.cfg.FinalActions[0].Command = command
	nativeInput(t, w, 100, "make a reply", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
	deliverReplies(t, w)
	messageID, actions := readFinalActionFixture(t, w)
	click := func(id int64) {
		w.handleFinalAction(finalActionIncoming(t, w, id, messageID, actions[0].Token))
	}
	click(101)
	state := waitOperation(t, w)
	nativeRPC(t, w, "fixture_goal_settled", nil)
	if !w.consumeRPCPrefix(w.client, w.client.QueuedEventSequence()) || w.rpcEventsConsumed <= state.events {
		t.Fatal("fixture did not supersede the shortcut preflight")
	}
	waitFor(t, func() bool { return !w.client.BufferedOutput() })
	w.operationReturned(state)
	if queueState(t, w, 101) != "cancelled" || w.taskActive() || researchTraceCount(trace, "prompt", command) != 0 {
		t.Fatal("stale shortcut started a submission")
	}
	click(102)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() })
	click(103)
	if queueState(t, w, 102) != "done" || w.goalCommand != nil || researchTraceCount(trace, "prompt", command) != 1 {
		t.Fatal("the shortcut was not reusable exactly once after stale preflight")
	}
}

func TestGoalStalePreflightDoesNotMutateExistingGoal(t *testing.T) {
	w, trace := goalFixture(t, "budget")
	client := w.client
	nativeInput(t, w, 100, "/goal resume", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "goal", "sourceName": "goal", "source": "builtin"})
	researchBarrier(t, w)
	for i, command := range []string{"/goal pause", "/goal off", "/goal set replacement", "/goal budget 42"} {
		id := int64(101 + i)
		waitFor(t, func() bool { return !client.BufferedOutput() })
		nativeInput(t, w, id, command, false)
		// Delay the writer until a newer event has invalidated the snapshot.
		w.operationFinished(waitOperation(t, w))
		nativeRPC(t, w, "fixture_goal_settled", nil)
		w.rpcOperationActive = false
		w.dispatchRPCOperation()
		result := waitOperation(t, w)
		w.operationReturned(result)
		if result.err != errGoalPreflightChanged || w.client != client || queueState(t, w, id) != "cancelled" || w.controlInProgress() || w.taskActive() || researchTraceCount(trace, "prompt", command) != 0 {
			t.Fatalf("%s changed the existing goal or retired a reusable runtime", command)
		}
		w.consumeRPCPrefix(client, client.QueuedEventSequence())
	}
	if researchTraceCount(trace, "goal", "pause") != 0 || researchTraceCount(trace, "goal", "drop") != 0 {
		t.Fatal("a stale structured control reached OMP")
	}
}

func TestGoalPreflightCancellationPreservesExternalTurn(t *testing.T) {
	for _, input := range []string{"/goal work", "/goal resume"} {
		t.Run(input, func(t *testing.T) {
			mode := "running"
			if input == "/goal resume" {
				mode = "budget"
			}
			w, trace := goalFixture(t, mode)
			client := w.client
			nativeInput(t, w, 100, input, false)
			// Hold the writer while the actor drains a wake after the snapshot.
			w.operationFinished(waitOperation(t, w))
			nativeRPC(t, w, "fixture_external_start", nil)
			select {
			case raw := <-client.Events():
				w.ingestEvent(raw)
			case <-time.After(3 * time.Second):
				t.Fatal("external wake missing before mutation")
			}
			w.rpcOperationActive = false
			w.dispatchRPCOperation()
			w.operationReturned(waitOperation(t, w))
			nativeInput(t, w, 101, "after external", false)
			if w.client != client || !w.externalTurn || queueState(t, w, 100) != "cancelled" || queueState(t, w, 101) != "pending" {
				t.Fatal("cancelled goal lost the wake or released queued work too early")
			}
			nativeRPC(t, w, "fixture_finish_root", nil)
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if researchTraceCount(trace, "prompt", "after external") != 1 || researchTraceCount(trace, "goal", "create") != 0 || researchTraceCount(trace, "goal", "resume") != 0 {
				t.Fatal("goal mutation or queued prompt was replayed")
			}
		})
	}
}

func TestNativeRunFailureRetainsOnlySafeRuntime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		state string
		keep  bool
	}{
		{"scope", errGoalScopeChanged, "cancelled", false},
		{"size", omp.ErrRequestTooLarge, "cancelled", true},
		{"ack lost", context.DeadlineExceeded, "uncertain", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, trace := goalFixture(t, "running")
			client := w.client
			nativeInput(t, w, 100, "/loop 1 task", false)
			state := waitOperation(t, w)
			// Hold the writer so we can deliver the failure at the submission boundary.
			w.operationFinished(state)
			if w.pendingSubmission == nil || !w.loopRunning() || len(w.rpcOperations) != 1 {
				t.Fatal("missing queued native submission")
			}
			w.rpcOperations = nil
			w.rpcOperationActive = false
			if tc.keep {
				w.ingestEvent([]byte(`{"type":"agent_start"}`))
			}
			w.finishPromptSubmission(operationResult{err: tc.err})
			if queueState(t, w, 100) != tc.state || (w.client == client) != tc.keep || w.taskActive() || w.steerFence.active || len(w.queue) != 0 || w.externalTurn != tc.keep {
				t.Fatal("unsafe settlement or lost buffered activity")
			}
			if researchTraceCount(trace, "prompt", "/loop 1 task") != 0 {
				t.Fatal("failed submission was replayed")
			}
		})
	}
}

func TestLoopOffPreemptsOnlyReadOnlyControl(t *testing.T) {
	for _, query := range []string{"/status", "/goal status", "/fast on"} {
		t.Run(query, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_FAST_MODE", "hold")
			w, trace := goalFixture(t, "running")
			fastRoot(t, w)
			w.steerFence = steerFence{active: true, run: &nativeRun{op: "loop", session: w.sessionID, epoch: w.client.CommandCatalog().Epoch}}
			if query != "/fast on" {
				nativeRPC(t, w, "fixture_goal_state_action", map[string]any{"action": "hold"})
			}
			nativeInput(t, w, 101, query, false)
			if query == "/fast on" {
				waitFixtureRPCTrace(t, trace, "fast_waiting", query)
				nativeInput(t, w, 102, "/loop off", false)
				if queueState(t, w, 102) != "cancelled" || queueState(t, w, 101) != "submitted" || researchTraceCount(trace, "prompt", "/loop off") != 0 {
					t.Fatal("loop off displaced an in-flight mutation")
				}
				return
			}
			waitFixtureRPCTrace(t, trace, "goal_state_waiting", "")
			nativeInput(t, w, 102, "/loop off", false)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if queueState(t, w, 102) != "done" || queueState(t, w, 100) != "submitted" || !w.loopRunning() || researchTraceCount(trace, "prompt", "/loop off") != 1 {
				t.Fatal("loop off waited behind a read or interrupted the current round")
			}
		})
	}
}

func TestLoopStopPreemptsStatusAndPreservesQueuePolicy(t *testing.T) {
	for _, action := range []string{"command", "progress button"} {
		t.Run(action, func(t *testing.T) {
			w, trace := goalFixture(t, "running")
			fastRoot(t, w)
			w.steerFence = steerFence{active: true, run: &nativeRun{op: "loop", session: w.sessionID, epoch: w.client.CommandCatalog().Epoch}}
			nativeInput(t, w, 101, "independent task", false)
			nativeRPC(t, w, "fixture_goal_state_action", map[string]any{"action": "hold"})
			nativeInput(t, w, 102, "/status", false)
			waitFixtureRPCTrace(t, trace, "goal_state_waiting", "")
			want := "cancelled"
			if action == "command" {
				nativeInput(t, w, 103, "/stop", false)
				drainControlOperations(t, w)
			} else {
				want = "pending"
				token := w.newProgressStopToken()
				w.confirms[token] = confirmation{action: "stop", generation: w.binding.Generation, active: w.active, turn: w.turn, user: w.owner, messageID: 90, expires: time.Now().Add(time.Minute)}
				clickKeyboard(w, w.owner, token+":0")
			}
			if researchTraceCount(trace, "abort", "") != 1 || w.client != nil || queueState(t, w, 100) != "cancelled" || queueState(t, w, 101) != want {
				t.Fatal("Stop missed the running loop or changed the independent queue policy")
			}
		})
	}
}

func TestLoopOffCancelsOutstandingPreflight(t *testing.T) {
	w, trace := goalFixture(t, "running")
	nativeRPC(t, w, "fixture_goal_state_action", map[string]any{"action": "hold"})
	nativeInput(t, w, 100, "/loop 2 do not start", false)
	waitFixtureRPCTrace(t, trace, "goal_state_waiting", "")
	nativeInput(t, w, 101, "/loop off", false)
	if queueState(t, w, 100) != "cancelled" || queueState(t, w, 101) != "done" || w.goalCommand != nil {
		t.Fatal("off acknowledged a loop that could still be admitted")
	}
	result := waitOperation(t, w)
	w.operationReturned(result)
	if w.taskActive() || w.client == nil || researchTraceCount(trace, "prompt", "/loop 2 do not start") != 0 {
		t.Fatal("late loop preflight started native work or retired an idle session")
	}
}

func TestLoopOffShortcutConsumesOnlyForMatchingPreflight(t *testing.T) {
	w, messageID, token := favoriteCommandFixture(t, "/loop off")
	click := func(id int64) {
		w.handleFinalAction(finalActionIncoming(t, w, id, messageID, token))
	}
	click(40) // No loop: leave the shortcut reusable.
	nativeInput(t, w, 41, "/loop 1 first", false)
	state := waitOperation(t, w)
	click(42)
	w.operationReturned(state)
	if w.goalCommand != nil || queueState(t, w, 41) != "cancelled" || queueState(t, w, 42) != "done" || w.taskActive() {
		t.Fatal("no-op consumed the shortcut or the accepted click failed to cancel preflight")
	}
	nativeInput(t, w, 43, "/loop 1 retry build", false)
	second := w.goalCommand
	click(44)
	if second == nil || w.goalCommand != second || queueState(t, w, 43) != "pending" {
		t.Fatal("the consumed shortcut cancelled a later loop")
	}
}

func TestLoopOffShortcutWithoutReservationPreservesPreflight(t *testing.T) {
	w, messageID, token := favoriteCommandFixture(t, "/loop off")
	nativeInput(t, w, 40, "/loop 1 original", false)
	pending := w.goalCommand
	in := finalActionIncoming(t, w, 41, messageID, token)
	// A reservation can disappear with its source message before consumption.
	defer w.withFinalAction(&finalActionDispatch{inboxID: in.id})()
	w.dispatchShortcut(in, "/loop off")
	if pending == nil || w.goalCommand != pending || queueState(t, w, 40) != "pending" || latestLanguageOutput(t, w) != w.tr(i18n.Msg.ActionUnavailable) {
		t.Fatal("loop preflight was cancelled without a valid shortcut reservation")
	}
}

func TestNativeRunBlocksResearchControls(t *testing.T) {
	for _, op := range []string{"loop", "guided"} {
		t.Run(op, func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			fastRoot(t, w)
			// The run owner alone must exclude research, independent of goal state.
			run := &nativeRun{op: op, session: w.sessionID, epoch: w.client.CommandCatalog().Epoch}
			w.steerFence = steerFence{active: true, run: run}
			for i, text := range []string{"/autoresearch off", "/autoresearch", "/autoresearch clear", "/autoresearch next experiment"} {
				id := int64(101 + i)
				nativeInput(t, w, id, text, false)
				if queueState(t, w, id) != "cancelled" || latestLanguageOutput(t, w) != w.tr(i18n.Msg.GoalIdleRequired) || w.controlInProgress() || len(w.queue) != 0 {
					t.Fatalf("%q bypassed the %s owner", text, op)
				}
			}
			if w.steerFence.run != run || w.active != 100 || queueState(t, w, 100) != "submitted" || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
				t.Fatal("research controls interrupted native work")
			}
		})
	}
}

func TestLoopSettlementWaitsForNativeConfirmation(t *testing.T) {
	for _, timing := range []string{"before-terminal", "during-probe", "during-final-status"} {
		t.Run(timing, func(t *testing.T) {
			w, trace := goalFixture(t, "running")
			fastRoot(t, w)
			client := w.client
			w.steerFence = steerFence{active: true, run: &nativeRun{op: "loop", session: w.sessionID, epoch: client.CommandCatalog().Epoch, started: true}}
			if timing == "before-terminal" {
				nativeRPC(t, w, "fixture_goal_confirm", nil)
			}
			nativeRPC(t, w, "fixture_finish_root", nil)
			if !w.consumeRPCPrefix(client, client.QueuedEventSequence()) || !w.steerFence.terminalSeen {
				t.Fatal("fixture did not deliver the terminal turn")
			}
			if timing != "before-terminal" {
				var result steerProbeResult
				select {
				case result = <-w.steerFence.probeResults:
				case <-time.After(3 * time.Second):
					t.Fatal("no loop settlement probe")
				}
				waitFor(t, func() bool { return !client.BufferedOutput() })
				if timing == "during-probe" {
					nativeRPC(t, w, "fixture_goal_confirm", nil)
					w.consumeRPCPrefix(client, client.QueuedEventSequence())
					w.steeredQuiescenceFinished(result)
				} else {
					w.steeredQuiescenceFinished(result)
					sample := receiveReplyStatus(t, w)
					nativeRPC(t, w, "fixture_goal_confirm", nil)
					// Telegram input and the status result both overtake the queued UI.
					nativeInput(t, w, 101, "/followup independent", false)
					w.operationReturned(sample)
				}
			}
			if timing != "during-final-status" {
				nativeInput(t, w, 101, "/followup independent", false)
			}
			w.steeredTick(time.Now())
			if w.steerFence.probeCancel != nil || w.steerFence.settled || w.replyStatus.pending != nil || !w.pendingNativeUI() ||
				queueState(t, w, 100) != "submitted" || queueState(t, w, 101) != "pending" || researchTraceCount(trace, "prompt", "independent") != 0 {
				t.Fatal("Loop settlement overtook a pending confirmation")
			}
			var button string
			for token, c := range w.confirms {
				if c.uiID == "goal-confirm" {
					button = token + ":0"
				}
			}
			if button == "" {
				t.Fatal("Loop lost the native confirmation button")
			}
			askTestCallback(w, w.owner, button)
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if w.client != client || queueState(t, w, 100) != "done" || !strings.Contains(researchBody(t, w, 100), "confirmed extension wake") || researchTraceCount(trace, "prompt", "independent") != 1 {
				t.Fatal("Loop did not retain the confirmation wake before releasing independent work")
			}
		})
	}
}

func TestLoopWatchdogCannotSettleYield(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 2
	command("/new " + t.TempDir())
	command("missing-terminal")
	w.dispatch()
	drainWatchdogEvents(t, w)
	command("/followup independent")
	w.steerFence = steerFence{active: true, run: &nativeRun{op: "loop", session: w.sessionID, epoch: w.client.CommandCatalog().Epoch}}
	stale := probeResultFor(w)
	stale.settled = true
	w.steerFence.terminalSeen = true
	w.steerFence.terminal = terminalDone
	now := time.Now()
	w.lastActivity = now
	w.idleProbeFinished(stale, now)
	if w.steerFence.settled || !w.loopRunning() || queueState(t, w, 2) != "submitted" || queueState(t, w, 3) != "pending" {
		t.Fatal("generic idle probe settled the loop or dispatched the next message")
	}
	w.steeredTick(now.Add(time.Second))
	select {
	case result := <-w.steerFence.probeResults:
		// A settled paused loop still owns the next prompt. Never reuse it.
		result.settled = true
		result.loopDisabled, _ = nativeRunAllowed([]byte(`{"loop":{"state":"paused"}}`), "loop")
		w.steeredQuiescenceFinished(result)
	case <-time.After(3 * time.Second):
		t.Fatal("loop waited for watchdog instead of its own probe")
	}
	if w.client != nil || queueState(t, w, 2) != "uncertain" || queueState(t, w, 3) != "pending" {
		t.Fatal("paused loop captured independent queued work")
	}
}

func TestLoopRejectsCaptureAndShellConditions(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	for _, input := range []string{"/loop", "/loop 1", "/loop 1m", "/loop 2 minutes", "/loop 0 check", "/loop 1 /goal reset", "/loop 10 --until cmd", "/loop 5 seconds --while cmd", "/loop 1m\uFEFF--until=cmd", "/loop --while cmd"} {
		command(input)
		if latestLanguageOutput(t, w) != w.tr(i18n.Msg.HelpLoop) || w.client != nil || len(w.queue) != 0 {
			t.Fatalf("unsafe or incomplete loop admitted: %q", input)
		}
	}
}

func TestManagedCommandsRejectFollowupBypass(t *testing.T) {
	w, _, trace := nativeWorker(t, "hyphens")
	nativeCatalogReady(t, w)
	for i, text := range []string{"/goal show", "/goal:pause", "/guided-goal test", "/guided_goal test", "/loop 1 run", "/loop --while cmd", "/tan inspect", "/pause on"} {
		id := int64(100 + i)
		nativeInput(t, w, id, "/followup "+text, false)
		w.dispatch()
		if queueState(t, w, id) != "cancelled" || w.taskActive() || researchTraceCount(trace, "prompt", text) != 0 {
			t.Fatalf("follow-up executed a managed command: %q", text)
		}
	}
}

func TestManagedFollowupRejectedWhileBusy(t *testing.T) {
	w, _ := goalFixture(t, "running")
	fastRoot(t, w)
	nativeInput(t, w, 101, "/followup independent", false)
	for i, text := range []string{"/goal:pause", "/guided_goal@fixture_bot task", "/loop 1 task"} {
		id := int64(102 + i)
		nativeInput(t, w, id, "/followup "+text, true)
		if queueState(t, w, id) != "cancelled" || w.active != 100 || len(w.queue) != 1 || w.queue[0].id != 101 || len(w.steers) != 0 {
			t.Fatalf("managed follow-up disturbed the busy root or its queue: %q", text)
		}
	}
}

func TestManagedFollowupDoesNotDisplacePreflight(t *testing.T) {
	w, _ := goalFixture(t, "running")
	nativeInput(t, w, 100, "/guided_goal original", false)
	state := waitOperation(t, w)
	nativeInput(t, w, 101, "/followup /loop 1 task", false)
	if queueState(t, w, 101) != "cancelled" || len(w.queue) != 0 {
		t.Fatal("managed follow-up queued ahead of the guided preflight")
	}
	w.operationReturned(state)
	goal := w.steerFence.goal
	if w.active != 100 || queueState(t, w, 100) != "submitted" || goal == nil || goal.op != "guided" || !goal.activated || !goal.accepted {
		t.Fatal("guided goal did not own the submission before agent_start")
	}
}

func TestLoopSnapshotDoesNotExposeCondition(t *testing.T) {
	var state detailedStatusState
	err := json.Unmarshal([]byte(`{"loop":{"state":"running","limit":{"kind":"iterations","remaining":3},"condition":{"command":"private"}}}`), &state)
	requireStoreOK(t, err)
	status := formatRuntimeStatus(i18n.English, state, "workspace", "session", "", 1, 0, true)
	if !strings.Contains(status, "Loop: running - 3 remaining") || strings.Contains(status, "private") {
		t.Fatal(status)
	}
}
