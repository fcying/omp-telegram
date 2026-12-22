package bridge

import (
	"bytes"
	"cmp"
	"encoding/json"
	"hash/maphash"
	"slices"
	"strings"

	"omp-telegram/internal/config"
	"omp-telegram/internal/i18n"
)

var todoSeed = maphash.MakeSeed()

// Keep only bounded literal rows and the order of currently closed tasks.
type todoProgress struct {
	closed, total int
	rows          []string
	revision      uint64
	closedAt      []todoClosure // Sorted by key, including off-screen tasks.
}

type todoClosure struct {
	key, revision uint64
}

type todoRow struct {
	marker, content string
	closedAt        uint64
}

type todoSnapshot struct {
	Phases []struct {
		Name  string `json:"name"`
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
	var occurrences map[uint64]int
	for _, phase := range snapshot.Phases {
		if phase.Tasks == nil {
			return
		}
		for _, task := range phase.Tasks {
			switch task.Status {
			case "completed", "abandoned": // OMP's isClosedTodo
				next.closed++
				if showText {
					// Only identities with a closed occurrence need a counter.
					if occurrences == nil {
						occurrences = make(map[uint64]int)
					}
					occurrences[maphash.Comparable(todoSeed, [2]string{phase.Name, task.Content})] = 0
				}
			case "in_progress", "pending":
			default:
				return
			}
			next.total++
		}
	}
	if next.total > 0 && showText {
		limit := w.b.cfg.TodoMaxItems
		if limit == 0 {
			limit = config.DefaultTodoMaxItems
		}
		next.visibleRows(snapshot, w.progress.Todo, min(limit, next.total), occurrences)
	}
	w.progress.Todo = next
}

func (next *todoProgress) visibleRows(snapshot todoSnapshot, previous todoProgress, limit int, occurrences map[uint64]int) {
	// OMP has no per-task timestamps. Keep the first observed closing revision
	// across duplicate snapshots, forgetting removed or reopened tasks.
	if next.closed > 0 {
		next.revision = previous.revision + 1
		next.closedAt = make([]todoClosure, 0, next.closed)
	}
	var active, pending, closed []todoRow
	closedLimit := max(0, limit-(next.total-next.closed))
	for _, phase := range snapshot.Phases {
		for _, task := range phase.Tasks {
			// OMP has no stable task IDs. Count open siblings too so a status
			// change cannot renumber later tasks with the same text.
			var identity uint64
			if occurrences != nil {
				identity = maphash.Comparable(todoSeed, [2]string{phase.Name, task.Content})
				_, tracked := occurrences[identity]
				if tracked {
					occurrences[identity]++
				}
			}
			switch task.Status {
			case "in_progress":
				if len(active) < limit {
					active = append(active, todoRow{marker: "▶", content: task.Content})
				}
			case "pending":
				if len(active)+len(pending) < limit {
					pending = append(pending, todoRow{marker: "○", content: task.Content})
				}
			case "completed", "abandoned":
				key := maphash.Comparable(todoSeed, struct {
					identity uint64
					ordinal  int
					status   string
				}{identity, occurrences[identity], task.Status})
				at := next.revision
				i, found := slices.BinarySearchFunc(previous.closedAt, key, func(c todoClosure, key uint64) int {
					return cmp.Compare(c.key, key)
				})
				if found {
					at = previous.closedAt[i].revision
				}
				next.closedAt = append(next.closedAt, todoClosure{key: key, revision: at})
				// On ties, later rows in the native list come first, even at the cutoff.
				if closedLimit == 0 || len(closed) == closedLimit && closed[closedLimit-1].closedAt > at {
					continue
				}
				marker := "✓"
				if task.Status == "abandoned" {
					marker = "×"
				}
				pos := len(closed)
				for pos > 0 && closed[pos-1].closedAt <= at {
					pos--
				}
				closed = slices.Insert(closed, pos, todoRow{marker: marker, content: task.Content, closedAt: at})
				closed = closed[:min(len(closed), closedLimit)]
			}
		}
	}
	slices.SortFunc(next.closedAt, func(a, b todoClosure) int { return cmp.Compare(a.key, b.key) })
	next.rows = make([]string, 0, limit)
	units := 0
	for _, group := range [][]todoRow{active, pending, closed} {
		for _, item := range group {
			text := menuText(item.content, maxToolDetailUnits-3)
			line := askLine(askLiteral(item.marker+" "+text, 3*maxToolDetailUnits+16))
			units += utf16Length(line)
			if units > maxToolDetailsUnits {
				return
			}
			next.rows = append(next.rows, line)
			if len(next.rows) == limit {
				return
			}
		}
	}
}

func (w *worker) renderTodoProgress(available int) string {
	todo := w.progress.Todo
	header := w.tr(i18n.Msg.TodoProgress, todo.closed, todo.total)
	available -= utf16Length(header)
	if available < 0 {
		return ""
	}
	if len(todo.rows) == 0 {
		return header
	}
	var section strings.Builder
	section.WriteString(header)
	for _, line := range todo.rows {
		cost := utf16Length(line)
		if cost > available {
			break
		}
		section.WriteString(line)
		available -= cost
	}
	return section.String()
}
