package bridge

import (
	"bytes"
	"encoding/json"
)

// Only the counts and one bounded literal survive the event, scoped to this task.
type todoProgress struct {
	closed, total int
	active        string
}

type todoSnapshot struct {
	Phases []struct {
		Tasks []struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"tasks"`
	} `json:"phases"`
	Uncommitted string `json:"uncommitted"`
}

type todoToolResult struct {
	ToolName string       `json:"toolName"`
	IsError  bool         `json:"isError"`
	Details  todoSnapshot `json:"details"`
}

// OMP v19.8.8 emits todo_updated for changes outside the native tool. Direct
// calls carry the same full snapshot in result.details and toolResult.details.
func (w *worker) updateTodoProgress(eventType string, raw []byte) {
	if !w.taskRunning() || w.finishing || w.b.cfg.ProgressMessagesDisabled() || w.research.root && !w.research.roundOpen {
		return
	}
	var snapshot todoSnapshot
	switch eventType {
	case "todo_auto_clear":
		w.progress.Todo = todoProgress{}
		return
	case "todo_updated":
		if json.Unmarshal(raw, &snapshot) != nil {
			return
		}
	case "tool_execution_end":
		var event struct {
			Result todoToolResult `json:"result"`
		}
		if json.Unmarshal(raw, &event) != nil || event.Result.IsError {
			return
		}
		snapshot = event.Result.Details
	case "message_end":
		// Avoid a second decode of large unrelated tool result messages.
		if !bytes.Contains(raw, []byte(`"todo"`)) {
			return
		}
		var result todoToolResult
		if json.Unmarshal(raw, &result) != nil || result.ToolName != "todo" || result.IsError {
			return
		}
		snapshot = result.Details
	}
	// Missing/malformed snapshots are not clears. An explicit empty array is.
	if snapshot.Phases == nil || snapshot.Uncommitted != "" {
		return
	}
	showText := w.b.cfg.ProgressMode == "verbose" || w.b.cfg.ShowTodo
	var next todoProgress
	for _, phase := range snapshot.Phases {
		if phase.Tasks == nil {
			return
		}
		for _, task := range phase.Tasks {
			next.total++
			switch task.Status {
			case "completed", "abandoned": // OMP's isClosedTodo
				next.closed++
			case "in_progress":
				if showText && next.active == "" {
					if text := menuText(task.Content, maxToolDetailUnits-3); text != "" {
						next.active = askLine(askLiteral(text, 3*maxToolDetailUnits+8))
					}
				}
			case "pending":
			default:
				return
			}
		}
	}
	w.progress.Todo = next
}
