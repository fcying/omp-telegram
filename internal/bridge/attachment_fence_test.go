package bridge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"omp-telegram/internal/omp"
)

func fenceWorker(t *testing.T) *worker {
	t.Helper()
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	if err := w.b.db.Accept(99, []byte(`{"update_id":99}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Mark(99, "submitted"); err != nil {
		t.Fatal(err)
	}
	w.active, w.busy, w.owner = 99, true, 7
	w.turn++
	return w
}

func fenceEvent(t *testing.T, w *worker, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	w.event(raw)
}

func fenceBatch(t *testing.T, w *worker, calls ...string) {
	t.Helper()
	blocks := make([]map[string]string, 0, len(calls)/2)
	for i := 0; i < len(calls); i += 2 {
		blocks = append(blocks, map[string]string{"type": "toolCall", "id": calls[i], "name": calls[i+1]})
	}
	fenceEvent(t, w, map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "stopReason": "toolUse", "content": blocks}})
}

func fenceSend(t *testing.T, w *worker, request, call, name string) {
	t.Helper()
	fenceEvent(t, w, map[string]any{"type": "host_tool_call", "id": request, "toolCallId": call, "toolName": "telegram_send", "arguments": map[string]string{"path": name}})
}

func fenceEnd(t *testing.T, w *worker, id, name string, failed bool) {
	t.Helper()
	fenceEvent(t, w, map[string]any{"type": "tool_execution_end", "toolCallId": id, "toolName": name, "isError": failed})
}

func fenceCount(t *testing.T, w *worker) int {
	t.Helper()
	var n int
	if err := w.b.db.DB.QueryRow("SELECT count(*) FROM outbox WHERE kind != 'text'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func fencePrepare(t *testing.T, w *worker) sendResult {
	t.Helper()
	select {
	case result := <-w.sendResults:
		if result.err != nil {
			t.Fatal(result.err)
		}
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("attachment snapshot did not complete")
		return sendResult{}
	}
}

func TestAttachmentFenceEarlierTool(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		failed     bool
	}{
		{"write completed", "write", false}, {"write failed", "write", true}, {"ask cancelled", "ask", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := fenceWorker(t)
			fenceBatch(t, w, "first", tc.tool, "send", "telegram_send")
			fenceSend(t, w, "host", "send", "artifact.txt")
			if _, ok := w.hostDeferred["host"]; !ok {
				t.Fatal("attachment was not held for earlier tool")
			}
			if n := fenceCount(t, w); n != 0 {
				t.Fatalf("queued %d attachments before tool completed", n)
			}
			if err := os.WriteFile(filepath.Join(w.binding.Workspace, "artifact.txt"), []byte("completed write"), 0600); err != nil {
				t.Fatal(err)
			}
			fenceEnd(t, w, "first", tc.tool, tc.failed)
			if tc.failed {
				if _, ok := w.hostRequests["host"]; ok {
					t.Fatal("failed predecessor retained attachment")
				}
				if n := fenceCount(t, w); n != 0 {
					t.Fatalf("failed predecessor queued %d attachments", n)
				}
				return
			}
			result := fencePrepare(t, w)
			data, err := os.ReadFile(result.file.Path)
			if err != nil || string(data) != "completed write" {
				t.Fatalf("snapshot = %q, %v", data, err)
			}
			w.preparedSend(result)
			if n := fenceCount(t, w); n != 1 {
				t.Fatalf("queued %d attachments", n)
			}
		})
	}
}

func TestAttachmentFenceDoesNotWaitForLaterTool(t *testing.T) {
	w := fenceWorker(t)
	if err := os.WriteFile(filepath.Join(w.binding.Workspace, "a"), []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	fenceBatch(t, w, "send", "telegram_send", "later", "write")
	fenceSend(t, w, "host", "send", "a")
	w.preparedSend(fencePrepare(t, w))
	if n := fenceCount(t, w); n != 1 {
		t.Fatalf("later call blocked attachment: %d", n)
	}
}

func TestAttachmentFenceTwoHostTools(t *testing.T) {
	w := fenceWorker(t)
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(w.binding.Workspace, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fenceBatch(t, w, "one", "telegram_send", "two", "telegram_send")
	fenceSend(t, w, "second", "two", "b")
	fenceSend(t, w, "first", "one", "a")
	w.preparedSend(fencePrepare(t, w))
	if n := fenceCount(t, w); n != 1 {
		t.Fatalf("first host queued %d attachments", n)
	}
	fenceEnd(t, w, "one", "telegram_send", false)
	w.preparedSend(fencePrepare(t, w))
	if n := fenceCount(t, w); n != 2 {
		t.Fatalf("both hosts queued %d attachments", n)
	}
}

func TestAttachmentFenceCancellationAndGeneration(t *testing.T) {
	for _, mode := range []string{"cancel", "generation"} {
		t.Run(mode, func(t *testing.T) {
			w := fenceWorker(t)
			fenceBatch(t, w, "first", "write", "send", "telegram_send")
			fenceSend(t, w, "host", "send", "a")
			if mode == "cancel" {
				fenceEvent(t, w, map[string]any{"type": "host_tool_cancel", "targetId": "host"})
			} else {
				w.releaseRuntime(true)
				w.binding.Generation++
			}
			fenceEnd(t, w, "first", "write", false)
			if n := fenceCount(t, w); n != 0 {
				t.Fatalf("%s queued %d attachments", mode, n)
			}
		})
	}
}

func TestAttachmentFenceRejectedAbortRetiresRuntime(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_HOLD_RPC", "")
	t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "abort")
	w := fenceWorker(t)
	client, binding := w.client, w.binding
	fenceBatch(t, w, "first", "write", "send", "telegram_send")
	fenceSend(t, w, "host", "send", "artifact.txt")
	if _, ok := w.hostDeferred["host"]; !ok {
		t.Fatal("attachment was not held for earlier tool")
	}
	acceptWorkerInput(t, w, 100, "/stop")
	result := waitOperation(t, w)
	if result.kind != "abort" || omp.ClassifyError(result.err) != "rejected" {
		t.Fatalf("abort result = %s, %v; want explicit rejection", result.kind, result.err)
	}
	w.operationReturned(result)
	assertRetiredOperationClient(t, w, client, binding)
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=99").Scan(&state); err != nil || state != "uncertain" {
		t.Fatalf("active task state = %q, error %v; want uncertain", state, err)
	}
	if n := fenceCount(t, w); n != 0 {
		t.Fatalf("rejected abort queued %d attachments", n)
	}
}

func TestAttachmentFenceRejectedAbortPreservesBatch(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_HOLD_RPC", "")
	t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "abort")
	w := fenceWorker(t)
	client := w.client
	path := filepath.Join(w.binding.Workspace, "artifact.txt")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	fenceBatch(t, w, "first", "write", "send", "telegram_send")
	acceptWorkerInput(t, w, 100, "/stop")
	result := waitOperation(t, w)
	if result.kind != "abort" || omp.ClassifyError(result.err) != "rejected" {
		t.Fatalf("abort result = %s, %v; want explicit rejection", result.kind, result.err)
	}
	w.operationReturned(result)
	if w.client != client || w.runtime != runtimeConnected || w.controlInProgress() {
		t.Fatal("rejected abort did not retain the runtime")
	}
	fenceSend(t, w, "host", "send", "artifact.txt")
	if _, ok := w.hostDeferred["host"]; !ok {
		t.Fatal("attachment was not held for earlier tool after rejected abort")
	}
	if n := fenceCount(t, w); n != 0 {
		t.Fatalf("queued %d attachments before tool completed", n)
	}
	if err := os.WriteFile(path, []byte("completed"), 0600); err != nil {
		t.Fatal(err)
	}
	fenceEnd(t, w, "first", "write", false)
	prepared := fencePrepare(t, w)
	contents, err := os.ReadFile(prepared.file.Path)
	if err != nil || string(contents) != "completed" {
		t.Fatalf("snapshot = %q, %v; want completed output", contents, err)
	}
	w.preparedSend(prepared)
	if n := fenceCount(t, w); n != 1 {
		t.Fatalf("queued %d attachments after tool completed", n)
	}
}

func TestAttachmentFenceMalformedEventsFailClosed(t *testing.T) {
	for _, mode := range []string{"missing-call-id", "missing-result", "unknown-result", "missing-content"} {
		t.Run(mode, func(t *testing.T) {
			w := fenceWorker(t)
			if err := os.WriteFile(filepath.Join(w.binding.Workspace, "a"), []byte("a"), 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "missing-content" {
				fenceEvent(t, w, map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "stopReason": "toolUse"}})
			} else {
				fenceBatch(t, w, "first", "write", "send", "telegram_send")
			}
			call := "send"
			if mode == "missing-call-id" {
				call = ""
			}
			fenceSend(t, w, "host", call, "a")
			if mode == "missing-result" {
				fenceEvent(t, w, map[string]any{"type": "tool_execution_end", "toolCallId": "first", "toolName": "write"})
			} else if mode == "unknown-result" {
				fenceEnd(t, w, "unknown", "write", false)
			}
			if _, ok := w.hostRequests["host"]; ok {
				t.Fatal("malformed event retained attachment")
			}
			if n := fenceCount(t, w); n != 0 {
				t.Fatalf("malformed event queued %d attachments", n)
			}
		})
	}
}

func TestAttachmentWithoutBatchRemainsSupported(t *testing.T) {
	w := fenceWorker(t)
	if err := os.WriteFile(filepath.Join(w.binding.Workspace, "a"), []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	fenceSend(t, w, "host", "", "a")
	w.preparedSend(fencePrepare(t, w))
	if n := fenceCount(t, w); n != 1 {
		t.Fatalf("unassociated host call queued %d attachments", n)
	}
}
