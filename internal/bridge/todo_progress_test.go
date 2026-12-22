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
		{"name":"hidden phase","tasks":[{"status":"pending","content":"Prepare"},{"status":"completed","content":"Collect"}]},
		{"name":"next","tasks":[{"status":"abandoned","content":"Skip"},{"status":"in_progress","content":"First\n  **active** <tag>","details":"hidden details","notes":["hidden notes"]},{"status":"in_progress","content":"Second"}]}
	]}`))
	for _, language := range []i18n.Language{i18n.English, i18n.Chinese} {
		w.b.setLanguage(language)
		got := w.renderProgress()
		if !strings.Contains(got, w.tr(i18n.Msg.TodoProgress, 2, 5)) || strings.Contains(got, "hidden") {
			t.Fatalf("wrong snapshot: %q", got)
		}
		html := telegram.ConvertMarkdown(got)
		want := "<code>▶ First **active** &lt;tag&gt;</code>\n<code>▶ Second</code>\n<code>○ Prepare</code>\n<code>× Skip</code>\n<code>✓ Collect</code>"
		if !strings.Contains(html, want) {
			t.Fatalf("TODO list lost priority, status or literal text: %q", html)
		}
	}
	w.b.setLanguage(i18n.English)
	w.event([]byte(`{"type":"todo_updated","phases":[]}`))
	if got := w.renderProgress(); got != baseline {
		t.Fatalf("explicit clear left stale progress: %q", got)
	}
}

func TestTodoProgressCompactStatusSpacing(t *testing.T) {
	w, f, _ := setupWorkspaceWorker(t)
	w.b.cfg.ProgressMode, w.b.cfg.ShowTodo = "summary", true
	w.b.cfg.StatusBar.Progress = [][]string{{"status"}}
	w.active, w.busy = 10, true
	w.previewResult = make(chan previewResult, 1)
	requireStoreOK(t, w.b.db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, w.b.db.Mark(10, "submitted"))
	w.event([]byte(`{"type":"todo_updated","phases":[{"tasks":[{"status":"in_progress","content":"Review files"}]}]}`))
	sendRealtimePreview(t, w)
	want := "<b>Status:</b> Running\n<b>TODO:</b> 0/1\n<code>▶ Review files</code>"
	if !f.has(11, w.tr(i18n.Msg.Processing)+"\n"+want) {
		t.Fatal("live status bar, status and TODO must occupy consecutive lines")
	}
	w.b.cfg.StatusBar.Progress = [][]string{}
	got := telegram.ConvertMarkdown(w.renderProgress())
	if got != want {
		t.Fatalf("headerless progress retained extra whitespace: %q", got)
	}

	// Telegram edits identify the existing message, not its topic.
	previewEdit := func() string {
		t.Helper()
		result := sendRealtimePreview(t, w)
		if result.created {
			t.Fatal("progress update created a second message")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		text, _ := f.messages[len(f.messages)-1]["text"].(string)
		return text
	}
	w.b.cfg.StatusBar.Progress = [][]string{{"status"}}
	w.b.cfg.ProgressMode = "verbose"
	w.b.cfg.ProgressRecentTools = 1
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"a","toolName":"read"}`))
	w.event([]byte(`{"type":"tool_execution_end","toolCallId":"a"}`))
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"b","toolName":"bash"}`))
	edited := previewEdit()
	const todo = "<b>TODO:</b> 0/1\n<code>▶ Review files</code>\n\n"
	const tools = "<b>Tools:</b>\n- bash: running\n<b>Recent tools:</b>\n- read: completed ("
	if !strings.Contains(edited, todo+tools) {
		t.Fatalf("running tools must appear between TODO and recent tools: %q", edited)
	}
	w.b.cfg.ShowThinking = true
	w.event([]byte(`{"type":"message_update","message":{"role":"assistant","content":[{"type":"thinking","summary":true,"thinking":"**Reviewing files**\nChecking paths"}]},"assistantMessageEvent":{"type":"thinking_delta","contentIndex":0}}`))
	edited = previewEdit()
	const summary = "<b>Reviewing files</b>\nChecking paths\n\n"
	if !strings.Contains(edited, todo+"<b>Thinking summary:</b>\n"+summary+tools) {
		t.Fatalf("TODO must precede thinking, active and recent tools: %q", edited)
	}
	w.b.setLanguage(i18n.Chinese)
	edited = previewEdit()
	for _, label := range []string{"<b>状态:</b> ", "<b>待办:</b> 0/1\n", "\n\n<b>思考摘要:</b>\n" + summary + "<b>工具:</b>\n", "<b>最近的工具:</b>\n"} {
		if !strings.Contains(edited, label) {
			t.Fatalf("missing localized progress heading %q: %q", label, edited)
		}
	}
	w.b.setLanguage(i18n.English)
	w.event([]byte(`{"type":"tool_execution_end","toolCallId":"b"}`))
	edited = previewEdit()
	const recent = "<b>Recent tools:</b> (1 earlier omitted)\n- bash: completed ("
	if !strings.Contains(edited, todo+"<b>Thinking summary:</b>\n"+summary+recent) {
		t.Fatalf("expected one blank line before recent tools with no active tool: %q", edited)
	}
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_start"}}`))
	w.stream.WriteString("first paragraph\n\nsecond paragraph")
	edited = previewEdit()
	prefix := w.tr(i18n.Msg.Processing) + "\n" + want + "\n\n" + recent
	if !strings.HasPrefix(edited, prefix) || !strings.HasSuffix(edited, ")\n\n<b>Output:</b>\nfirst paragraph\n\nsecond paragraph") {
		t.Fatalf("unexpected spacing in verbose preview edit: %q", edited)
	}
	w.b.setLanguage(i18n.Chinese)
	edited = previewEdit()
	if !strings.Contains(edited, "<b>最近的工具:</b> (已省略之前的 1 个)\n- bash:") {
		t.Fatalf("localized omission count must stay on the heading line: %q", edited)
	}
	if !strings.HasSuffix(edited, "\n\n<b>输出:</b>\nfirst paragraph\n\nsecond paragraph") {
		t.Fatalf("localized output heading changed the preview body: %q", edited)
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
	w.event([]byte(`{"type":"todo_updated","phases":[{"tasks":[{"status":"completed","content":"Analyze"},{"status":"completed","content":"Configure"},{"status":"in_progress","content":"Review files"},{"status":"pending","content":"Report","details":"private details"}]}]}`))
	sendRealtimePreview(t, w)
	want := "<code>▶ Review files</code>\n<code>○ Report</code>\n<code>✓ Configure</code>\n<code>✓ Analyze</code>"
	if !f.has(11, "<b>TODO:</b> 2/4\n"+want+"\n\n<b>Tools:</b>\n- bash: running") || f.has(11, "private") {
		t.Fatal("summary must show all four TODOs without verbose tool arguments or task details")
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
			got = w.renderProgress()
			if !strings.Contains(got, w.tr(i18n.Msg.TodoProgress, 1, 1)) || strings.Contains(got, "✓ implement") != (mode == "verbose") || strings.Contains(got, "▶ implement") {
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
	if strings.Contains(want, "current") || len(w.progress.Todo.rows) != 0 || !strings.Contains(want, w.tr(i18n.Msg.TodoProgress, 0, 1)) {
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

func TestTodoProgressWindow(t *testing.T) {
	for _, tc := range []struct {
		name, states, want string
		limit              int
	}{
		{"default", "CCCCCCAPPP", "GHIJF", 0},
		{"five closed of seven", "CCCCCAP", "FGEDC", 0},
		{"explicit eight", "CCCCCCAPPP", "GHIJFEDC", 8},
		{"open before closed", "CCCAPP", "DEF", 3},
		{"active first", "PCAPCP", "CAD", 3},
		{"distant active", "CAPPPPA", "BG", 2},
		{"active overflow", "CAAAPA", "BC", 2},
		{"one", "CCAPP", "C", 1},
		{"first pending", "CCCPP", "DEC", 3},
		{"all closed together", "CCCCC", "ED", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := todoProgressWorker(t, "summary")
			w.b.cfg.ShowTodo, w.b.cfg.TodoMaxItems = true, tc.limit
			var tasks []string
			for i, code := range tc.states {
				status := map[rune]string{'C': "completed", 'A': "in_progress", 'P': "pending"}[code]
				tasks = append(tasks, `{"status":"`+status+`","content":"task-`+string(rune('A'+i))+`"}`)
			}
			w.event([]byte(`{"type":"todo_updated","phases":[{"tasks":[` + strings.Join(tasks, ",") + `]}]}`))
			got := w.renderProgress()
			counts := w.tr(i18n.Msg.TodoProgress, strings.Count(tc.states, "C"), len(tc.states))
			more := w.tr(i18n.Msg.More, len(tc.states)-len(tc.want))
			if !strings.Contains(got, counts) || strings.Contains(got, more) || strings.Count(got, "task-") != len(tc.want) {
				t.Fatalf("expected full counts and visible tasks without an omission notice: %q", got)
			}
			for _, id := range tc.want {
				_, rest, found := strings.Cut(got, "task-"+string(id))
				if !found {
					t.Fatalf("expected ordered window %q, missing %c in %q", tc.want, id, got)
				}
				got = rest
			}
		})
	}
}

func TestTodoProgressLatestClosuresFirst(t *testing.T) {
	w := todoProgressWorker(t, "summary")
	w.b.cfg.ShowTodo, w.b.cfg.TodoMaxItems = true, 3
	update := func(states, want string) {
		t.Helper()
		var tasks []string
		for i, code := range states {
			status := map[rune]string{'C': "completed", 'A': "in_progress", 'P': "pending", 'X': "abandoned"}[code]
			tasks = append(tasks, `{"status":"`+status+`","content":"task-`+string(rune('A'+i))+`"}`)
		}
		w.event([]byte(`{"type":"todo_updated","phases":[{"name":"work","tasks":[` + strings.Join(tasks, ",") + `]}]}`))
		got := w.renderProgress()
		parts := strings.Split(got, "task-")
		var visible string
		for _, part := range parts[1:] {
			visible += part[:1]
		}
		if visible != want {
			t.Fatalf("%s: got %s, want %s: %q", states, visible, want, got)
		}
	}
	update("APPP", "ABC")
	update("APCP", "ABD") // C closes while all visible slots are occupied.
	update("CACP", "BDA")
	update("CACA", "BDA")
	update("CACC", "BDA")
	update("CACC", "BDA") // Duplicate result must not reorder A and D.
	update("CXCC", "BDA")
	update("AXCC", "ABD") // Reopened A loses its old closing position.
	update("CXCC", "ABD")
	w.event([]byte(`{"type":"todo_auto_clear"}`))
	update("CXCC", "DCB")
	update("APCC", "ABD")
	update("CCCC", "BAD") // A and B closed together, after C and D.
}

func TestTodoProgressDuplicateClosures(t *testing.T) {
	w := todoProgressWorker(t, "verbose")
	update := func(first, middle, last string, want string) {
		t.Helper()
		w.event([]byte(`{"type":"todo_updated","phases":[{"name":"work","tasks":[
			{"content":"check","status":"` + first + `"},
			{"content":"build","status":"` + middle + `"},
			{"content":"check","status":"` + last + `"}
		]}]}`))
		got := w.renderProgress()
		if !strings.Contains(got, want) {
			t.Fatalf("duplicate tasks lost their closing order: want %q in %q", want, got)
		}
	}
	update("pending", "pending", "completed", "`○ check`\n`○ build`\n`✓ check`")
	update("pending", "completed", "completed", "`○ check`\n`✓ build`\n`✓ check`")
	update("completed", "completed", "completed", "`✓ check`\n`✓ build`\n`✓ check`")
	update("completed", "completed", "in_progress", "`▶ check`\n`✓ check`\n`✓ build`")
	update("completed", "completed", "completed", "`✓ check`\n`✓ check`\n`✓ build`")
}

func TestTodoProgressHiddenClosuresSurviveLongList(t *testing.T) {
	w := todoProgressWorker(t, "verbose")
	w.b.cfg.TodoMaxItems = 2
	prefix := strings.Repeat(`{"content":"old","status":"completed"},`, 256)
	update := func(first, second string) {
		w.event([]byte(`{"type":"todo_updated","phases":[{"tasks":[` + prefix + `
			{"content":"first","status":"` + first + `"},
			{"content":"second","status":"` + second + `"}
		]}]}`))
	}
	update("pending", "pending")
	update("completed", "pending")
	update("completed", "completed")
	got := w.renderProgress()
	if !strings.Contains(got, "**TODO:** 258/258\n`✓ second`\n`✓ first`") || strings.Contains(got, w.tr(i18n.Msg.More, 256)) {
		t.Fatalf("expected compact counts and only the latest two rows: %q", got)
	}
	w.event([]byte(`{"type":"todo_updated","phases":[{"tasks":[{"content":"first","status":"completed"}]}]}`))
	if len(w.progress.Todo.closedAt) != 1 || cap(w.progress.Todo.closedAt) != 1 {
		t.Fatal("removed tasks retained the long list's closure storage")
	}
}

func TestTodoProgressTightBudgetKeepsActiveRowWhole(t *testing.T) {
	w := todoProgressWorker(t, "verbose")
	w.event([]byte(`{"type":"todo_updated","phases":[{"tasks":[{"status":"completed","content":"prior"},{"status":"in_progress","content":"检查\ud840\udc00"},{"status":"pending","content":"next"}]}]}`))
	header := w.tr(i18n.Msg.TodoProgress, 1, 3)
	want := header + "\n`▶ 检查\U00020000`"
	budget := utf16Length(want)
	got := w.renderTodoProgress(budget)
	if got != want {
		t.Fatalf("active row lost to earlier item: %q", got)
	}
	got = w.renderTodoProgress(budget - 1)
	if got != header {
		t.Fatalf("partial row leaked into progress: %q", got)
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
		if w.progress.Todo.total != 0 || len(w.progress.Todo.rows) != 0 {
			t.Fatalf("%s retained a hidden todo", mode)
		}
	}
	w := todoProgressWorker(t, "summary")
	w.b.cfg.ShowTodo = true
	w.busy = false
	w.event(event)
	w.busy = true
	if w.progress.Todo.total != 0 || len(w.progress.Todo.rows) != 0 {
		t.Fatal("inactive worker retained a todo")
	}
	w.event(event)
	w.stream.WriteString(strings.Repeat("output ", maxProgressUnits))
	got := w.renderProgress()
	if !utf8.ValidString(got) || utf16Length(got) > maxProgressUnits || strings.Contains(got, "hidden tail") || strings.Count(got, "\U00020000") > maxToolDetailUnits/2 {
		t.Fatalf("unbounded or broken progress: %q", got)
	}
	html := telegram.ConvertMarkdown(got)
	if !strings.Contains(html, "<pre>▶ `**literal** &lt;x&gt; ``` ") || !strings.Contains(html, "</pre>") {
		t.Fatalf("task escaped its literal boundary: %q", html)
	}
}
