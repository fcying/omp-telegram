package omp

import (
	"context"
	"encoding/json"
	"errors"
)

// These exact native goal diagnostics are emitted before admission writes state.
var (
	ErrGoalDisabled = errors.New("omp: goal mode disabled")
	ErrGoalPlanMode = errors.New("omp: goal blocked by plan mode")
	ErrGoalNoTools  = errors.New("omp: goal blocked by --no-tools")
)

func goalAdmissionRejection(raw json.RawMessage) error {
	var reason string
	if json.Unmarshal(raw, &reason) != nil {
		return nil
	}
	switch reason {
	case "Goal mode is disabled (goal.enabled).":
		return ErrGoalDisabled
	case "Exit plan mode before starting a goal.":
		return ErrGoalPlanMode
	case "Goal mode is unavailable in a --no-tools session.":
		return ErrGoalNoTools
	default:
		return nil
	}
}

// classifiedError preserves the existing error while exposing safe diagnostic metadata.
type classifiedError struct {
	kind string
	err  error
}

func (e *classifiedError) Error() string { return e.err.Error() }
func (e *classifiedError) Unwrap() error { return e.err }

// ClassifyError returns a fixed reason, never native diagnostics or raw error text.
func ClassifyError(err error) string {
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, ErrBoundSessionMissing) {
		return "file_missing"
	}
	var classified *classifiedError
	if errors.As(err, &classified) {
		return classified.kind
	}
	if errors.Is(err, errProtocol) {
		return "protocol"
	}
	return "unknown"
}
