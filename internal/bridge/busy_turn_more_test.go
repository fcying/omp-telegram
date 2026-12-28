package bridge

import (
	"context"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/store"
)

func TestBusyProbeRecoversWithoutTerminalEvent(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Submit(10, 0))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, confirms: map[string]confirmation{}})
	w.pendingSubmission = &pendingSubmission{q: queued{id: 10, text: "Continue"}}
	w.ingestEvent([]byte(`{"type":"agent_start"}`))
	w.operationReturned(operationResult{kind: "prompt", events: w.rpcEventsConsumed + 1, err: busyRejection()})
	if !w.externalTurn || w.busyRetryID != 10 {
		t.Fatalf("busy deferral: external=%t gate=%d", w.externalTurn, w.busyRetryID)
	}
	w.event([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"unconfirmed report"}]}}`))
	w.busyProbeActive = true
	w.operationReturned(operationResult{kind: "busy_state", active: 10, events: w.rpcEventsConsumed, data: []byte(`{"isStreaming":false,"isCompacting":false,"isSettled":true}`)})
	var reports int
	requireStoreOK(t, db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE text='unconfirmed report'").Scan(&reports))
	if reports != 0 {
		t.Fatal("idle probe delivered a report without terminal confirmation")
	}
	if w.externalTurn || w.busyRetryID != 0 || w.busyProbeActive {
		t.Fatalf("idle probe did not release the gate: external=%t gate=%d active=%t", w.externalTurn, w.busyRetryID, w.busyProbeActive)
	}
	if !w.canDispatch() {
		t.Fatal("queue stayed blocked after confirmed idle")
	}
}

func TestBusyRetriesAreBounded(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Submit(10, 0))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, confirms: map[string]confirmation{}})
	w.pendingSubmission = &pendingSubmission{q: queued{id: 10, text: "Continue", busyRetries: maxBusySubmissionAttempts - 1}}
	w.operationReturned(operationResult{kind: "prompt", err: busyRejection()})
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "failed" {
		t.Fatalf("exhausted busy prompt state = %q, want failed", state)
	}
	if len(w.queue) != 0 || w.busyRetryID != 0 {
		t.Fatalf("queue=%+v gate=%d", w.queue, w.busyRetryID)
	}
	var notices int
	requireStoreOK(t, db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE text LIKE '%session stayed busy%'").Scan(&notices))
	if notices != 1 {
		t.Fatalf("busy exhaustion notices = %d", notices)
	}
}

func TestExternalTurnDeliversMessageEndWhenAgentEndOmitsMessages(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	w.event([]byte(`{"type":"agent_start"}`))
	w.event([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"final from message_end"}]}}`))
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
	var count int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=? AND text=?", w.key.chat, w.key.thread, "final from message_end").Scan(&count))
	if count != 1 {
		t.Fatalf("message_end report delivered %d times", count)
	}
}

func TestExternalTurnDeliversRepeatedMessageOnce(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	body := `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"once"}]}}`
	w.event([]byte(`{"type":"agent_start"}`))
	w.event([]byte(body))
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"once"}]}]}`))
	var count int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=? AND text=?", w.key.chat, w.key.thread, "once").Scan(&count))
	if count != 1 {
		t.Fatalf("repeated report delivered %d times", count)
	}
}

func TestExternalTurnDefersQueuedPromptUntilAgentEnd(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	w.event([]byte(`{"type":"agent_start"}`))
	if !w.externalTurn {
		t.Fatal("unsolicited agent_start did not mark the external turn")
	}
	command("deferred behind external turn")
	if w.client == nil {
		t.Fatal("prompt preparation did not start the runtime")
	}
	if len(w.queue) != 1 || w.active != 0 {
		t.Fatalf("prompt raced an external turn: queue=%d active=%d", len(w.queue), w.active)
	}
	w.event([]byte(`{"type":"agent_end","isTerminal":false,"messages":[]}`))
	if !w.externalTurn {
		t.Fatal("yielded external turn released the runtime gate early")
	}
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
	if w.externalTurn {
		t.Fatal("terminal external agent_end kept the runtime gate")
	}
	w.dispatch()
	if len(w.queue) != 0 || w.pendingSubmission == nil {
		t.Fatalf("prompt not dispatched after external turn ended: queue=%d pending=%v", len(w.queue), w.pendingSubmission)
	}
	if w.active != 2 {
		t.Fatalf("dispatched queue head was not active: active=%d", w.active)
	}
	if !strings.Contains(w.pendingSubmission.q.text, "deferred behind external turn") {
		t.Fatalf("dispatched prompt = %+v", w.pendingSubmission)
	}
}

func TestExternalTurnBlocksExistingQueueHead(t *testing.T) {
	w := &worker{externalTurn: true}
	if !w.taskOrSessionBusy() || !w.sessionControlBusy() {
		t.Fatal("unsolicited turn with an empty queue was not treated as busy")
	}
	w.queue = []queued{{id: 5}}
	if !w.taskOrSessionBusy() || !w.sessionControlBusy() || w.canDispatch() {
		t.Fatal("external turn exempted an existing queue head")
	}
}

func TestBusyProbeCannotReleaseAnotherPromptOrOvertakeEvents(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	w.b.cfg.QueueCapacity = 4
	command("first")
	command("second")
	w.busyRetryID, w.busyProbeActive = 2, true
	idle := operationResult{kind: "busy_state", active: 2, generation: w.binding.Generation, clientID: w.client.ID(), turn: w.turn, events: w.rpcEventsConsumed,
		data: []byte(`{"isStreaming":false,"isCompacting":false,"isSettled":true}`)}
	w.cancelQueuedTask(2)
	if !w.canDispatch() {
		t.Fatal("cancelled retry still blocked the queue")
	}
	w.busyRetryID, w.busyProbeActive = 3, true
	w.operationFinished(idle)
	if !w.busyProbeActive || w.canDispatch() {
		t.Fatal("cancelled prompt's probe released its successor")
	}
	idle.active = 3
	stale := idle
	stale.clientID++
	w.operationFinished(stale)
	stale = idle
	stale.generation++
	w.operationFinished(stale)
	stale = idle
	stale.turn++
	w.operationFinished(stale)
	if !w.busyProbeActive || w.canDispatch() {
		t.Fatal("stale runtime probe released the current retry")
	}
	w.event([]byte(`{"type":"agent_start"}`))
	w.operationFinished(idle)
	if !w.externalTurn || w.busyRetryID != 3 || w.busyProbeActive {
		t.Fatal("an older idle result erased newer native activity")
	}
	w.event([]byte(`{"type":"agent_end","isTerminal":true}`))
	w.busyProbeActive = true
	idle.events = w.rpcEventsConsumed + 1
	w.operationFinished(idle)
	if w.canDispatch() {
		t.Fatal("idle probe overtook an unread event")
	}
}

// Use the RPC pipe so the reader and actor agree on the get_state boundary.
func startUnterminatedExternalTurn(t *testing.T, w *worker) {
	t.Helper()
	nativeRPC(t, w, "fixture_external_start", nil)
	nativeUntil(t, w, func() bool { return w.externalTurn })
}

func TestBusyProbesWaitForConfirmedIdle(t *testing.T) {
	for _, tc := range []struct {
		name     string
		state    string
		external bool
	}{
		{"streaming", `{"isStreaming":true,"isCompacting":false,"isSettled":false}`, true},
		{"compaction", `{"isStreaming":false,"isCompacting":true,"isSettled":false}`, false},
		{"async", `{"isStreaming":false,"isCompacting":false,"isSettled":true,"hasPendingAsyncWork":true}`, true},
		{"queued", `{"isStreaming":false,"isCompacting":false,"isSettled":true,"queuedMessageCount":1}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			command("/new " + t.TempDir())
			w.b.cfg.QueueCapacity = 2
			command("deferred")
			w.busyRetryID = 2
			if tc.external {
				startUnterminatedExternalTurn(t, w)
			}
			result := operationResult{kind: "busy_state", active: 2, generation: w.binding.Generation, clientID: w.client.ID(), turn: w.turn, events: w.rpcEventsConsumed, data: []byte(tc.state)}
			for range 300 {
				w.busyProbeActive = true
				w.operationFinished(result)
			}
			if queueState(t, w, 2) != "pending" || w.canDispatch() || w.externalTurn != tc.external || w.client == nil {
				t.Fatal("normal runtime activity failed or released the waiting prompt")
			}
			w.maybeProbeBusyRuntime(time.Now().Add(time.Minute))
			w.operationReturned(waitOperation(t, w))
			w.dispatch()
			if w.active != 2 || len(w.queue) != 0 || w.externalTurn {
				t.Fatal("confirmed idle did not resume the waiting prompt")
			}
		})
	}
}

func TestExternalTurnEndsDuringAutomaticCompaction(t *testing.T) {
	for _, end := range []string{"missing", "during-probe"} {
		t.Run(end, func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			w.b.cfg.QueueCapacity = 1
			command("/new " + t.TempDir())
			client := w.client
			startUnterminatedExternalTurn(t, w)
			nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{"type": "auto_compaction_start"}})
			nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{"type": "agent_end", "isTerminal": true}})
			nativeUntil(t, w, func() bool { return !w.externalTurn })
			nativeInput(t, w, 2, "after compaction", false)
			if w.busyRetryID != 0 || !w.compacting || queueState(t, w, 2) != "pending" {
				t.Fatal("external agent_end released work before compaction finished")
			}
			w.maybeProbeBusyRuntime(time.Now())
			if !w.busyProbeActive {
				t.Fatal("orphaned compaction blocked dispatch without starting an idle probe")
			}
			probe := waitOperation(t, w)
			if end == "missing" {
				// Keep the reader's actual boundary but report native compaction.
				probe.data = []byte(`{"isStreaming":false,"isCompacting":true,"isSettled":false}`)
				w.operationReturned(probe)
				w.dispatch()
				if !w.compacting || queueState(t, w, 2) != "pending" {
					t.Fatal("compacting snapshot released the waiting prompt")
				}
				w.maybeProbeBusyRuntime(w.busyRetryAt)
				w.operationReturned(waitOperation(t, w))
			} else {
				w.busyProbeErrors = maxBusyProbeErrors - 1
				w.event([]byte(`{"type":"auto_compaction_end"}`))
				probe.err = context.DeadlineExceeded
				w.operationReturned(probe)
			}
			w.dispatch()
			if w.client != client || w.compacting || w.active != 2 {
				t.Fatal("confirmed compaction completion did not resume work on the original runtime")
			}
			nativeUntil(t, w, func() bool { return queueState(t, w, 2) == "done" })
		})
	}
}

func TestExternalTurnRecoverySurvivesHeadRemoval(t *testing.T) {
	for _, mode := range []string{"cancel", "exhaust", "empty"} {
		t.Run(mode, func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			w.b.cfg.QueueCapacity = 4
			command("/new " + t.TempDir())
			command("first")
			if mode != "empty" {
				command("second")
			}
			w.busyRetryID = 2
			startUnterminatedExternalTurn(t, w)
			w.maybeProbeBusyRuntime(time.Now())
			old := waitOperation(t, w)
			if mode == "exhaust" {
				w.failBusySubmission(w.queue[0])
			} else {
				w.cancelQueuedTask(2)
			}
			w.operationReturned(old)
			if !w.externalTurn || w.canDispatch() || !w.sessionControlBusy() {
				t.Fatal("removing the head or its stale result released an external turn")
			}
			w.maybeProbeBusyRuntime(time.Now())
			w.operationReturned(waitOperation(t, w))
			if w.sessionControlBusy() {
				t.Fatal("missing terminal wedged the runtime after head removal")
			}
			if mode == "empty" {
				command("second")
			}
			w.dispatch()
			if w.active != 3 {
				t.Fatal("next task blocked after external recovery")
			}
		})
	}
}

func TestBusyProbeConsecutiveFailuresRetireRuntimeAndKeepQueue(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	w.b.cfg.QueueCapacity = 2
	command("waiting")
	w.event([]byte(`{"type":"agent_start"}`))
	w.event([]byte(`{"type":"auto_compaction_start"}`))
	old, binding := w.client, w.binding
	probe := operationResult{kind: "busy_state", generation: binding.Generation, clientID: old.ID(), turn: w.turn, events: w.rpcEventsConsumed}
	for range maxBusyProbeErrors - 1 {
		w.busyProbeActive = true
		probe.err = context.DeadlineExceeded
		w.operationFinished(probe)
	}
	w.busyProbeActive = true
	probe.err, probe.data = nil, []byte(`{"isStreaming":true}`)
	w.operationFinished(probe)
	for range maxBusyProbeErrors - 1 {
		w.busyProbeActive = true
		probe.err = context.DeadlineExceeded
		w.operationFinished(probe)
	}
	if w.client != old || !w.externalTurn || w.canDispatch() {
		t.Fatal("healthy busy state did not reset the consecutive failure budget")
	}
	w.busyProbeActive = true
	probe.err, probe.data = nil, []byte(`{}`)
	w.operationFinished(probe)
	if w.client != nil || w.externalTurn || !sameBindingIdentity(w.binding, binding) || queueState(t, w, 2) != "pending" {
		t.Fatal("unobservable runtime was retained or pending work was lost")
	}
	w.dispatch()
	nativeUntil(t, w, func() bool { return w.active == 2 })
	if w.client == old || queueState(t, w, 2) != "submitted" {
		t.Fatal("waiting prompt did not resume on a fresh runtime")
	}
}
