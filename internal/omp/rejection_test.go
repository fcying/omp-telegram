package omp

import (
	"fmt"
	"testing"
)

func TestIsBusyRejection(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil"},
		{name: "busy code", err: &classifiedError{kind: "rejected", err: &CommandRejection{Command: "prompt", Code: "session_busy"}}, want: true},
		{name: "busy message", err: &classifiedError{kind: "rejected", err: &CommandRejection{Command: "prompt", Message: "Agent is already processing. Use steer() or followUp() to queue messages, or wait for completion."}}, want: true},
		{name: "wrapped busy", err: fmt.Errorf("wrapped: %w", &CommandRejection{Command: "prompt", Code: "session_busy"}), want: true},
		{name: "fragment", err: &CommandRejection{Command: "prompt", Message: "already processing"}},
		{name: "provider diagnostic", err: &CommandRejection{Command: "prompt", Message: "Provider is already processing a payment"}},
		{name: "conflicting code", err: &CommandRejection{Command: "prompt", Code: "invalid_request", Message: "Agent is already processing. Use steer() or followUp() to queue messages, or wait for completion."}},
		{name: "busy message other command", err: &CommandRejection{Command: "steer", Message: "already processing"}},
		{name: "busy code other command", err: &CommandRejection{Command: "compact", Code: "session_busy"}},
		{name: "missing command", err: &CommandRejection{Message: "already processing"}},
		{name: "other rejection", err: &classifiedError{kind: "rejected", err: &CommandRejection{Command: "prompt", Message: "unknown command"}}},
		{name: "unrelated error", err: fmt.Errorf("omp: RPC output ended")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsBusyRejection(tc.err); got != tc.want {
				t.Fatalf("IsBusyRejection(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}
