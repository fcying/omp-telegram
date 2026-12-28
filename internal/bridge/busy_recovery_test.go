package bridge

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"omp-telegram/internal/media"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

func TestBusyRejectionResubmitsWithAttachments(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	dir := filepath.Join(w.b.cfg.DataDir, "attachments", "inbox", "incoming-retry")
	requireStoreOK(t, os.MkdirAll(dir, 0700))
	file := filepath.Join(dir, "photo.jpg")
	if err := os.WriteFile(file, []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	w.b.retainIncoming(dir)
	requireStoreOK(t, w.b.db.Accept(920, []byte(`{"update_id":920}`)))
	requireStoreOK(t, w.b.db.Submit(920, 0))
	q := queued{id: 920, user: 7, text: "photo task", directory: dir, images: []media.Image{{Type: "image", Data: "aW1hZ2U=", MimeType: "image/jpeg"}}}
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: 920, err: busyRejection()})
	if w.pendingSubmission != nil || w.busyRetryID != 920 {
		t.Fatalf("busy rollback left pending=%v gate=%d", w.pendingSubmission, w.busyRetryID)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("busy rollback removed attachment: %v", err)
	}
	w.busyProbeActive = true
	w.operationReturned(operationResult{kind: "busy_state", active: q.id, clientID: w.client.ID(), generation: w.binding.Generation, turn: w.turn, events: w.rpcEventsConsumed, data: []byte(`{"isStreaming":false,"isCompacting":false,"isSettled":true}`)})
	if w.busyRetryID != 0 {
		t.Fatalf("idle probe kept retry gate %d", w.busyRetryID)
	}
	w.dispatch()
	if w.pendingSubmission == nil || w.pendingSubmission.q.id != 920 {
		t.Fatalf("prompt was not resubmitted: %+v", w.pendingSubmission)
	}
	if w.pendingSubmission.q.directory != dir || len(w.pendingSubmission.q.images) != 1 || w.activeAttachmentDir != dir {
		t.Fatalf("resubmission lost attachments: dir=%q images=%d active=%q", w.pendingSubmission.q.directory, len(w.pendingSubmission.q.images), w.activeAttachmentDir)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("resubmission removed attachment: %v", err)
	}
}

func TestBusyRejectionAfterStopCancelsOnlyRequestedWork(t *testing.T) {
	for _, tc := range []struct {
		name           string
		button, reject bool
	}{
		{"command", false, false}, {"button", true, false},
		{"command-rejected-abort", false, true}, {"button-rejected-abort", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.reject {
				t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "abort")
			}
			w, _, command := setupWorkspaceWorker(t)
			command("/new " + t.TempDir())
			dir := filepath.Join(w.b.cfg.DataDir, "attachments", "inbox", "incoming-stopped")
			requireStoreOK(t, os.MkdirAll(dir, 0700))
			requireStoreOK(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("unsubmitted"), 0600))
			q := queued{id: 920, user: 7, text: "original", directory: dir}
			w.b.retainIncoming(q.directory)
			requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":920}`)))
			requireStoreOK(t, w.b.db.Submit(q.id, 0))
			requireStoreOK(t, w.b.db.Accept(921, []byte(`{"update_id":921}`)))
			w.queue = []queued{{id: 921, text: "following"}}
			w.beginRootSubmission(q)
			w.pendingSubmission = &pendingSubmission{q: q}
			w.rpcOperationActive = true
			if tc.button {
				w.stopActiveTask()
			} else {
				w.stop()
			}
			w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, err: busyRejection()})
			drainControlOperations(t, w)
			if queueState(t, w, q.id) != "cancelled" || w.busyRetryID != 0 || w.taskActive() {
				t.Fatal("stopped prompt was revived by the busy rejection")
			}
			_, err := os.Stat(q.directory)
			_, retained := w.b.incomingInUseSnapshot()[q.directory]
			if retained || !os.IsNotExist(err) {
				t.Fatalf("stopped attachment still in use=%t, stat=%v", retained, err)
			}
			if tc.button {
				if len(w.queue) != 1 || w.queue[0].id != 921 || queueState(t, w, 921) != "pending" {
					t.Fatal("task Stop did not preserve the following prompt")
				}
			} else if len(w.queue) != 0 || queueState(t, w, 921) != "cancelled" {
				t.Fatal("/stop did not clear the queue")
			}
		})
	}
}

func TestBusyStopPreemptsStatusAndSurvivesResearchLookup(t *testing.T) {
	for _, mode := range []string{"status-command", "status-button", "research-command", "research-button"} {
		t.Run(mode, func(t *testing.T) {
			research := mode == "research-command" || mode == "research-button"
			fixture := ""
			if research {
				fixture = "autoresearch"
			}
			w, _, trace := nativeWorker(t, fixture)
			nativeCatalogReady(t, w)
			q := queued{id: 920, user: 7, text: "stopped"}
			requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":920}`)))
			requireStoreOK(t, w.b.db.Submit(q.id, 0))
			w.beginRootSubmission(q)
			w.pendingSubmission = &pendingSubmission{q: q}
			w.rpcOperationActive = true
			if research {
				w.rememberResearchMode(w.client, false)
				nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "updated"})
			} else {
				nativeInput(t, w, 921, "/status", false)
				if w.controlOp != controlStatus {
					t.Fatal("status did not wait for prompt admission")
				}
			}
			if mode == "status-button" || mode == "research-button" {
				w.stopActiveTask()
			} else {
				nativeInput(t, w, 922, "/stop", false)
			}
			if research && (w.research.control == nil || w.research.control.intent != "stop") {
				t.Fatal("catalog change did not force the asynchronous stop lookup")
			}
			if !research && w.controlOp != controlAbort {
				t.Fatal("ordinary Stop did not preempt the pending status query")
			}
			w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, err: busyRejection()})
			nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.rpcOperationActive })
			if queueState(t, w, q.id) != "cancelled" || len(w.queue) != 0 || w.busyRetryID != 0 || researchTraceCount(trace, "prompt", "stopped") != 0 {
				t.Fatal("Stop lost ownership of the rejected submission")
			}
		})
	}
}

func TestOrdinaryStopPreemptsStatusAfterAdmission(t *testing.T) {
	w, _, trace := nativeWorker(t, "")
	nativeInput(t, w, 100, "wait", false)
	nativeUntil(t, w, func() bool { return w.taskRunning() && !w.rpcOperationActive })
	nativeInput(t, w, 101, "/status", false)
	w.stopActiveTask()
	drainControlOperations(t, w)
	if queueState(t, w, 100) != "cancelled" || w.client != nil || researchTraceCount(trace, "abort", "") != 1 {
		t.Fatal("status prevented the admitted root from being stopped")
	}
}

func TestBusyRollbackFailureStopsWorkerAndReleasesAttachment(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	w.b.fatal = make(chan error, 1)
	q := queued{id: 921, text: "photo", directory: t.TempDir()}
	w.b.retainIncoming(q.directory)
	requireStoreOK(t, w.b.db.Accept(q.id, []byte(`{"update_id":921}`)))
	requireStoreOK(t, w.b.db.Submit(q.id, 0))
	_, err := w.b.db.DB.Exec(`CREATE TRIGGER reject_reopen BEFORE UPDATE OF state ON inbox
WHEN OLD.id=921 AND NEW.state='pending' BEGIN SELECT RAISE(ABORT,'rollback rejected'); END`)
	requireStoreOK(t, err)
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.operationReturned(operationResult{kind: "prompt", generation: w.binding.Generation, active: q.id, err: busyRejection()})
	w.b.incomingMu.Lock()
	_, retained := w.b.incomingInUse[q.directory]
	w.b.incomingMu.Unlock()
	if retained || len(w.b.fatal) != 1 || w.ctx.Err() == nil || len(w.queue) != 0 || queueState(t, w, q.id) != "submitted" {
		t.Fatal("failed rollback silently dropped or replayed the task, or leaked its attachment")
	}
}

func TestNonBusyPromptRejectionStaysUncertain(t *testing.T) {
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
	w.b.cfg.QueueCapacity = 4
	q := queued{id: 10, text: "Continue"}
	w.beginRootSubmission(q)
	w.pendingSubmission = &pendingSubmission{q: q}
	w.operationReturned(operationResult{kind: "prompt", err: &omp.CommandRejection{Command: "prompt", Message: "Extension is already processing this request"}})
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "uncertain" {
		t.Fatalf("non-busy rejection state = %q, want uncertain", state)
	}
	if len(w.queue) != 0 || w.busyRetryID != 0 || w.pendingSubmission != nil || w.taskActive() {
		t.Fatalf("non-busy rejection requeued work: queue=%d gate=%d pending=%v active=%d", len(w.queue), w.busyRetryID, w.pendingSubmission, w.active)
	}
}
