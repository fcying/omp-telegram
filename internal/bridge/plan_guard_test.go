package bridge

import (
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/i18n"
)

func TestPlanIdleReleaseRequiresCurrentDisabledSnapshot(t *testing.T) {
	for _, mode := range []string{"on", "off", "unknown-type", "new activity", "missing field", "different session"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", mode)
			w, _, command := setupWorkspaceWorker(t)
			w.b.cfg.IdleTimeout = time.Minute
			command("/new " + t.TempDir())
			client := w.client
			w.lastActivity = time.Now().Add(-2 * time.Minute)
			w.releaseIdleRuntime(time.Now())
			result := waitOperation(t, w)
			switch mode {
			case "new activity":
				w.touchActivity()
			case "missing field":
				result.data = []byte(`{"sessionId":"` + w.sessionID + `","isStreaming":false,"isCompacting":false,"isSettled":true}`)
			case "different session":
				result.data = []byte(`{"sessionId":"other","planModeEnabled":false,"isStreaming":false,"isCompacting":false,"isSettled":true}`)
			}
			w.operationReturned(result)
			if mode == "off" {
				if w.client != nil || !w.binding.Running {
					t.Fatal("disabled plan kept an idle runtime or closed its binding")
				}
			} else if client == nil || w.client != client {
				t.Fatal("unconfirmed idle check released the runtime")
			}
			if mode == "on" {
				w.releaseIdleRuntime(time.Now().Add(time.Hour))
				if w.rpcOperationActive {
					t.Fatal("idle plan was repeatedly polled without any activity")
				}
			}
		})
	}
}

func TestPlanRestartWarnsOnlyMatchingGenerationOnce(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	requireStoreOK(t, w.b.db.TrackPlan(w.binding, true))
	other := w.binding
	other.Generation++
	notice := w.tr(i18n.Msg.PlanReset)
	pending, err := w.b.db.NotifyPlanReset(other, notice)
	requireStoreOK(t, err)
	if pending || strings.Contains(nativeOutputs(t, w), notice) {
		t.Fatal("restart warning crossed a binding generation")
	}
	w.releaseRuntime(true)
	w.restoreBinding()
	w.restoreBinding()
	if w.client != nil || !w.plan.reset || strings.Count(nativeOutputs(t, w), notice) != 1 {
		t.Fatal("restart silently dropped Plan, launched OMP or duplicated the warning")
	}
}

func TestPlanResetRequiresChoiceAcrossRestarts(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
	w, trace := goalFixture(t, "running")
	requireStoreOK(t, w.b.db.TrackPlan(w.binding, true))
	w.releaseRuntime(true)
	nativeInput(t, w, 100, "must not execute", false)
	nativeCatalogReady(t, w)
	if !w.plan.reset || strings.Count(nativeOutputs(t, w), w.tr(i18n.Msg.PlanReset)) != 1 {
		t.Fatal("lazy resume lost the reset barrier or duplicated its notice")
	}
	for i, text := range []string{"/help", "/status", "/goal status"} {
		id := int64(101 + i)
		nativeInput(t, w, id, text, false)
		nativeUntil(t, w, func() bool { return !w.controlInProgress() })
		if queueState(t, w, id) != "done" || !w.plan.reset {
			t.Fatal("read-only input failed or acknowledged the mode change")
		}
	}
	w.releaseRuntime(true)
	w.restoreBinding()
	for i, text := range []string{"/followup task", "/goal task", "/loop 1 task", "/guided_goal task", "/plan", "/plan on task", "/review", "another task"} {
		id := int64(104 + i)
		nativeInput(t, w, id, text, false)
		if queueState(t, w, id) != "cancelled" || w.taskActive() || len(w.queue) != 0 {
			t.Fatalf("reset admitted %q", text)
		}
	}
	// The fixture has no Plan builtin. Explicit off is still possible after
	// verifying the same session reports planModeEnabled:false.
	nativeInput(t, w, 112, "/plan off", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() })
	if w.plan.reset || queueState(t, w, 112) != "done" || queueState(t, w, 100) != "cancelled" || researchTraceCount(trace, "prompt", "must not execute") != 0 {
		t.Fatal("explicit mode choice replayed old work or failed to clear the barrier")
	}
	w.releaseRuntime(true)
	nativeInput(t, w, 113, "resubmitted", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 113) == "done" })
	if researchTraceCount(trace, "prompt", "resubmitted") != 1 {
		t.Fatal("only the explicitly resubmitted task should execute")
	}
}

func TestPlanExplicitResumeSameSessionRequiresChoice(t *testing.T) {
	for _, phase := range []string{"active", "awaiting choice"} {
		t.Run(phase, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "on")
			w, _, trace := nativeWorker(t, "enabled")
			nativeCatalogReady(t, w)
			before := w.binding
			if phase == "awaiting choice" {
				w.releaseRuntime(true)
				w.restoreBinding()
			}
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
			nativeInput(t, w, 100, "/resume "+before.SessionID, false)
			nativeCatalogReady(t, w)
			if w.binding.Generation != before.Generation+1 || w.binding.Session != before.Session || w.sessionID != before.SessionID {
				t.Fatal("explicit resume did not replace the process for the same session file")
			}
			if !w.plan.reset || strings.Count(nativeOutputs(t, w), w.tr(i18n.Msg.PlanReset)) != 1 {
				t.Fatal("explicit resume lost the old generation's Plan choice or duplicated its notice")
			}
			nativeInput(t, w, 101, "blocked after resume", false)
			nativeInput(t, w, 102, "/plan off", false)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if queueState(t, w, 101) != "cancelled" || researchTraceCount(trace, "prompt", "blocked after resume") != 0 ||
				queueState(t, w, 102) != "done" || w.plan.reset {
				t.Fatal("explicit resume admitted unconfirmed work or failed to accept a verified choice")
			}
		})
	}
}

func TestPlanResearchOffRestoresBarrierOnlyOnColdStart(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	w.releaseRuntime(true)
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "on")
	for _, id := range []int64{100, 101} {
		// The first off restores a process reporting Plan on. The next reuses it.
		nativeInput(t, w, id, "/autoresearch off", false)
		nativeUntil(t, w, func() bool { return !w.controlInProgress() })
		if queueState(t, w, id) != "done" || !w.plan.supported || !w.plan.tracked || w.plan.reset {
			t.Fatal("research off lost live Plan state or treated a connected process as restarted")
		}
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
	for _, id := range []int64{102, 104} {
		w.releaseRuntime(true)
		nativeInput(t, w, id, "/autoresearch off", false)
		// Deliver before consuming the identity result, as the actor can.
		nativeInput(t, w, id+1, "queued during research restore", false)
		nativeUntil(t, w, func() bool { return !w.controlInProgress() })
		if queueState(t, w, id) != "done" || !w.plan.reset || strings.Count(nativeOutputs(t, w), w.tr(i18n.Msg.PlanReset)) != 1 {
			t.Fatal("research restore lost the pending Plan choice, repeated its notice or blocked off")
		}
		if queueState(t, w, id+1) != "cancelled" || researchTraceCount(trace, "prompt", "queued during research restore") != 0 {
			t.Fatal("research off released work queued before Plan recovery")
		}
	}
	nativeInput(t, w, 106, "blocked after research off", false)
	if queueState(t, w, 106) != "cancelled" || researchTraceCount(trace, "prompt", "blocked after research off") != 0 {
		t.Fatal("successful research off acknowledged the change of Plan mode")
	}
}

func TestPlanResearchRestoreFailureDoesNotConsumeNotice(t *testing.T) {
	for _, failure := range []string{"identity", "notice"} {
		t.Run(failure, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "on")
			w, _, trace := researchWorker(t, "autoresearch")
			w.releaseRuntime(true)
			if failure == "identity" {
				t.Setenv("OMP_TELEGRAM_FIXTURE_RESUME_MODEL", "identity")
			} else {
				_, err := w.b.db.DB.Exec(`CREATE TRIGGER reject_notice BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'outbox unavailable'); END`)
				requireStoreOK(t, err)
			}
			nativeInput(t, w, 100, "/autoresearch off", false)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if w.client != nil || len(w.b.slots) != 0 || !w.resumeFailed || !w.research.disablePending ||
				queueState(t, w, 100) != "uncertain" || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
				t.Fatal("failed Plan recovery leaked a runtime or proceeded with research off")
			}
			if failure == "notice" {
				_, err := w.b.db.DB.Exec(`DROP TRIGGER reject_notice`)
				requireStoreOK(t, err)
			}
			notice := w.tr(i18n.Msg.PlanReset)
			if strings.Contains(nativeOutputs(t, w), notice) {
				t.Fatal("unvalidated restore published a Plan reset")
			}
			pending, err := w.b.db.NotifyPlanReset(w.binding, notice)
			requireStoreOK(t, err)
			if !pending || strings.Count(nativeOutputs(t, w), notice) != 1 {
				t.Fatal("failed restore consumed the pending Plan warning")
			}
		})
	}
}

func TestPlanResetSurvivesWorkspaceMoveAndRestart(t *testing.T) {
	for _, phase := range []string{"active", "awaiting choice"} {
		t.Run(phase, func(t *testing.T) {
			w, _, trace := nativeWorker(t, "enabled")
			nativeCatalogReady(t, w)
			tracked := w.trackPlan(true)
			if !tracked {
				t.Fatal("failed to track Plan")
			}
			if phase == "awaiting choice" {
				w.releaseRuntime(true)
				w.restoreBinding()
			}
			nativeInput(t, w, 100, "/move "+t.TempDir(), false)
			nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" && !w.controlInProgress() })
			w.releaseRuntime(true)
			w.restoreBinding()
			if !w.plan.reset || strings.Count(nativeOutputs(t, w), w.tr(i18n.Msg.PlanReset)) != 1 {
				t.Fatal("move lost the pending choice or duplicated the reset notice")
			}
			nativeInput(t, w, 101, "do not run", false)
			if queueState(t, w, 101) != "cancelled" || researchTraceCount(trace, "prompt", "do not run") != 0 {
				t.Fatal("moved session executed work without a Plan choice")
			}
		})
	}
}

func TestPlanResetRemindsAfterTemporaryRelease(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
	w, trace := goalFixture(t, "running")
	requireStoreOK(t, w.b.db.TrackPlan(w.binding, true))
	w.releaseRuntime(true)
	for i := range 2 {
		id := int64(100 + i)
		nativeInput(t, w, id, "still blocked", false)
		nativeCatalogReady(t, w)
		if queueState(t, w, id) != "cancelled" || strings.Count(nativeOutputs(t, w), w.tr(i18n.Msg.PlanReset)) != i+1 || researchTraceCount(trace, "prompt", "still blocked") != 0 {
			t.Fatal("each rejected input needs exactly one notice, including after a temporary release")
		}
		w.releaseRuntime(true)
	}
}

func TestPlanResetShortcutCannotAuthorizeExecution(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
	w, messageID, token := favoriteCommandFixture(t, "/plan off")
	requireStoreOK(t, w.b.db.TrackPlan(w.binding, true))
	w.releaseRuntime(true)
	w.restoreBinding()
	w.handleFinalAction(finalActionIncoming(t, w, 40, messageID, token))
	nativeUntil(t, w, func() bool { return !w.controlInProgress() })
	nativeInput(t, w, 41, "do not run", false)
	if !w.plan.reset || queueState(t, w, 41) != "cancelled" || w.taskActive() {
		t.Fatal("an old shortcut cleared a reset without a direct mode choice")
	}
}

func TestPlanFollowupQuoteKeepsChoice(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
	w, trace := goalFixture(t, "running")
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan", "sourceName": "plan", "source": "builtin"})
	researchBarrier(t, w)
	nativeInput(t, w, 100, "/followup /plan on", true)
	nativeInput(t, w, 101, "only in plan", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() && len(w.queue) == 0 })
	if researchTraceCount(trace, "prompt", "/plan on") != 1 || queueState(t, w, 101) != "cancelled" || researchTraceCount(trace, "prompt", "only in plan") != 0 {
		t.Fatal("quoted mode change lost its admission barrier")
	}
}

func TestPlanExactColonCommandKeepsIdentity(t *testing.T) {
	w, _, trace := nativeWorker(t, "enabled")
	nativeCatalogReady(t, w)
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan:off", "sourceName": "plan:off", "source": "file"})
	researchBarrier(t, w)
	nativeInput(t, w, 100, "/plan:off", false)
	nativeUntil(t, w, func() bool { return !w.taskActive() && !w.controlInProgress() && len(w.queue) == 0 })
	if researchTraceCount(trace, "prompt", "/plan:off") != 1 || researchTraceCount(trace, "prompt", "/plan off") != 0 || w.plan.tracked {
		t.Fatal("an exact command was reinterpreted as a builtin toggle")
	}
}

func TestPlanTrackingFailureDoesNotSubmit(t *testing.T) {
	w, trace := goalFixture(t, "running")
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan", "sourceName": "plan", "source": "builtin"})
	researchBarrier(t, w)
	_, err := w.b.db.DB.Exec(`CREATE TRIGGER reject_plan BEFORE INSERT ON meta WHEN NEW.key LIKE 'plan:%' BEGIN SELECT RAISE(ABORT,'plan unavailable'); END`)
	requireStoreOK(t, err)
	nativeInput(t, w, 100, "/plan draft", false)
	if queueState(t, w, 100) != "cancelled" || researchTraceCount(trace, "prompt", "/plan draft") != 0 || w.taskActive() {
		t.Fatal("unrecorded plan crossed the submission boundary")
	}
}

func TestPlanRefreshPrecedesQueuedResearch(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
	w, _, trace := researchWorker(t, "autoresearch")
	// A just-finished Plan task exited planning while research was queued.
	nativeInput(t, w, 100, "wait", false)
	nativeUntil(t, w, func() bool { return w.taskRunning() && !w.rpcOperationActive })
	tracked := w.trackPlan(true)
	if !tracked {
		t.Fatal("cannot record prior Plan")
	}
	nativeInput(t, w, 101, "/autoresearch next", false)
	researchBarrier(t, w)
	nativeRPC(t, w, "fixture_finish_root", nil)
	nativeUntil(t, w, func() bool { return w.active == 101 || queueState(t, w, 101) == "cancelled" })
	if w.plan.tracked || queueState(t, w, 101) == "cancelled" {
		t.Fatal("stale Plan state rejected research after native exit")
	}
	waitFixtureRPCTrace(t, trace, "prompt", "/autoresearch next")
}

func TestPlanControlRechecksBuiltinOnWriter(t *testing.T) {
	for _, name := range []string{"plan", "loop"} {
		t.Run(name, func(t *testing.T) {
			w, _, trace := nativeWorker(t, "enabled")
			nativeCatalogReady(t, w)
			nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": name, "sourceName": name, "source": "builtin"})
			researchBarrier(t, w)
			requireStoreOK(t, w.b.db.Accept(100, []byte(`{"update_id":100}`)))
			text := "/" + name + " off"
			w.rpcOperationActive = true
			w.beginNativeControl(incoming{id: 100}, text)
			nativeRPC(t, w, "fixture_catalog_update", map[string]any{"removeName": name})
			if len(w.rpcOperations) != 1 || w.client.CommandCatalog().HasCommand(name) {
				t.Fatal("expected a queued control with its command removed")
			}
			w.rpcOperationActive = false
			w.dispatchRPCOperation()
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if queueState(t, w, 100) != "cancelled" || w.client == nil || researchTraceCount(trace, "prompt", text) != 0 {
				t.Fatal("withdrawn control was submitted or treated as uncertain")
			}
		})
	}
}

func TestPlanChoiceFencesQueuedWorkUntilVerified(t *testing.T) {
	for _, tc := range []struct {
		input, wire, mode string
		confirmed         bool
	}{
		{"/plan on", "/plan on", "off", false},
		{"/plan off", "/plan off", "on", false},
		{"/plan on", "/plan on", "missing", false},
		{"/plan@fixture_bot:ON", "/plan on", "on", true},
		{"/plan off", "/plan off", "off", true},
	} {
		t.Run(tc.input+"/"+tc.mode, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", tc.mode)
			w, trace := goalFixture(t, "running")
			nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan", "sourceName": "plan", "source": "builtin"})
			researchBarrier(t, w)
			nativeInput(t, w, 100, tc.input, false)
			nativeInput(t, w, 101, "work after mode change", false)
			if queueState(t, w, 101) != "pending" {
				t.Fatal("the next input bypassed the mode check")
			}
			nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.taskActive() && len(w.queue) == 0 })
			if researchTraceCount(trace, "prompt", tc.wire) != 1 {
				t.Fatal("mode change not sent exactly once")
			}
			calls := researchTraceCount(trace, "prompt", "work after mode change")
			if tc.confirmed {
				if calls != 1 || queueState(t, w, 101) != "done" || w.plan.tracked != (tc.mode == "on") || strings.Contains(nativeOutputs(t, w), w.tr(i18n.Msg.PlanChoiceConfirmed, tc.wire)) {
					t.Fatal("confirmed mode did not release work exactly once or requested a duplicate submission")
				}
			} else {
				if calls != 0 || queueState(t, w, 101) != "cancelled" || queueState(t, w, 100) == "done" {
					t.Fatal("a local ACK released work in the wrong mode")
				}
				nativeInput(t, w, 102, "not yet confirmed", false)
				if queueState(t, w, 102) != "cancelled" || researchTraceCount(trace, "prompt", "not yet confirmed") != 0 {
					t.Fatal("unconfirmed mode did not survive lazy resume")
				}
			}
		})
	}
}

func TestQueuedPlanChoicePreventsSteeringPastIt(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
	w, _, trace := askTestWorker(t)
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan", "sourceName": "plan", "source": "builtin"})
	researchBarrier(t, w)
	nativeInput(t, w, 101, "/plan on", false)
	nativeInput(t, w, 102, "work after plan", false)
	nativeRPC(t, w, "fixture_finish_root", nil)
	nativeUntil(t, w, func() bool { return !w.taskActive() && !w.controlInProgress() && len(w.queue) == 0 })
	if queueState(t, w, 102) != "cancelled" || researchTraceCount(trace, "prompt", "work after plan") != 0 {
		t.Fatal("later work overtook the queued plan choice as guidance")
	}
}

func TestQueuedPlanCatalogRejectionCancelsLaterWork(t *testing.T) {
	for _, tc := range []struct {
		name, choice string
		update       map[string]any
	}{
		{"removed", "/plan on", map[string]any{"removeName": "plan"}},
		{"refused source", "/plan off", map[string]any{"sourceName": "plan", "source": "extension"}},
		{"new session", "/plan@fixture_bot:ON", map[string]any{"newSession": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan", "sourceName": "plan", "source": "builtin"})
			researchBarrier(t, w)
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			nativeInput(t, w, 100, tc.choice, false)
			waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			nativeInput(t, w, 101, "dependent prompt", false)
			nativeInput(t, w, 102, "/native_local", false)
			nativeRPC(t, w, "fixture_catalog_update", tc.update)
			nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
			nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "cancelled" && !w.rpcOperationActive })
			w.dispatch()
			if queueState(t, w, 101) != "cancelled" || queueState(t, w, 102) != "cancelled" || len(w.queue) != 0 {
				t.Fatal("obsolete Plan choice left dependent work executable")
			}
			for _, entry := range fixtureRPCTrace(trace) {
				if entry.kind == "prompt" && entry.payload != "/session info" {
					t.Fatalf("catalog rejection sent %q", entry.payload)
				}
			}
		})
	}
}

func TestQueuedPlanDiscoveryRejectsOnlyDependentWork(t *testing.T) {
	for _, failure := range []string{"unsupported", "refused source"} {
		t.Run(failure, func(t *testing.T) {
			w, _, trace := nativeWorker(t, "hold")
			waitFixtureRPCTrace(t, trace, "catalog_waiting", "")
			nativeInput(t, w, 100, "wait", false)
			nativeUntil(t, w, func() bool { return w.busy && !w.rpcOperationActive })
			nativeInput(t, w, 101, "/followup earlier work", false)
			nativeInput(t, w, 102, "/plan@fixture_bot:ON", true)
			nativeInput(t, w, 103, "/unknown", false)
			nativeInput(t, w, 104, "dependent work", false)
			if failure == "unsupported" {
				nativeRPC(t, w, "fixture_catalog_unsupported", nil)
			} else {
				nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan", "sourceName": "plan", "source": "extension"})
			}
			nativeUntil(t, w, func() bool { return queueState(t, w, 102) == "cancelled" })
			if w.active != 100 || len(w.queue) != 1 || w.queue[0].id != 101 || len(w.steers) != 0 ||
				queueState(t, w, 103) != "cancelled" || queueState(t, w, 104) != "cancelled" {
				t.Fatal("discovery rejection changed earlier work or released a later input as guidance")
			}
			nativeRPC(t, w, "fixture_finish_root", nil)
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if researchTraceCount(trace, "prompt", "earlier work") != 1 || researchTraceCount(trace, "prompt", "dependent work") != 0 {
				t.Fatal("Plan rejection did not preserve the queue prefix exactly once")
			}
		})
	}
}

func TestUnadvertisedPlanChoiceNeverBecomesGuidanceOrQuotedPrompt(t *testing.T) {
	for _, mode := range []string{"enabled", "hold"} {
		t.Run(mode, func(t *testing.T) {
			w, _, trace := nativeWorker(t, mode)
			if mode == "enabled" {
				nativeCatalogReady(t, w)
			}
			nativeInput(t, w, 100, "wait", false)
			nativeUntil(t, w, func() bool { return w.busy && !w.rpcOperationActive })
			nativeInput(t, w, 101, "/plan on", true)
			nativeInput(t, w, 102, "requires planning", false)
			if mode == "hold" {
				nativeRPC(t, w, "fixture_catalog_update", nil)
			}
			nativeRPC(t, w, "fixture_finish_root", nil)
			nativeUntil(t, w, func() bool { return !w.taskActive() && len(w.queue) == 0 && !w.controlInProgress() })
			if queueState(t, w, 101) != "cancelled" || queueState(t, w, 102) != "cancelled" {
				t.Fatal("unavailable Plan choice or its dependent work escaped rejection")
			}
			for _, entry := range fixtureRPCTrace(trace) {
				if entry.kind == "prompt" && entry.payload != "/session info" && entry.payload != "wait" {
					t.Fatalf("unavailable Plan choice sent %q", entry.payload)
				}
			}
		})
	}
}

func TestQueuedPlanStaleAdmissionRejectsLaterWork(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	// A raw followup has no native command session to catch the identity change.
	nativeInput(t, w, 100, "/followup /plan on", false)
	nativeInput(t, w, 101, "after stale admission", false)
	select {
	case result := <-w.operations:
		w.operationReturned(result)
	case <-time.After(5 * time.Second):
		t.Fatal("mode admission did not finish")
	}
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"newSession": true})
	w.dispatch()
	if !w.resumeFailed || queueState(t, w, 100) != "cancelled" || queueState(t, w, 101) != "cancelled" ||
		researchTraceCount(trace, "prompt", "after stale admission") != 0 {
		t.Fatal("stale admission left dependent work queued for a different session")
	}
}

func TestQueuedPlanFailedAdmissionCannotReplayAfterResearchOff(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "error"})
	nativeInput(t, w, 100, "/followup /plan off", false)
	nativeInput(t, w, 101, "after failed choice", false)
	nativeUntil(t, w, func() bool { return w.resumeFailed && !w.rpcOperationActive })
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": ""})
	nativeInput(t, w, 102, "/autoresearch off", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 102) == "done" })
	if queueState(t, w, 100) != "cancelled" || queueState(t, w, 101) != "cancelled" || len(w.queue) != 0 ||
		researchTraceCount(trace, "prompt", "after failed choice") != 0 {
		t.Fatal("recovering from an admission failure released work meant for a different mode")
	}
}

func TestPlanBlocksConcurrentNativeRuns(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "on")
	w, trace := goalFixture(t, "running")
	for i, input := range []string{"/goal work", "/guided_goal task", "/loop 1 task"} {
		id := int64(100 + i)
		nativeInput(t, w, id, input, false)
		nativeUntil(t, w, func() bool { return !w.controlInProgress() })
		if w.taskActive() || queueState(t, w, id) != "cancelled" || researchTraceCount(trace, "prompt", input) != 0 {
			t.Fatal("Plan admitted a conflicting run")
		}
	}
}
