package store

import (
	"testing"
)

func TestOpenReportsSubmittedInputs(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	requireStoreOK(t, err)
	raw := []byte(`{"update_id":10,"message":{"message_id":1,"message_thread_id":11,"chat":{"id":-10},"text":"in flight"}}`)
	requireStoreOK(t, s.Accept(10, raw))
	requireStoreOK(t, s.Submit(10, 0))
	requireStoreOK(t, s.Accept(11, []byte(`{"update_id":11,"message":{"message_id":2,"message_thread_id":11,"chat":{"id":-10},"text":"still queued"}}`)))
	requireStoreOK(t, s.Close())

	reopened, err := Open(dir)
	requireStoreOK(t, err)
	inputs := reopened.RecoveredInputs()
	if len(inputs) != 1 || inputs[0].ID != 10 || inputs[0].Chat != -10 || inputs[0].Thread != 11 {
		t.Fatalf("recovered inputs = %+v", inputs)
	}
	var state string
	requireStoreOK(t, reopened.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "uncertain" {
		t.Fatalf("interrupted submission state = %q", state)
	}
	requireStoreOK(t, reopened.Close())

	third, err := Open(dir)
	requireStoreOK(t, err)
	defer third.Close()
	if inputs := third.RecoveredInputs(); len(inputs) != 0 {
		t.Fatalf("recovered submission reported again: %+v", inputs)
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
