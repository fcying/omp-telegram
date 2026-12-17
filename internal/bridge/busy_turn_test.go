package bridge

import (
	"context"
	"strings"
	"testing"

	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

func TestBusyPromptRejectionKeepsPromptQueued(t *testing.T) {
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
	w.active, w.busy = 10, true
	q := queued{id: 10, text: "Continue"}
	w.pendingSubmission = &q
	w.operationReturned(operationResult{kind: "prompt", err: &omp.CommandRejection{
		Command: "prompt",
		Message: "Agent is already processing. Use steer() or followUp() to queue messages, or wait for completion.",
	}})
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "pending" {
		t.Fatalf("inbox state after busy rejection = %q, want pending", state)
	}
	if len(w.queue) != 1 || w.queue[0].id != 10 || w.queue[0].text != "Continue" {
		t.Fatalf("queued prompt after busy rejection = %+v", w.queue)
	}
	if !w.externalTurn || w.taskActive() || w.pendingSubmission != nil {
		t.Fatalf("busy rejection state: externalTurn=%t active=%d pending=%v", w.externalTurn, w.active, w.pendingSubmission)
	}
}

func TestExternalTurnDeliversOnlyCompletedFinalReport(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	count := func() int {
		var n int
		requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=? AND text LIKE '%ba61ffe3%'", w.key.chat, w.key.thread).Scan(&n))
		return n
	}
	w.event([]byte(`{"type":"agent_start"}`))
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"partial answer"}}`))
	w.event([]byte(`{"type":"agent_end","isTerminal":false,"messages":[]}`))
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","stopReason":"error","errorStatus":429,"content":[{"type":"text","text":"partial answer"}]}]}`))
	if got := count(); got != 0 {
		t.Fatalf("failed external turn delivered %d report(s)", got)
	}
	w.event([]byte(`{"type":"agent_start"}`))
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"✅ Committed as ba61ffe3 on main."}]}]}`))
	if got := count(); got != 1 {
		t.Fatalf("completed external turn delivered %d report(s)", got)
	}
	if w.externalTurn {
		t.Fatal("terminal external agent_end kept the runtime gate")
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
	if len(w.queue) != 0 || w.active == 0 {
		t.Fatalf("prompt not dispatched after external turn ended: queue=%d active=%d", len(w.queue), w.active)
	}
	if w.pendingSubmission == nil || !strings.Contains(w.pendingSubmission.text, "deferred behind external turn") {
		t.Fatalf("dispatched prompt = %+v", w.pendingSubmission)
	}
}
