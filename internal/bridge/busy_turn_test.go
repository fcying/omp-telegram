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

func TestBusyRollbackRetiresLatePreviewWithoutReusingTurn(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	q := queued{id: 913, text: "retry"}
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":913}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.previewBusy = true
	w.previewRetirement = &previewRetirement{}
	late := previewResult{created: true, id: 701, taskID: q.id, turn: w.turn, generation: w.binding.Generation, epoch: w.previewEpoch, retirement: w.previewRetirement}
	w.operationReturned(operationResult{kind: "prompt", active: q.id, generation: w.binding.Generation, err: busyRejection()})
	w.busyProbeActive = true
	w.operationReturned(operationResult{kind: "busy_state", active: q.id, clientID: w.client.ID(), turn: w.turn, generation: w.binding.Generation, events: w.rpcEventsConsumed,
		data: []byte(`{"isStreaming":false,"isCompacting":false,"isSettled":true}`)})
	w.dispatch()
	if w.active != q.id || w.turn == late.turn {
		t.Fatal("retry did not acquire a fresh turn")
	}
	w.previewFinished(late)
	awaitProgressDeletion(t, w, q.id, late.id)
	deleted := f.deletedMessageIDs()
	if len(deleted) == 0 || deleted[0] != late.id || w.previewID != 0 {
		t.Fatal("late progress was retained or attached to the next attempt")
	}
}

func TestExternalTurnDeliversOnlyCompletedFinalReport(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	count := func() int {
		var n int
		requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=?", w.key.chat, w.key.thread).Scan(&n))
		return n
	}
	before := count()
	const cached = `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"earlier answer"}]}}`
	const emptyEnd = `{"type":"agent_end","isTerminal":true,"messages":[]}`
	for _, tc := range []struct {
		name   string
		events []string
	}{
		{"failed stream", []string{`{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","stopReason":"error","errorStatus":429}]}`}},
		{"delta only", []string{emptyEnd}},
		{"new partial message", []string{cached, `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"partial answer"}}`, emptyEnd}},
		{"cancelled", []string{cached, `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"aborted"}]}`}},
		{"metadata error", []string{cached, `{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop","errorStatus":429}]}`}},
		{"omitted error", []string{cached, `{"type":"message_end","message":{"role":"assistant","stopReason":"error"}}`, emptyEnd}},
		{"yielded", []string{cached, `{"type":"agent_end","isTerminal":false}`, emptyEnd}},
		{"length limit", []string{`{"type":"agent_end","messages":[{"role":"assistant","stopReason":"length","content":[{"type":"text","text":"partial answer"}]}]}`}},
	} {
		w.event([]byte(`{"type":"agent_start"}`))
		w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"partial answer"}}`))
		for _, raw := range tc.events {
			w.event([]byte(raw))
		}
		got := count()
		if got != before {
			t.Fatalf("%s delivered %d unexpected report(s)", tc.name, got-before)
		}
	}
	w.event([]byte(`{"type":"agent_start"}`))
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"✅ Committed as ba61ffe3 on main."}]}]}`))
	got := count()
	if got != before+1 {
		t.Fatalf("completed external turn delivered %d report(s)", got-before)
	}
	if w.externalTurn {
		t.Fatal("terminal external agent_end kept the runtime gate")
	}
}

func TestAcceptedPromptSeparatesExternalTurnAtAck(t *testing.T) {
	for _, mode := range []string{"unread", "buffered", "research"} {
		t.Run(mode, func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			w.b.cfg.QueueCapacity = 4
			command("/new " + t.TempDir())
			command("external-before-prompt-ack")
			w.dispatch()
			id, requestID, turn := w.active, w.rootRequestID, w.turn
			if id != 2 || requestID == "" || w.pendingSubmission == nil {
				t.Fatal("missing queued root submission")
			}
			if mode == "research" {
				w.research.root = true
			}
			result := waitOperation(t, w)
			if result.err != nil || result.events < w.rpcEventsConsumed+3 {
				t.Fatalf("prompt ACK did not cover external turn: %+v", result)
			}
			if mode != "unread" {
				// The worker can also see the new run's start before handling the ACK.
				for n := w.rpcEventsConsumed; n <= result.events; n++ {
					select {
					case raw := <-w.client.Events():
						w.ingestEvent(raw)
					case <-w.ctx.Done():
						t.Fatal("missing buffered event")
					}
				}
			}
			w.operationReturned(result)
			if w.active != id || w.rootRequestID != requestID || w.turn != turn || w.externalTurn || queueState(t, w, id) != "submitted" {
				t.Fatal("external turn settled or replaced the accepted root")
			}
			var count int
			requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE text='external done' AND COALESCE(inbox_id,0)=0").Scan(&count))
			if count != 1 {
				t.Fatalf("unowned reports = %d, want 1", count)
			}
			if mode == "research" {
				if !w.research.accepted || !w.research.roundOpen {
					t.Fatal("post-ACK research round was not opened")
				}
				return
			}
			for w.taskActive() {
				select {
				case raw := <-w.client.Events():
					w.ingestEvent(raw)
				case op := <-w.operations:
					w.operationReturned(op)
				case <-w.ctx.Done():
					t.Fatal("accepted prompt did not finish")
				}
			}
			if queueState(t, w, id) != "done" || researchBody(t, w, id) != "answer: external-before-prompt-ack" {
				t.Fatal("accepted prompt did not own exactly its own reply")
			}
		})
	}
}

func TestAcceptedPromptExternalEndAfterAck(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	requireStoreOK(t, w.b.db.Accept(911, []byte(`{"update_id":911}`)))
	requireStoreOK(t, w.b.db.Submit(911, 0))
	q := queued{id: 911, text: "new task"}
	w.pendingSubmission = &pendingSubmission{q: q}
	w.beginRootSubmission(q)
	w.rootRequestID = "new-root"
	w.ingestEvent([]byte(`{"type":"agent_start"}`))
	w.ingestEvent([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"outside"}]}}`))
	w.ingestEvent([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
	w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, events: w.rpcEventsConsumed + 1})
	if w.active != q.id || w.rootRequestID != "new-root" || queueState(t, w, q.id) != "submitted" {
		t.Fatal("external turn spanning the ACK settled the root")
	}
	var count int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE text='outside' AND COALESCE(inbox_id,0)=0").Scan(&count))
	if count != 1 {
		t.Fatalf("external reports = %d, want 1", count)
	}
	w.ingestEvent([]byte(`{"type":"agent_start"}`))
	w.ingestEvent([]byte(`{"type":"agent_end","messages":[{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"inside"}]}]}`))
	awaitReplyStatus(t, w)
	if queueState(t, w, q.id) != "done" || researchBody(t, w, q.id) != "inside" {
		t.Fatal("accepted root lost its own answer")
	}
}

func TestExternalTurnRejectsHostCallsAcrossPromptAck(t *testing.T) {
	for _, before := range []bool{true, false} {
		trace := filepath.Join(t.TempDir(), "rpc")
		t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
		w, _, command := setupWorkspaceWorker(t)
		command("/new " + t.TempDir())
		requireStoreOK(t, os.WriteFile(filepath.Join(w.binding.Workspace, "artifact.txt"), []byte("external"), 0600))
		q := queued{id: 911, text: "new task"}
		requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":911}`)))
		requireStoreOK(t, w.b.db.Submit(q.id, 0))
		w.beginRootSubmission(q)
		w.pendingSubmission = &pendingSubmission{q: q}
		w.ingestEvent([]byte(`{"type":"agent_start"}`))
		w.ingestEvent([]byte(`{"type":"host_tool_call","id":"external","toolName":"telegram_send","arguments":{"path":"artifact.txt","kind":"document"}}`))
		through := w.rpcEventsConsumed + 1
		if before {
			through++
		}
		w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, events: through})
		if len(w.hostRequests) != 0 || len(w.hostDeferred) != 0 {
			t.Fatal("foreign call acquired the root's attachment permissions")
		}
		select {
		case raw := <-w.client.Events():
			w.ingestEvent(raw)
		case <-w.ctx.Done():
			t.Fatal("external tool received no response")
		}
		waitFixtureRPCTrace(t, trace, "host_tool_error", "external")
		if w.externalTurn || w.active != q.id || queueState(t, w, q.id) != "submitted" {
			t.Fatal("external tool rejection was missing or settled the Telegram root")
		}
	}
}

func TestAcceptedNativePromptKeepsCorrelatedLocalResultBeforeAck(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	requireStoreOK(t, w.b.db.Accept(912, []byte(`{"update_id":912}`)))
	requireStoreOK(t, w.b.db.Submit(912, 0))
	q := queued{id: 912, text: "/native_local", kind: queuedNativeCommand}
	w.pendingSubmission = &pendingSubmission{q: q}
	w.beginRootSubmission(q)
	w.rootRequestID = "local-root"
	w.ingestEvent([]byte(`{"type":"prompt_result","status":"error","agentInvoked":false}`))
	w.ingestEvent([]byte(`{"type":"prompt_result","id":"local-root","status":"completed","agentInvoked":false,"sessionSettled":true}`))
	w.operationReturned(operationResult{kind: "native_prompt", generation: w.binding.Generation, active: q.id, events: w.rpcEventsConsumed + 2})
	state := queueState(t, w, q.id)
	if state != "done" || w.taskActive() {
		t.Fatalf("correlated native completion before ACK: state=%s active=%d", state, w.active)
	}
}

func TestPendingSubmissionBufferOverflowIsUncertain(t *testing.T) {
	for _, mode := range []string{"slots", "bytes", "prefix"} {
		t.Run(mode, func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			command("/new " + t.TempDir())
			w.b.cfg.QueueCapacity = 2
			command("external-before-prompt-ack")
			w.dispatch()
			ack := waitOperation(t, w)
			if ack.err != nil || ack.events <= w.rpcEventsConsumed {
				t.Fatal("fixture did not produce unread pre-ACK events")
			}
			p := w.pendingSubmission
			if mode == "slots" {
				for range omp.MaxRPCBufferedEvents {
					w.ingestEvent([]byte(`{"type":"agent_start"}`))
				}
			} else {
				// Precharge the budget without allocating a 64 MiB test frame.
				frame := []byte(`{"type":"agent_start"}`)
				p.heldBytes = omp.MaxRPCBufferedBytes - cap(frame)
				w.ingestEvent(frame)
			}
			if w.pendingSubmission != p || queueState(t, w, 2) != "submitted" {
				t.Fatal("buffer rejected a frame fitting exactly")
			}
			if mode != "prefix" {
				w.ingestEvent([]byte(`{"type":"agent_end"}`))
				if w.client != nil || w.taskActive() {
					t.Fatal("live overflow waited for ACK instead of retiring the task")
				}
			}
			ack.err = busyRejection()
			w.operationReturned(ack)
			if queueState(t, w, 2) != "uncertain" || w.client != nil || w.pendingSubmission != nil || w.taskActive() || len(w.queue) != 0 || w.busyRetryID != 0 {
				t.Fatal("overflow allowed replay or attribution of an incomplete event prefix")
			}
		})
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
