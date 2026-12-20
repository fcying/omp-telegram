package bridge

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

const busyMessage = "Agent is already processing. Use steer() or followUp() to queue messages, or wait for completion."

func busyRejection() error {
	return &omp.CommandRejection{Command: "prompt", Message: busyMessage}
}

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
	dir := t.TempDir()
	attachment := filepath.Join(dir, "photo.jpg")
	if err := os.WriteFile(attachment, []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	w.b.retainIncoming(dir)
	q := queued{id: 10, text: "Continue", directory: dir}
	w.pendingSubmission = &pendingSubmission{q: q}
	w.operationReturned(operationResult{kind: "prompt", err: busyRejection()})
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "pending" {
		t.Fatalf("inbox state after busy rejection = %q, want pending", state)
	}
	if len(w.queue) != 1 || w.queue[0].id != 10 || w.queue[0].text != "Continue" || w.queue[0].busyRetries != 1 {
		t.Fatalf("queued prompt after busy rejection = %+v", w.queue)
	}
	if w.externalTurn || w.taskActive() || w.pendingSubmission != nil || w.busyRetryID != 10 {
		t.Fatalf("busy rejection state: external=%t active=%d pending=%v gate=%d", w.externalTurn, w.active, w.pendingSubmission, w.busyRetryID)
	}
	if _, err := os.Stat(attachment); err != nil {
		t.Fatalf("busy rejection removed attachment: %v", err)
	}
	w.b.incomingMu.Lock()
	_, retained := w.b.incomingInUse[dir]
	w.b.incomingMu.Unlock()
	if !retained {
		t.Fatal("busy rejection released attachment retention")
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

func TestBusyRejectionReplaysPreAdmissionTurnAsExternal(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	requireStoreOK(t, w.b.db.Accept(910, []byte(`{"update_id":910}`)))
	requireStoreOK(t, w.b.db.Submit(910, 0))
	q := queued{id: 910, text: "queued prompt"}
	w.pendingSubmission = &pendingSubmission{q: q}
	w.beginRootSubmission(q)
	w.ingestEvent([]byte(`{"type":"agent_start"}`))
	w.ingestEvent([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"external done"}]}}`))
	w.ingestEvent([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
	if w.active != 910 || w.rpcEventsConsumed != 0 || len(w.pendingSubmission.held) != 3 {
		t.Fatalf("pending submission did not buffer events while task active: active=%d consumed=%d held=%d", w.active, w.rpcEventsConsumed, len(w.pendingSubmission.held))
	}
	res := operationResult{kind: "prompt", generation: w.binding.Generation, events: w.rpcEventsConsumed + 3, err: busyRejection()}
	w.operationReturned(res)
	if w.externalTurn || w.taskActive() || w.active != 0 || w.pendingSubmission != nil {
		t.Fatalf("pre-admission turn leaked into task state: external=%t active=%d", w.externalTurn, w.active)
	}
	if len(w.queue) != 1 || w.queue[0].id != 910 || w.busyRetryID != 910 {
		t.Fatalf("queue=%+v gate=%d", w.queue, w.busyRetryID)
	}
	var notices int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=? AND text=?", w.key.chat, w.key.thread, "external done").Scan(&notices))
	if notices != 1 {
		t.Fatalf("pre-admission external report delivered %d times", notices)
	}
	var state string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=910").Scan(&state))
	if state != "pending" {
		t.Fatalf("inbox state = %q, want pending", state)
	}
}
