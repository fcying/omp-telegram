package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

type resumeFixtureSession struct {
	ID        string `json:"sessionId"`
	CWD       string `json:"cwd"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
}

func fixtureFlagValue(flag string) string {
	for i, arg := range os.Args {
		if arg == flag && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
		if strings.HasPrefix(arg, flag+"=") {
			return strings.TrimPrefix(arg, flag+"=")
		}
	}
	return ""
}

// The ACP fixture lists only explicitly supplied metadata, never host history.
func runResumeListFixture() {
	var sessions []resumeFixtureSession
	if profiles := os.Getenv("OMP_TELEGRAM_FIXTURE_SESSIONS_BY_PROFILE"); profiles != "" {
		var byProfile map[string][]resumeFixtureSession
		if json.Unmarshal([]byte(profiles), &byProfile) != nil {
			os.Exit(2)
		}
		profile := fixtureFlagValue("--profile")
		if failProfile := os.Getenv("OMP_TELEGRAM_FIXTURE_FAIL_PROFILE"); failProfile != "" && failProfile == profile {
			os.Exit(2)
		}
		sessions = byProfile[profile]
	} else if raw := os.Getenv("OMP_TELEGRAM_FIXTURE_SESSIONS"); raw != "" {
		if json.Unmarshal([]byte(raw), &sessions) != nil {
			os.Exit(2)
		}
	}
	out := json.NewEncoder(os.Stdout)
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				CWD    string `json:"cwd"`
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if json.Unmarshal(scan.Bytes(), &request) != nil {
			os.Exit(2)
		}
		if len(request.ID) == 0 {
			continue
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"sessionCapabilities": map[string]any{"list": map[string]any{}}}}
			if trace := os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_TRACE"); trace != "" {
				cwd, err := os.Getwd()
				if err != nil {
					os.Exit(2)
				}
				file, err := os.OpenFile(trace, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					os.Exit(2)
				}
				_, writeErr := fmt.Fprintln(file, cwd)
				closeErr := file.Close()
				if writeErr != nil || closeErr != nil {
					os.Exit(2)
				}
			}
		case "session/list":
			marker := os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_GATE")
			gateProfile := os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_GATE_PROFILE")
			if marker != "" && (gateProfile == "" || gateProfile == fixtureFlagValue("--profile")) {
				if err := os.WriteFile(marker, []byte("waiting"), 0600); err != nil {
					os.Exit(2)
				}
				waitForFixtureFile(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_RELEASE"))
			}
			matches := make([]resumeFixtureSession, 0)
			for _, s := range sessions {
				if s.CWD != request.Params.CWD {
					continue
				}
				if os.Getenv("OMP_TELEGRAM_FIXTURE_DELETE") != "" {
					if _, err := os.Stat(filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), s.ID+".jsonl")); err != nil {
						continue
					}
				}
				matches = append(matches, s)
			}
			start := 0
			if request.Params.Cursor != "" {
				var err error
				start, err = strconv.Atoi(request.Params.Cursor)
				if err != nil || start < 0 || start > len(matches) {
					os.Exit(2)
				}
			}
			end := min(start+3, len(matches))
			page := map[string]any{"sessions": matches[start:end]}
			if end < len(matches) {
				page["nextCursor"] = strconv.Itoa(end)
			}
			result = page
		default:
			// Listing must never create, load, or prompt a session.
			os.Exit(2)
		}
		if out.Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}) != nil {
			os.Exit(2)
		}
	}
}

func fixtureRenderArgumentIndex() int {
	for i := 1; i+3 < len(os.Args); i++ {
		if os.Args[i] == "render" && os.Args[i+2] == "-q" && os.Args[i+3] == "-t" {
			return i
		}
	}
	return -1
}

func runResumeRenderFixture() {
	index := fixtureRenderArgumentIndex()
	if index < 0 {
		os.Exit(2)
	}
	requested := strings.ToLower(os.Args[index+1])
	recordBridgeFixtureTrace("OMP_TELEGRAM_FIXTURE_RENDER_TRACE", os.Args[1:])
	root := os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT")
	if marker := os.Getenv("OMP_TELEGRAM_FIXTURE_RENDER_MARKER"); marker != "" {
		if err := os.WriteFile(marker, []byte("render\n"), 0600); err != nil {
			os.Exit(2)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		os.Exit(2)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if strings.HasPrefix(strings.ToLower(id), requested) {
			fmt.Fprintf(os.Stderr, "session  %s\nopen  fixture\n", filepath.Join(root, entry.Name()))
			return
		}
	}
	os.Exit(2)
}

func setResumeFixtures(t *testing.T, cwd string, count int) []resumeFixtureSession {
	t.Helper()
	sessions := make([]resumeFixtureSession, 0, count+1)
	for i := range count {
		s := resumeFixtureSession{ID: fmt.Sprintf("abcd%04x-0000-4000-8000-%012x", i, i), CWD: cwd, Title: fmt.Sprintf("native-choice-%02d", i), UpdatedAt: fmt.Sprintf("2026-09-%02dT12:00:00Z", 20-i)}
		sessions = append(sessions, s)
		data, err := json.Marshal(map[string]string{"type": "session", "id": s.ID, "cwd": cwd})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), s.ID+".jsonl")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(path) })
	}
	sessions = append(sessions, resumeFixtureSession{ID: "ffff0000-0000-4000-8000-000000000000", CWD: t.TempDir(), Title: "foreign-directory-choice", UpdatedAt: "2026-09-21T12:00:00Z"})
	data, err := json.Marshal(sessions)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(data))
	return sessions[:count]
}

func finishResumeList(t *testing.T, w *worker) resumeListResult {
	t.Helper()
	select {
	case result := <-w.resumeResults:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("native session listing did not finish")
		return resumeListResult{}
	}
}

func pickerView(t *testing.T, f *fakeHTTP) (string, [][]map[string]any) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.messages) - 1; i >= 0; i-- {
		markup, ok := f.messages[i]["reply_markup"].(map[string]any)
		if !ok {
			continue
		}
		rows, ok := markup["inline_keyboard"].([]any)
		if !ok {
			continue
		}
		keyboard := make([][]map[string]any, 0, len(rows))
		for _, row := range rows {
			buttons := make([]map[string]any, 0, len(row.([]any)))
			for _, button := range row.([]any) {
				buttons = append(buttons, button.(map[string]any))
			}
			keyboard = append(keyboard, buttons)
		}
		text, _ := f.messages[i]["text"].(string)
		return text, keyboard
	}
	t.Fatal("session picker keyboard missing")
	return "", nil
}

func requireFinishedSessionPicker(t *testing.T, f *fakeHTTP, messageID int64, want string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.messages) - 1; i >= 0; i-- {
		message := f.messages[i]
		id, _ := message["message_id"].(float64)
		if int64(id) != messageID {
			continue
		}
		text, _ := message["text"].(string)
		if text != want {
			continue
		}
		markup, _ := message["reply_markup"].(map[string]any)
		rows, ok := markup["inline_keyboard"].([]any)
		if !ok || len(rows) != 0 {
			t.Fatalf("completed picker retained buttons: %v", message)
		}
		return
	}
	t.Fatalf("picker message %d was not completed with %q", messageID, want)
}

func requireNoSessionSelectionReceipt(t *testing.T, f *fakeHTTP) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, message := range f.messages {
		text, _ := message["text"].(string)
		if strings.HasPrefix(text, "Selected:") {
			t.Fatalf("rejected picker choice produced a selection receipt: %q", text)
		}
	}
}

func requirePickerFooter(t *testing.T, rows [][]map[string]any, labels ...string) {
	t.Helper()
	if len(rows) == 0 {
		t.Fatal("picker has no button rows")
	}
	footer := rows[len(rows)-1]
	if len(footer) != len(labels) {
		t.Fatalf("picker footer = %v, want %v", footer, labels)
	}
	for i, label := range labels {
		if footer[i]["text"] != label {
			t.Fatalf("picker footer = %v, want %v", footer, labels)
		}
	}
}

func pickerButtons(t *testing.T, f *fakeHTTP) []map[string]any {
	t.Helper()
	_, rows := pickerView(t, f)
	var buttons []map[string]any
	for _, row := range rows {
		buttons = append(buttons, row...)
	}
	return buttons
}

func resumeButtons(t *testing.T, f *fakeHTTP) []map[string]any {
	t.Helper()
	_, rows := pickerView(t, f)
	var buttons []map[string]any
	for _, row := range rows {
		if len(row) == 3 && row[2]["style"] == "danger" {
			if _, err := strconv.Atoi(row[0]["text"].(string)); err == nil {
				buttons = append(buttons, row[0])
				continue
			}
		}
		buttons = append(buttons, row...)
	}
	return buttons
}

func clickResume(w *worker, user int64, data string) {
	message := update(0, 11, "").Message
	message.MessageID = 1
	w.callback(&telegram.CallbackQuery{ID: "picker-callback", From: telegram.User{ID: user}, Message: message, Data: data})
}

func TestResumePickerListsNativeDirectoryAndNavigates(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	original := w.binding
	sessions := setResumeFixtures(t, original.Workspace, 12)
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	seen, pages := 0, 0
	var previous string
	for {
		text, rows := pickerView(t, f)
		pages++
		if strings.Contains(text, "\n\n<pre>") {
			t.Fatalf("unexpected blank line before session choices: %q", text)
		}
		if len(rows) < 2 || len(rows)-1 > 10 {
			t.Fatalf("session page has invalid row count: %v", rows)
		}
		for _, row := range rows[:len(rows)-1] {
			number := seen + 1
			if len(row) != 3 || row[0]["text"] != strconv.Itoa(number) || row[1]["text"] != fmt.Sprintf("Pin %d", number) || row[2]["text"] != fmt.Sprintf("Delete %d", number) || row[2]["style"] != "danger" {
				t.Fatalf("session %d lost numbered actions: %v", number, row)
			}
			if !containsAll(text, fmt.Sprintf("%d. %s", number, sessions[seen].Title), "ID: "+sessions[seen].ID, original.Workspace) {
				t.Fatalf("session %d lost full identity: %q", number, text)
			}
			seen++
		}
		footer := rows[len(rows)-1]
		if pages == 1 && !strings.Contains(text, "2026-09-20 12:00 UTC") {
			t.Fatalf("native update time missing: %q", text)
		}
		if seen == len(sessions) {
			requirePickerFooter(t, rows, "Previous", "Cancel")
			previous = footer[0]["callback_data"].(string)
			break
		}
		if pages == 1 {
			requirePickerFooter(t, rows, "Next", "Cancel")
		} else {
			requirePickerFooter(t, rows, "Previous", "Next", "Cancel")
		}
		clickResume(w, 7, footer[len(footer)-2]["callback_data"].(string))
	}
	if pages < 2 {
		t.Fatal("twelve sessions fit on a single page")
	}
	clickResume(w, 7, previous)
	for pages--; pages > 1; pages-- {
		_, rows := pickerView(t, f)
		clickResume(w, 7, rows[len(rows)-1][0]["callback_data"].(string))
	}
	text, _ := pickerView(t, f)
	if !strings.Contains(text, "1. "+sessions[0].Title) || !sameBindingIdentity(w.binding, original) {
		t.Fatal("navigation did not restore the first page without changing the session")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, message := range f.messages {
		data, _ := json.Marshal(message)
		if strings.Contains(string(data), "foreign-directory-choice") {
			t.Fatal("picker exposed a session from another directory")
		}
	}
}

func TestResumePickerPinsAndSortsSessions(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	before := w.binding
	sessions := setResumeFixtures(t, before.Workspace, 3)
	requireStoreOK(t, w.b.db.SetPinnedSession(w.b.bot.ID, w.key.chat, w.key.thread, before.Workspace, sessions[1].ID, true))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	text, rows := pickerView(t, f)
	buttons := pickerButtons(t, f)
	listed := strings.Contains(text, "1. "+sessions[1].Title+" [pinned]")
	paired := len(rows[0]) == 3 && buttons[0]["text"] == "1" && buttons[1]["text"] == "Unpin 1"
	if !listed || !paired {
		t.Fatalf("pinned session was not first with adjacent unpin: %s; %v", text, rows[0])
	}
	requirePickerFooter(t, rows, "Cancel")
	clickResume(w, 7, buttons[1]["callback_data"].(string))
	if !sameBindingIdentity(w.binding, before) {
		t.Fatal("pin toggle changed the active session")
	}
	pinned, err := w.b.db.PinnedSessions(w.b.bot.ID, w.key.chat, w.key.thread, before.Workspace)
	requireStoreOK(t, err)
	if len(pinned) != 0 {
		t.Fatalf("unpin left favorites: %+v", pinned)
	}
	text, rows = pickerView(t, f)
	buttons = pickerButtons(t, f)
	if !strings.Contains(text, "1. "+sessions[0].Title) || buttons[1]["text"] != "Pin 1" {
		t.Fatalf("native order was not restored after unpin: %s; %v", text, buttons[:2])
	}
	if len(rows[2]) != 3 || rows[2][1]["text"] != "Pin 3" || rows[2][2]["text"] != "Delete 3" {
		t.Fatal("third session pin button missing")
	}
	pinData := rows[2][1]["callback_data"].(string)
	clickResume(w, 7, pinData)
	if !sameBindingIdentity(w.binding, before) {
		t.Fatal("pin toggle changed the active session")
	}
	pinned, err = w.b.db.PinnedSessions(w.b.bot.ID, w.key.chat, w.key.thread, before.Workspace)
	requireStoreOK(t, err)
	if _, ok := pinned[strings.ToLower(sessions[2].ID)]; !ok || len(pinned) != 1 {
		t.Fatalf("pinned session state = %+v", pinned)
	}
	text, rows = pickerView(t, f)
	if !strings.Contains(text, "1. "+sessions[2].Title+" [pinned]") || rows[0][1]["text"] != "Unpin 1" {
		t.Fatalf("newly pinned session was not promoted: %s; %v", text, rows[0])
	}
}

func TestResumePickerPinRejectsDeletedPersistedBinding(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	command("/close")
	generation := w.binding.Generation
	setResumeFixtures(t, w.binding.Workspace, 1)
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	buttons := pickerButtons(t, f)
	deleted, err := w.b.db.DeleteClosedBinding(w.b.bot.ID, w.key.chat, w.key.thread, generation)
	if err != nil || !deleted {
		t.Fatalf("test binding deletion = %t, error %v", deleted, err)
	}
	clickResume(w, 7, buttons[1]["callback_data"].(string))
	pinned, err := w.b.db.PinnedSessions(w.b.bot.ID, w.key.chat, w.key.thread, w.binding.Workspace)
	requireStoreOK(t, err)
	if len(pinned) != 0 {
		t.Fatalf("stale pin callback changed favorites: %+v", pinned)
	}
}

func TestResumePickerSelectionRestoresNativeSession(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	before := w.binding
	sessions := setResumeFixtures(t, before.Workspace, 2)
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	buttons := resumeButtons(t, f)
	// A nonzero choice must select, not take the ordinary confirmation cancel path.
	token := buttons[1]["callback_data"].(string)
	clickResume(w, 7, token)
	requireFinishedSessionPicker(t, f, 1, "Selected: "+sessions[1].Title+"\nID: "+sessions[1].ID)
	if w.client == nil || w.sessionID != sessions[1].ID || w.binding.Workspace != before.Workspace || w.binding.Generation <= before.Generation {
		t.Fatal("selection failed to restore chosen native identity and working directory")
	}
	if filepath.Base(w.binding.Session) != sessions[1].ID+".jsonl" {
		t.Fatal("selection restored an unrelated native session file")
	}
	restored := w.binding
	clickResume(w, 7, token)
	if !sameBindingIdentity(w.binding, restored) {
		t.Fatal("replayed selection restarted native session")
	}
	requireFinishedSessionPicker(t, f, 1, "Selected: "+sessions[1].Title+"\nID: "+sessions[1].ID)
}

func TestResumePickerSelectionReceiptBoundsTitle(t *testing.T) {
	for _, test := range []struct {
		name  string
		title string
		want  string
	}{
		{name: "whitespace", title: " native\n\t title ", want: "native title"},
		{name: "empty", title: "\n\t", want: "Untitled"},
		{name: "utf16-bound", title: strings.Repeat("😀", 30), want: strings.Repeat("😀", 20) + "..."},
	} {
		t.Run(test.name, func(t *testing.T) {
			w, f, command := setupWorkspaceWorker(t)
			command("/new test")
			sessions := setResumeFixtures(t, w.binding.Workspace, 1)
			sessions[0].Title = test.title
			listing, err := json.Marshal(sessions)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(listing))
			command("/resume")
			w.resumeListed(finishResumeList(t, w))
			clickResume(w, 7, resumeButtons(t, f)[0]["callback_data"].(string))
			requireFinishedSessionPicker(t, f, 1, "Selected: "+test.want+"\nID: "+sessions[0].ID)
			if w.client == nil || w.sessionID != sessions[0].ID {
				t.Fatal("receipt formatting changed the selected native session")
			}
		})
	}
}

func TestResumePickerCurrentSelectionKeepsProcess(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	before, client := w.binding, w.client
	data, _ := json.Marshal([]resumeFixtureSession{{ID: w.sessionID, CWD: before.Workspace, Title: "current-native-session", UpdatedAt: "2026-09-20T12:00:00Z"}})
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(data))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	text, _ := pickerView(t, f)
	if !strings.Contains(text, "1. * current-native-session") {
		t.Fatalf("current session was not marked in the picker: %q", text)
	}
	clickResume(w, 7, resumeButtons(t, f)[0]["callback_data"].(string))
	if w.client != client || !sameBindingIdentity(w.binding, before) {
		t.Fatal("selecting active native session restarted it")
	}
}

func TestResumePickerRejectsInvalidCallbacks(t *testing.T) {
	for _, scenario := range []string{"wrong-user", "expired", "cancel", "busy"} {
		t.Run(scenario, func(t *testing.T) {
			w, f, command := setupWorkspaceWorker(t)
			command("/new test")
			before, client := w.binding, w.client
			setResumeFixtures(t, before.Workspace, 2)
			command("/resume")
			w.resumeListed(finishResumeList(t, w))
			buttons := resumeButtons(t, f)
			user, index := int64(7), 0
			switch scenario {
			case "wrong-user":
				user = 8
			case "expired":
				for token, c := range w.confirms {
					c.expires = time.Now().Add(-time.Second)
					w.confirms[token] = c
				}
			case "cancel":
				index = len(buttons) - 1
			case "busy":
				w.b.cfg.QueueCapacity = 1
				command("wait")
				w.dispatch()
			}
			token := buttons[index]["callback_data"].(string)
			clickResume(w, user, token)
			if !sameBindingIdentity(w.binding, before) || w.client != client {
				t.Fatal("invalid picker callback switched the active session")
			}
			if scenario == "busy" && !w.busy {
				t.Fatal("picker interrupted the active task")
			}
			if scenario == "cancel" {
				assertFinishedMenu(t, f, 1, "/resume")
				clickResume(w, 7, buttons[0]["callback_data"].(string))
				if !sameBindingIdentity(w.binding, before) || w.client != client {
					t.Fatal("cancelled picker accepted an old selection")
				}
				assertFinishedMenu(t, f, 1, "/resume")
			}
			if scenario != "cancel" {
				requireNoSessionSelectionReceipt(t, f)
			}
		})
	}
}

func TestResumePickerMissingBindingEmptyListAndBusy(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/resume")
	_, guidanceErr := w.b.db.NextOutput()
	if w.client != nil || len(w.confirms) != 0 || guidanceErr != nil {
		t.Fatal("unbound picker did not provide guidance without allocating a session")
	}
	command("/new test")
	before := w.binding
	setResumeFixtures(t, before.Workspace, 0)
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	if len(w.confirms) != 0 || !sameBindingIdentity(w.binding, before) {
		t.Fatal("empty native list created a picker or changed the binding")
	}
	for _, state := range []string{"busy", "compacting", "queued"} {
		w.busy, w.compacting, w.queue = false, false, nil
		switch state {
		case "busy":
			w.busy = true
		case "compacting":
			w.compacting = true
		case "queued":
			w.queue = []queued{{}}
		}
		command("/resume")
		if len(w.confirms) != 0 || !sameBindingIdentity(w.binding, before) {
			t.Fatalf("%s picker request changed current session", state)
		}
		select {
		case <-w.resumeResults:
			t.Fatalf("%s state queried sessions instead of rejecting picker", state)
		default:
		}
	}
	w.busy, w.compacting, w.queue = false, false, nil
}

func TestResumePickerRejectsDeletedPersistedBinding(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	command("/close")
	generation := w.binding.Generation
	setResumeFixtures(t, w.binding.Workspace, 1)
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	buttons := resumeButtons(t, f)
	data := buttons[0]["callback_data"].(string)
	deleted, err := w.b.db.DeleteClosedBinding(w.b.bot.ID, w.key.chat, w.key.thread, generation)
	if err != nil || !deleted {
		t.Fatalf("test binding deletion = %t, error %v", deleted, err)
	}
	clickResume(w, 7, data)
	requireNoSessionSelectionReceipt(t, f)
	if _, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread); err == nil {
		t.Fatal("stale picker recreated the deleted binding")
	}
	if w.binding.Generation != generation || w.binding.Running {
		t.Fatalf("stale picker changed in-memory binding: %+v", w.binding)
	}
}

func TestResumePickerInvalidatedBeforeGenerationReuse(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	command("/close")
	generation := w.binding.Generation
	setResumeFixtures(t, w.binding.Workspace, 1)
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	data := resumeButtons(t, f)[0]["callback_data"].(string)
	token, _, _ := strings.Cut(data, ":")
	deleted, err := w.b.db.DeleteClosedBinding(w.b.bot.ID, w.key.chat, w.key.thread, generation)
	if err != nil || !deleted {
		t.Fatalf("test binding deletion = %t, error %v", deleted, err)
	}
	// A successful deletion targeting this worker clears its in-memory binding identity.
	w.binding.Generation = 0

	command("/new test")
	if _, exists := w.confirms[token]; exists {
		t.Fatal("old picker confirmation survived deleted-binding recreation")
	}
	if w.binding.Generation != generation {
		t.Fatalf("test did not exercise generation reuse: got %d, want %d", w.binding.Generation, generation)
	}
	client, binding := w.client, w.binding
	clickResume(w, 7, data)
	if w.client != client || !sameBindingIdentity(w.binding, binding) {
		t.Fatal("stale picker restarted the generation-reused binding")
	}
}

func TestResumePickerEpochRejectsReusedGeneration(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	command("/close")
	generation := w.binding.Generation
	setResumeFixtures(t, w.binding.Workspace, 1)
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	data := resumeButtons(t, f)[0]["callback_data"].(string)
	token, _, _ := strings.Cut(data, ":")
	deleted, err := w.b.db.DeleteClosedBinding(w.b.bot.ID, w.key.chat, w.key.thread, generation)
	if err != nil || !deleted {
		t.Fatalf("test binding deletion = %t, error %v", deleted, err)
	}
	replacement := w.binding
	replacement.Session = filepath.Join(replacement.Workspace, "replacement.jsonl")
	replacement.Running = false
	requireStoreOK(t, w.b.db.Save(replacement))
	w.b.bindingsEpoch.Add(1)
	clickResume(w, 7, data)
	requireNoSessionSelectionReceipt(t, f)
	if _, exists := w.confirms[token]; exists {
		t.Fatal("deleted-binding picker confirmation survived the epoch change")
	}
	stored, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	requireStoreOK(t, err)
	if stored != replacement {
		t.Fatalf("stale picker changed generation-reused binding: %+v", stored)
	}
}

func TestResumePickerDoesNotPublishAfterPersistedBindingDeletion(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	command("/close")
	generation := w.binding.Generation
	setResumeFixtures(t, w.binding.Workspace, 1)
	command("/resume")
	result := finishResumeList(t, w)
	deleted, err := w.b.db.DeleteClosedBinding(w.b.bot.ID, w.key.chat, w.key.thread, generation)
	if err != nil || !deleted {
		t.Fatalf("test binding deletion = %t, error %v", deleted, err)
	}
	messageCount := f.messageCount()
	w.resumeListed(result)
	if len(w.confirms) != 0 || f.messageCount() != messageCount {
		t.Fatal("stale session listing published an actionable picker")
	}
}

func TestResumePickerIgnoresStaleListResults(t *testing.T) {
	for _, scenario := range []string{"generation", "reset", "superseded"} {
		t.Run(scenario, func(t *testing.T) {
			w, f, command := setupWorkspaceWorker(t)
			command("/new test")
			setResumeFixtures(t, w.binding.Workspace, 2)
			command("/resume")
			result := finishResumeList(t, w)
			switch scenario {
			case "generation":
				w.binding.Generation++
			case "reset":
				command("/close")
			case "superseded":
				w.cancelResumeList()
				command("/resume")
				_ = finishResumeList(t, w)
			}
			before := f.messageCount()
			w.resumeListed(result)
			if len(w.confirms) != 0 || f.messageCount() != before {
				t.Fatal("stale native listing published an actionable picker")
			}
		})
	}
}

func TestResumePickerRefusesAnotherTopicsActiveSession(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.slots = make(chan struct{}, 2)
	command("/new test")
	before, client := w.binding, w.client
	ctx, cancel := context.WithCancel(w.ctx)
	other := testWorker(t, &worker{b: w.b, key: target{chat: -10, thread: 22}, ctx: ctx, cancel: cancel, confirms: make(map[string]confirmation)})
	t.Cleanup(func() { other.teardownWorker(true); cancel(); other.background.Wait() })
	other.start(false, before.Workspace, "", false)
	if other.client == nil {
		t.Fatal("other topic did not start a native session")
	}
	otherClient, otherBinding := other.client, other.binding
	data, _ := json.Marshal([]resumeFixtureSession{{ID: other.sessionID, CWD: before.Workspace, Title: "other-topic-native-session", UpdatedAt: "2026-09-20T12:00:00Z"}})
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(data))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickResume(w, 7, resumeButtons(t, f)[0]["callback_data"].(string))
	if w.client != client || !sameBindingIdentity(w.binding, before) || other.client != otherClient || !sameBindingIdentity(other.binding, otherBinding) {
		t.Fatal("selection of an owned session interrupted a topic or opened it concurrently")
	}
}

func TestExportPickerRejectsCallbackFromDifferentMessage(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	sessions := setResumeFixtures(t, w.binding.Workspace, 1)
	command("/export")
	w.resumeListed(finishResumeList(t, w))
	text, rows := pickerView(t, f)
	if len(rows) != 1 || len(rows[0]) != 2 || rows[0][0]["text"] != "Export 1" || rows[0][1]["text"] != "Cancel" || !strings.Contains(text, "ID: "+sessions[0].ID) {
		t.Fatalf("export picker lost its single export action or session identity: %s; %v", text, rows)
	}
	data := rows[0][0]["callback_data"].(string)
	before := w.binding
	w.callback(&telegram.CallbackQuery{ID: "stale-export-picker", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: 999}, Data: data})
	if len(w.confirms) != 0 || w.exportCancel != nil || !sameBindingIdentity(w.binding, before) {
		t.Fatal("export callback from another message remained actionable")
	}
}

func TestExportPickerRejectsGenerationChange(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	setResumeFixtures(t, w.binding.Workspace, 1)
	command("/export")
	w.resumeListed(finishResumeList(t, w))
	data := resumeButtons(t, f)[0]["callback_data"].(string)
	w.binding.Generation++
	clickResume(w, 7, data)
	requireNoSessionSelectionReceipt(t, f)
	if len(w.confirms) != 0 || w.exportCancel != nil {
		t.Fatal("generation-stale export picker remained actionable")
	}
}

func TestResumePickerLocalizesLabelsWithoutTranslatingSessionData(t *testing.T) {
	for _, test := range []struct {
		title string
		want  string
	}{
		{title: "Untitled", want: "Untitled"},
		{title: "Main chat", want: "Main chat"},
		{title: "Untitled Main chat 中文", want: "Untitled Main chat 中文"},
		{title: "", want: "无标题"},
	} {
		t.Run(test.title, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			requireStoreOK(t, err)
			defer db.Close()
			w, fake := newBindingTestWorker(t, db)
			w.b.setLanguage("zh")
			session := omp.SessionSummary{ID: "abcd1234-0000-4000-8000-000000000000", CWD: "/Workspace/on", Title: test.title}
			w.showResumePage(confirmation{action: "resume", workspace: session.CWD, sessions: []omp.SessionSummary{session}}, 0, 0)
			text, rows := pickerView(t, fake)
			for _, data := range []string{session.ID, session.CWD, "1. " + test.want + "\nID: "} {
				if !strings.Contains(text, data) {
					t.Fatalf("session data was changed during localization: missing %q in %q", data, text)
				}
			}
			if !strings.Contains(text, "已保存的 omp 会话") || len(rows) != 2 || rows[0][0]["text"] != "1" || rows[0][1]["text"] != "置顶 1" || rows[0][2]["text"] != "删除 1" || rows[1][0]["text"] != "取消" {
				t.Fatalf("session picker labels were not localized: %q; %v", text, rows)
			}
		})
	}
}

func TestSessionPickerContinuesFullLiteralTitle(t *testing.T) {
	for _, action := range []string{"resume", "export"} {
		t.Run(action, func(t *testing.T) {
			w, f, command := setupWorkspaceWorker(t)
			command("/new test")
			sessions := setResumeFixtures(t, w.binding.Workspace, 1)
			sessions[0].Title = strings.Repeat("标题😀 **bold** [link](https://example.test) ```code```\n", 160)
			listing, err := json.Marshal(sessions)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(listing))
			command("/" + action)
			w.resumeListed(finishResumeList(t, w))
			var complete strings.Builder
			page := 0
			for {
				text, rows := pickerView(t, f)
				data := rows[0][0]["callback_data"].(string)
				token, _, _ := strings.Cut(data, ":")
				c := w.confirms[token]
				if len(c.uiPages) < 3 || c.page != page {
					t.Fatalf("long title did not retain its content page: %+v", c.uiPages)
				}
				payload := c.uiPages[page]
				if payload.start != 0 || payload.end != 1 || !utf8.ValidString(payload.text) || !strings.HasPrefix(payload.text, "1. ") || !strings.Contains(text, payload.text) {
					t.Fatalf("literal continuation lost text, UTF-8, or global identity: %q; %+v", text, payload)
				}
				complete.WriteString(strings.TrimPrefix(payload.text, "1. "))
				selectLabel := "1"
				if action == "export" {
					selectLabel = "Export 1"
				} else if len(rows[0]) != 3 || rows[0][1]["text"] != "Pin 1" || rows[0][2]["text"] != "Delete 1" {
					t.Fatalf("continued title lost short sibling actions: %v", rows[0])
				}
				if rows[0][0]["text"] != selectLabel {
					t.Fatalf("continued title leaked into a button: %v", rows[0])
				}
				if page+1 == len(c.uiPages) {
					break
				}
				footer := rows[len(rows)-1]
				clickResume(w, 7, footer[len(footer)-2]["callback_data"].(string))
				_, nextRows := pickerView(t, f)
				nextData := nextRows[0][0]["callback_data"].(string)
				clickResume(w, 7, data)
				_, afterStale := pickerView(t, f)
				if afterStale[0][0]["callback_data"] != nextData || w.sessionID == sessions[0].ID || w.exportCancel != nil {
					t.Fatal("stale continuation selected a session or replaced the current page")
				}
				page++
			}
			want := sessions[0].Title + " | 2026-09-20 12:00 UTC\nID: " + sessions[0].ID + "\nWorkspace: " + w.binding.Workspace
			if complete.String() != want {
				t.Fatalf("continued title or session metadata was clipped: got %q, want %q", complete.String(), want)
			}
		})
	}
}

func TestResumePickerContentPageActionsKeepGlobalIdentity(t *testing.T) {
	for _, action := range []string{"select", "pin"} {
		t.Run(action, func(t *testing.T) {
			w, f, command := setupWorkspaceWorker(t)
			command("/new test")
			before := w.binding
			sessions := setResumeFixtures(t, before.Workspace, 3)
			for i := range sessions {
				sessions[i].Title = fmt.Sprintf("choice-%d ", i) + strings.Repeat("标题😀", 80)
			}
			listing, err := json.Marshal(sessions)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(listing))
			command("/resume")
			w.resumeListed(finishResumeList(t, w))
			_, rows := pickerView(t, f)
			requirePickerFooter(t, rows, "Next", "Cancel")
			clickResume(w, 7, rows[len(rows)-1][0]["callback_data"].(string))
			_, rows = pickerView(t, f)
			if rows[0][0]["text"] != "2" || rows[0][1]["text"] != "Pin 2" {
				t.Fatalf("content page used a local session number: %v", rows)
			}
			stale := rows[0][0]["callback_data"].(string)
			if action == "select" {
				clickResume(w, 7, stale)
				if w.sessionID != sessions[1].ID || w.binding.Generation <= before.Generation {
					t.Fatal("numbered second-page selection restored the wrong native session")
				}
				return
			}
			clickResume(w, 7, rows[0][1]["callback_data"].(string))
			text, rows := pickerView(t, f)
			if !containsAll(text, "1. "+sessions[1].Title+" [pinned]", sessions[1].ID) || rows[0][1]["text"] != "Unpin 1" {
				t.Fatalf("pin did not reorder and reset content pages: %q; %v", text, rows)
			}
			pinned, err := w.b.db.PinnedSessions(w.b.bot.ID, w.key.chat, w.key.thread, before.Workspace)
			requireStoreOK(t, err)
			if _, ok := pinned[pinnedSessionKey(sessions[1].ID)]; !ok || len(pinned) != 1 {
				t.Fatalf("second-page pin targeted the wrong session: %v", pinned)
			}
			currentData := rows[0][0]["callback_data"]
			clickResume(w, 7, stale)
			_, rows = pickerView(t, f)
			if rows[0][0]["callback_data"] != currentData || !sameBindingIdentity(w.binding, before) {
				t.Fatal("pre-sort callback acted on the reordered session page")
			}
		})
	}
}
