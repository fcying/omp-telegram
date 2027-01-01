package store

import "testing"

func TestOpenMarksSubmittedConversationsInterrupted(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	requireStoreOK(t, err)
	binding := Binding{Bot: 1, Chat: -10, Thread: 11, Workspace: "/w", Session: "/w/s.jsonl", SessionID: "id", Generation: 1, Running: true}
	requireStoreOK(t, s.Save(binding))
	raw := []byte(`{"update_id":10,"message":{"message_id":1,"message_thread_id":11,"chat":{"id":-10},"text":"in flight"}}`)
	requireStoreOK(t, s.Accept(10, raw))
	requireStoreOK(t, s.Submit(10, 0))
	requireStoreOK(t, s.Accept(11, []byte(`{"update_id":11,"message":{"message_id":2,"message_thread_id":11,"chat":{"id":-10},"text":"still queued"}}`)))
	requireStoreOK(t, s.Close())

	reopened, err := Open(dir)
	requireStoreOK(t, err)
	got, err := reopened.Binding(1, -10, 11)
	requireStoreOK(t, err)
	if !got.Interrupted {
		t.Fatal("submitted conversation was not marked interrupted")
	}
	var state string
	requireStoreOK(t, reopened.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "uncertain" {
		t.Fatalf("interrupted submission state = %q", state)
	}
	requireStoreOK(t, reopened.Close())
	reopened, err = Open(dir)
	requireStoreOK(t, err)
	got, err = reopened.Binding(1, -10, 11)
	requireStoreOK(t, err)
	if !got.Interrupted {
		t.Fatal("interrupted marker did not survive another exit before enqueueing")
	}
	notice := "gateway restarted"
	requireStoreOK(t, reopened.EnqueueInterruptedNotice(got, -10, 11, []string{notice}))
	var notices int
	requireStoreOK(t, reopened.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=-10 AND thread=11 AND text=?", notice).Scan(&notices))
	if notices != 1 {
		t.Fatalf("interrupted notices = %d", notices)
	}
	got, err = reopened.Binding(1, -10, 11)
	requireStoreOK(t, err)
	if got.Interrupted {
		t.Fatal("interrupted marker survived notice enqueue")
	}
	if err := reopened.EnqueueInterruptedNotice(got, -10, 11, []string{notice}); err == nil {
		t.Fatal("duplicate interrupted notice enqueued")
	}
	requireStoreOK(t, reopened.Close())

	third, err := Open(dir)
	requireStoreOK(t, err)
	defer third.Close()
	got, err = third.Binding(1, -10, 11)
	requireStoreOK(t, err)
	if got.Interrupted {
		t.Fatal("recovery marked the conversation again")
	}
	requireStoreOK(t, third.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=-10 AND thread=11 AND text=?", notice).Scan(&notices))
	if notices != 1 {
		t.Fatalf("interrupted notice duplicated on restart: %d", notices)
	}
}

func TestOpenMarksCallbackConversationInterrupted(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	requireStoreOK(t, err)
	requireStoreOK(t, s.Save(Binding{Bot: 1, Chat: -20, Thread: 22, Workspace: "/w", Session: "/w/s.jsonl", SessionID: "id", Generation: 1, Running: true}))
	raw := []byte(`{"update_id":20,"callback_query":{"id":"cb","message":{"message_id":3,"message_thread_id":22,"chat":{"id":-20}}}}`)
	requireStoreOK(t, s.Accept(20, raw))
	requireStoreOK(t, s.Submit(20, 0))
	requireStoreOK(t, s.Close())

	reopened, err := Open(dir)
	requireStoreOK(t, err)
	defer reopened.Close()
	got, err := reopened.Binding(1, -20, 22)
	requireStoreOK(t, err)
	if !got.Interrupted {
		t.Fatal("callback-triggered conversation was not marked interrupted")
	}
	var state string
	requireStoreOK(t, reopened.DB.QueryRow("SELECT state FROM inbox WHERE id=20").Scan(&state))
	if state != "uncertain" {
		t.Fatalf("callback submission state = %q", state)
	}
}

func TestOpenDoesNotReportSubmittedControlsAsTasks(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Save(Binding{Bot: 1, Chat: -10, Thread: 11, Workspace: "/w", Session: "/w/s.jsonl", SessionID: "id", Generation: 1, Running: true}))
	requireStoreOK(t, s.Accept(1, []byte(`{"message":{"chat":{"id":-10},"message_thread_id":11,"text":"/help"}}`)))
	requireStoreOK(t, s.Mark(1, InboxSubmitted))
	requireStoreOK(t, s.Accept(2, []byte(`{"callback_query":{"message":{"chat":{"id":-10},"message_thread_id":11}}}`)))
	requireStoreOK(t, s.Mark(2, InboxSubmitted))
	requireStoreOK(t, s.Accept(3, []byte(`{"message":{"chat":{"id":-10},"message_thread_id":11,"text":"/btw"}}`)))
	requireStoreOK(t, s.SubmitControl(3, 44))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	got, err := s.Binding(1, -10, 11)
	requireStoreOK(t, err)
	count, err := s.Uncertain()
	requireStoreOK(t, err)
	if got.Interrupted || count != 3 {
		t.Fatalf("control recovery: interrupted=%t uncertain=%d", got.Interrupted, count)
	}
}

func TestSchema28PreservesInFlightWarning(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Save(Binding{Bot: 1, Chat: -10, Thread: 11, Workspace: "/w", Session: "/w/s.jsonl", SessionID: "id", Generation: 1, Running: true}))
	requireStoreOK(t, s.Accept(1, []byte(`{"message":{"chat":{"id":-10},"message_thread_id":11,"text":"run"}}`)))
	requireStoreOK(t, s.Submit(1, 0))
	restoreSchema29(t, s)
	_, err := s.DB.Exec("ALTER TABLE inbox DROP COLUMN task_submission; PRAGMA user_version=28")
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	got, err := s.Binding(1, -10, 11)
	requireStoreOK(t, err)
	count, err := s.Uncertain()
	requireStoreOK(t, err)
	if !got.Interrupted || count != 1 {
		t.Fatalf("legacy recovery: interrupted=%t uncertain=%d", got.Interrupted, count)
	}
}

func TestReopenSubmissionReturnsSubmittedPromptToPending(t *testing.T) {
	s, err := Open(t.TempDir())
	requireStoreOK(t, err)
	defer s.Close()
	requireStoreOK(t, s.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, s.Submit(10, 0))
	requireStoreOK(t, s.ReopenSubmission(10))
	var state string
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "pending" {
		t.Fatalf("reopened submission state = %q", state)
	}
	if err := s.ReopenSubmission(10); err == nil {
		t.Fatal("reopening a pending submission succeeded")
	}
	requireStoreOK(t, s.Submit(10, 0))
}
