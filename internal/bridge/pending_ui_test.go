package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"omp-telegram/internal/store"
)

func TestPromptOperationDeadline(t *testing.T) {
	for _, tc := range []struct {
		name              string
		ui                bool
		parentLimit, want time.Duration
	}{
		{"ordinary", false, time.Hour, 30 * time.Second},
		{"interactive", true, time.Hour, 10 * time.Minute},
		{"parent", true, time.Minute, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithTimeout(context.Background(), tc.parentLimit)
				defer cancel()
				p := &pendingSubmission{q: queued{id: 1}}
				p.firstEvent.Store(1)
				w := testWorker(t, &worker{ctx: parent, pendingSubmission: p, rpcOperations: []rpcOperation{{
					kind: "prompt", active: 1,
					call: func(ctx context.Context) (json.RawMessage, error) {
						<-ctx.Done()
						return nil, ctx.Err()
					},
				}}})
				start := time.Now()
				w.dispatchRPCOperation()
				if tc.ui {
					time.Sleep(time.Second)
					w.ingestEvent([]byte(`{"type":"extension_ui_request","method":"select","id":"select-1"}`))
					time.Sleep(15 * time.Second)
					w.ingestEvent([]byte(`{"type":"extension_ui_request","method":"select","id":"select-2"}`))
				}
				w.background.Wait()
				elapsed := time.Since(start)
				if elapsed != tc.want {
					t.Fatalf("prompt expired after %v, want %v", elapsed, tc.want)
				}
				if tc.want < tc.parentLimit {
					result := <-w.operations
					if !errors.Is(result.err, context.DeadlineExceeded) {
						t.Fatalf("prompt deadline error = %v", result.err)
					}
				}
			})
		})
	}
}

func TestPendingPromptPresentsNativeUIBeforeAck(t *testing.T) {
	w, _, _ := nativeWorker(t, "enabled")
	q := queued{id: 901, text: "review"}
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":901}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.pendingSubmission.firstEvent.Store(1)

	raw, err := json.Marshal(map[string]any{
		"type": "extension_ui_request", "id": "before-ack-select", "method": "select",
		"title": "Choose a review target", "options": []string{"Base branch", "Uncommitted changes"},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.ingestEvent(raw)
	if w.pendingSubmission == nil || len(w.pendingSubmission.held) != 0 || w.rpcEventsConsumed != 1 {
		t.Fatalf("pre-ACK UI prefix state: pending=%v consumed=%d", w.pendingSubmission != nil, w.rpcEventsConsumed)
	}
	if w.ask != nil || len(w.confirms) != 1 {
		t.Fatalf("native select was not presented: ask=%v confirmations=%d", w.ask != nil, len(w.confirms))
	}

	// A later event remains held and is replayed once after the matching ACK.
	w.ingestEvent([]byte(`{"type":"notice","message":"after UI"}`))
	if len(w.pendingSubmission.held) != 1 || w.rpcEventsConsumed != 1 {
		t.Fatal("post-UI event was consumed before its ACK boundary")
	}
}

func TestPendingPromptRejectsAmbiguousExternalUIAndDoesNotReplay(t *testing.T) {
	w, _, _ := nativeWorker(t, "enabled")
	q := queued{id: 902, text: "review"}
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":902}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.pendingSubmission.firstEvent.Store(1)

	w.ingestEvent([]byte(`{"type":"agent_start"}`))
	w.ingestEvent([]byte(`{"type":"extension_ui_request","id":"foreign-ui","method":"select","title":"External","options":["A"]}`))
	if w.pendingSubmission != nil || w.taskActive() || w.ask != nil || len(w.confirms) != 0 {
		t.Fatal("ambiguous external UI was attached to the submitted task")
	}
	if state := queueState(t, w, q.id); state != string(store.InboxUncertain) {
		t.Fatalf("ambiguous submission state = %q, want uncertain", state)
	}
}

func TestPendingPromptBusyRejectionAfterUIIsNotRetried(t *testing.T) {
	w, _, _ := nativeWorker(t, "enabled")
	q := queued{id: 905, text: "review"}
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":905}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.pendingSubmission.firstEvent.Store(1)
	w.ingestEvent([]byte(`{"type":"extension_ui_request","id":"busy-ui","method":"select","title":"Choose","options":["A"]}`))
	if w.pendingSubmission == nil || !w.pendingSubmission.uiObserved {
		t.Fatal("native UI was not recorded on the pending submission")
	}
	w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, err: busyRejection()})
	if w.pendingSubmission != nil || w.taskActive() || len(w.queue) != 0 || w.busyRetryID != 0 {
		t.Fatal("busy rejection retried a prompt after presenting native UI")
	}
	if state := queueState(t, w, q.id); state != string(store.InboxUncertain) {
		t.Fatalf("UI-bearing busy rejection state = %q, want uncertain", state)
	}
}

func TestPendingPromptBusyRejectionWithBufferedUIIsNotRetried(t *testing.T) {
	w, _, _ := nativeWorker(t, "enabled")
	q := queued{id: 906, text: "review"}
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":906}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	w.beginRootSubmission(q)
	p := &pendingSubmission{q: q}
	w.pendingSubmission = p
	p.firstEvent.Store(1)
	_, held := w.holdPendingEvent(p, []byte(`{"type":"extension_ui_request","id":"buffered-ui","method":"select","title":"Choose","options":["A"]}`))
	if !held {
		t.Fatal("failed to buffer native UI")
	}
	w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, events: 1, err: busyRejection()})
	if state := queueState(t, w, q.id); state != string(store.InboxUncertain) || len(w.queue) != 0 || w.busyRetryID != 0 {
		t.Fatalf("buffered UI busy rejection: state=%q queue=%d retry=%d", state, len(w.queue), w.busyRetryID)
	}
}

func TestPendingPromptCancellationIsNotReplayed(t *testing.T) {
	w, _, _ := nativeWorker(t, "enabled")
	q := queued{id: 903, text: "review"}
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":903}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.pendingSubmission.firstEvent.Store(1)

	w.ingestEvent([]byte(`{"type":"extension_ui_request","id":"before-ack-select","method":"select","title":"Choose","options":["A"]}`))
	w.ingestEvent([]byte(`{"type":"extension_ui_request","method":"cancel","targetId":"unrelated"}`))
	if len(w.confirms) != 1 || w.pendingSubmission == nil {
		t.Fatal("unrelated native cancel invalidated the live selection")
	}
	w.ingestEvent([]byte(`{"type":"extension_ui_request","method":"cancel","targetId":"before-ack-select"}`))
	if len(w.confirms) != 0 || w.pendingSubmission == nil || w.active != q.id {
		t.Fatal("native cancel should withdraw only its own dialog")
	}
	w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, events: 3})
	if w.pendingSubmission != nil || w.rpcEventsConsumed != 3 || w.active != q.id || len(w.confirms) != 0 {
		t.Fatal("ACK replayed or lost an already processed dialog")
	}
}

func TestPendingPromptUIAfterWireAckBelongsToAcceptedTask(t *testing.T) {
	w, _, _ := nativeWorker(t, "enabled")
	nativeCatalogReady(t, w)
	nativeInput(t, w, 2, "wait", false)
	ack := waitOperation(t, w)
	if ack.err != nil || ack.kind != "prompt" {
		t.Fatalf("prompt ACK = %s, %v", ack.kind, ack.err)
	}
	// The reader saw the ACK, but the worker handles agent_start and the
	// dialog first. Neither frame belongs to an unsolicited turn.
	nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": json.RawMessage(`{"type":"extension_ui_request","id":"accepted","method":"select","title":"Choose","options":["A"]}`)})
	through := w.client.QueuedEventSequence()
	for n := w.rpcEventsConsumed; n < through; n++ {
		select {
		case raw := <-w.client.Events():
			w.ingestEvent(raw)
		case <-time.After(3 * time.Second):
			t.Fatal("missing native dialog after prompt ACK")
		}
	}
	w.operationReturned(ack)
	if w.externalTurn || w.active != 2 || len(w.confirms) != 1 || w.rpcEventsConsumed != through {
		t.Fatal("post-ACK interactive prompt was mistaken for an external turn")
	}
}

func TestPendingPromptRejectsUIBeforeWrite(t *testing.T) {
	w, _, _ := nativeWorker(t, "enabled")
	q := queued{id: 907, user: 7, text: "review"}
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":907}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.pendingSubmission.firstEvent.Store(w.rpcEventsConsumed + 2)
	w.ingestEvent([]byte(`{"type":"extension_ui_request","id":"prior","method":"select","title":"Choose","options":["A"]}`))
	if w.client != nil || len(w.confirms) != 0 || queueState(t, w, q.id) != "uncertain" {
		t.Fatal("a dialog queued before the writer gate was attributed to the new task")
	}
}

func TestPendingPromptBusyRejectionReplaysOnlyUnprocessedPrefix(t *testing.T) {
	w, _, _ := nativeWorker(t, "enabled")
	q := queued{id: 904, text: "review"}
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":904}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.pendingSubmission.firstEvent.Store(1)
	w.ingestEvent([]byte(`{"type":"notice","message":"old event"}`))
	w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, events: 1, err: busyRejection()})
	if w.pendingSubmission != nil || w.taskActive() || len(w.queue) != 1 || w.queue[0].id != q.id || w.busyRetryID != q.id {
		t.Fatal("busy prompt rejection did not preserve the unsubmitted prompt")
	}
}
