package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

func TestGoalLostAcknowledgmentDoesNotReplay(t *testing.T) {
	_, trace := fixtureRPCControlFiles(t, "")
	t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL_EXIT", "1")
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	client, binding := w.client, w.binding
	nativeInput(t, w, 100, "/goal verify output", false)
	w.operationReturned(waitOperation(t, w)) // Idle preflight.
	if queueState(t, w, 100) != "submitted" {
		t.Fatal("goal was not durably submitted before execution")
	}
	nativeInput(t, w, 101, "/followup independent work", false)
	result := waitOperation(t, w)
	if result.kind != "goal_start" || !uncertainOperationOutcome(result.err, result.cancelled) {
		t.Fatalf("goal result = %s, %v; want missing acknowledgment", result.kind, result.err)
	}
	w.operationReturned(result)
	assertRetiredOperationClient(t, w, client, binding)
	if queueState(t, w, 100) != "uncertain" || queueState(t, w, 101) != "pending" {
		t.Fatal("goal failure did not preserve the queued task and settle the submitted goal as uncertain")
	}
	w.dispatch()
	w.operationReturned(waitOperation(t, w))
	if researchTraceCount(trace, "goal", "create") != 1 || researchTraceCount(trace, "prompt", "independent work") != 1 {
		t.Fatal("replacement runtime replayed the goal or did not admit queued work")
	}
}

func goalFixture(t *testing.T, mode string) (*worker, string) {
	t.Helper()
	t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL", mode)
	w, _, trace := nativeWorker(t, "goal")
	nativeCatalogReady(t, w)
	return w, trace
}

func fixtureStartGoal(t *testing.T, w *worker) {
	t.Helper()
	nativeInput(t, w, 100, "/goal run this goal", false)
	nativeUntil(t, w, func() bool {
		goal := w.steerFence.goal
		return goal != nil && goal.accepted && goal.started && !w.rpcOperationActive
	})
}

func TestGoalStopSettlesOutputAndSteerBeforeAck(t *testing.T) {
	w, trace := goalFixture(t, "abort-complete")
	fixtureStartGoal(t, w)
	nativeInput(t, w, 101, "queued steer to withdraw", false)
	nativeUntil(t, w, func() bool { return len(w.steers) == 1 && !w.rpcOperationActive })
	nativeInput(t, w, 102, "/stop", false)
	// Deliberately apply the ACK first. The worker must consume the prefix itself.
	w.operationReturned(waitOperation(t, w))
	nativeUntil(t, w, func() bool { return w.client == nil && !w.taskActive() })
	if queueState(t, w, 100) != "done" || queueState(t, w, 101) != "cancelled" || researchBody(t, w, 100) != "finished before stop" {
		t.Fatal("Stop lost a confirmed reply or did not settle the withdrawn steer")
	}
	if researchTraceCount(trace, "abort_and_restore_queue", "") != 1 || researchTraceCount(trace, "abort", "") != 0 {
		t.Fatal("Stop used an RPC that can dispatch the retained steer")
	}
}

func TestGoalStopCancelsBlockingControl(t *testing.T) {
	for _, control := range []string{"/goal status", "/status", "/fast"} {
		t.Run(control, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_FAST_MODE", "hold")
			w, trace := goalFixture(t, "running")
			fixtureStartGoal(t, w)
			waiting, payload := "fast_waiting", control
			if control != "/fast" {
				nativeRPC(t, w, "fixture_goal_state_action", map[string]any{"action": "hold"})
				waiting, payload = "goal_state_waiting", ""
			}
			nativeInput(t, w, 101, control, false)
			waitFixtureRPCTrace(t, trace, waiting, payload)
			nativeInput(t, w, 102, "/stop", false)
			nativeUntil(t, w, func() bool { return w.client == nil && !w.taskActive() })
			if queueState(t, w, 100) != "cancelled" || researchTraceCount(trace, "abort_and_restore_queue", "") != 1 {
				t.Fatal("Stop waited behind a read/control ACK or did not abort the goal safely")
			}
		})
	}
}

func TestStopDuringStatusRevokesAskBeforeAbortAck(t *testing.T) {
	for _, owner := range []string{"goal", "loop"} {
		for _, action := range []string{"command", "button"} {
			t.Run(owner+"/"+action, func(t *testing.T) {
				w, trace := goalFixture(t, "running")
				if owner == "goal" {
					fixtureStartGoal(t, w)
				} else {
					fastRoot(t, w)
					w.steerFence = steerFence{active: true, run: &nativeRun{op: "loop", session: w.sessionID, epoch: w.client.CommandCatalog().Epoch}}
				}
				askTestOpen(t, w, "ask-stop", askTestQuestion("topic", "Continue?", false, "Yes"))
				token := w.ask.token
				nativeRPC(t, w, "fixture_goal_state_action", map[string]any{"action": "hold"})
				nativeInput(t, w, 101, "/status", false)
				waitFixtureRPCTrace(t, trace, "goal_state_waiting", "")
				if action == "command" {
					nativeInput(t, w, 102, "/stop", false)
				} else {
					w.stopActiveTask()
				}
				_, live := w.confirms[token]
				if live || !w.uiStopped || w.controlOp != controlAbort {
					t.Fatal("Ask remained actionable while Stop waited behind the cancelled status read")
				}
				nativeUntil(t, w, func() bool { return w.client == nil && !w.taskActive() })
				if queueState(t, w, 100) != "cancelled" {
					t.Fatal("Stop failed to retire the active owner")
				}
			})
		}
	}
}

func TestGuidedGoalStopBeforeFirstTurn(t *testing.T) {
	w, trace := goalFixture(t, "running")
	nativeInput(t, w, 100, "/guided_goal interview", false)
	// Hold the writer after preflight, before prompt ACK and agent_start.
	w.operationFinished(waitOperation(t, w))
	nativeInput(t, w, 101, "/status", false)
	nativeInput(t, w, 102, "/stop", false)
	goal := w.steerFence.goal
	if goal == nil || goal.stopCutoff == nil || w.controlOp != controlAbort || w.statusCancel != nil {
		t.Fatal("Stop did not fence the submitted interview before the first turn")
	}
	w.goalStopTimedOut(goal.stopDeadline)
	if w.client != nil || queueState(t, w, 100) != "uncertain" || researchTraceCount(trace, "prompt", "/guided-goal interview") != 0 {
		t.Fatal("a stalled guided admission was replayed or left active")
	}
}

func TestGoalToolOwnershipRequiresCurrentCreate(t *testing.T) {
	w, _ := goalFixture(t, "running")
	fastRoot(t, w)
	update := []byte(`{"type":"goal_updated","goal":{"id":"g","status":"active","objective":"test"}}`)
	w.event(update)
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"get","toolName":"goal","args":{"op":"get"}}`))
	w.event(update)
	w.event([]byte(`{"type":"tool_execution_end","toolCallId":"get","toolName":"goal","result":{"details":{"op":"get","goal":{"id":"other","status":"active"}}}}`))
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"old","toolName":"goal","args":{"op":"create"}}`))
	w.event([]byte(`{"type":"tool_execution_end","toolCallId":"old","toolName":"goal","isError":true}`))
	w.event(update)
	if w.steerFence.goal != nil {
		t.Fatal("a read or stale create adopted an unrelated goal")
	}
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"new","toolName":"goal","args":{"op":"create"}}`))
	created := []byte(`{"type":"tool_execution_end","toolCallId":"new","toolName":"goal","result":{"details":{"op":"create","goal":{"id":"g","status":"active","objective":"test"}}}}`)
	w.processEvent(created, true)
	if w.steerFence.goal != nil {
		t.Fatal("foreign activation adopted by a pending prompt")
	}
	w.event(update)
	w.event(created)
	goal := w.steerFence.goal
	if goal == nil || goal.id != "g" || !goal.started || !goal.accepted || w.active != 100 {
		t.Fatal("current native goal creation failed to retain the submitting task")
	}
}

func queueGoalToolCreate(t *testing.T, w *worker) {
	t.Helper()
	for _, event := range []map[string]any{
		{"type": "tool_execution_start", "toolCallId": "create", "toolName": "goal", "args": map[string]any{"op": "create"}},
		{"type": "tool_execution_end", "toolCallId": "create", "toolName": "goal", "result": map[string]any{"details": map[string]any{
			"op": "create", "goal": map[string]any{"id": "fixture-goal", "status": "active", "objective": "test"},
		}}},
	} {
		nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": event})
	}
}

func TestGoalToolSessionRoundTripBeforeAdoption(t *testing.T) {
	w, _ := goalFixture(t, "running")
	fastRoot(t, w)
	client := w.client
	nativeInput(t, w, 101, "/followup independent", false)
	queueGoalToolCreate(t, w)
	// The actor hasn't processed the create yet, but the reader has seen A -> B -> A.
	nativeRPC(t, w, "fixture_goal_session_roundtrip", nil)
	if catalog := client.CommandCatalog(); catalog.SessionID != w.sessionID || catalog.Epoch == w.rootEpoch {
		t.Fatal("fixture did not change the epoch while retaining the original session ID")
	}
	w.consumeRPCPrefix(client, client.QueuedEventSequence())
	if w.client != nil || queueState(t, w, 100) != "uncertain" || queueState(t, w, 101) != "pending" || strings.Contains(nativeOutputs(t, w), "foreign session text") {
		t.Fatal("tool adoption crossed session epochs or lost the independent queue")
	}
}

func TestGoalToolAdoptionPreemptsResearchRead(t *testing.T) {
	for _, tc := range []struct{ query, stop string }{
		{"/autoresearch", "command"}, {"/autoresearch next experiment", "button"},
		{"/autoresearch off", "command"}, {"/autoresearch off", "button"},
		{"/stop", "already requested"},
	} {
		t.Run(tc.query+"/"+tc.stop, func(t *testing.T) {
			// Supply the fixture goal identity used by abort_and_restore_queue.
			t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL", "budget")
			w, _, trace := researchWorker(t, "autoresearch")
			fastRoot(t, w)
			client := w.client
			nativeInput(t, w, 101, "/followup independent", false)
			// Invalidate the cached mode-off proof without changing the session.
			nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "unrelated"})
			researchEventBarrier(t, w)
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			nativeInput(t, w, 102, tc.query, false)
			waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			queueGoalToolCreate(t, w)
			if !w.consumeRPCPrefix(client, client.QueuedEventSequence()) || w.steerFence.goal == nil || w.research.control != nil {
				t.Fatal("mode lookup retained control after Goal adoption")
			}
			if tc.query != "/stop" && queueState(t, w, 102) != "cancelled" {
				t.Fatal("superseded mode lookup was not cancelled")
			}
			want := "cancelled"
			switch tc.stop {
			case "command":
				nativeInput(t, w, 103, "/stop", false)
			case "button":
				want = "pending"
				token := w.newProgressStopToken()
				w.confirms[token] = confirmation{action: "stop", generation: w.binding.Generation, active: w.active, turn: w.turn, user: w.owner, messageID: 90, expires: time.Now().Add(time.Minute)}
				clickKeyboard(w, w.owner, token+":0")
			}
			drainControlOperations(t, w)
			if w.client != nil || w.research.disablePending || w.resumeFailed || queueState(t, w, 100) != "cancelled" || queueState(t, w, 101) != want ||
				researchTraceCount(trace, "abort_and_restore_queue", "") != 1 || researchTraceCount(trace, "abort", "") != 0 || researchTraceCount(trace, "prompt", tc.query) != 0 {
				t.Fatal("Goal Stop was blocked, ran as research, or changed the independent queue policy")
			}
		})
	}
}

func TestLoopStopWhileNamePending(t *testing.T) {
	for _, mode := range []string{"ack", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL_HOLD_NAME", "1")
			w, trace := goalFixture(t, "running")
			fastRoot(t, w)
			w.steerFence = steerFence{active: true, run: &nativeRun{op: "loop", session: w.sessionID, epoch: w.client.CommandCatalog().Epoch}}
			nativeInput(t, w, 101, "/name pending", false)
			waitFixtureRPCTrace(t, trace, "goal_name_waiting", "")
			nativeInput(t, w, 102, "/stop", false)
			if w.controlOp != controlAbort || w.nameStopDeadline.IsZero() {
				t.Fatal("name prevented Loop stop")
			}
			if mode == "timeout" {
				w.nameStopTimedOut(w.nameStopDeadline)
				if w.client != nil || queueState(t, w, 100) != "uncertain" {
					t.Fatal("loop kept running behind a stalled name change")
				}
				return
			}
			nativeRPC(t, w, "fixture_goal_release_name", nil)
			nativeUntil(t, w, func() bool { return w.client == nil && !w.taskActive() })
			if queueState(t, w, 100) != "cancelled" || researchTraceCount(trace, "abort", "") != 1 {
				t.Fatal("loop stop did not survive the name ACK")
			}
		})
	}
}

func TestGoalStopWhileNamePending(t *testing.T) {
	for _, mode := range []string{"ack", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL_HOLD_NAME", "1")
			w, trace := goalFixture(t, "running")
			fixtureStartGoal(t, w)
			nativeInput(t, w, 101, "/followup independent work", false)
			nativeInput(t, w, 102, "/name pending title", false)
			waitFixtureRPCTrace(t, trace, "goal_name_waiting", "")
			nativeInput(t, w, 103, "/stop", false)
			goal := w.steerFence.goal
			if goal == nil || goal.stopDeadline.IsZero() || w.controlOp != controlAbort || queueState(t, w, 101) != "cancelled" {
				t.Fatal("Stop did not claim the goal and clear waiting work while naming was pending")
			}
			if mode == "timeout" {
				w.goalStopTimedOut(goal.stopDeadline)
				if w.client != nil || queueState(t, w, 100) != "uncertain" {
					t.Fatal("Stop did not retire a runtime still blocked by naming at the deadline")
				}
				return
			}
			nativeRPC(t, w, "fixture_goal_release_name", nil)
			w.operationReturned(waitOperation(t, w))
			if w.controlOp != controlAbort {
				t.Fatal("A naming ACK released the pending Stop")
			}
			nativeUntil(t, w, func() bool { return w.client == nil && !w.taskActive() })
			if queueState(t, w, 100) != "cancelled" || researchTraceCount(trace, "abort_and_restore_queue", "") != 1 {
				t.Fatal("Stop did not abort the goal after naming completed")
			}
		})
	}
}

func TestGoalRecoveryDoesNotReadmitPendingWork(t *testing.T) {
	db, err := store.Open(t.TempDir())
	requireStoreOK(t, err)
	t.Cleanup(func() { requireStoreOK(t, db.Close()) })
	b := testBridge(t, &Bridge{db: db, bot: telegram.User{Username: "fixture_bot"}})
	for i, text := range []string{
		"/goal review output", "/goal@fixture_bot:ReSuMe", "/goal status", "/goal", "/goal off", "/goal@another_bot resume",
		"/goal set next", "/goal budget off", "/goal show", "/goal pause",
	} {
		id := int64(i + 1)
		raw, err := json.Marshal(update(id, 11, text))
		requireStoreOK(t, err)
		requireStoreOK(t, db.Accept(id, raw))
	}
	requireStoreOK(t, b.cancelPendingPrompts("restore"))
	for i, want := range []string{"cancelled", "cancelled", "pending", "pending", "pending", "pending", "cancelled", "cancelled", "pending", "cancelled"} {
		var got string
		requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", i+1).Scan(&got))
		if got != want {
			t.Errorf("inbox %d = %q, want %q", i+1, got, want)
		}
	}
}

func TestGoalInvalidOperationsNeverBecomeObjectives(t *testing.T) {
	w, trace := goalFixture(t, "running")
	for i, arg := range []string{
		"set", "SET\uFEFF", "show more", "status now", "pause later", "resume one", "off now", "drop everything",
		"budget", "budget -1", "budget +3", "budget 0", "budget 1.2", "budget 12k", "budget 1e6",
		"budget 9007199254740992", "budget 1 2", "budget off\nresume",
	} {
		id := int64(i + 100)
		nativeInput(t, w, id, "/goal "+arg, false)
		if queueState(t, w, id) != "cancelled" || w.controlInProgress() || w.taskActive() {
			t.Fatalf("invalid goal argument %q reached native admission", arg)
		}
	}
	if researchTraceCount(trace, "goal", "create") != 0 || !strings.Contains(nativeOutputs(t, w), "/goal") {
		t.Fatal("invalid goal operation submitted a goal or failed to show usage")
	}
}

func TestGoalSetCreatesAndShowReadsRunningObjective(t *testing.T) {
	w, trace := goalFixture(t, "running")
	nativeInput(t, w, 100, "/goal@fixture_bot:SeT\tshow  this\nunchanged", true)
	nativeUntil(t, w, func() bool { return w.steerFence.goal != nil && w.steerFence.goal.accepted })
	root := w.steerFence.goal
	if root.objective != "show  this\nunchanged" || researchTraceCount(trace, "goal", "create") != 1 {
		t.Fatal("set failed to create the literal objective through structured goal admission")
	}
	nativeInput(t, w, 101, "/goal SHOW", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() })
	if queueState(t, w, 101) != "done" || !strings.Contains(nativeOutputs(t, w), "unchanged") || w.steerFence.goal != root {
		t.Fatal("show did not read the running goal without displacing its owner")
	}
	for i, arg := range []string{"pause", "budget off", "set another"} {
		id := int64(102 + i)
		nativeInput(t, w, id, "/goal "+arg, false)
		if queueState(t, w, id) != "cancelled" || w.steerFence.goal != root {
			t.Fatalf("%s interrupted the running goal", arg)
		}
	}
}

func TestGoalShowPausedAccounting(t *testing.T) {
	for _, language := range []i18n.Language{i18n.English, i18n.Chinese} {
		t.Run(string(language), func(t *testing.T) {
			w, _ := goalFixture(t, "budget")
			w.b.setLanguage(language)
			client := w.client
			want := strings.Join([]string{
				w.tr(i18n.Msg.GoalStatus, "paused", "budgeted task"),
				w.tr(i18n.Msg.GoalTokensUsed, 1234),
				w.tr(i18n.Msg.GoalBudget, "1000"),
				w.tr(i18n.Msg.GoalTokensRemaining, 0),
				w.tr(i18n.Msg.GoalTimeUsed, "1m5s"),
			}, "\n")
			for i, command := range []string{"/goal show", "/goal status", "/goal"} {
				id := int64(100 + i)
				before := nativeOutputs(t, w)
				nativeInput(t, w, id, command, false)
				nativeUntil(t, w, func() bool { return !w.controlInProgress() })
				got := strings.TrimPrefix(nativeOutputs(t, w), before)
				if queueState(t, w, id) != "done" || w.client != client || w.taskActive() || !strings.Contains(got, want) {
					t.Fatalf("%s did not report the paused goal's over-budget usage: %q, want %q", command, got, want)
				}
			}
		})
	}
}

func TestGoalShowOptionalAccounting(t *testing.T) {
	w := &worker{b: &Bridge{}}
	header := w.tr(i18n.Msg.GoalStatus, "active", "work")
	used := func(n int) string { return "\n" + w.tr(i18n.Msg.GoalTokensUsed, n) }
	budget := func(n string) string { return "\n" + w.tr(i18n.Msg.GoalBudget, n) }
	left := func(n int64) string { return "\n" + w.tr(i18n.Msg.GoalTokensRemaining, n) }
	elapsed := func(s string) string { return "\n" + w.tr(i18n.Msg.GoalTimeUsed, s) }
	for _, tc := range []struct{ name, fields, want string }{
		{"partial", `"tokensUsed":3,"tokenBudget":11,"timeUsedSeconds":3661`, used(3) + budget("11") + left(8) + elapsed("1h1m1s")},
		{"zero", `"tokensUsed":0,"tokenBudget":11,"timeUsedSeconds":0`, used(0) + budget("11") + left(11) + elapsed("0s")},
		{"exhausted", `"tokensUsed":11,"tokenBudget":11`, used(11) + budget("11") + left(0)},
		{"unbounded", `"tokensUsed":2,"timeUsedSeconds":null`, used(2) + budget("off")},
		{"absent", `"createdAt":1,"updatedAt":7001`, budget("off")},
		{"null", `"tokensUsed":null,"tokenBudget":null`, budget("off")},
		{"missing usage", `"tokenBudget":11,"remainingTokens":8`, budget("11")},
		{"bad usage", `"tokensUsed":-1,"tokenBudget":11,"timeUsedSeconds":1`, budget("11") + elapsed("1s")},
		{"bad budget", `"tokensUsed":2,"tokenBudget":"11","timeUsedSeconds":1.2`, used(2)},
		{"bad types", `"tokensUsed":"2","tokenBudget":0,"timeUsedSeconds":{}`, ""},
		{"overflow", `"tokensUsed":9007199254740992,"tokenBudget":11,"timeUsedSeconds":18446744073709551616`, budget("11")},
		{"large", `"tokensUsed":1,"tokenBudget":9007199254740991,"timeUsedSeconds":36000000000`, used(1) + budget("9007199254740991") + left(9007199254740990) + elapsed("10000000h0m0s")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{"sessionId":"s","goal":{"enabled":true,"mode":"active","goal":{"id":"g","status":"active","objective":"work",` + tc.fields + `}}}`)
			if got, ok := w.goalStatusText(raw, "s"); !ok || got != header+tc.want {
				t.Fatalf("goal status = %q, supported=%t, want %q", got, ok, header+tc.want)
			}
		})
	}
}

func TestGoalShowKeepsStrictStateBoundaries(t *testing.T) {
	w := &worker{b: &Bridge{}}
	raw := json.RawMessage(`{"sessionId":"s","goal":{"goal":{"id":"g","status":"active","objective":"work","tokenBudget":"off"}}}`)
	if _, _, ok := readGoalState(raw); ok {
		t.Fatal("malformed budget allowed a mutation preflight")
	}
	if _, ok := w.goalStatusText(raw, "other"); ok {
		t.Fatal("show exposed another session's goal")
	}
	for _, state := range []string{`{"sessionId":"s"}`, `{"sessionId":"s","goal":{}}`, `{"sessionId":"s","goal":{"goal":{"tokensUsed":0}}}`} {
		if _, ok := w.goalStatusText(json.RawMessage(state), "s"); ok {
			t.Fatalf("show accepted malformed goal state %s", state)
		}
	}
	if got, ok := w.goalStatusText(json.RawMessage(`{"sessionId":"s","goal":null}`), "s"); !ok || got != w.tr(i18n.Msg.GoalNone) {
		t.Fatalf("explicit no-goal state: got %q, supported=%t", got, ok)
	}
}

func TestGoalPausedRefusalsAndExplicitPause(t *testing.T) {
	w, trace := goalFixture(t, "budget")
	client := w.client
	command := func(id int64, text, state string) {
		t.Helper()
		nativeInput(t, w, id, text, false)
		nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() })
		if got := queueState(t, w, id); got != state || w.client != client {
			t.Fatalf("%s: inbox %s, expected %s without closing runtime", text, got, state)
		}
	}
	command(100, "/goal set other objective", "cancelled")
	command(101, "/goal budget 100", "cancelled")
	command(102, "/goal pause", "cancelled")
	command(103, "/goal resume", "done") // fixture transitions to budget-limited
	// A file named goal must never receive these builtin-only commands.
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "goal"})
	command(104, "/goal set other objective", "cancelled")
	command(105, "/goal budget off", "cancelled")
	command(106, "/goal pause", "done")
	command(107, "/goal show", "done")
	if researchTraceCount(trace, "goal", "pause") != 1 || researchTraceCount(trace, "goal", "resume") != 1 ||
		researchTraceCount(trace, "goal", "create") != 0 || researchTraceCount(trace, "goal", "drop") != 0 ||
		researchTraceCount(trace, "prompt", "/goal set other objective") != 0 || researchTraceCount(trace, "prompt", "/goal budget off") != 0 ||
		!strings.Contains(nativeOutputs(t, w), "budgeted task") {
		t.Fatal("goal controls replaced, resumed or lost the original paused objective")
	}
}

func TestGoalBuiltinWithoutActivationRetiresOwner(t *testing.T) {
	for _, tc := range []struct{ arg, wire string }{
		{"set replacement", "/goal set replacement"},
		{"BuDgEt 000042", "/goal budget 42"},
		{"budget OFF", "/goal budget off"},
	} {
		t.Run(tc.arg, func(t *testing.T) {
			w, trace := goalFixture(t, "budget")
			nativeInput(t, w, 100, "/goal resume", false)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() })
			// Advertise /goal but let the fixture handle it as an ordinary prompt.
			nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "goal", "sourceName": "goal", "source": "builtin"})
			// Test the missing activation after a write, not a stale preflight.
			// The forwarder releases byte credit after the actor receives the frame.
			researchBarrier(t, w)
			waitFor(t, func() bool { return !w.client.BufferedOutput() })
			nativeInput(t, w, 101, "/goal "+tc.arg, true)
			w.operationReturned(waitOperation(t, w))
			if w.active != 101 || w.steerFence.goal == nil || queueState(t, w, 101) != "submitted" {
				t.Fatal("potential continuation had no durable goal owner at submission")
			}
			w.operationReturned(waitOperation(t, w))
			if queueState(t, w, 101) != "uncertain" || w.client != nil || researchTraceCount(trace, "prompt", tc.wire) != 1 ||
				researchTraceCount(trace, "goal", "drop") != 0 || researchTraceCount(trace, "goal", "create") != 0 {
				t.Fatal("uncorroborated goal ACK was accepted, replayed, or replaced via drop/create")
			}
		})
	}
}

func TestGoalBuiltinRequiresMatchingMutationInAckPrefix(t *testing.T) {
	budget := uint64(9007199254740991)
	g := &nativeGoal{ID: "old", Objective: "same objective", Status: "active", TokenBudget: &budget}
	root := goalRoot{op: "set", previousID: "old", objective: g.Objective}
	if root.matchesActivation(g) {
		t.Fatal("old objective accounting update was mistaken for a replacement")
	}
	g.ID = "replacement"
	if !root.matchesActivation(g) {
		t.Fatal("new goal ID with the requested objective was not recognized")
	}
	op, text := parseGoalArguments("budget 9007199254740991")
	root = goalRoot{op: op, id: g.ID, objective: g.Objective, budget: text}
	ack := operationResult{events: 5, data: json.RawMessage(`{"agentInvoked":false}`)}
	if !root.matchesActivation(g) || root.acceptedStart(ack) {
		t.Fatal("local ACK alone confirmed a goal budget")
	}
	root.activated, root.activatedAt = true, 6
	if root.acceptedStart(ack) {
		t.Fatal("post-ACK goal update confirmed an earlier command")
	}
	ack.events = 6
	if !root.acceptedStart(ack) {
		t.Fatal("budget update with local ACK was not recognized")
	}
	g.TokenBudget = nil
	if root.matchesActivation(g) {
		t.Fatal("unlimited budget was mistaken for a bounded one")
	}
}

func TestGoalOutputStartsAtNativeActivation(t *testing.T) {
	w, _ := goalFixture(t, "foreign")
	nativeRPC(t, w, "fixture_goal_state_action", map[string]any{"action": "old-output"})
	nativeInput(t, w, 100, "/goal run this goal", false)
	w.operationReturned(waitOperation(t, w)) // Old events are in the reader, not in the actor.
	if queueState(t, w, 100) != "submitted" {
		t.Fatal("settled old turn prevented goal admission")
	}
	nativeUntil(t, w, func() bool { return !w.taskActive() })
	if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "goal answer" {
		t.Fatal("preflight or pre-activation output was attributed to the new goal")
	}
}

func TestGoalSessionRoundTripInvalidatesOwner(t *testing.T) {
	w, _ := goalFixture(t, "running")
	fixtureStartGoal(t, w)
	nativeRPC(t, w, "fixture_goal_session_roundtrip", nil)
	if w.client.CommandCatalog().SessionID != w.sessionID {
		t.Fatal("fixture did not return to the original session before actor delivery")
	}
	nativeUntil(t, w, func() bool { return w.client == nil })
	if queueState(t, w, 100) != "uncertain" || strings.Contains(nativeOutputs(t, w), "foreign session text") {
		t.Fatal("goal retained ownership across a native session round trip")
	}
}

func TestGoalRejectedAfterMutationRetiresRuntime(t *testing.T) {
	w, _ := goalFixture(t, "rejected")
	nativeInput(t, w, 100, "/goal run this goal", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() })
	if queueState(t, w, 100) != "uncertain" || w.client != nil {
		t.Fatal("failed goal acknowledgment after mutation reused the runtime")
	}
}

func TestGoalPlanPreflightExplainsConflict(t *testing.T) {
	for _, lang := range []i18n.Language{i18n.English, i18n.Chinese} {
		t.Run(string(lang), func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "on")
			w, trace := goalFixture(t, "running")
			w.b.setLanguage(lang)
			nativeInput(t, w, 100, "/goal run", false)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if queueState(t, w, 100) != "cancelled" || researchTraceCount(trace, "goal", "create") != 0 || !strings.Contains(nativeOutputs(t, w), w.tr(i18n.Msg.GoalPlanMode)) {
				t.Fatal("Plan conflict did not explain why the goal was refused before submission")
			}
		})
	}
}

func TestGoalPromptDroppedBeforeFirstTurn(t *testing.T) {
	for _, op := range []string{"set", "guided", "loop"} {
		for _, status := range []string{"error", "aborted"} {
			t.Run(op+"/"+status, func(t *testing.T) {
				w, _ := goalFixture(t, "running")
				fastRoot(t, w)
				w.activeInputKind = queuedNativeCommand
				epoch := w.client.CommandCatalog().Epoch
				w.steerFence = steerFence{active: true}
				if op != "loop" {
					w.steerFence.goal = &goalRoot{op: op, session: w.sessionID, epoch: epoch, activated: true, accepted: true}
				}
				if op != "set" {
					w.steerFence.run = &nativeRun{op: op, session: w.sessionID, epoch: epoch}
				}
				result := func(id string) {
					w.event([]byte(fmt.Sprintf(`{"type":"prompt_result","agentInvoked":true,"id":%q,"status":%q}`, id, status)))
				}
				result("another-request")
				if !w.taskActive() || w.client == nil {
					t.Fatal("foreign prompt result retired the current root")
				}
				result(w.rootRequestID)
				if w.taskActive() || w.client != nil || queueState(t, w, 100) != "uncertain" || len(w.queue) != 0 {
					t.Fatal("dropped prompt was reported successful, stranded or replayed")
				}
			})
		}
	}
}

func TestGoalAdmissionRejectionKeepsRuntime(t *testing.T) {
	for _, tc := range []struct{ mode, notice string }{
		{"disabled", "Enable goal.enabled"},
		{"plan-mode", "Exit plan mode"},
		{"no-tools", "unavailable in a --no-tools session"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			w, _ := goalFixture(t, tc.mode)
			client := w.client
			nativeInput(t, w, 100, "/goal run this goal", false)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() })
			if queueState(t, w, 100) != "cancelled" || w.client != client || !strings.Contains(nativeOutputs(t, w), tc.notice) {
				t.Fatal("Known pre-write rejection did not preserve the runtime or explain the reason")
			}
		})
	}
}

func TestGoalCreateExplainsExistingGoal(t *testing.T) {
	for _, language := range []i18n.Language{i18n.English, i18n.Chinese} {
		t.Run(string(language), func(t *testing.T) {
			w, trace := goalFixture(t, "budget")
			w.b.setLanguage(language)
			client := w.client
			command := func(id int64, text string) {
				t.Helper()
				nativeInput(t, w, id, text, false)
				nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() })
			}
			command(100, "/goal replacement")
			paused := nativeOutputs(t, w)
			if queueState(t, w, 100) != "cancelled" || !strings.Contains(paused, "/goal resume") || !strings.Contains(paused, "/goal off") || strings.Contains(paused, "goal.enabled") {
				t.Fatalf("missing paused goal guidance: %q", paused)
			}
			command(101, "/goal resume")
			before := nativeOutputs(t, w)
			command(102, "/goal replacement")
			limited := strings.TrimPrefix(nativeOutputs(t, w), before)
			if queueState(t, w, 102) != "cancelled" || !strings.Contains(limited, "budget-limited") || !strings.Contains(limited, "/goal set") || !strings.Contains(limited, "/goal off") || strings.Contains(limited, "/goal resume") {
				t.Fatalf("wrong guidance for a budget-limited goal: %q", limited)
			}
			if w.client != client || researchTraceCount(trace, "goal", "create") != 0 || researchTraceCount(trace, "goal", "drop") != 0 {
				t.Fatal("attempting to replace a goal changed the runtime or sent a mutation")
			}
		})
	}
}

func TestGoalBudgetLimitedResumeKeepsRuntime(t *testing.T) {
	w, _ := goalFixture(t, "budget")
	client := w.client
	nativeInput(t, w, 100, "/goal resume", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() })
	if queueState(t, w, 100) != "done" || w.client != client || !strings.Contains(nativeOutputs(t, w), "budget-limited") {
		t.Fatal("legal budget-limited resume was not reported as confirmed")
	}
}

func TestGoalPreflightExcludesRestoredAutoresearch(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL", "running")
	t.Setenv("OMP_TELEGRAM_FIXTURE_AUTORESEARCH_MODE", "on")
	w, _, trace := researchWorker(t, "autoresearch")
	client := w.client
	nativeInput(t, w, 100, "/goal run this goal", false)
	nativeInput(t, w, 101, "/autoresearch off", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() })
	if queueState(t, w, 100) != "cancelled" || queueState(t, w, 101) != "cancelled" || w.client != client ||
		researchTraceCount(trace, "goal", "create") != 0 || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
		t.Fatal("goal preflight did not prove that research was off, or research control interrupted preflight")
	}
}

func TestGoalPreflightPreservesRootlessAsk(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL", "running")
	w, _, trace := askTestWorker(t)
	nativeRPC(t, w, "fixture_finish_root", nil)
	nativeUntil(t, w, func() bool { return !w.taskActive() })
	askTestEvent(t, w, map[string]any{"id": "rootless-editor", "method": "editor", "title": "Idle question"})
	if w.ask == nil || w.taskActive() {
		t.Fatal("fixture did not open a rootless Ask")
	}
	nativeInput(t, w, 101, "/goal run this goal", false)
	if w.ask == nil || queueState(t, w, 101) != "cancelled" || researchTraceCount(trace, "goal", "create") != 0 {
		t.Fatal("goal displaced the pending Ask")
	}
}

func TestGoalPreflightLeavesUnavailableShortcutRetryable(t *testing.T) {
	w, trace := goalFixture(t, "running")
	configureFinalActionFixture(w)
	w.b.cfg.FinalActions[0].Command = "/goal resume"
	nativeInput(t, w, 100, "make a reply", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
	deliverReplies(t, w)
	messageID, actions := readFinalActionFixture(t, w)
	for _, id := range []int64{101, 102} {
		w.handleFinalAction(finalActionIncoming(t, w, id, messageID, actions[0].Token))
		nativeUntil(t, w, func() bool { return !w.controlInProgress() })
		if queueState(t, w, id) != "cancelled" {
			t.Fatalf("click %d did not reach the no-paused-goal check", id)
		}
	}
	nativeInput(t, w, 103, "/goal off", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() })
	if queueState(t, w, 103) != "cancelled" || researchTraceCount(trace, "goal", "drop") != 0 || !strings.Contains(nativeOutputs(t, w), "No native goal is visible") {
		t.Fatal("drop reported removal without a visible goal")
	}
}

func TestGoalFinalPauseRoutesNewInputToIndependentTask(t *testing.T) {
	w, trace := goalFixture(t, "running")
	fixtureStartGoal(t, w)
	nativeRPC(t, w, "fixture_goal_state_action", map[string]any{"action": "hold-pause"})
	nativeRPC(t, w, "fixture_finish_root", nil)
	nativeUntil(t, w, func() bool { return w.steerFence.goal != nil && w.steerFence.goal.pausing })
	waitFixtureRPCTrace(t, trace, "goal_pause_waiting", "")
	nativeInput(t, w, 101, "independent after pause", false)
	if len(w.deferredSteers) != 0 || len(w.queue) != 1 || w.queue[0].id != 101 {
		t.Fatal("input after final pause entered the goal's steer queue")
	}
	nativeRPC(t, w, "fixture_goal_release_pause", nil)
	nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
	if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "root completed" || researchBody(t, w, 101) != "answer: independent after pause" {
		t.Fatal("goal and independent input did not settle with separate replies")
	}
}

func TestGoalCompletionRacingPause(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{{"pause-completion", "done"}, {"pause-null", "uncertain"}} {
		t.Run(tc.mode, func(t *testing.T) {
			w, _ := goalFixture(t, tc.mode)
			fixtureStartGoal(t, w)
			client := w.client
			nativeRPC(t, w, "fixture_finish_root", nil)
			nativeUntil(t, w, func() bool { return w.steerFence.goal != nil && w.steerFence.goal.pausing })
			// Apply the ACK ahead of the completion frames already on the wire.
			w.operationReturned(waitOperation(t, w))
			nativeUntil(t, w, func() bool { return !w.taskActive() })
			if queueState(t, w, 100) != tc.want || (w.client == client) != (tc.want == "done") {
				t.Fatal("A null pause ACK did not require matching native completion evidence")
			}
			if tc.want == "done" && researchBody(t, w, 100) != "root completed\n\nextension completed the goal before pause" {
				t.Fatal("The completing wake did not retain the goal's reply owner")
			}
		})
	}
}

func TestGoalSettlementRetryReleasesFollowup(t *testing.T) {
	for _, scenario := range []string{"settled-before-busy-result", "busy-without-event", "probe-timeout", "stale-pause"} {
		t.Run(scenario, func(t *testing.T) {
			w, trace := goalFixture(t, "running")
			fixtureStartGoal(t, w)
			nativeInput(t, w, 101, "/followup independent work", false)
			busyOnce := func() {
				nativeRPC(t, w, "fixture_goal_state_action", map[string]any{"action": "busy-once"})
			}
			if scenario != "stale-pause" {
				busyOnce()
			}
			nativeRPC(t, w, "fixture_finish_root", nil)
			nativeUntil(t, w, func() bool { return w.steerFence.terminalSeen })
			// Hold the snapshot outside the actor to control its order relative to events.
			var probe steerProbeResult
			select {
			case probe = <-w.steerFence.probeResults:
			case <-time.After(3 * time.Second):
				t.Fatal("missing first goal probe")
			}
			if probe.err != nil || probe.settled != (scenario == "stale-pause") {
				t.Fatalf("unexpected first probe: settled=%t err=%v", probe.settled, probe.err)
			}
			switch scenario {
			case "settled-before-busy-result":
				nativeRPC(t, w, "fixture_goal_settled", nil)
				consumed := w.consumeRPCPrefix(w.client, w.client.QueuedEventSequence())
				if !consumed {
					t.Fatal("lost session_settled")
				}
			case "probe-timeout":
				probe.err = context.DeadlineExceeded
			case "stale-pause":
				busyOnce() // The final pre-pause read no longer confirms idle.
			}
			w.steeredQuiescenceFinished(probe)
			if scenario == "stale-pause" {
				w.operationReturned(waitOperation(t, w))
			}
			if queueState(t, w, 100) != "submitted" || queueState(t, w, 101) != "pending" || researchTraceCount(trace, "goal", "pause") != 0 {
				t.Fatal("goal paused or released the queue without fresh idle evidence")
			}
			if scenario != "settled-before-busy-result" {
				w.steeredTick(time.Now())
			}
			if w.steerFence.probeCancel == nil {
				t.Fatal("settlement notification or next tick did not start a fresh probe")
			}
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if queueState(t, w, 100) != "done" || researchTraceCount(trace, "goal", "pause") != 1 || researchBody(t, w, 101) != "answer: independent work" {
				t.Fatal("fresh settlement did not pause the goal once and release independent work")
			}
		})
	}
}

func TestGoalPauseRechecksAfterBlockedMutationLane(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL_HOLD_NAME", "1")
	w, trace := goalFixture(t, "running")
	fixtureStartGoal(t, w)
	nativeInput(t, w, 101, "/name pending title", false)
	waitFixtureRPCTrace(t, trace, "goal_name_waiting", "")
	nativeRPC(t, w, "fixture_finish_root", nil)
	nativeUntil(t, w, func() bool { return w.steerFence.goal.pausing })
	nativeRPC(t, w, "fixture_goal_begin_completing_wake", nil)
	nativeRPC(t, w, "fixture_goal_release_name", nil)
	w.operationReturned(waitOperation(t, w)) // Naming releases the mutation lane.
	w.operationReturned(waitOperation(t, w)) // Revalidation sees the still-open completing wake.
	if queueState(t, w, 100) != "submitted" || researchTraceCount(trace, "goal", "pause") != 0 {
		t.Fatal("The stale idle snapshot paused or finalized the completing native wake")
	}
	nativeRPC(t, w, "fixture_goal_end_completing_wake", nil)
	nativeUntil(t, w, func() bool { return !w.taskActive() })
	if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "root completed\n\ncompleted in the wake" || researchTraceCount(trace, "goal", "pause") != 0 {
		t.Fatal("The completing wake did not finish normally without a pause")
	}
}

func TestGoalFinalStatusYieldsToQueuedNativeWake(t *testing.T) {
	w, _ := goalFixture(t, "running")
	fixtureStartGoal(t, w)
	client := w.client
	nativeRPC(t, w, "fixture_goal_complete_live_run", nil)
	if !w.consumeRPCPrefix(client, client.QueuedEventSequence()) || !w.steerFence.terminalSeen {
		t.Fatal("fixture did not deliver the initial terminal turn")
	}
	w.finishReplyWithStatus(false)
	oldSample := receiveReplyStatus(t, w)
	nativeRPC(t, w, "fixture_goal_status_wake", nil)
	// The operation channel wins even though the wake is already queued.
	w.operationReturned(oldSample)
	if w.replyStatus.pending != nil || queueState(t, w, 100) != "submitted" {
		t.Fatal("The stale sample committed the goal before the wake settled")
	}
	nativeUntil(t, w, func() bool { return !w.taskActive() })
	if w.client != client || queueState(t, w, 100) != "done" ||
		researchBody(t, w, 100) != "goal completed despite lost receipt\n\nextension wake during final status" {
		t.Fatal("The wake lost task ownership while the final status was being sampled")
	}
}

func TestGoalSettlementWaitsForNativeConfirmation(t *testing.T) {
	for _, timing := range []string{"before-pause", "during-final-status"} {
		t.Run(timing, func(t *testing.T) {
			w, trace := goalFixture(t, "running")
			fixtureStartGoal(t, w)
			client := w.client
			if timing == "before-pause" {
				nativeRPC(t, w, "fixture_goal_confirm", nil)
				nativeRPC(t, w, "fixture_finish_root", nil)
				consumed := w.consumeRPCPrefix(client, client.QueuedEventSequence())
				if !consumed || !w.steerFence.terminalSeen {
					t.Fatal("fixture did not deliver the terminal turn")
				}
				w.steeredTick(time.Now())
				if w.steerFence.probeCancel != nil || researchTraceCount(trace, "goal", "pause") != 0 {
					t.Fatal("The goal proceeded toward pause with a pending confirmation")
				}
			} else {
				nativeRPC(t, w, "fixture_goal_complete_live_run", nil)
				consumed := w.consumeRPCPrefix(client, client.QueuedEventSequence())
				if !consumed || !w.steerFence.terminalSeen {
					t.Fatal("fixture did not deliver the terminal turn")
				}
				w.finishReplyWithStatus(false)
				oldSample := receiveReplyStatus(t, w)
				nativeRPC(t, w, "fixture_goal_confirm", nil)
				w.operationReturned(oldSample) // The dialog is already queued on the wire.
			}
			if queueState(t, w, 100) != "submitted" || !w.pendingNativeUI() || w.replyStatus.pending != nil {
				t.Fatal("Goal settlement did not yield to the native confirmation")
			}
			var button string
			for token, confirmation := range w.confirms {
				if confirmation.uiID == "goal-confirm" {
					button = token + ":0"
				}
			}
			if button == "" {
				t.Fatal("The extension's confirmation lost its Telegram button")
			}
			askTestCallback(w, w.owner, button)
			nativeUntil(t, w, func() bool { return !w.taskActive() })
			if w.client != client || queueState(t, w, 100) != "done" || !strings.Contains(researchBody(t, w, 100), "confirmed extension wake") {
				t.Fatal("Answering the confirmation did not resume the original goal task")
			}
		})
	}
}

func TestGoalExitDuringFinalStatusPreservesIndependentQueue(t *testing.T) {
	for _, mode := range []string{"idle-lane", "busy-lane"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL_HOLD_NAME", "1")
			w, trace := goalFixture(t, "running")
			fixtureStartGoal(t, w)
			client := w.client
			nativeRPC(t, w, "fixture_goal_complete_live_run", nil)
			consumed := w.consumeRPCPrefix(client, client.QueuedEventSequence())
			if !consumed || !w.steerFence.terminalSeen {
				t.Fatal("fixture did not deliver the terminal turn")
			}
			w.finishReplyWithStatus(false)
			oldSample := receiveReplyStatus(t, w)
			nativeInput(t, w, 101, "/followup independent after exit", false)
			if mode == "busy-lane" {
				nativeInput(t, w, 102, "/name pending title", false)
				waitFixtureRPCTrace(t, trace, "goal_name_waiting", "")
			}
			requireStoreOK(t, client.TerminateNow())
			w.failed()
			w.operationReturned(oldSample)
			if mode == "busy-lane" {
				w.operationReturned(waitOperation(t, w))
			}
			if w.client != nil || queueState(t, w, 100) != "done" || queueState(t, w, 101) != "pending" {
				t.Fatal("Runtime exit lost the confirmed answer or cancelled the independent queue")
			}
			w.dispatch()
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if researchBody(t, w, 101) != "answer: independent after exit" {
				t.Fatal("Preserved work did not run as independent work after reconnecting")
			}
		})
	}
}

func TestGoalAcceptsSameSessionWakeWithoutContinuationMarker(t *testing.T) {
	w, _ := goalFixture(t, "extension-wake")
	client := w.client
	nativeInput(t, w, 100, "/goal run this goal", false)
	nativeUntil(t, w, func() bool { return !w.taskActive() && !w.controlInProgress() })
	if w.client != client || queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "back from native extension wake" {
		t.Fatal("a same-session extension wake lost its goal owner")
	}
}

func TestGoalStopRejectsLaterWireEventsBeforeActorHandlesAck(t *testing.T) {
	w, _ := goalFixture(t, "abort-complete")
	fixtureStartGoal(t, w)
	nativeInput(t, w, 101, "/stop", false)
	result := waitOperation(t, w)
	// Consume beyond the ACK first, deliberately inverting the actor's ordering.
	if !w.consumeRPCPrefix(w.client, result.events+3) {
		t.Fatal("fixture did not keep the transport open for the post-ACK turn")
	}
	w.operationReturned(result)
	if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "finished before stop" {
		t.Fatal("post-ACK frames changed a confirmed goal result")
	}
}

func TestGoalStopPreservesAlreadyObservedError(t *testing.T) {
	w, _ := goalFixture(t, "abort-error")
	fixtureStartGoal(t, w)
	nativeInput(t, w, 101, "/stop", false)
	w.operationReturned(waitOperation(t, w))
	if queueState(t, w, 100) != "uncertain" || !strings.Contains(nativeOutputs(t, w), "finished before stop") {
		t.Fatal("Stop replaced a confirmed provider failure with cancellation")
	}
}

func TestGoalStopRetiresBlockedNativeLane(t *testing.T) {
	w, trace := goalFixture(t, "hold-abort")
	fixtureStartGoal(t, w)
	nativeInput(t, w, 101, "/stop", false)
	waitFixtureRPCTrace(t, trace, "abort_and_restore_queue", "")
	w.goalStopTimedOut(w.steerFence.goal.stopDeadline)
	if w.client != nil || queueState(t, w, 100) != "uncertain" {
		t.Fatal("blocked native Stop did not retire its runtime at the deadline")
	}
}

func TestGoalConfirmedOffRequiresDroppedEvent(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{{"budget", "done"}, {"drop-no-op", "uncertain"}} {
		t.Run(tc.mode, func(t *testing.T) {
			w, _ := goalFixture(t, tc.mode)
			nativeInput(t, w, 100, "/goal off", false)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if queueState(t, w, 100) != tc.want || (w.client != nil) != (tc.want == "done") {
				t.Fatal("drop outcome did not require an event for the expected goal")
			}
		})
	}
}

func TestGoalNativeDropReportsIncompleteAndKeepsReply(t *testing.T) {
	w, _ := goalFixture(t, "running")
	fixtureStartGoal(t, w)
	client := w.client
	nativeRPC(t, w, "fixture_goal_drop_live_run", nil)
	nativeUntil(t, w, func() bool { return !w.taskActive() })
	if w.client != client || queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "partial result before dropping the goal" {
		t.Fatal("Dropping the goal lost its confirmed reply or closed the runtime")
	}
	const notice = "OMP stopped running this goal (status: dropped). The goal has not been reported complete."
	if !strings.Contains(nativeOutputs(t, w), notice) {
		t.Fatal("Dropping the goal did not report the incomplete objective")
	}
}

func TestGoalMissingSteerReceiptDoesNotBlockConfirmedAnswer(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PENDING_STEER", "hold")
	w, _ := goalFixture(t, "running")
	fixtureStartGoal(t, w)
	nativeInput(t, w, 101, "queued guidance", false)
	nativeUntil(t, w, func() bool { return len(w.steers) == 1 && !w.rpcOperationActive })
	nativeRPC(t, w, "fixture_goal_complete_live_run", nil)
	nativeUntil(t, w, func() bool { return !w.steerFence.receiptDeadline.IsZero() })
	if queueState(t, w, 101) != "submitted" {
		t.Fatal("steer settled before its receipt grace expired")
	}
	nativeUntil(t, w, func() bool { return w.client == nil && !w.taskActive() })
	if queueState(t, w, 101) != "uncertain" || queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "goal completed despite lost receipt" {
		t.Fatal("a missing steer receipt blocked or invalidated the confirmed goal answer")
	}
}

func TestGoalNeverInheritsStaleResearchOwner(t *testing.T) {
	w, _ := goalFixture(t, "running")
	w.research.enabled = true
	fixtureStartGoal(t, w)
	if w.research.root {
		t.Fatal("goal has two owners because of stale research state")
	}
}

func TestGoalPreflightPreservesNativeConfirmation(t *testing.T) {
	w, trace := goalFixture(t, "running")
	w.owner = 7
	askTestEvent(t, w, map[string]any{"id": "old-confirm", "method": "confirm", "title": "Keep this confirmation?"})
	if !w.pendingNativeUI() {
		t.Fatal("fixture did not open the native confirmation")
	}
	nativeInput(t, w, 100, "/goal run this goal", false)
	if queueState(t, w, 100) != "cancelled" || !w.pendingNativeUI() || researchTraceCount(trace, "goal", "create") != 0 {
		t.Fatal("goal displaced the pending native confirmation")
	}
}

func TestRealOMPGoalCompatibility(t *testing.T) {
	binary := realOMPBinary(t)
	for _, scenario := range []string{"continuation", "completed", "dropped", "no-continuation", "commands", "stop-resume", "process-pause", "extension-wake", "disabled", "no-tools", "loop", "loop-off", "guided"} {
		t.Run(scenario, func(t *testing.T) {
			root, err := filepath.Abs(t.TempDir())
			requireStoreOK(t, err)
			for _, name := range []string{"home", "agent", "workspace", "sessions", "data", "tmp"} {
				requireStoreOK(t, os.MkdirAll(filepath.Join(root, name), 0700))
			}
			t.Setenv("HOME", filepath.Join(root, "home"))
			t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(root, "agent"))
			t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
			t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
			environment, err := omp.NewEnvironment("allowlist", []string{"HOME", "PI_CODING_AGENT_DIR", "TMPDIR", "PATH"}, nil)
			requireStoreOK(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			harness := &realOMPProvider{changed: make(chan struct{}, 1), errors: make(chan string, 1)}
			secondRound := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				serveGoalSmoke(w, r, harness, scenario, secondRound, ctx)
			}))
			t.Cleanup(server.Close)
			models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"apiKey":"local-smoke-placeholder","api":"openai-completions","models":[{"id":"gpt-5","name":"Goal smoke","reasoning":true,"input":["text"],"contextWindow":128000,"maxTokens":4096}]}}}`, server.URL+"/v1")
			requireStoreOK(t, os.WriteFile(filepath.Join(root, "agent", "models.yml"), []byte(models), 0600))
			modes := `["rpc"]`
			if scenario == "no-continuation" || scenario == "commands" {
				modes = `[]`
			}
			nativeConfig := filepath.Join(root, "native.yml")
			configText := fmt.Sprintf(`{"modelRoles":{"default":"openai/gpt-5"},"defaultThinkingLevel":"off","prewalk":{"enabled":false},"task":{"crossInstance":false},"goal":{"enabled":%t,"continuationModes":%s},"disabledProviders":["ollama","llama.cpp","lm-studio","apple"]}`, scenario != "disabled", modes)
			requireStoreOK(t, os.WriteFile(nativeConfig, []byte(configText), 0600))
			workspace := filepath.Join(root, "workspace")
			args := []string{"--config", nativeConfig, "--session-dir", filepath.Join(root, "sessions"), "--no-title", "--no-lsp", "--no-skills", "--no-rules"}
			switch scenario {
			case "disabled":
				args = append(args, "--tools", "write")
			case "no-tools":
				args = append(args, "--no-tools")
			default:
				args = append(args, "--tools", "goal,write")
			}
			if scenario == "extension-wake" {
				extension := filepath.Join(root, "goal-wake.ts")
				requireStoreOK(t, os.WriteFile(extension, []byte(`export default function (pi) {
	let sent = false;
	pi.on("agent_end", () => {
		if (sent) return;
		sent = true;
		pi.sendMessage({ customType: "bridge-goal-wake", content: "native extension wake", display: false },
			{ deliverAs: "nextTurn", triggerTurn: true });
	});
}
`), 0600))
				args = append(args, "-e", extension)
			} else {
				args = append(args, "--no-extensions")
			}
			db, err := store.Open(filepath.Join(root, "data"))
			requireStoreOK(t, err)
			oldTransport := http.DefaultTransport
			http.DefaultTransport = &fakeHTTP{}
			w := testWorker(t, &worker{
				b: testBridge(t, &Bridge{ctx: ctx, cfg: config.Config{
					OMP: binary, OMPArgs: [][]string{args}, OMPEnvironment: environment,
					DataDir: filepath.Join(root, "data"), WorkspaceRoot: workspace, QueueCapacity: 4, ProgressMode: "off",
				}, db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}, slots: make(chan struct{}, 1)}),
				key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel, confirms: make(map[string]confirmation),
			})
			t.Cleanup(func() {
				w.teardownWorker(true)
				w.background.Wait()
				http.DefaultTransport = oldTransport
				requireStoreOK(t, db.Close())
			})
			input := func(id int64, text string) { nativeInput(t, w, id, text, false) }
			until := func(ready func() bool) { realOMPUntil(t, w, harness, ready) }
			done := func(id int64) bool {
				t.Helper()
				switch state := queueState(t, w, id); state {
				case "done":
					return true
				case "pending", "submitted":
					return false
				default:
					t.Fatalf("inbox %d settled as %s; runtime connected=%t", id, state, w.client != nil)
					return false
				}
			}
			input(1, "/new "+workspace)
			until(func() bool { return w.nativeCatalog.cancel == nil })
			if w.client == nil {
				t.Fatalf("isolated native OMP did not start: %s", nativeOutputs(t, w))
			}
			if scenario == "loop" || scenario == "loop-off" {
				input(100, "/loop 1 inspect the sample output")
				until(func() bool {
					return harness.count() == 1 || w.client == nil || !w.controlInProgress() && !w.taskActive()
				})
				if harness.count() != 1 || !w.loopRunning() {
					t.Fatalf("native loop failed to start: %s", nativeOutputs(t, w))
				}
				input(101, "independent message")
				if queueState(t, w, 101) != "pending" || len(w.queue) != 1 {
					t.Fatal("plain input was captured by the active loop")
				}
				want := "loop answer 1\n\nloop answer 2"
				calls := 3
				if scenario == "loop-off" {
					input(102, "/loop off")
					until(func() bool { return done(102) })
					if queueState(t, w, 100) != "submitted" || harness.count() != 1 {
						t.Fatal("off ended the running turn or released the queue early")
					}
					want, calls = "loop answer 1", 2
				}
				close(secondRound)
				until(func() bool { return done(100) && done(101) })
				if harness.count() != calls || researchBody(t, w, 100) != want || researchBody(t, w, 101) != "independent reply" {
					t.Fatalf("loop crossed the task boundary: calls=%d body=%q next=%q", harness.count(), researchBody(t, w, 100), researchBody(t, w, 101))
				}
				return
			}
			if scenario == "guided" {
				input(100, "/guided_goal sample task")
				until(func() bool { return done(100) })
				if harness.count() != 1 || researchBody(t, w, 100) != "Which output should I verify?" {
					t.Fatal("guided interview lost its first reply")
				}
				input(101, "Verify the build and stop after two attempts")
				until(func() bool { return harness.count() == 4 || done(101) })
				if w.active != 101 || w.steerFence.goal == nil || w.steerFence.goal.id == "" {
					t.Fatalf("guided continuation: calls=%d active=%d owned=%t", harness.count(), w.active, w.steerFence.goal != nil)
				}
				input(102, "/followup independent message")
				close(secondRound)
				until(func() bool { return done(101) && done(102) })
				if harness.count() != 5 || researchBody(t, w, 101) != "goal created\n\nguided goal finished" || researchBody(t, w, 102) != "independent reply" {
					t.Fatal("guided continuation crossed the task boundary")
				}
				return
			}
			if scenario == "commands" {
				checkStatus := func(id int64, want string) {
					t.Helper()
					before := nativeOutputs(t, w)
					input(id, "/status")
					until(func() bool { return done(id) && !w.controlInProgress() })
					reply := strings.TrimPrefix(nativeOutputs(t, w), before)
					fields := statusFields(reply)
					state, _, _ := strings.Cut(fields["Goal"], " (")
					if fields["Todo"] != "0" {
						t.Fatal("expected an empty todo list in a fresh native session")
					}
					if state != want || strings.Contains(reply, "original") {
						t.Fatalf("unexpected /status goal summary, expected %s", want)
					}
				}
				checkStatus(10, "off")
				// With RPC continuation disabled, seed an active idle goal and
				// restore it between commands after the bridge's automatic pause.
				readGoal := func() *nativeGoal {
					t.Helper()
					raw, err := w.client.Call(ctx, "get_state", nil)
					requireStoreOK(t, err)
					_, g, ok := readGoalState(raw)
					if !ok || g == nil {
						t.Fatal("a goal control lost the native objective")
					}
					return g
				}
				_, err := w.client.Call(ctx, "goal", map[string]any{"op": "create", "objective": "original"})
				requireStoreOK(t, err)
				old := readGoal()
				checkStatus(11, "Active")
				for i, command := range []string{"budget 5000", "budget off", "pause", "set replacement"} {
					if i != 0 {
						_, err = w.client.Call(ctx, "goal", map[string]any{"op": "resume"})
						requireStoreOK(t, err)
					}
					id := int64(100 + i)
					input(id, "/goal "+command)
					until(func() bool { return done(id) })
					g := readGoal()
					if g.Status != "paused" {
						t.Fatalf("%s left an active objective after releasing the queue", command)
					}
					if i == 0 {
						checkStatus(12, "Paused")
					}
					if command == "set replacement" {
						if g.ID == old.ID || g.Objective != "replacement" || harness.count() != 1 || researchBody(t, w, id) != "replacement answer" {
							t.Fatal("replacement did not own exactly its new objective and first turn")
						}
					} else if g.ID != old.ID || g.Objective != old.Objective || harness.count() != 0 ||
						(i == 0 && g.budgetText() != "5000") || (i != 0 && g.TokenBudget != nil) {
						t.Fatalf("%s mutated the objective, lost the budget or ran a turn", command)
					}
				}
				return
			}
			input(100, "/goal inspect the sample output")
			switch scenario {
			case "process-pause":
				until(func() bool { return harness.count() == 1 && w.pendingSubmission == nil })
				client := w.client
				input(101, "/pause on")
				until(func() bool { return done(101) })
				input(102, "/followup independent message")
				close(secondRound)
				// Observe the model's tool request over the real reader before checking
				// that the in-flight call finished but the write is still parked.
				for {
					select {
					case event, open := <-client.Events():
						if !open {
							t.Fatal("paused OMP disconnected")
						}
						w.ingestEvent(event)
						var frame rpcEvent
						requireStoreOK(t, json.Unmarshal(event, &frame))
						if frame.Type != "message_end" || !strings.Contains(string(frame.Message), "pause-output.txt") {
							continue
						}
					case <-ctx.Done():
						t.Fatal("paused goal did not finish its in-flight model call")
					}
					break
				}
				w.b.cfg.IdleTimeout = time.Minute
				later := time.Now().Add(12 * time.Hour)
				w.probeStuckTask(later)
				w.releaseIdleRuntime(later)
				data, err := client.Call(ctx, "get_state", nil)
				requireStoreOK(t, err)
				var state struct{ Paused, IsStreaming bool }
				requireStoreOK(t, json.Unmarshal(data, &state))
				output := filepath.Join(workspace, "pause-output.txt")
				_, err = os.Stat(output)
				if !os.IsNotExist(err) || !state.Paused || !state.IsStreaming || !w.pause.active() || w.client != client || w.active != 100 || w.idleProbe.cancel != nil || harness.count() != 1 || queueState(t, w, 102) != "pending" {
					t.Fatal("pause lost goal ownership, ran a tool, dispatched queued work or started idle recovery")
				}
				input(103, "/pause off")
				until(func() bool { return done(103) && done(100) && done(102) })
				body, err := os.ReadFile(output)
				requireStoreOK(t, err)
				if w.client != client || w.pause.active() || strings.TrimSpace(string(body)) != "continued" || harness.count() != 4 || researchBody(t, w, 100) != "goal finished" || researchBody(t, w, 102) != "independent reply" {
					t.Fatal("continue did not finish the same goal before its queued follow-up")
				}
				// A completed goal removes itself; there is no remaining goal to drop.
				data, err = client.Call(ctx, "get_state", nil)
				requireStoreOK(t, err)
				_, remaining, supported := readGoalState(data)
				if !supported || remaining != nil {
					t.Fatal("continuing the process did not complete the original native goal")
				}
				return
			case "disabled", "no-tools":
				client := w.client
				until(func() bool { return !w.controlInProgress() && !w.taskActive() })
				wantNotice := "Enable goal.enabled"
				if scenario == "no-tools" {
					wantNotice = "unavailable in a --no-tools session"
				}
				state, output := queueState(t, w, 100), nativeOutputs(t, w)
				if state != "cancelled" || w.client != client || harness.count() != 0 || !strings.Contains(output, wantNotice) {
					t.Fatalf("refused goal: inbox=%s same_runtime=%t provider_calls=%d replies=%q", state, w.client == client, harness.count(), output)
				}
				return
			case "extension-wake":
				client := w.client
				until(func() bool { return done(100) })
				if w.client != client || harness.count() != 4 || researchBody(t, w, 100) != "initial goal answer\n\nextension goal answer" {
					t.Fatalf("extension wake lost its goal owner: calls=%d reply=%q", harness.count(), researchBody(t, w, 100))
				}
				written, err := os.ReadFile(filepath.Join(workspace, "goal-output.txt"))
				requireStoreOK(t, err)
				if string(written) != "written by OMP" {
					t.Fatalf("goal did not use configured write tool: %q", written)
				}
				return
			case "no-continuation":
				until(func() bool { return done(100) })
				if harness.count() != 0 || w.client == nil {
					t.Fatal("goal with continuation disabled ran a model turn or lost its session")
				}
				raw, err := w.client.Call(ctx, "get_state", nil)
				requireStoreOK(t, err)
				if _, native, supported := readGoalState(raw); !supported || native == nil || native.Status != "paused" {
					t.Fatal("goal without a turn was not paused before releasing the queue")
				}
			case "continuation":
				until(func() bool { return harness.count() == 3 })
				input(101, "/followup independent message")
				if queueState(t, w, 100) != "submitted" || queueState(t, w, 101) != "pending" {
					t.Fatal("first goal yield released the root or let a followup overtake it")
				}
				close(secondRound)
				until(func() bool { return done(100) && done(101) })
				if got := researchBody(t, w, 100); got != "first goal round\n\nsecond goal round" {
					t.Fatalf("goal root body = %q", got)
				}
				if got := researchBody(t, w, 101); got != "independent reply" || harness.count() != 4 {
					t.Fatalf("queued work = %q, calls = %d", got, harness.count())
				}
			case "completed", "dropped":
				client := w.client
				until(func() bool { return done(100) })
				wantBody := "goal finished"
				if scenario == "dropped" {
					wantBody = "partial result before dropping the goal"
				}
				if w.client != client || harness.count() != 2 || researchBody(t, w, 100) != wantBody {
					t.Fatal("native goal did not settle on its original runtime and root")
				}
				output := nativeOutputs(t, w)
				if strings.Contains(output, "The goal has not been reported complete.") != (scenario == "dropped") ||
					scenario == "dropped" && !strings.Contains(output, "status: dropped") {
					t.Fatalf("wrong goal outcome notice after %s: %q", scenario, output)
				}
				raw, err := w.client.Call(ctx, "get_state", nil)
				requireStoreOK(t, err)
				if _, native, supported := readGoalState(raw); !supported || native != nil {
					t.Fatalf("native goal was not cleared after %s", scenario)
				}
				return
			case "stop-resume":
				until(func() bool { return harness.count() == 1 && w.steerFence.goal != nil && w.steerFence.goal.accepted })
				input(109, "guidance to withdraw on stop")
				until(func() bool { return len(w.steers) == 1 && !w.rpcOperationActive })
				id := w.sessionID
				input(110, "/stop")
				until(func() bool { return w.client == nil && !w.controlInProgress() })
				if queueState(t, w, 100) != "cancelled" || queueState(t, w, 109) != "cancelled" || harness.count() != 1 {
					t.Fatalf("Stop: goal=%s steer=%s provider_calls=%d", queueState(t, w, 100), queueState(t, w, 109), harness.count())
				}
				input(111, "/goal replace the stopped goal")
				until(func() bool { return !w.controlInProgress() && !w.taskActive() })
				notice := nativeOutputs(t, w)
				if queueState(t, w, 111) != "cancelled" || !strings.Contains(notice, "paused goal") || !strings.Contains(notice, "/goal resume") || !strings.Contains(notice, "/goal off") {
					t.Fatalf("missing guidance after stopping a goal: %q", notice)
				}
				input(112, "/goal status")
				until(func() bool { return done(112) })
				if w.sessionID != id || harness.count() != 1 {
					t.Fatal("replacement or status switched session or resumed the goal")
				}
				input(113, "/goal resume")
				until(func() bool { return done(113) })
				got := researchBody(t, w, 113)
				if got != "resumed goal reply" || harness.count() != 2 {
					t.Fatalf("resumed work = %q, calls = %d", got, harness.count())
				}
			}
			input(120, "/goal off")
			until(func() bool { return done(120) })
			raw, err := w.client.Call(ctx, "get_state", nil)
			requireStoreOK(t, err)
			if _, native, supported := readGoalState(raw); !supported || native != nil {
				t.Fatal("goal off did not remove the saved goal")
			}
		})
	}
}

func serveGoalSmoke(w http.ResponseWriter, r *http.Request, h *realOMPProvider, scenario string, secondRound <-chan struct{}, ctx context.Context) {
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
		_, _ = fmt.Fprint(w, `{"object":"list","data":[{"id":"gpt-5","object":"model"}]}`)
		return
	}
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Stream bool `json:"stream"`
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil || !req.Stream {
		h.reject(w, "unexpected goal provider request")
		return
	}
	h.mu.Lock()
	h.calls++
	stage := h.calls
	h.mu.Unlock()
	select {
	case h.changed <- struct{}{}:
	default:
	}
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(delta map[string]any, finish any) {
		chunk, _ := json.Marshal(map[string]any{"id": "goal-smoke", "object": "chat.completion.chunk", "model": "gpt-5", "created": 1,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
		w.(http.Flusher).Flush()
	}
	emitTool := func(name, arguments string) {
		emit(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call-goal-%d", stage), "type": "function", "function": map[string]any{"name": name, "arguments": arguments}}}}, nil)
		emit(map[string]any{}, "tool_calls")
	}
	text := ""
	switch {
	case scenario == "guided" && stage == 1:
		text = "Which output should I verify?"
	case scenario == "guided" && stage == 2:
		emitTool("goal", `{"op":"create","objective":"Verify the build and stop after two attempts"}`)
	case scenario == "guided" && stage == 3:
		text = "goal created"
	case scenario == "guided" && stage == 4:
		select {
		case <-secondRound:
		case <-r.Context().Done():
			return
		case <-ctx.Done():
			return
		}
		text = "guided goal finished"
	case scenario == "guided" && stage == 5 && len(req.Messages) != 0 && strings.Contains(realOMPContentText(req.Messages[len(req.Messages)-1].Content), "independent message"):
		text = "independent reply"
	case scenario == "loop" || scenario == "loop-off":
		if stage == 1 {
			select {
			case <-secondRound:
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			}
		}
		if stage > 3 || len(req.Messages) == 0 {
			h.reject(w, "loop exceeded its iteration limit")
			return
		}
		last := realOMPContentText(req.Messages[len(req.Messages)-1].Content)
		switch {
		case strings.Contains(last, "independent message"):
			text = "independent reply"
		case strings.Contains(last, "inspect the sample output"):
			text = fmt.Sprintf("loop answer %d", stage)
		default:
			h.reject(w, "loop changed the submitted prompt")
			return
		}
	case scenario == "commands" && stage == 1:
		text = "replacement answer"
	case scenario == "extension-wake" && stage == 1:
		text = "initial goal answer"
	case scenario == "extension-wake" && stage == 2:
		woke := false
		for _, msg := range req.Messages {
			if strings.Contains(realOMPContentText(msg.Content), "native extension wake") {
				woke = true
				break
			}
		}
		if !woke {
			h.reject(w, "next goal turn did not come from the native extension")
			return
		}
		emitTool("write", `{"path":"goal-output.txt","content":"written by OMP"}`)
	case scenario == "extension-wake" && stage == 3:
		emitTool("goal", `{"op":"complete"}`)
	case scenario == "extension-wake" && stage == 4:
		text = "extension goal answer"
	case scenario == "process-pause" && stage == 1:
		select {
		case <-secondRound:
		case <-r.Context().Done():
			return
		case <-ctx.Done():
			return
		}
		emitTool("write", `{"path":"pause-output.txt","content":"continued"}`)
	case scenario == "process-pause" && stage == 2:
		emitTool("goal", `{"op":"complete"}`)
	case scenario == "process-pause" && stage == 3:
		text = "goal finished"
	case scenario == "process-pause" && stage == 4 && len(req.Messages) != 0 && strings.Contains(realOMPContentText(req.Messages[len(req.Messages)-1].Content), "independent message"):
		text = "independent reply"
	case scenario == "stop-resume" && stage == 1:
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
		return
	case scenario == "stop-resume" && stage == 2:
		text = "resumed goal reply"
	case (scenario == "continuation" || scenario == "completed" || scenario == "dropped") && stage == 1:
		arguments := `{"op":"get"}`
		if scenario == "completed" {
			arguments = `{"op":"complete"}`
		} else if scenario == "dropped" {
			arguments = `{"op":"drop"}`
		}
		emitTool("goal", arguments)
	case scenario == "completed" && stage == 2:
		text = "goal finished"
	case scenario == "dropped" && stage == 2:
		text = "partial result before dropping the goal"
	case scenario == "continuation" && stage == 2:
		text = "first goal round"
	case scenario == "continuation" && stage == 3:
		select {
		case <-secondRound:
		case <-r.Context().Done():
			return
		case <-ctx.Done():
			return
		}
		text = "second goal round"
	case scenario == "continuation" && stage == 4:
		for _, m := range req.Messages {
			if strings.Contains(realOMPContentText(m.Content), "independent message") {
				text = "independent reply"
				break
			}
		}
		if text == "" {
			h.reject(w, "unfinished goal was restarted instead of admitting the independent message")
			return
		}
	default:
		h.reject(w, "goal ran an unexpected provider turn")
		return
	}
	if text != "" {
		emit(map[string]any{"content": text}, nil)
		emit(map[string]any{}, "stop")
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}
