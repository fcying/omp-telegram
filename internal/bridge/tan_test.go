package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/telegram"
)

// Emit native-shaped progress before the ACK. OMP can defer both custom
// transcript rows for as long as the parent turn is streaming.
func fixtureTan(cmd, resp map[string]any, emit func(any)) bool {
	if os.Getenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS") != "tan" {
		return false
	}
	switch cmd["type"] {
	case "get_available_commands":
		resp["data"] = map[string]any{"commands": []any{map[string]any{"name": "tan", "source": "builtin"}}}
	case "set_subagent_subscription":
		level, _ := cmd["level"].(string)
		recordFixtureRPCTrace("subscription", level)
		if fixtureRejectsRPC("set_subagent_subscription") {
			resp["success"], resp["error"] = false, "PRIVATE_SUBSCRIPTION_REJECTION"
			break
		}
		resp["data"] = map[string]any{"level": level}
	case "cancel_subagent":
		id, _ := cmd["subagentId"].(string)
		recordFixtureRPCTrace("cancel_subagent", id)
		resp["data"] = map[string]any{"cancelled": true}
	case "prompt":
		message, _ := cmd["message"].(string)
		work, tan := strings.CutPrefix(message, "/tan ")
		if !tan {
			return false
		}
		recordFixtureRPCTrace("prompt", message)
		resp["data"] = map[string]any{"agentInvoked": false}
		switch work {
		case "refuse":
			emit(map[string]any{"type": "notice", "level": "error", "source": "tan", "message": "Plan mode refusal; api_key=PRIVATE"})
		case "refuse B", "refuse C":
			emit(map[string]any{"type": "notice", "level": "error", "source": "tan", "message": work})
		case "reject":
			resp["success"], resp["error"] = false, "PRIVATE_REJECTION"
		case "fast":
			emit(tanTestRow("background-tan-dispatch", "Quick", work, "", false))
			emit(tanTestRow("tan-result", "Quick", work, "quick report", false))
		case "naming":
		default:
			emit(map[string]any{"type": "subagent_progress", "payload": map[string]any{"agent": "tan", "detached": true, "assignment": work,
				"progress": map[string]any{"id": "agent-" + work, "toolCount": 3, "currentToolArgs": "PRIVATE"}}})
		}
	default:
		return false
	}
	emit(resp)
	return true
}

func tanTestRow(kind, id, work, report string, failed bool) json.RawMessage {
	data, _ := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "custom", "customType": kind, "display": true, "details": map[string]any{"work": work, "agentId": id, "report": report, "failed": failed},
	}})
	return data
}

func TestTanColdCatalogRejectsExtension(t *testing.T) {
	w, _, trace := nativeWorker(t, "hold")
	nativeInput(t, w, 10, "/tan@fixture_bot inspect", true)
	if w.canReleaseRuntime() || len(w.queue) != 0 || w.taskActive() {
		t.Fatal("discovering a side command did not pin the runtime independently")
	}
	// A reader-published update must wake discovery before its held ACK.
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "tan", "sourceName": "tan", "source": "extension"})
	nativeUntil(t, w, func() bool { return w.tanCount() == 0 })
	if queueState(t, w, 10) != "cancelled" || researchTraceCount(trace, "prompt", "/tan inspect") != 0 {
		t.Fatal("non-builtin /tan fell back to a prompt")
	}
}

func TestTanFastReportAndRefusal(t *testing.T) {
	w, _, trace := nativeWorker(t, "tan")
	nativeInput(t, w, 10, "/tan fast", false)
	nativeUntil(t, w, func() bool { return w.tanCount() == 0 })
	w.event(tanTestRow("tan-result", "Quick", "fast", "repeated", false))
	if rows := researchReplies(t, w, 10); len(rows) != 1 || !strings.Contains(rows[0], "quick report") || queueState(t, w, 10) != "done" {
		t.Fatalf("terminal before ACK lost or replayed: %q", rows)
	}
	nativeInput(t, w, 11, "/tan refuse", false)
	nativeUntil(t, w, func() bool { return w.tanCount() == 0 })
	if queueState(t, w, 11) != "cancelled" || !strings.Contains(researchBody(t, w, 11), "Plan mode refusal") || strings.Contains(nativeOutputs(t, w), "PRIVATE") {
		t.Fatal("native refusal was not delivered safely on its own inbox")
	}
	if researchTraceCount(trace, "subscription", "progress") != 1 || w.taskActive() || len(w.queue) != 0 {
		t.Fatal("side commands did not share a progress subscription")
	}
}

func TestTanDuringMainTurnIndependentProgressAndStop(t *testing.T) {
	w, command, trace := nativeWorker(t, "tan")
	f := http.DefaultTransport.(*fakeHTTP)
	w.b.cfg.ProgressMode = "summary"
	before := w.rpcLastAgentStart
	command("wait")
	w.dispatch()
	nativeUntil(t, w, func() bool {
		return w.rpcLastAgentStart > before && !w.rpcOperationActive && w.taskActive()
	})
	root, turn, budget := w.rootRequestID, w.turn, w.assistantDelivery
	nativeInput(t, w, 10, "/tan first", false)
	nativeInput(t, w, 11, "/tan second", false)
	nativeUntil(t, w, func() bool {
		a, b := w.tan.jobs[10], w.tan.jobs[11]
		return a != nil && b != nil && a.accepted && b.accepted && a.tools != nil && b.tools != nil
	})
	now := time.Now()
	w.tanTick(now)
	a, b := w.tan.jobs[10], w.tan.jobs[11]
	nativeUntil(t, w, func() bool { return a.previewID != 0 && b.previewID != 0 })
	if a.previewID == b.previewID || !f.has(11, "Tan #1") || !f.has(11, "Tan #2") || !f.has(11, "Tools: 3") || f.has(11, "PRIVATE") {
		t.Fatal("compact Tan progress was not independent or exposed arguments")
	}
	f.mu.Lock()
	raw, err := json.Marshal(f.messages[a.previewID-1]["reply_markup"])
	f.mu.Unlock()
	requireStoreOK(t, err)
	var kb telegram.Keyboard
	requireStoreOK(t, json.Unmarshal(raw, &kb))
	if len(kb.InlineKeyboard) != 1 || len(kb.InlineKeyboard[0]) != 1 {
		t.Fatalf("missing isolated Stop: %s", raw)
	}
	stop := kb.InlineKeyboard[0][0].CallbackData
	btwClick(t, w, 12, 8, a.previewID, stop)
	btwClick(t, w, 13, 7, b.previewID, stop)
	if a.stopping || b.stopping {
		t.Fatal("foreign or wrong-message Stop was accepted")
	}
	btwClick(t, w, 14, 7, a.previewID, stop)
	nativeUntil(t, w, func() bool { return w.tanCount() == 1 })
	btwClick(t, w, 15, 7, a.previewID, stop)
	if researchTraceCount(trace, "cancel_subagent", "agent-first") != 1 || queueState(t, w, 10) != "cancelled" || queueState(t, w, 11) != "submitted" {
		t.Fatal("Stop did not target only its own native agent")
	}
	w.event([]byte(`{"type":"subagent_progress","payload":{"agent":"tan","detached":true,"progress":{"id":"agent-second","toolCount":12}}}`))
	w.tanTick(now.Add(12 * time.Second))
	nativeUntil(t, w, func() bool { return !b.previewBusy })
	f.mu.Lock()
	last := f.messages[len(f.messages)-1]
	f.mu.Unlock()
	if last["message_id"] != float64(b.previewID) || !strings.Contains(last["text"].(string), "Tools: 12") {
		t.Fatal("second Tan did not edit its own progress")
	}
	w.event(tanTestRow("tan-result", "agent-first", "second", "wrong agent", false))
	w.event([]byte(`{"type":"message_end","message":{"role":"custom","customType":"tan-result","display":false,"details":{"agentId":"agent-second","work":"second"}}}`))
	report := strings.Repeat("result ", 1400) + "REPORT-END"
	w.event(tanTestRow("tan-result", "agent-second", "second", report, false))
	rows := researchReplies(t, w, 11)
	if len(rows) < 2 || !strings.Contains(telegram.ConvertMarkdown(rows[len(rows)-1]), "REPORT-END") || strings.Contains(nativeOutputs(t, w), "wrong agent") {
		t.Fatal("independent report was lost, misattributed or not chunked")
	}
	if w.active != 2 || w.rootRequestID != root || w.turn != turn || w.assistantDelivery != budget || w.previewID != 0 || w.tanCount() != 0 || len(w.queue) != 0 {
		t.Fatal("Tan modified main ownership, progress or budget")
	}
}

func TestTanIdenticalWorkRequiresBinding(t *testing.T) {
	w, _, trace := nativeWorker(t, "tan")
	nativeInput(t, w, 10, "/tan naming", false)
	nativeInput(t, w, 11, "/tan naming", false)
	nativeUntil(t, w, func() bool { return w.tan.jobs[10] != nil && w.tan.jobs[10].accepted })
	nativeInput(t, w, 12, "/tan naming", false)
	w.b.cfg.AllowedUsers = []int64{7, 8}
	other := update(14, 11, "/tan naming")
	other.Message.From.ID = 8
	raw, err := json.Marshal(other)
	requireStoreOK(t, err)
	requireStoreOK(t, w.b.db.Accept(14, raw))
	w.handle(incoming{id: 14, msg: other.Message})
	if w.tanCount() != 1 || queueState(t, w, 11) != "cancelled" || queueState(t, w, 12) != "cancelled" || queueState(t, w, 14) != "cancelled" || researchTraceCount(trace, "prompt", "/tan naming") != 1 {
		t.Fatal("duplicate work reached OMP before the original assignment was bound")
	}
	w.event(tanTestRow("background-tan-dispatch", "first", "naming", "", false))
	nativeInput(t, w, 13, "/tan naming", false)
	nativeUntil(t, w, func() bool { return w.tan.jobs[13] != nil && w.tan.jobs[13].accepted })
	w.event(tanTestRow("background-tan-dispatch", "second", "naming", "", false))
	w.cancelTan(w.tan.jobs[13])
	nativeUntil(t, w, func() bool { return w.tanCount() == 1 })
	w.event(tanTestRow("tan-result", "first", "naming", "original report", false))
	if queueState(t, w, 13) != "cancelled" || researchTraceCount(trace, "cancel_subagent", "second") != 1 ||
		queueState(t, w, 10) != "done" || !strings.Contains(researchBody(t, w, 10), "original report") || researchTraceCount(trace, "prompt", "/tan naming") != 2 {
		t.Fatal("same-work cancellation or delivery used the wrong inbox")
	}
}

func TestTanAnonymousRefusalsWaitForDispatchIdentity(t *testing.T) {
	w, _, trace := nativeWorker(t, "tan")
	nativeInput(t, w, 10, "/tan naming", false)
	nativeInput(t, w, 11, "/tan refuse B", false)
	nativeInput(t, w, 12, "/tan refuse C", false)
	nativeInput(t, w, 13, "/tan reject", false)
	nativeInput(t, w, 14, "/tan active", false)
	nativeUntil(t, w, func() bool { return w.tan.jobs[10] != nil && w.tan.jobs[10].accepted })
	for _, id := range []int64{11, 12, 13, 14} {
		if queueState(t, w, id) != "pending" {
			t.Fatalf("Tan %d overtook the unbound job", id)
		}
	}
	w.event(tanTestRow("background-tan-dispatch", "A", "naming", "", false))
	nativeUntil(t, w, func() bool {
		r := w.tan.jobs[14]
		return r != nil && r.accepted && r.agent != "" && w.tanCount() == 2
	})
	if queueState(t, w, 10) != "submitted" || queueState(t, w, 11) != "cancelled" || queueState(t, w, 12) != "cancelled" || queueState(t, w, 13) != "cancelled" ||
		!strings.Contains(researchBody(t, w, 11), "refuse B") || !strings.Contains(researchBody(t, w, 12), "refuse C") || strings.Contains(nativeOutputs(t, w), "PRIVATE") {
		t.Fatal("an anonymous refusal settled the wrong dispatch")
	}
	w.event(tanTestRow("tan-result", "A", "naming", "report A", false))
	w.stopTans()
	nativeUntil(t, w, func() bool { return w.tanCount() == 0 })
	if queueState(t, w, 10) != "done" || !strings.Contains(researchBody(t, w, 10), "report A") || researchTraceCount(trace, "cancel_subagent", "agent-active") != 1 {
		t.Fatal("bound jobs lost independent reporting or cancellation")
	}
}

func TestTanUnconfirmedDispatchDoesNotLendNextJobItsRefusal(t *testing.T) {
	w, _, trace := nativeWorker(t, "tan")
	nativeInput(t, w, 10, "/tan naming", false)
	nativeInput(t, w, 11, "/tan waiting", false)
	nativeUntil(t, w, func() bool { return w.tan.jobs[10] != nil && w.tan.jobs[10].accepted })
	now := time.Now()
	w.tanTick(now)
	w.tanTick(now.Add(2 * time.Minute))
	if queueState(t, w, 10) != "submitted" || w.canReleaseRuntime() || queueState(t, w, 11) != "cancelled" || researchTraceCount(trace, "prompt", "/tan waiting") != 0 {
		t.Fatal("an unconfirmed dispatch released another native request")
	}
	nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{"type": "notice", "source": "tan", "level": "error", "message": "late failure"}})
	researchBarrier(t, w)
	nativeInput(t, w, 12, "/tan fast", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 12) == "done" })
	if queueState(t, w, 10) != "cancelled" || !strings.Contains(researchBody(t, w, 10), "late failure") || strings.Contains(researchBody(t, w, 12), "late failure") || !strings.Contains(researchBody(t, w, 12), "quick report") {
		t.Fatal("late refusal was reassigned or blocked an independent later job")
	}
}

// Let the fixture write the real RPC events but delay the prompt result at
// the actor boundary. No wall-clock wait for the 30-second RPC timeout.
func tanWithLostAck(t *testing.T, w *worker, work string) tanResult {
	t.Helper()
	nativeInput(t, w, 10, "/tan "+work, false)
	nativeUntil(t, w, func() bool { return w.tan.naming != nil })
	select {
	case result := <-w.tan.results:
		if result.job != w.tan.jobs[10] || result.err != nil || !localControlAck(result.ack) {
			t.Fatal("expected a local Tan prompt response")
		}
		result.ack, result.err = nil, context.DeadlineExceeded
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("missing fixture prompt result")
		return tanResult{}
	}
}

func TestTanEvidenceBeforeLostAck(t *testing.T) {
	for _, mode := range []string{"bound", "report", "stop-before-ack", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			w, _, trace := nativeWorker(t, "tan")
			work := "live"
			if mode == "report" {
				work = "fast"
			}
			result := tanWithLostAck(t, w, work)
			researchEventBarrier(t, w)
			if mode == "stop-before-ack" {
				w.b.cfg.ProgressMode = "summary"
				w.tanTick(time.Now())
				r := result.job
				nativeUntil(t, w, func() bool { return r.previewID != 0 })
				btwClick(t, w, 11, 7, r.previewID, tanPrefix+r.token)
				nativeUntil(t, w, func() bool { return queueState(t, w, 10) == "cancelled" })
			}
			if mode == "malformed" {
				result.err, result.ack = nil, json.RawMessage(`{"agentInvoked":"invalid"}`)
			}
			w.tanFinished(result)
			switch mode {
			case "report":
				if queueState(t, w, 10) != "done" || strings.Count(nativeOutputs(t, w), "quick report") != 1 {
					t.Fatal("lost ACK discarded or duplicated the earlier report")
				}
			case "stop-before-ack":
				if researchTraceCount(trace, "cancel_subagent", "agent-live") != 1 || queueState(t, w, 10) != "cancelled" {
					t.Fatal("pre-ACK Stop did not retain the native cancellation")
				}
			default:
				w.tanTick(time.Now().Add(2 * time.Hour))
				if w.tanCount() != 1 || w.canReleaseRuntime() || queueState(t, w, 10) != "submitted" {
					t.Fatal("lost control of a bound Tan after an inconclusive ACK")
				}
				nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": tanTestRow("tan-result", "agent-live", work, "late report", false)})
				nativeUntil(t, w, func() bool { return queueState(t, w, 10) == "done" })
				if !strings.Contains(researchBody(t, w, 10), "late report") {
					t.Fatal("lost the bound agent's report")
				}
			}
			if w.tanCount() != 0 || researchTraceCount(trace, "prompt", "/tan "+work) != 1 {
				t.Fatal("a late ACK revived or replayed a completed Tan")
			}
		})
	}
}

func TestTanStopSurvivesLostAckAndDelayedBinding(t *testing.T) {
	for _, mode := range []string{"dispatch", "dispatch-after-timeout", "progress-after-timeout"} {
		t.Run(mode, func(t *testing.T) {
			w, _, trace := nativeWorker(t, "tan")
			result := tanWithLostAck(t, w, "naming")
			nativeInput(t, w, 11, "/stop", false)
			w.tanFinished(result)
			event := tanTestRow("background-tan-dispatch", "late", "naming", "", false)
			if mode != "dispatch" {
				now := time.Now()
				w.tanTick(now)
				w.tanTick(now.Add(2 * time.Minute))
				if w.tanCount() != 1 || queueState(t, w, 10) != "submitted" || w.canReleaseRuntime() {
					t.Fatal("timeout released a Tan with an outstanding Stop")
				}
			}
			if mode == "progress-after-timeout" {
				event = json.RawMessage(`{"type":"subagent_progress","payload":{"agent":"tan","detached":true,"assignment":"naming","progress":{"id":"late"}}}`)
			}
			nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": event})
			nativeUntil(t, w, func() bool { return queueState(t, w, 10) == "cancelled" })
			if w.tanCount() != 0 || researchTraceCount(trace, "prompt", "/tan naming") != 1 || researchTraceCount(trace, "cancel_subagent", "late") != 1 {
				t.Fatal("late binding lost the Stop intent or replayed the task")
			}
		})
	}
}

func TestTanSharesWaitingCapacityDuringPause(t *testing.T) {
	w, _, trace := nativeWorker(t, "tan")
	w.b.cfg.QueueCapacity = 2
	nativeInput(t, w, 10, "/tan naming", false)
	nativeUntil(t, w, func() bool { return w.tan.jobs[10] != nil && w.tan.jobs[10].accepted })
	nativeInput(t, w, 11, "/pause on", false)
	nativeUntil(t, w, func() bool { return w.pause.active() && w.pause.cancel == nil })
	nativeInput(t, w, 12, "pending prompt", false)
	nativeInput(t, w, 13, "/tan waiting", false)
	w.tanTick(time.Now().Add(2 * time.Hour))
	nativeInput(t, w, 14, "/tan overflow", false)
	nativeInput(t, w, 15, "overflow prompt", false)
	if queueState(t, w, 12) != "pending" || queueState(t, w, 13) != "pending" || queueState(t, w, 14) != "cancelled" || queueState(t, w, 15) != "cancelled" || w.tanCount() != 2 {
		t.Fatal("queued Tan and ordinary prompt did not share the paused queue limit")
	}
	nativeInput(t, w, 16, "/stop", false)
	if w.pendingInputFull() || queueState(t, w, 12) != "cancelled" || queueState(t, w, 13) != "cancelled" {
		t.Fatal("Stop did not release the waiting reservations")
	}
	w.event(tanTestRow("background-tan-dispatch", "late", "naming", "", false))
	nativeUntil(t, w, func() bool { return w.tanCount() == 0 })
	nativeInput(t, w, 17, "/pause off", false)
	nativeUntil(t, w, func() bool { return !w.pause.blocked() })
	nativeInput(t, w, 18, "/tan fast", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 18) == "done" })
	if researchTraceCount(trace, "prompt", "/tan waiting") != 0 || researchTraceCount(trace, "prompt", "/tan overflow") != 0 || researchTraceCount(trace, "prompt", "/tan fast") != 1 {
		t.Fatal("withdrawn Tan reached OMP or later capacity was lost")
	}
}

func TestTanWaitingCapacityReleasedOnSubmission(t *testing.T) {
	w, _, _ := nativeWorker(t, "tan")
	w.b.cfg.QueueCapacity = 1
	nativeInput(t, w, 10, "/tan first", false)
	nativeInput(t, w, 11, "/tan overflow", false)
	if queueState(t, w, 11) != "cancelled" {
		t.Fatal("cold setup bypassed queue capacity")
	}
	nativeUntil(t, w, func() bool { return w.tan.jobs[10] != nil && w.tan.jobs[10].agent != "" })
	nativeInput(t, w, 12, "/tan fast", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 12) == "done" })
	if queueState(t, w, 10) != "submitted" || w.pendingInputFull() {
		t.Fatal("a running Tan occupied the waiting queue")
	}
}

func TestTanStopWhileNamingAndGlobalStop(t *testing.T) {
	w, _, trace := nativeWorker(t, "tan")
	nativeInput(t, w, 10, "/tan active", false)
	nativeInput(t, w, 11, "/tan naming", false)
	nativeInput(t, w, 12, "/tan waiting", false)
	nativeUntil(t, w, func() bool {
		a, b := w.tan.jobs[10], w.tan.jobs[11]
		return a != nil && b != nil && a.accepted && b.accepted && a.agent != ""
	})
	w.stopTans()
	if queueState(t, w, 12) != "cancelled" || researchTraceCount(trace, "prompt", "/tan waiting") != 0 {
		t.Fatal("Stop did not withdraw an undispatched job")
	}
	w.event(tanTestRow("background-tan-dispatch", "Late", "naming", "", false))
	nativeUntil(t, w, func() bool { return w.tanCount() == 0 })
	if researchTraceCount(trace, "cancel_subagent", "Late") != 1 || researchTraceCount(trace, "cancel_subagent", "agent-active") != 1 || queueState(t, w, 10) != "cancelled" || queueState(t, w, 11) != "cancelled" {
		t.Fatal("global Stop missed an active or still naming Tan")
	}
}

func TestTanSessionRetirementAndLateResult(t *testing.T) {
	w, _, _ := nativeWorker(t, "tan")
	nativeInput(t, w, 10, "/tan naming", false)
	nativeUntil(t, w, func() bool { return w.tan.jobs[10] != nil && w.tan.jobs[10].accepted })
	w.event(tanTestRow("background-tan-dispatch", "old", "naming", "", false))
	if w.canReleaseRuntime() {
		t.Fatal("idle runtime was releasable while a Tan was running")
	}
	w.releaseRuntime(true)
	nativeInput(t, w, 11, "/tan naming", false)
	nativeUntil(t, w, func() bool { return w.tan.jobs[11] != nil && w.tan.jobs[11].accepted })
	w.event(tanTestRow("tan-result", "old", "naming", "stale", false))
	w.event(tanTestRow("background-tan-dispatch", "new", "naming", "", false))
	w.event(tanTestRow("tan-result", "new", "naming", "failed locally", true))
	if queueState(t, w, 10) != "uncertain" || queueState(t, w, 11) != "cancelled" || !strings.Contains(researchBody(t, w, 11), "failed locally") || strings.Contains(nativeOutputs(t, w), "stale") {
		t.Fatal("replacement Tan received stale reports or lost failure")
	}
}
