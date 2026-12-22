package bridge

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"omp-telegram/internal/config"
	"omp-telegram/internal/i18n"
	"omp-telegram/internal/telegram"
)

func todoProgressWorker(t *testing.T, mode string) *worker {
	t.Helper()
	return testWorker(t, &worker{
		b:         &Bridge{cfg: config.Config{ProgressMode: mode}},
		taskState: taskState{active: 10, busy: true},
	})
}

func TestTodoProgressLiveSnapshot(t *testing.T) {
	w := todoProgressWorker(t, "verbose")
	baseline := w.renderProgress()
	w.event([]byte(`{"type":"todo_updated","phases":[
		{"name":"hidden phase","tasks":[{"status":"pending","content":"hidden pending"},{"status":"completed","content":"hidden completed"}]},
		{"name":"next","tasks":[{"status":"abandoned","content":"hidden abandoned"},{"status":"in_progress","content":"First\n  **active** <tag>","details":"hidden details","notes":["hidden notes"]},{"status":"in_progress","content":"hidden second"}]}
	]}`))
	for _, language := range []i18n.Language{i18n.English, i18n.Chinese} {
		w.b.setLanguage(language)
		got := w.renderProgress()
		if !strings.Contains(got, w.tr(i18n.Msg.TodoProgress, 2, 5)) || strings.Contains(got, "hidden") {
			t.Fatalf("wrong snapshot: %q", got)
		}
		if html := telegram.ConvertMarkdown(got); !strings.Contains(html, "<code>First **active** &lt;tag&gt;</code>") {
			t.Fatalf("active task did not render literally: %q", html)
		}
	}
	w.b.setLanguage(i18n.English)
	w.event([]byte(`{"type":"todo_updated","phases":[]}`))
	if got := w.renderProgress(); got != baseline {
		t.Fatalf("explicit clear left stale progress: %q", got)
	}
}

func TestTodoProgressSummaryDoesNotExposeToolDetails(t *testing.T) {
	w, f, _ := setupWorkspaceWorker(t)
	w.b.cfg.ProgressMode, w.b.cfg.ShowTodo = "summary", true
	w.active, w.busy = 10, true
	w.previewResult = make(chan previewResult, 1)
	requireStoreOK(t, w.b.db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, w.b.db.Mark(10, "submitted"))
	w.event([]byte(`{"type":"tool_execution_start","toolName":"bash","toolCallId":"a","args":{"command":"private args"}}`))
	w.event([]byte(`{"type":"todo_updated","phases":[{"tasks":[{"status":"in_progress","content":"Review files"},{"status":"in_progress","content":"private second"}]}]}`))
	sendRealtimePreview(t, w)
	if !f.has(11, w.tr(i18n.Msg.TodoProgress, 0, 2)) || !f.has(11, "Review files") || f.has(11, "private") {
		t.Fatal("summary must show counts and only the first active TODO, without verbose tool arguments")
	}
}

func TestTodoProgressNativeResultsReplaceSnapshot(t *testing.T) {
	for _, mode := range []string{"summary", "verbose"} {
		t.Run(mode, func(t *testing.T) {
			w := todoProgressWorker(t, mode)
			w.event([]byte(`{"type":"tool_execution_end","toolName":"todo","toolCallId":"a","isError":false,"result":{"content":[],"details":{"op":"init","storage":"session","phases":[{"name":"work","tasks":[{"content":"implement","status":"in_progress"}]}]}}}`))
			got := w.renderProgress()
			if !strings.Contains(got, w.tr(i18n.Msg.TodoProgress, 0, 1)) || strings.Contains(got, "implement") != (mode == "verbose") {
				t.Fatalf("execution result missing: %q", got)
			}
			w.event([]byte(`{"type":"message_end","message":{"role":"toolResult","toolName":"todo","toolCallId":"b","isError":false,"content":[],"details":{"op":"done","storage":"session","phases":[{"name":"work","tasks":[{"content":"implement","status":"completed"}]}]}}}`))
			if got := w.renderProgress(); !strings.Contains(got, w.tr(i18n.Msg.TodoProgress, 1, 1)) || strings.Contains(got, "implement") {
				t.Fatalf("message result did not replace execution result: %q", got)
			}
			w.event([]byte(`{"type":"todo_auto_clear"}`))
			if got := w.renderProgress(); strings.Contains(got, w.tr(i18n.Msg.TodoProgress, 1, 1)) {
				t.Fatalf("automatic clear left stale counts: %q", got)
			}
		})
	}
}

func TestTodoProgressRejectsUnownedAndInvalidSnapshots(t *testing.T) {
	w := todoProgressWorker(t, "summary")
	w.event([]byte(`{"type":"todo_updated","phases":[{"name":"p","tasks":[{"status":"in_progress","content":"current"}]}]}`))
	want := w.renderProgress()
	if strings.Contains(want, "current") || w.progress.Todo.active != "" || !strings.Contains(want, w.tr(i18n.Msg.TodoProgress, 0, 1)) {
		t.Fatalf("summary with show_todo disabled must retain only TODO counts: %q", want)
	}
	w.processEvent([]byte(`{"type":"todo_updated","phases":[]}`), true)
	w.externalTurn = true
	w.event([]byte(`{"type":"todo_auto_clear"}`))
	w.externalTurn = false
	if got := w.renderProgress(); got != want {
		t.Fatalf("foreign update changed current progress: %q", got)
	}
	for _, raw := range []string{
		`{"type":"todo_updated","phases":null}`,
		`{"type":"todo_updated","phases":[{"name":"p","tasks":[{"content":"bad","status":"other"}]}]}`,
		`{"type":"todo_updated","phases":[{"tasks":[]},{}]}`,
		`{"type":"tool_execution_end","toolName":"todo","isError":true,"result":{"details":{"phases":[]}}}`,
		`{"type":"tool_execution_end","toolName":"todo","result":{"isError":true,"details":{"phases":[]}}}`,
		`{"type":"tool_execution_end","toolName":"other","result":{"details":{"phases":[]}}}`,
		`{"type":"message_end","message":{"role":"toolResult","toolName":"other","content":"todo","details":{"phases":[]}}}`,
		`{"type":"message_end","message":{"role":"toolResult","toolName":"todo","isError":true,"details":{"phases":[]}}}`,
		`{"type":"message_end","message":{"role":"toolResult","toolName":"todo","details":{"uncommitted":"stale","phases":[]}}}`,
	} {
		w.event([]byte(raw))
		if got := w.renderProgress(); got != want {
			t.Fatalf("%s changed progress to %q", raw, got)
		}
	}
}

func TestTodoProgressBoundedLiteralAndDisabledModes(t *testing.T) {
	content, err := json.Marshal("`**literal** <x> ``` " + strings.Repeat("\U00020000", 5000) + "hidden tail")
	if err != nil {
		t.Fatal(err)
	}
	event := []byte(`{"type":"todo_updated","phases":[{"name":"p","tasks":[{"content":` + string(content) + `,"status":"in_progress"}]}]}`)
	for _, mode := range []string{"off", "typing-only"} {
		w := todoProgressWorker(t, mode)
		w.b.cfg.ShowTodo = true
		w.event(event)
		if w.progress.Todo != (todoProgress{}) {
			t.Fatalf("%s retained a hidden todo", mode)
		}
	}
	w := todoProgressWorker(t, "summary")
	w.b.cfg.ShowTodo = true
	w.busy = false
	w.event(event)
	w.busy = true
	if w.progress.Todo != (todoProgress{}) {
		t.Fatal("inactive worker retained a todo")
	}
	w.event(event)
	w.stream.WriteString(strings.Repeat("output ", maxProgressUnits))
	got := w.renderProgress()
	if !utf8.ValidString(got) || utf16Length(got) > maxProgressUnits || strings.Contains(got, "hidden tail") || strings.Count(got, "\U00020000") > maxToolDetailUnits/2 {
		t.Fatalf("unbounded or broken progress: %q", got)
	}
	if html := telegram.ConvertMarkdown(got); !strings.Contains(html, "<pre>`**literal** &lt;x&gt; ``` ") || !strings.Contains(html, "</pre>") {
		t.Fatalf("task escaped its literal boundary: %q", html)
	}
}
