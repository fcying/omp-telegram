package bridge

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-telegram/internal/media"
	"omp-telegram/internal/telegram"
)

type queueMenuSnapshot struct {
	messageID   int64
	text        string
	rows        [][]map[string]any
	hasKeyboard bool
}

func queueReady(t *testing.T, w *worker, command func(string)) {
	t.Helper()
	command("/new " + t.TempDir())
	output, err := w.b.db.NextOutput()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.MarkOutput(output.ID, "sending"); err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.MarkOutput(output.ID, "done"); err != nil {
		t.Fatal(err)
	}
}

func latestQueueMenu(t *testing.T, f *fakeHTTP) queueMenuSnapshot {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.messages) - 1; i >= 0; i-- {
		message := f.messages[i]
		text, ok := message["text"].(string)
		if !ok || !strings.HasPrefix(text, "Queue\n") {
			continue
		}
		markup, hasKeyboard := message["reply_markup"].(map[string]any)
		var rawRows []any
		if hasKeyboard {
			rawRows, _ = markup["inline_keyboard"].([]any)
		}
		rows := make([][]map[string]any, 0, len(rawRows))
		for _, rawRow := range rawRows {
			rawButtons := rawRow.([]any)
			row := make([]map[string]any, 0, len(rawButtons))
			for _, rawButton := range rawButtons {
				row = append(row, rawButton.(map[string]any))
			}
			rows = append(rows, row)
		}
		messageID := int64(i + 1)
		if rawID, ok := message["message_id"].(float64); ok {
			messageID = int64(rawID)
		}
		return queueMenuSnapshot{messageID: messageID, text: text, rows: rows, hasKeyboard: hasKeyboard}
	}
	t.Fatal("queue message missing")
	return queueMenuSnapshot{}
}

func queueButtonData(t *testing.T, menu queueMenuSnapshot, label string) string {
	t.Helper()
	for _, row := range menu.rows {
		for _, button := range row {
			if button["text"] != label {
				continue
			}
			data, ok := button["callback_data"].(string)
			if ok {
				return data
			}
		}
	}
	t.Fatalf("queue button %q missing", label)
	return ""
}

func lastCallback(t *testing.T, f *fakeHTTP) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.callbacks) == 0 {
		t.Fatal("callback answer missing")
	}
	return f.callbacks[len(f.callbacks)-1]
}

func queueCancelData(t *testing.T, menu queueMenuSnapshot, preview string) string {
	t.Helper()
	index := 0
	for _, line := range strings.Split(menu.text, "\n") {
		var number int
		line = strings.TrimPrefix(strings.TrimPrefix(line, "<pre>"), "<code>")
		if _, err := fmt.Sscanf(strings.TrimLeft(line, "`"), "%d. ", &number); err == nil {
			index = number
		}
		if index != 0 && strings.Contains(line, preview) {
			return queueButtonData(t, menu, fmt.Sprintf("Cancel %d", index))
		}
	}
	t.Fatalf("queue cancel button for %q missing", preview)
	return ""
}

func clickQueue(w *worker, user, messageID int64, data string) {
	w.callback(&telegram.CallbackQuery{
		ID:   "queue-callback",
		From: telegram.User{ID: user},
		Message: &telegram.Message{
			MessageID: messageID,
		},
		Data: data,
	})
}

func queueState(t *testing.T, w *worker, id int64) string {
	t.Helper()
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestQueueViewerCancelsOnlySelectedPendingTask(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	queueReady(t, w, command)
	command("active task")
	w.dispatch()
	active := w.active
	if active == 0 || !w.busy {
		t.Fatal("active task did not start")
	}
	command("/followup first queued task")
	first := w.queue[0].id
	command("/followup second queued task")
	second := w.queue[1].id

	command("/queue")
	menu := latestQueueMenu(t, f)
	if strings.Contains(menu.text, "\n\n") || !strings.Contains(menu.text, "Running: yes") || !strings.Contains(menu.text, "Pending: 2") {
		t.Fatalf("queue summary = %q", menu.text)
	}
	for _, row := range menu.rows {
		for _, button := range row {
			if button["text"] == "Stop" {
				t.Fatal("queue menu exposed an active Stop button")
			}
		}
	}
	data := queueCancelData(t, menu, "first queued task")
	clickQueue(w, 8, menu.messageID, data)
	if got := lastCallback(t, f); got != "This action has expired" || len(w.queue) != 2 {
		t.Fatalf("unauthorized queue cancel answer=%q queue=%+v", got, w.queue)
	}
	clickQueue(w, 7, menu.messageID, data)

	if w.active != active || !w.busy || len(w.queue) != 1 || w.queue[0].id != second {
		t.Fatalf("queue cancel changed active or other pending work: active=%d busy=%t queue=%+v", w.active, w.busy, w.queue)
	}
	if got := queueState(t, w, first); got != "cancelled" {
		t.Fatalf("cancelled queue task state = %q", got)
	}
	if got := queueState(t, w, second); got != "pending" {
		t.Fatalf("untouched queue task state = %q", got)
	}
	if got := lastCallback(t, f); got != "Cancelled queued task." {
		t.Fatalf("queue cancel callback answer = %q", got)
	}
	var aborts int
	if err := w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE text LIKE 'Abort requested%'").Scan(&aborts); err != nil {
		t.Fatal(err)
	}
	if aborts != 0 {
		t.Fatal("queue cancellation aborted the active task")
	}
}

func TestQueueCancelReportsTaskAlreadyDispatched(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 2
	queueReady(t, w, command)
	command("active task")
	w.dispatch()
	command("/followup queued task")
	queuedID := w.queue[0].id
	command("/queue")
	menu := latestQueueMenu(t, f)
	data := queueCancelData(t, menu, "queued task")

	w.event([]byte(`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"active done"}]}]}`))
	awaitReplyStatus(t, w)
	w.dispatch()
	if w.active != queuedID || len(w.queue) != 0 || !w.busy {
		t.Fatalf("queued task did not become active: active=%d queue=%+v busy=%t", w.active, w.queue, w.busy)
	}
	clickQueue(w, 7, menu.messageID, data)
	if got := lastCallback(t, f); got != "Task is no longer queued." {
		t.Fatalf("stale queue cancel answer = %q", got)
	}
	if w.active != queuedID || !w.busy {
		t.Fatal("stale queue cancellation aborted the active task")
	}
	if got := queueState(t, w, queuedID); got != "submitted" {
		t.Fatalf("active task state after stale cancel = %q", got)
	}
}

func TestQueueViewerPaginatesPendingTasks(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 16
	queueReady(t, w, command)
	for i := range 11 {
		command("queued task " + string(rune('1'+i)))
	}
	w.queue[1].preparing = true
	w.queue[1].text = ""
	command("/queue")
	menu := latestQueueMenu(t, f)
	if !strings.Contains(menu.text, "Running: no") || !strings.Contains(menu.text, "Pending: 11") || !strings.Contains(menu.text, "Page 1/2") {
		t.Fatalf("first queue page summary = %q", menu.text)
	}
	if !strings.Contains(menu.text, "Preparing attachment...") || len(menu.rows) != 11 {
		t.Fatalf("first queue page rows = %+v", menu.rows)
	}
	next := queueButtonData(t, menu, "Next")
	clickQueue(w, 7, menu.messageID, next)
	menu = latestQueueMenu(t, f)
	if !strings.Contains(menu.text, "Page 2/2") || len(menu.rows) != 2 {
		t.Fatalf("second queue page = text %q rows %+v", menu.text, menu.rows)
	}
	previous := queueButtonData(t, menu, "Previous")
	clickQueue(w, 7, menu.messageID, previous)
	menu = latestQueueMenu(t, f)
	if !strings.Contains(menu.text, "Page 1/2") {
		t.Fatalf("previous queue page = %q", menu.text)
	}
}

func TestQueueCancelCleansPreparedAttachment(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	command("attachment task")
	id := w.queue[0].id
	directory := filepath.Join(w.b.cfg.DataDir, "attachments", "inbox", "incoming-queued")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "file.txt"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	cancelled := false
	w.queue[0].preparing = true
	w.queue[0].cancel = func() { cancelled = true }
	w.queue[0].directory = directory
	command("/queue")
	menu := latestQueueMenu(t, f)
	clickQueue(w, 7, menu.messageID, queueCancelData(t, menu, "Preparing attachment..."))
	if !cancelled || len(w.queue) != 0 {
		t.Fatalf("preparing task cancellation = cancelled:%t queue:%+v", cancelled, w.queue)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("prepared attachment directory remains: %v", err)
	}
	if got := queueState(t, w, id); got != "cancelled" {
		t.Fatalf("prepared attachment state = %q", got)
	}
}

func TestQueueViewerShowsEmptyQueue(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 2
	queueReady(t, w, command)
	command("/queue")
	menu := latestQueueMenu(t, f)
	if menu.text != "Queue\nRunning: no\nPending: 0" {
		t.Fatalf("empty queue summary = %q", menu.text)
	}
	if menu.hasKeyboard || len(menu.rows) != 0 {
		t.Fatalf("empty queue exposed a keyboard: %+v", menu)
	}
	for _, c := range w.confirms {
		if c.action == "queue" {
			t.Fatal("empty queue created an actionable token")
		}
	}
}

func TestQueueCloseAfterCancelCanRetryKeyboardRemoval(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	queueReady(t, w, command)
	w.b.cfg.QueueCapacity = 2
	command("missing-terminal")
	w.dispatch()
	command("/followup pending one")
	command("/followup pending two")
	command("/queue")
	menu := latestQueueMenu(t, f)
	clickQueue(w, 7, menu.messageID, queueCancelData(t, menu, "pending one"))
	menu = latestQueueMenu(t, f)
	if len(w.queue) != 1 || !strings.Contains(menu.text, "Pending: 1") {
		t.Fatalf("queue after cancel = %+v, menu = %q", w.queue, menu.text)
	}
	data := queueButtonData(t, menu, "Close")
	token, _, _ := strings.Cut(data, ":")
	f.failKeyboardClear = true
	clickQueue(w, 7, menu.messageID, data)
	if got := lastCallback(t, f); got != "Could not close the queue menu. Tap Close again." {
		t.Fatalf("failed cleanup callback = %q", got)
	}
	if _, ok := w.confirms[token]; !ok {
		t.Fatal("failed keyboard cleanup consumed the Close button")
	}
	f.failKeyboardClear = false
	clickQueue(w, 7, menu.messageID, data)
	if got := lastCallback(t, f); got != "Closed" {
		t.Fatalf("successful close callback = %q", got)
	}
	if _, ok := w.confirms[token]; ok {
		t.Fatal("successful Close left the menu actionable")
	}
	assertKeyboardClears(t, f, int(menu.messageID), int(menu.messageID))
}

func TestQueueCancelPreservesOrderAndReportsEachTask(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	queueReady(t, w, command)
	for _, text := range []string{"A", "B", "C"} {
		command(text)
	}
	ids := []int64{w.queue[0].id, w.queue[1].id, w.queue[2].id}
	command("/queue")
	cancel := func(preview string) {
		t.Helper()
		menu := latestQueueMenu(t, f)
		clickQueue(w, 7, menu.messageID, queueCancelData(t, menu, preview))
		if got := lastCallback(t, f); got != "Cancelled queued task." {
			t.Fatalf("cancel %s callback answer = %q", preview, got)
		}
	}
	cancel("B")
	if len(w.queue) != 2 || w.queue[0].id != ids[0] || w.queue[1].id != ids[2] {
		t.Fatalf("after middle cancellation queue = %+v", w.queue)
	}
	if got := queueState(t, w, ids[1]); got != "cancelled" {
		t.Fatalf("middle task state = %q", got)
	}
	cancel("A")
	if len(w.queue) != 1 || w.queue[0].id != ids[2] {
		t.Fatalf("after first cancellation queue = %+v", w.queue)
	}
	if got := queueState(t, w, ids[0]); got != "cancelled" {
		t.Fatalf("first task state = %q", got)
	}
	cancel("C")
	if len(w.queue) != 0 {
		t.Fatalf("after last cancellation queue = %+v", w.queue)
	}
	if got := queueState(t, w, ids[2]); got != "cancelled" {
		t.Fatalf("last task state = %q", got)
	}
	menu := latestQueueMenu(t, f)
	if menu.text != "Queue\nRunning: no\nPending: 0" || !menu.hasKeyboard || len(menu.rows) != 0 {
		t.Fatalf("refreshed empty queue retained buttons: %+v", menu)
	}
	for _, c := range w.confirms {
		if c.action == "queue" && c.messageID == menu.messageID {
			t.Fatal("empty queue retained an actionable token")
		}
	}
}

func TestQueueCancelLastItemReturnsToPreviousPage(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 16
	queueReady(t, w, command)
	for i := range 11 {
		command(string(rune('A' + i)))
	}
	command("/queue")
	menu := latestQueueMenu(t, f)
	clickQueue(w, 7, menu.messageID, queueButtonData(t, menu, "Next"))
	menu = latestQueueMenu(t, f)
	clickQueue(w, 7, menu.messageID, queueCancelData(t, menu, "K"))
	if got := lastCallback(t, f); got != "Cancelled queued task." {
		t.Fatalf("last page cancellation answer = %q", got)
	}
	menu = latestQueueMenu(t, f)
	if !strings.Contains(menu.text, "Pending: 10") || !strings.Contains(menu.text, "Page 1/1") {
		t.Fatalf("page after last item cancellation = %q", menu.text)
	}
	if len(w.queue) != 10 || w.queue[0].text != "A" || w.queue[9].text != "J" {
		t.Fatalf("remaining queue after pagination cancellation = %+v", w.queue)
	}
}

func TestQueueCallbackRejectsStaleMessageAndGeneration(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 2
	queueReady(t, w, command)
	command("pending")
	command("/queue")
	menu := latestQueueMenu(t, f)
	data := queueCancelData(t, menu, "pending")
	clickQueue(w, 7, menu.messageID+1, data)
	if got := lastCallback(t, f); got != "This action has expired" || len(w.queue) != 1 {
		t.Fatalf("wrong message callback answer=%q queue=%+v", got, w.queue)
	}
	command("/queue")
	menu = latestQueueMenu(t, f)
	w.binding.Generation++
	clickQueue(w, 7, menu.messageID, queueCancelData(t, menu, "pending"))
	if got := lastCallback(t, f); got != "This action has expired" || len(w.queue) != 1 {
		t.Fatalf("stale generation callback answer=%q queue=%+v", got, w.queue)
	}
}

func TestQueueStaleMediaResultCleansCancelledTask(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	command("attachment task")
	id := w.queue[0].id
	directory := filepath.Join(w.b.cfg.DataDir, "attachments", "inbox", "incoming-stale")
	w.queue[0].preparing = true
	w.queue[0].directory = directory
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "file.txt"), []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if !w.cancelQueuedTask(id) {
		t.Fatal("queued attachment was not cancelled")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "late.txt"), []byte("late"), 0600); err != nil {
		t.Fatal(err)
	}
	w.preparedMedia(mediaResult{id: id, generation: w.binding.Generation, input: media.Input{Directory: directory}, logger: w.mediaTaskLogger(id)})
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("stale media directory remains: %v", err)
	}
	if len(w.queue) != 0 {
		t.Fatalf("stale media result recreated queue: %+v", w.queue)
	}
	if got := queueState(t, w, id); got != "cancelled" {
		t.Fatalf("stale media changed state to %q", got)
	}
}

func TestQueueStaleMediaGenerationCancelsPreparingTask(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 1
	queueReady(t, w, command)
	command("attachment task")
	id := w.queue[0].id
	w.queue[0].preparing = true
	cancelled := false
	w.queue[0].cancel = func() { cancelled = true }
	oldGeneration := w.binding.Generation
	w.queue[0].mediaGeneration = oldGeneration
	w.binding.Generation++
	directory := filepath.Join(w.b.cfg.DataDir, "attachments", "inbox", "incoming-old-generation")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "image.bin"), []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	w.preparedMedia(mediaResult{
		id: id, generation: oldGeneration, input: media.Input{Directory: directory}, logger: w.mediaTaskLogger(id),
	})
	if !cancelled || len(w.queue) != 0 || queueState(t, w, id) != "cancelled" {
		t.Fatalf("stale media result left a preparing task pending: cancelled=%v queue=%+v state=%s", cancelled, w.queue, queueState(t, w, id))
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("stale media directory remains: %v", err)
	}
}

func TestQueueObsoleteMediaAttemptCannotCancelCurrentPlaceholder(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	id := int64(501)
	requireStoreOK(t, w.b.db.Accept(id, []byte(`{"update_id":501}`)))
	currentGeneration := w.binding.Generation
	w.queue = append(w.queue, queued{id: id, preparing: true, mediaGeneration: currentGeneration, mediaAttempt: 2})
	directory := filepath.Join(w.b.cfg.DataDir, "attachments", "inbox", "incoming-obsolete-attempt")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "old.bin"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	w.preparedMedia(mediaResult{
		id: id, generation: currentGeneration, attempt: 1,
		input: media.Input{Directory: directory}, logger: w.mediaTaskLogger(id),
	})
	if len(w.queue) != 1 || w.queue[0].id != id || !w.queue[0].preparing || w.queue[0].mediaAttempt != 2 || queueState(t, w, id) != "pending" {
		t.Fatal("obsolete preparation attempt changed the current placeholder")
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("obsolete attempt's directory remains: %v", err)
	}
}

func TestQueueCancelReleasesCapacity(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 2
	queueReady(t, w, command)
	command("A")
	command("B")
	second := w.queue[1].id
	command("/queue")
	menu := latestQueueMenu(t, f)
	clickQueue(w, 7, menu.messageID, queueCancelData(t, menu, "B"))
	if got := lastCallback(t, f); got != "Cancelled queued task." {
		t.Fatalf("capacity cancellation answer = %q", got)
	}
	command("C")
	if len(w.queue) != 2 || w.queue[0].text != "A" || w.queue[1].text != "C" {
		t.Fatalf("queue did not reuse capacity: %+v", w.queue)
	}
	if got := queueState(t, w, second); got != "cancelled" {
		t.Fatalf("released capacity task state = %q", got)
	}
}

func TestQueueBodyUsesContentPagesAndCancelsOriginalID(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 16
	queueReady(t, w, command)
	for i := range 11 {
		command(fmt.Sprintf("queued %d", i+1))
		w.queue[i].displayText = strings.Repeat("😀", 41)
	}
	metadata := "```\n**metadata** [link](https://example.test)\n`tail`" + strings.Repeat("界", 20)
	w.queue[0].displayText = metadata
	firstID, targetID := w.queue[0].id, w.queue[10].id
	command("/queue")
	menu := latestQueueMenu(t, f)
	if !strings.Contains(menu.text, metadata) || len(menu.rows) >= 11 {
		t.Fatalf("queue did not preserve literal metadata or paginate by bytes: %q rows=%+v", menu.text, menu.rows)
	}
	for _, row := range menu.rows[:len(menu.rows)-1] {
		if len(row) != 2 || row[0]["disabled"] == nil || row[1]["text"] != "Cancel "+row[0]["text"].(string) || row[1]["style"] != "danger" {
			t.Fatalf("queue exposed long labels or lost cancellation styling: %+v", row)
		}
	}
	clickQueue(w, 7, menu.messageID, queueButtonData(t, menu, "Next"))
	menu = latestQueueMenu(t, f)
	data := queueButtonData(t, menu, "Cancel 11")
	if !strings.HasSuffix(data, fmt.Sprintf(":cancel:%d", targetID)) {
		t.Fatalf("global queue number mapped to wrong identity: %q", data)
	}
	if !w.cancelQueuedTask(firstID) {
		t.Fatal("could not shift the pending queue before the callback")
	}
	clickQueue(w, 7, menu.messageID, data)
	if queueState(t, w, targetID) != "cancelled" || len(w.queue) != 9 || w.queue[0].text != "queued 2" || w.queue[8].text != "queued 10" {
		t.Fatalf("queue cancellation used a shifted index: %+v", w.queue)
	}
	menu = latestQueueMenu(t, f)
	if !strings.Contains(menu.text, "Page 1/1") {
		t.Fatalf("queue contraction did not rebuild and clamp content pages: %q", menu.text)
	}
}

func TestQueuePreviewRetainsUTF16BudgetWithoutPromptHistory(t *testing.T) {
	q := queued{displayText: strings.Repeat("😀", 41), text: "hidden full prompt history"}
	if got, want := queueTaskText("en", q), strings.Repeat("😀", 40)+"..."; got != want {
		t.Fatalf("queue preview changed its 80-unit budget or exposed prompt history: got %q want %q", got, want)
	}
}
