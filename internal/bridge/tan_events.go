package bridge

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

// Only the displayed result contains a report. OMP may emit the hidden
// next-turn record with the same customType and identity much later.
type tanRow struct {
	Role, CustomType string
	Display          bool
	Details          struct {
		AgentID, Work, Report string
		Failed                bool
		DurationMS            int64
	}
}

func (w *worker) tanEvent(e rpcEvent, raw []byte) bool {
	switch e.Type {
	case "available_commands_update", "session_info_update":
		w.checkTanScope()
		if s := w.tan.setup; s != nil && s.lookup && s.scope.client.CommandCatalog().State != omp.CatalogUnknown {
			s.cancel() // A published catalog wins over a still unanswered query.
		}
		return false
	case "command_output":
		// Suppress only the redundant native status. Never derive IDs or
		// authorize cancellation from human-readable command output.
		return strings.HasPrefix(e.Text, "Dispatched background tan ")
	case "notice":
		var n struct{ Source, Level, Message string }
		if json.Unmarshal(raw, &n) != nil || n.Source != "tan" || n.Level != "error" {
			return false
		}
		w.checkTanScope()
		w.tanRefusal(n.Message)
		return true
	case "subagent_progress", "subagent_lifecycle":
		if w.tanCount() != 0 {
			w.checkTanScope()
			w.tanSubagent(e.Type, raw)
		}
		return true
	case "message_start", "message_end":
		if !bytes.Contains(e.Message, []byte(`"customType"`)) {
			return false
		}
		var row tanRow
		if json.Unmarshal(e.Message, &row) != nil || row.Role != "custom" || (row.CustomType != "background-tan-dispatch" && row.CustomType != "tan-result") {
			return false
		}
		if e.Type == "message_end" && row.Display {
			w.checkTanScope()
			w.tanMessage(row)
		}
		return true
	}
	return false
}

// Mid-turn OMP holds both transcript rows until a turn boundary. Progress
// carries the exact assignment earlier. Neither a bare lifecycle ID nor a
// stale report can create a binding, even for identical work.
func (w *worker) matchTan(id, work string, bind bool) *tanJob {
	if id == "" {
		return nil
	}
	if w.tan.seen[id] {
		for _, r := range w.tan.jobs {
			if r.agent == id && (work == "" || work == r.work) {
				return r
			}
		}
		return nil
	}
	candidate := w.pendingTanDispatch()
	if !bind || candidate == nil || work != candidate.work {
		return nil
	}
	candidate.agent = id
	candidate.unconfirmed = false
	candidate.missingSince = time.Time{}
	w.tan.seen[id] = true
	w.tanDispatched(candidate)
	if candidate.stopping {
		w.cancelTan(candidate)
	}
	return candidate
}

func (w *worker) tanSubagent(kind string, raw []byte) {
	var frame struct {
		Payload struct {
			ID, Agent, Assignment, Task, Status string
			Detached                            bool
			Progress                            struct {
				ID        string
				ToolCount *int
			}
		}
	}
	if json.Unmarshal(raw, &frame) != nil {
		return
	}
	p := frame.Payload
	if p.Agent != "tan" || !p.Detached {
		return
	}
	if kind == "subagent_progress" {
		work := p.Assignment
		if work == "" {
			work = p.Task
		}
		if r := w.matchTan(p.Progress.ID, work, true); r != nil {
			w.tanLive(r)
			if p.Progress.ToolCount != nil {
				r.tools = p.Progress.ToolCount
			}
		}
		return
	}
	r := w.matchTan(p.ID, "", false)
	if r == nil {
		return
	}
	switch p.Status {
	case "started":
		w.tanLive(r)
	case "aborted":
		w.endTan(r, tanStopped())
	case "failed", "completed":
		// The report follows the lifecycle, possibly after the main turn.
		r.ended, r.endedAt = p.Status, time.Now()
		w.queueKeyboardCleanup(r.previewID)
	}
}

func (w *worker) tanLive(r *tanJob) {
	if !r.live {
		r.live = true
		if r.stopping {
			w.cancelTan(r)
		}
	}
}

func (w *worker) tanMessage(row tanRow) {
	d := row.Details
	if d.Work == "" {
		return
	}
	dispatch := row.CustomType == "background-tan-dispatch"
	r := w.matchTan(d.AgentID, d.Work, dispatch)
	if r == nil || dispatch {
		return
	}
	if d.DurationMS > 0 {
		r.endedAt = r.started.Add(time.Duration(d.DurationMS) * time.Millisecond)
	}
	report := strings.TrimSpace(d.Report)
	if d.Failed || r.ended == "failed" || report == "" {
		w.endTan(r, tanOutcome{store.InboxCancelled, i18n.Tan.Failed, terminalFailureDetail(report)})
		return
	}
	w.endTan(r, tanOutcome{store.InboxDone, i18n.Tan.Completed, report})
}

// A refusal carries no request ID. The single writer-scoped dispatch is
// the only possible owner, even when the event precedes its prompt ACK.
func (w *worker) pendingTanDispatch() *tanJob {
	r := w.tan.naming
	if r == nil {
		return nil
	}
	first := r.firstEvent.Load()
	if first == 0 || first > w.rpcEventsConsumed {
		return nil
	}
	return r
}

func (w *worker) tanRefusal(message string) {
	r := w.pendingTanDispatch()
	if r == nil {
		return
	}
	w.endTan(r, tanOutcome{store.InboxCancelled, i18n.Tan.Failed, terminalFailureDetail(message)})
	w.tanDispatched(r)
}

type tanOutcome struct {
	state  store.InboxState
	status i18n.Message
	body   string
}

func tanStopped() tanOutcome   { return tanOutcome{store.InboxCancelled, i18n.Tan.Stopped, ""} }
func tanUncertain() tanOutcome { return tanOutcome{store.InboxUncertain, i18n.Tan.Uncertain, ""} }
