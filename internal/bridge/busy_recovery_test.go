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
	dir := t.TempDir()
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
	w.operationReturned(operationResult{kind: "busy_state", data: []byte(`{"isStreaming":false,"isCompacting":false,"isSettled":true}`)})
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
	w.operationReturned(operationResult{kind: "prompt", err: &omp.CommandRejection{Command: "prompt", Code: "invalid_request", Message: "bad input"}})
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "uncertain" {
		t.Fatalf("non-busy rejection state = %q, want uncertain", state)
	}
	if len(w.queue) != 0 || w.busyRetryID != 0 || w.pendingSubmission != nil || w.taskActive() {
		t.Fatalf("non-busy rejection requeued work: queue=%d gate=%d pending=%v active=%d", len(w.queue), w.busyRetryID, w.pendingSubmission, w.active)
	}
}
