package bridge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/telegram"
)

// Simulate both the current background builtin and a dialog that blocks its
// prompt response. Only a matching UI response can release the latter.
type planReviewFixture struct {
	ack    map[string]any
	dialog string
	probe  string
}

func (f *planReviewFixture) handle(cmd, resp map[string]any, emit func(any), session string, round func(string)) bool {
	mode := os.Getenv("OMP_TELEGRAM_FIXTURE_PLAN_REVIEW")
	if mode == "" {
		return false
	}
	switch cmd["type"] {
	case "get_state":
		if f.probe == "" {
			return false
		}
		recordFixtureRPCTrace("review_probe", f.probe)
		sessionID := strings.TrimSuffix(filepath.Base(session), ".jsonl")
		switch f.probe {
		case "rejected":
			resp["success"], resp["error"] = false, "PRIVATE_STATE_REJECTION"
		case "malformed":
			resp["data"] = map[string]any{"sessionId": sessionID, "isStreaming": "invalid"}
		default:
			if f.probe == "foreign" {
				sessionID = "other-session"
			}
			resp["data"] = map[string]any{"sessionId": sessionID, "isStreaming": false, "isCompacting": false, "queuedMessageCount": 0}
		}
		f.probe = ""
		emit(resp)
	case "get_available_commands":
		commands := []any{map[string]any{"name": "plan-review", "source": "builtin"}}
		if os.Getenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS") == "tan" {
			commands = append(commands, map[string]any{"name": "tan", "source": "builtin"})
		}
		resp["data"] = map[string]any{"commands": commands}
		emit(resp)
	case "prompt":
		if cmd["message"] != "/plan-review" {
			return false
		}
		recordFixtureRPCTrace("prompt", "/plan-review")
		if mode == "busy" {
			resp["success"], resp["code"], resp["error"] = false, "session_busy", "PRIVATE_REJECTION"
			emit(resp)
			return true
		}
		resp["data"] = map[string]any{"agentInvoked": false}
		if mode == "inactive" {
			emit(map[string]any{"type": "command_output", "text": "Plan mode is not active."})
			emit(resp)
			return true
		}
		if mode == "aborted" || mode == "error" {
			emit(resp)
			emit(map[string]any{"type": "prompt_result", "id": cmd["id"], "status": mode, "agentInvoked": false})
			return true
		}
		if mode == "blocking" || mode == "early-turn" {
			f.ack = resp
		} else {
			emit(resp)
			emit(map[string]any{"type": "prompt_result", "id": cmd["id"], "status": "completed", "agentInvoked": false})
		}
		if mode == "read-failed" {
			emit(map[string]any{"type": "command_output", "text": "read failed api_key=PRIVATE_DIAGNOSTIC"})
			return true
		}
		if mode == "missing" {
			emit(map[string]any{"type": "command_output", "text": "No plan to review yet. The agent writes it to a local://<slug>-plan.md file in plan mode."})
			return true
		}
		f.dialog = fmt.Sprint("plan-", cmd["id"])
		request := planTestEvent(f.dialog, planReviewFile(session))
		request["type"] = "extension_ui_request"
		emit(request)
	case "extension_ui_response":
		if f.dialog == "" || cmd["id"] != f.dialog {
			return false
		}
		f.dialog = ""
		value, _ := cmd["value"].(string)
		if cmd["cancelled"] == true {
			value = "cancel"
		}
		recordFixtureRPCTrace("plan_decision", value)
		if f.ack != nil && mode == "blocking" {
			emit(f.ack)
			f.ack = nil
		}
		if value == planApprove {
			if mode == "failed" {
				emit(map[string]any{"type": "notice", "source": "plan", "level": "error", "message": "PRIVATE_PROVIDER_FAILURE"})
			} else if strings.HasPrefix(mode, "late-") {
				f.probe = strings.TrimPrefix(mode, "late-")
			} else if mode == "restore-failed" {
				emit(map[string]any{"type": "command_output", "text": "restore failed api_key=PRIVATE_DIAGNOSTIC"})
			} else if mode == "overtaken" {
				round("external result")
			} else {
				fixturePlanExecution(emit, "developer")
			}
		}
		if f.ack != nil {
			emit(f.ack)
			f.ack = nil
		}
	default:
		return false
	}
	return true
}

func fixturePlanDirective(role, attribution, file, body string) map[string]any {
	text := "Plan approved.\n\n<plan path=\"local://" + file + "\">\n" + strings.TrimSuffix(body, "\n") + "\n</plan>\n"
	return map[string]any{"role": role, "attribution": attribution, "synthetic": role == "developer", "content": []any{map[string]any{"type": "text", "text": text}}}
}

func fixturePlanExecution(emit func(any), role string) {
	directive := fixturePlanDirective(role, "agent", "login-plan.md", reviewBody)
	answer := map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "plan execution finished"}}}
	emit(map[string]any{"type": "agent_start"})
	messages := []any{}
	if role == "user" {
		// A queued follow-up can share a run with an earlier response. The
		// terminal snapshot will include the earlier message again.
		prefix := map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "external prefix"}}}
		emit(map[string]any{"type": "message_end", "message": prefix})
		emit(map[string]any{"type": "turn_end"})
		emit(map[string]any{"type": "turn_start"})
		messages = append(messages, prefix)
		emit(map[string]any{"type": "message_start", "message": directive})
	}
	emit(map[string]any{"type": "message_end", "message": directive})
	emit(map[string]any{"type": "message_end", "message": answer})
	emit(map[string]any{"type": "agent_end", "isTerminal": true, "messages": append(messages, directive, answer)})
}

func planReviewFile(session string) string {
	return filepath.Join(strings.TrimSuffix(session, ".jsonl"), "local", "login-plan.md")
}

const reviewBody = "# Login plan\n\nReview the following steps:\n" +
	"one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\nPRIVATE_REVIEW_TAIL\n"

func writeReviewPlan(t *testing.T, session string) {
	t.Helper()
	file := planReviewFile(session)
	requireStoreOK(t, os.MkdirAll(filepath.Dir(file), 0700))
	requireStoreOK(t, os.WriteFile(file, []byte(reviewBody), 0600))
}

func planReviewWorker(t *testing.T, mode string) (*worker, *fakeHTTP, string) {
	t.Helper()
	workspace := t.TempDir()
	trace := filepath.Join(t.TempDir(), "trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", workspace)
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN_REVIEW", mode)
	w, fake, command := setupWorkspaceWorker(t)
	w.b.bot.Username = "fixture_bot"
	w.b.cfg.AllowedUsers, w.b.cfg.AllowedChats = []int64{7, 8}, []int64{-10}
	w.b.cfg.QueueCapacity, w.b.cfg.ProgressMode = 4, "off"
	command("/new " + workspace)
	nativeCatalogReady(t, w)
	writeReviewPlan(t, w.binding.Session)
	return w, fake, trace
}

func planReviewButton(t *testing.T, w *worker, fake *fakeHTTP, id int64, label string) {
	t.Helper()
	data := askTestButton(t, fake, label)
	token, _, _ := strings.Cut(data, ":")
	message := update(w.confirms[token].messageID, 11, "Plan controls").Message
	message.From = &telegram.User{ID: 99, IsBot: true}
	u := telegram.Update{UpdateID: id, CallbackQuery: &telegram.CallbackQuery{
		ID: fmt.Sprint("choice-", id), From: telegram.User{ID: 7}, Message: message, Data: data,
	}}
	raw, err := json.Marshal(u)
	requireStoreOK(t, err)
	requireStoreOK(t, w.b.db.Accept(id, raw))
	w.handle(incoming{id: id, callback: u.CallbackQuery})
	w.dispatch()
	if queueState(t, w, id) != "done" {
		t.Fatal("callback update not settled")
	}
}

func reviewVisible(w *worker) bool {
	return w.ask != nil && w.ask.plan != nil && w.ask.cancel == nil && w.ask.messageID != 0
}

func TestPlanReviewRootAcrossPromptAck(t *testing.T) {
	for _, mode := range []string{"blocking", "background", "early-turn"} {
		t.Run(mode, func(t *testing.T) {
			w, f, trace := planReviewWorker(t, mode)
			nativeInput(t, w, 100, "/plan_review@fixture_bot", true)
			nativeUntil(t, w, func() bool { return reviewVisible(w) })
			if (w.pendingSubmission != nil) != (mode != "background") || queueState(t, w, 100) != "submitted" || f.has(11, "PRIVATE_") {
				t.Fatal("lost pending root or exposed plan without a view request")
			}
			nativeInput(t, w, 101, "/plan-review", false)
			nativeInput(t, w, 102, "next task", false)
			if queueState(t, w, 101) != "cancelled" || queueState(t, w, 102) != "pending" || len(w.queue) != 1 {
				t.Fatal("a second review or later prompt took over the open review")
			}
			planReviewButton(t, w, f, 103, w.tr(i18n.Msg.PlanPreviewSend))
			nativeUntil(t, w, func() bool { return reviewVisible(w) })
			if !f.has(11, "PRIVATE_REVIEW_TAIL") {
				t.Fatal("review did not open the complete session plan")
			}
			stale := askTestButton(t, f, planApprove)
			planReviewButton(t, w, f, 104, planApprove)
			askTestCallback(w, 7, stale)
			nativeUntil(t, w, func() bool { return queueState(t, w, 102) == "done" })
			if queueState(t, w, 100) != "done" || strings.Count(nativeOutputs(t, w), "plan execution finished") != 1 ||
				!strings.Contains(researchBody(t, w, 100), "plan execution finished") || !strings.Contains(researchBody(t, w, 102), "next task") ||
				researchTraceCount(trace, "prompt", "/plan-review") != 1 || researchTraceCount(trace, "plan_decision", planApprove) != 1 {
				t.Fatal("execution was duplicated, lost, or attached to another root")
			}
		})
	}
}

func TestPlanReviewNonExecution(t *testing.T) {
	for _, tc := range []struct{ mode, action, state string }{
		{"blocking", "cancel", "cancelled"}, {"background", "refine", "done"}, {"background", "withdraw", "cancelled"},
		{"background", "changed", "cancelled"}, {"background", "stop", "cancelled"}, {"blocking", "stop", "uncertain"},
		{"inactive", "", "cancelled"}, {"missing", "", "cancelled"}, {"busy", "", "cancelled"}, {"failed", "approve", "uncertain"},
		{"aborted", "", "cancelled"}, {"error", "", "uncertain"},
	} {
		t.Run(tc.mode+"-"+tc.action, func(t *testing.T) {
			w, f, trace := planReviewWorker(t, tc.mode)
			nativeInput(t, w, 100, "/plan-review", false)
			if tc.action != "" {
				nativeUntil(t, w, func() bool { return reviewVisible(w) })
				planReviewButton(t, w, f, 101, w.tr(i18n.Msg.PlanPreviewSend))
				nativeUntil(t, w, func() bool { return reviewVisible(w) })
				stale := askTestButton(t, f, planApprove)
				switch tc.action {
				case "withdraw":
					askTestEvent(t, w, map[string]any{"method": "cancel", "targetId": w.ask.id})
				case "stop":
					nativeInput(t, w, 102, "/stop", false)
				case "refine":
					planReviewButton(t, w, f, 102, planRefine)
				case "cancel":
					planReviewButton(t, w, f, 102, w.tr(i18n.Msg.Cancel))
				case "changed", "approve":
					if tc.action == "changed" {
						requireStoreOK(t, os.WriteFile(planReviewFile(w.binding.Session), []byte("edited"), 0600))
					}
					planReviewButton(t, w, f, 102, planApprove)
				}
				askTestCallback(w, 7, stale)
			}
			nativeUntil(t, w, func() bool {
				return !w.taskActive() && !w.rpcOperationActive && !w.controlInProgress() && !w.pendingNativeUI()
			})
			if state := queueState(t, w, 100); state != tc.state || strings.Contains(nativeOutputs(t, w), "PRIVATE_") ||
				researchTraceCount(trace, "prompt", "/plan-review") != 1 || strings.Contains(nativeOutputs(t, w), "plan execution finished") {
				t.Fatalf("review state %s, want %s without execution, retry or private output", state, tc.state)
			}
			if tc.action == "refine" && researchTraceCount(trace, "plan_decision", planRefine) != 1 ||
				tc.mode == "missing" && !strings.Contains(nativeOutputs(t, w), "No plan to review yet.") ||
				tc.action == "changed" && researchTraceCount(trace, "plan_decision", "cancel") != 1 {
				t.Fatal("lost native rejection or decision")
			}
			nativeInput(t, w, 103, "after review", false)
			nativeUntil(t, w, func() bool { return queueState(t, w, 103) == "done" })
		})
	}
}

func TestPlanReviewWaitsForApprovedExecutionAfterForeignTurn(t *testing.T) {
	w, f, trace := planReviewWorker(t, "overtaken")
	nativeInput(t, w, 100, "/plan_review", false)
	nativeUntil(t, w, func() bool { return reviewVisible(w) })
	planReviewButton(t, w, f, 101, w.tr(i18n.Msg.PlanPreviewSend))
	nativeUntil(t, w, func() bool { return reviewVisible(w) })
	planReviewButton(t, w, f, 102, planApprove)
	nativeUntil(t, w, func() bool { return strings.Contains(nativeOutputs(t, w), "external result") })
	nativeInput(t, w, 103, "after execution", false)
	emit := func(event any) {
		nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": event})
	}
	for _, other := range []map[string]any{
		fixturePlanDirective("user", "user", "login-plan.md", reviewBody),
		fixturePlanDirective("developer", "agent", "other-plan.md", reviewBody),
		fixturePlanDirective("developer", "agent", "login-plan.md", "different plan"),
	} {
		emit(map[string]any{"type": "agent_start"})
		emit(map[string]any{"type": "message_end", "message": other})
		emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "unowned stream"}})
		emit(map[string]any{"type": "agent_end", "isTerminal": true})
	}
	researchBarrier(t, w)
	if w.active != 100 || queueState(t, w, 100) != "submitted" || queueState(t, w, 103) != "pending" || len(researchReplies(t, w, 100)) != 0 || w.stream.Len() != 0 {
		t.Fatal("a foreign turn took the approved root or released its queue")
	}
	fixturePlanExecution(emit, "user")
	nativeUntil(t, w, func() bool { return queueState(t, w, 103) == "done" })
	var standalone int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT count(*) FROM outbox WHERE coalesce(inbox_id,0)=0 AND text LIKE '%external prefix%'").Scan(&standalone))
	if standalone != 1 || strings.Count(nativeOutputs(t, w), "external prefix") != 1 || strings.Count(nativeOutputs(t, w), "plan execution finished") != 1 {
		t.Fatal("the shared run lost or duplicated its independent external answer")
	}
	if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "plan execution finished" || strings.Count(nativeOutputs(t, w), "external result") != 1 ||
		strings.Contains(nativeOutputs(t, w), "PRIVATE_REVIEW_TAIL") || researchTraceCount(trace, "prompt", "after execution") != 1 {
		t.Fatal("approved execution, external output and subsequent prompt were not separated")
	}
}

func startPlanReviewProbe(t *testing.T, w *worker) {
	t.Helper()
	// The forwarder releases frame credit after handing off the last event.
	// Advance the grace period only once the probe can observe an idle reader.
	waitFor(t, func() bool { return !w.client.BufferedOutput() })
	now := time.Now()
	w.planReviewTick(now)
	w.planReviewTick(now.Add(planReviewGrace))
	if !w.rpcOperationActive {
		t.Fatal("plan review state probe did not start after the grace period")
	}
}

func TestPlanReviewBackgroundExitPreservesTan(t *testing.T) {
	for _, mode := range []string{"read-failed", "restore-failed"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS", "tan")
			t.Setenv("OMP_TELEGRAM_FIXTURE_ABORT_STATE", "pending")
			w, f, trace := planReviewWorker(t, mode)
			client := w.client
			nativeInput(t, w, 90, "/tan live", false)
			nativeUntil(t, w, func() bool { r := w.tan.jobs[90]; return r != nil && r.accepted && r.agent != "" })
			nativeInput(t, w, 100, "/plan_review", false)
			if mode == "restore-failed" {
				nativeUntil(t, w, func() bool { return reviewVisible(w) })
				now := time.Now()
				w.planReviewTick(now)
				w.planReviewTick(now.Add(time.Hour))
				if !reviewVisible(w) || w.rpcOperationActive {
					t.Fatal("timed out while awaiting the user's decision")
				}
				planReviewButton(t, w, f, 101, w.tr(i18n.Msg.PlanPreviewSend))
				nativeUntil(t, w, func() bool { return reviewVisible(w) })
				planReviewButton(t, w, f, 102, planApprove)
				nativeUntil(t, w, func() bool { return w.ask == nil && w.askSending == 0 })
				nativeInput(t, w, 103, "must not inherit plan", false)
			}
			researchBarrier(t, w)
			if w.stuckTaskEligible() || queueState(t, w, 100) != "submitted" {
				t.Fatal("an untagged output settled the review or armed the generic watchdog")
			}
			startPlanReviewProbe(t, w)
			nativeUntil(t, w, func() bool { return !w.rpcOperationActive })
			if w.client != client || w.tanCount() != 1 || strings.Contains(nativeOutputs(t, w), "PRIVATE") || !strings.Contains(nativeOutputs(t, w), w.tr(i18n.PlanReview.Unconfirmed)) || researchTraceCount(trace, "prompt", "/plan-review") != 1 {
				t.Fatal("review wait leaked diagnostics, missed the notice, replayed the command or retired the Tan")
			}
			if queueState(t, w, 100) != "submitted" || w.active != 100 || mode == "restore-failed" && queueState(t, w, 103) != "pending" {
				t.Fatal("an inconclusive probe released the review or its queue")
			}
			nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": tanTestRow("tan-result", "agent-live", "live", "independent report", false)})
			nativeUntil(t, w, func() bool { return queueState(t, w, 90) == "done" })
			if w.client != client || !strings.Contains(researchBody(t, w, 90), "independent report") {
				t.Fatal("waiting for review lost the independent Tan report")
			}
			if mode == "restore-failed" {
				// Only the native plan error confirms that execution failed to start.
				nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{"type": "notice", "source": "plan", "level": "error", "message": "PRIVATE_PROVIDER_FAILURE"}})
				nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "uncertain" })
				if w.client != client || queueState(t, w, 103) != "cancelled" || researchTraceCount(trace, "prompt", "must not inherit plan") != 0 {
					t.Fatal("confirmed launch failure released a queued prompt into the approved plan")
				}
			} else {
				nativeInput(t, w, 103, "/stop", false)
				nativeUntil(t, w, func() bool { return !w.taskActive() && !w.controlInProgress() })
				if w.client == client || queueState(t, w, 100) != "cancelled" {
					t.Fatal("Stop failed to retire the unconfirmed review")
				}
			}
			nativeInput(t, w, 104, "after failure", false)
			nativeUntil(t, w, func() bool { return queueState(t, w, 104) == "done" })
		})
	}
}

func TestPlanReviewExecutionAfterProbe(t *testing.T) {
	for _, mode := range []string{"idle", "rejected", "malformed", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			w, f, trace := planReviewWorker(t, "late-"+mode)
			client := w.client
			nativeInput(t, w, 100, "/plan_review", false)
			nativeUntil(t, w, func() bool { return reviewVisible(w) })
			planReviewButton(t, w, f, 101, w.tr(i18n.Msg.PlanPreviewSend))
			nativeUntil(t, w, func() bool { return reviewVisible(w) })
			planReviewButton(t, w, f, 102, planApprove)
			nativeUntil(t, w, func() bool { return w.ask == nil && w.askSending == 0 })
			researchBarrier(t, w)
			startPlanReviewProbe(t, w)
			nativeUntil(t, w, func() bool { return !w.rpcOperationActive })
			// Process the idle or unusable snapshot before any execution event.
			nativeInput(t, w, 103, "after slow approval", false)
			now := time.Now().Add(time.Hour)
			w.planReviewTick(now)
			w.planReviewTick(now.Add(planReviewGrace))
			researchBarrier(t, w)
			output := nativeOutputs(t, w)
			if strings.Count(output, w.tr(i18n.PlanReview.Unconfirmed)) != 1 || strings.Contains(output, "PRIVATE") || researchTraceCount(trace, "review_probe", mode) != 1 {
				t.Fatal("expected one safe wait notice after the review probe")
			}
			if w.client != client || w.active != 100 || queueState(t, w, 100) != "submitted" || queueState(t, w, 103) != "pending" || researchTraceCount(trace, "prompt", "after slow approval") != 0 {
				t.Fatal("the snapshot released an approved review before its directive")
			}
			fixturePlanExecution(func(event any) {
				nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": event})
			}, "developer")
			nativeUntil(t, w, func() bool { return queueState(t, w, 103) == "done" })
			if researchTraceCount(trace, "prompt", "/plan-review") != 1 || researchTraceCount(trace, "prompt", "after slow approval") != 1 {
				t.Fatal("lost or replayed a prompt after a delayed review")
			}
			if mode == "foreign" {
				// A changed session ID advances the catalog epoch. Even a matching
				// directive from that epoch cannot belong to the old review.
				if w.client == client || queueState(t, w, 100) != "uncertain" || strings.Contains(nativeOutputs(t, w), "plan execution finished") {
					t.Fatal("foreign execution crossed the session fence")
				}
				return
			}
			if w.client != client || queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "plan execution finished" || strings.Count(nativeOutputs(t, w), "plan execution finished") != 1 {
				t.Fatal("late execution did not settle the original review before subsequent work")
			}
		})
	}
}

func TestPlanReviewProbeCannotOvertakeExecution(t *testing.T) {
	w, f, _ := planReviewWorker(t, "overtaken")
	nativeInput(t, w, 100, "/plan_review", false)
	nativeUntil(t, w, func() bool { return reviewVisible(w) })
	planReviewButton(t, w, f, 101, w.tr(i18n.Msg.PlanPreviewSend))
	nativeUntil(t, w, func() bool { return reviewVisible(w) })
	planReviewButton(t, w, f, 102, planApprove)
	nativeUntil(t, w, func() bool { return w.askSending == 0 && strings.Contains(nativeOutputs(t, w), "external result") })
	startPlanReviewProbe(t, w)
	result := waitOperation(t, w)
	fixturePlanExecution(func(event any) {
		// A compact stream may deliver the directive only in message_end.
		if event.(map[string]any)["type"] != "message_start" {
			nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": event})
		}
	}, "user")
	w.operationReturned(result)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
	if researchBody(t, w, 100) != "plan execution finished" || strings.Count(nativeOutputs(t, w), "external prefix") != 1 {
		t.Fatal("stale idle snapshot stole the execution turn or lost the preceding external answer")
	}
}

func TestPlanReviewDoesNotOwnForeignUIOrTurns(t *testing.T) {
	w, f, trace := planReviewWorker(t, "background")
	nativeInput(t, w, 100, "/plan_review", false)
	nativeUntil(t, w, func() bool { return reviewVisible(w) })
	current := w.ask
	view := askTestButton(t, f, w.tr(i18n.Msg.PlanPreviewSend))
	askTestEvent(t, w, planTestEvent("other", planReviewFile(w.binding.Session)))
	askTestEvent(t, w, map[string]any{"method": "cancel", "targetId": "other"})
	responses := askTestState(t, w)
	if len(responses) != 1 || responses[0].ID != "other" || !responses[0].Cancelled || w.ask != current {
		t.Fatal("unrelated approval or withdrawal displaced the active review")
	}
	// The agent_start invalidates the dialog even if the matching native
	// cancellation has not arrived yet. This is not the approved turn.
	for _, event := range []map[string]any{
		{"type": "agent_start"},
		{"type": "agent_end", "messages": []any{map[string]any{"role": "assistant", "stopReason": "stop", "content": "foreign result"}}},
	} {
		nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": event})
	}
	researchBarrier(t, w)
	askTestCallback(w, 7, view)
	if queueState(t, w, 100) != "cancelled" || w.ask != nil || f.has(11, "PRIVATE_REVIEW_TAIL") || researchTraceCount(trace, "plan_decision", planApprove) != 0 {
		t.Fatal("foreign turn executed a plan, exposed a stale preview, or settled as a review result")
	}
}

func TestPlanReviewRequiresIdleBuiltin(t *testing.T) {
	w, _, trace := nativeWorker(t, "hold")
	waitFixtureRPCTrace(t, trace, "catalog_waiting", "")
	nativeInput(t, w, 100, "/plan_review", false)
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan-review", "releaseQuery": true})
	nativeCatalogReady(t, w)
	nativeInput(t, w, 101, "/plan-review", false)
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"removeName": "plan-review"})
	researchBarrier(t, w)
	nativeInput(t, w, 102, "/plan_review", true)
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan-review", "sourceName": "plan-review", "source": "builtin"})
	researchBarrier(t, w)
	nativeInput(t, w, 103, "/plan-review:extra", false)
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "plan_review"})
	researchBarrier(t, w)
	nativeInput(t, w, 104, "/plan_review", false)
	nativeInput(t, w, 105, "wait", false)
	researchBarrier(t, w)
	nativeInput(t, w, 106, "/plan_review", false)
	nativeInput(t, w, 107, "/plan-review", false)
	for _, id := range []int64{100, 101, 102, 103, 104, 106, 107} {
		if queueState(t, w, id) != "cancelled" {
			t.Fatalf("unsupported or busy review %d not refused", id)
		}
	}
	if w.active != 105 || len(w.queue) != 0 || researchTraceCount(trace, "prompt", "/plan-review") != 0 || researchTraceCount(trace, "prompt", "/plan_review") != 0 {
		t.Fatal("review fell through to a model, queued, or displaced the active task")
	}
}
