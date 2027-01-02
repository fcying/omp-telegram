package bridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

// recoveryDaemon keeps one transport installed across complete daemon lifetimes.
// Each restart closes and reopens SQLite, exercising crash-state reconciliation.
type recoveryDaemon struct {
	t      *testing.T
	root   string
	cfg    config.Config
	db     *store.Store
	fake   *fakeHTTP
	cancel context.CancelFunc
	done   chan error
	nextID int64
	chat   int64
}

func newRecoveryDaemon(t *testing.T, maxWorkers int) *recoveryDaemon {
	t.Helper()
	return newRecoveryDaemonForChat(t, maxWorkers, -10)
}

func newRecoveryDaemonForChat(t *testing.T, maxWorkers int, chat int64) *recoveryDaemon {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d := &recoveryDaemon{
		t: t, root: t.TempDir(), chat: chat,
		fake: &fakeHTTP{updates: make(chan telegram.Update, 32)},
		cfg:  config.Config{Token: "fake", AllowedUsers: []int64{7}, AllowedChats: []int64{chat}, WorkspaceRoot: t.TempDir(), OMP: exe, DataDir: t.TempDir(), MaxWorkers: maxWorkers, QueueCapacity: 4, OMPArgsFingerprint: strings.Repeat("b", 64)},
	}
	old := http.DefaultTransport
	http.DefaultTransport = d.fake
	t.Cleanup(func() {
		defer func() { http.DefaultTransport = old }()
		d.stop()
	})
	d.start()
	return d
}

func (d *recoveryDaemon) start() {
	d.t.Helper()
	var err error
	d.db, err = store.Open(d.root)
	if err != nil {
		d.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = cancel
	d.done = make(chan error, 1)
	cfg, db, done := d.cfg, d.db, d.done
	logs := testLogs(d.t)
	go func() { done <- Run(ctx, cfg, db, logs, testAppVersion) }()
}

func (d *recoveryDaemon) stop() {
	d.t.Helper()
	if d.cancel == nil {
		return
	}
	d.cancel()
	select {
	case err := <-d.done:
		if err != nil {
			d.t.Error(err)
		}
	case <-time.After(10 * time.Second):
		d.t.Fatal("daemon shutdown timed out")
	}
	d.cancel = nil
	if err := d.db.Close(); err != nil {
		d.t.Fatal(err)
	}
}

func (d *recoveryDaemon) send(thread int64, text string) int64 {
	d.t.Helper()
	d.nextID++
	u := update(d.nextID, thread, text)
	u.Message.Chat.ID = d.chat
	if d.chat > 0 {
		u.Message.Chat.Type = "private"
	}
	d.fake.updates <- u
	return d.nextID
}

func (d *recoveryDaemon) command(thread int64, text string) {
	d.t.Helper()
	waitInputDone(d.t, d.db, d.send(thread, text))
}

func (d *recoveryDaemon) binding(thread int64) store.Binding {
	d.t.Helper()
	b, err := d.db.Binding(99, d.chat, thread)
	if err != nil {
		d.t.Fatal(err)
	}
	return b
}

func (d *recoveryDaemon) state(id int64) string {
	d.t.Helper()
	var state string
	if err := d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state); err != nil {
		d.t.Fatal(err)
	}
	return state
}

func (d *recoveryDaemon) outputCount(thread int64) int {
	d.t.Helper()
	var count int
	if err := d.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=?", d.chat, thread).Scan(&count); err != nil {
		d.t.Fatal(err)
	}
	return count
}

func (d *recoveryDaemon) cold(before store.Binding) store.Binding {
	d.t.Helper()
	d.fake.mu.Lock()
	firstOutput := len(d.fake.messages)
	d.fake.mu.Unlock()
	d.command(before.Thread, "/status")
	// A temporary status runtime may still be draining metadata when rendered.
	waitFor(d.t, func() bool {
		d.fake.mu.Lock()
		defer d.fake.mu.Unlock()
		for _, message := range d.fake.messages[firstOutput:] {
			thread, _ := message["message_thread_id"].(float64)
			text, _ := message["text"].(string)
			if int64(thread) != before.Thread || !strings.Contains(text, before.SessionID) {
				continue
			}
			if strings.Contains(text, "\nOMP: ") {
				return true
			}
		}
		return false
	})
	after := d.binding(before.Thread)
	if after != before {
		d.t.Fatalf("startup changed saved binding: before=%+v after=%+v", before, after)
	}
	return after
}

func TestForeignBotCommandsRemainIgnoredAfterRestart(t *testing.T) {
	d := newRecoveryDaemonForChat(t, 1, 7)
	ids := []int64{
		d.send(0, "/status@OtherBot"),
		d.send(0, "/review@OtherBot foo"),
		d.send(0, "/foo@OtherBot"),
		d.send(0, "/status@OtherBot:arg"),
		d.send(0, "/review@OtherBot:foo"),
		d.send(0, "/foo@OtherBot:arg"),
	}
	for _, id := range ids {
		waitFor(t, func() bool {
			var state string
			return d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state) == nil && state == "ignored"
		})
	}
	d.stop()
	d.start()
	// A command to this bot is a polling barrier and must still be accepted.
	d.command(0, "/help@FIXTURE_BOT")
	for _, id := range ids {
		if got := d.state(id); got != "ignored" {
			t.Fatalf("foreign command %d changed after restart: %s", id, got)
		}
	}
	pending, err := d.db.Pending(256)
	if err != nil || len(pending) != 0 {
		t.Fatalf("foreign commands remain eligible for replay: %v, %v", pending, err)
	}
	var replies int
	if err := d.db.DB.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&replies); err != nil || replies != 1 {
		t.Fatalf("foreign commands generated replies: count=%d, err=%v", replies, err)
	}
}

func TestDeferredPromptIncludesFollowup(t *testing.T) {
	for _, input := range []struct {
		text string
		want bool
	}{
		{"ordinary text", true},
		{"/review foo", true},
		{"/followup foo", true},
		{"/stauts", true},
		{"/status", false},
		{"/followup@FIXTURE_BOT foo", true},
		{"/followup@OtherBot foo", false},
		{"/followup:foo", true},
		{"/followup@OtherBot:foo", false},
		{"/compact:focus", false},
		{"/unknown:arg", true},
		{"/opt/user@host/file", true},
	} {
		t.Run(input.text, func(t *testing.T) {
			if got := deferredPrompt(&telegram.Message{Text: input.text}, "fixture_bot"); got != input.want {
				t.Fatalf("deferredPrompt(%q) = %t, want %t", input.text, got, input.want)
			}
		})
	}
}

func TestPendingSlashMessagesKeepTheirRoutingAfterRestart(t *testing.T) {
	d := newRecoveryDaemonForChat(t, 1, 7)
	d.command(0, "/help")
	d.stop()
	preCrash, err := store.Open(d.root)
	if err != nil {
		t.Fatal(err)
	}
	firstPending := d.nextID + 1
	inputs := []struct {
		text, state string
	}{
		{"/review@OtherBot foo", "ignored"},
		{"/foo@OtherBot", "ignored"},
		{"/followup@OtherBot later", "ignored"},
		{"/followup later", "cancelled"},
		{"/followup@FIXTURE_BOT later", "cancelled"},
		{"/stauts@fixture_bot", "cancelled"},
		{"/opt/user@host/file 是什么", "cancelled"},
		{"/tmp/foo@bar", "cancelled"},
	}
	for _, input := range inputs {
		d.nextID++
		u := update(d.nextID, 0, input.text)
		u.Message.Chat.ID = d.chat
		u.Message.Chat.Type = "private"
		raw, err := json.Marshal(u)
		if err != nil {
			t.Fatal(err)
		}
		if err := preCrash.Accept(d.nextID, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := preCrash.Close(); err != nil {
		t.Fatal(err)
	}
	d.start()
	d.command(0, "/help@FIXTURE_BOT")
	for i, input := range inputs {
		id := firstPending + int64(i)
		waitFor(t, func() bool { return d.state(id) == input.state })
	}
	if got := d.outputCount(0); got != 2 {
		t.Fatalf("recovered slash messages produced %d replies, want only the two help replies", got)
	}
}

func TestCrashRecoveryCancelsPendingFollowupsWithoutRPCReplay(t *testing.T) {
	sessionRoot := t.TempDir()
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", sessionRoot)
	trace := filepath.Join(t.TempDir(), "rpc-trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d := &recoveryDaemon{
		t: t, root: t.TempDir(), chat: -10,
		fake: &fakeHTTP{updates: make(chan telegram.Update, 32)},
		cfg: config.Config{Token: "fake", AllowedUsers: []int64{7}, AllowedChats: []int64{-10},
			WorkspaceRoot: t.TempDir(), OMP: exe, DataDir: t.TempDir(), MaxWorkers: 1, QueueCapacity: 4, OMPArgsFingerprint: strings.Repeat("a", 64)},
	}
	old := http.DefaultTransport
	http.DefaultTransport = d.fake
	t.Cleanup(func() {
		defer func() { http.DefaultTransport = old }()
		d.stop()
	})
	// Build crash residue before any daemon or worker exists; no teardown can cancel it.
	preCrash, err := store.Open(d.root)
	if err != nil {
		t.Fatal(err)
	}
	defer preCrash.Close()
	workspace := t.TempDir()
	sessionID := "11111111-1111-4111-8111-111111111111"
	session := filepath.Join(sessionRoot, sessionID+".jsonl")
	header, err := json.Marshal(map[string]string{"type": "session", "id": sessionID, "cwd": workspace})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(session, header, 0600); err != nil {
		t.Fatal(err)
	}
	if err := preCrash.Save(store.Binding{Bot: 99, Chat: d.chat, Thread: 11, Workspace: workspace,
		Session: session, SessionID: sessionID, Generation: 1, Running: true}); err != nil {
		t.Fatal(err)
	}
	inputs := []struct {
		text, state string
	}{
		{"/followup RECOVERED_FOLLOWUP_EXECUTED", "cancelled"},
		{"/followup@FIXTURE_BOT RECOVERED_DIRECTED_EXECUTED", "cancelled"},
		{"/review RECOVERED_REVIEW_EXECUTED", "cancelled"},
		{"RECOVERED_ORDINARY_EXECUTED", "cancelled"},
		{"/status", "done"},
		{"/followup@OtherBot RECOVERED_FOREIGN_EXECUTED", "ignored"},
	}
	for _, input := range inputs {
		d.nextID++
		u := update(d.nextID, 11, input.text)
		raw, err := json.Marshal(u)
		if err != nil {
			t.Fatal(err)
		}
		if err := preCrash.Accept(d.nextID, raw); err != nil {
			t.Fatal(err)
		}
	}
	var pending int
	if err := preCrash.DB.QueryRow("SELECT count(*) FROM inbox WHERE state='pending'").Scan(&pending); err != nil || pending != len(inputs) {
		t.Fatalf("crash residue must remain pending: count=%d err=%v", pending, err)
	}
	if err := preCrash.Close(); err != nil {
		t.Fatal(err)
	}
	d.start()
	d.command(11, "after restart")
	for i, input := range inputs {
		if state := d.state(int64(i + 1)); state != input.state {
			t.Fatalf("recovered %q = %s, want %s", input.text, state, input.state)
		}
	}
	d.stop()
	prompts := 0
	for _, request := range fixtureRPCTrace(trace) {
		if request.kind != "prompt" {
			continue
		}
		if strings.Contains(request.payload, "RECOVERED_") {
			t.Fatalf("recovered queue replayed a prompt: %q", request.payload)
		}
		if request.payload == "after restart" {
			prompts++
		}
	}
	if prompts != 1 {
		t.Fatalf("fresh post-restart prompt submissions = %d, want 1", prompts)
	}
}

func TestDaemonRecoveryPreservesLiveSessionsWithoutReplayingTasks(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	d := newRecoveryDaemon(t, 3)
	for _, thread := range []int64{11, 22, 33} {
		d.command(thread, "/new "+t.TempDir())
	}
	live, stopped := d.binding(11), d.binding(22)
	if !filepath.IsAbs(live.Session) || !live.Running || !stopped.Running {
		t.Fatal("new sessions did not persist absolute identity and running intent")
	}
	d.command(33, "/close")
	closed := d.binding(33)
	if closed.Running {
		t.Fatal("explicit close retained running intent")
	}
	stopTask := d.send(22, "wait")
	waitFor(t, func() bool {
		var state string
		return d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", stopTask).Scan(&state) == nil && state == "submitted"
	})
	d.command(22, "/stop")
	if !d.binding(22).Running {
		t.Fatal("stop cleared running intent")
	}
	uncertain := d.send(11, "wait")
	waitFor(t, func() bool {
		var state string
		return d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", uncertain).Scan(&state) == nil && state == "submitted"
	})
	queued := d.send(11, "/review queued-before-restart")
	waitFor(t, func() bool {
		var state string
		return d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", queued).Scan(&state) == nil && state == "pending"
	})
	d.stop()
	// Prompt acceptance may touch last_used_at after the submitted inbox state is visible.
	snapshot, err := store.Open(d.root)
	if err != nil {
		t.Fatal(err)
	}
	persistedLive, err := snapshot.Binding(99, d.chat, 11)
	if err != nil {
		t.Fatal(err)
	}
	persistedStopped, err := snapshot.Binding(99, d.chat, 22)
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshot.Close(); err != nil {
		t.Fatal(err)
	}
	live.LastUsedAt = persistedLive.LastUsedAt
	stopped.LastUsedAt = persistedStopped.LastUsedAt
	lastUsedBeforeRestart := map[int64]int64{11: live.LastUsedAt, 22: stopped.LastUsedAt}
	// A changed discovery root makes ID-based resume fail; only the saved
	// absolute native file path can recover these sessions.
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	d.start()
	coldLive := d.cold(live)
	coldStopped := d.cold(stopped)
	if coldLive.LastUsedAt != lastUsedBeforeRestart[11] || coldStopped.LastUsedAt != lastUsedBeforeRestart[22] {
		t.Fatalf("startup binding recovery changed last-used timestamps: before=%v live=%d stopped=%d", lastUsedBeforeRestart, coldLive.LastUsedAt, coldStopped.LastUsedAt)
	}
	waitFor(t, func() bool { return d.fake.has(11, "Gateway restarted while the previous task was active") })
	if d.fake.has(22, "Gateway restarted while the previous task was active") {
		t.Fatal("idle session restoration published an interruption warning")
	}
	if d.binding(11).Interrupted {
		t.Fatal("restored binding retained its interruption marker")
	}
	if state := d.state(uncertain); state != "uncertain" {
		t.Fatalf("interrupted submission became %q", state)
	}
	if state := d.state(queued); state != "cancelled" {
		t.Fatalf("previously queued prompt became %q", state)
	}
	// A replayed wait prompt would hold the fixture busy and prevent this reply.
	for _, before := range []store.Binding{live, stopped} {
		id := d.send(before.Thread, "cwd")
		waitFor(t, func() bool { return d.fake.has(before.Thread, "answer: "+before.Workspace) })
		waitInputDone(t, d.db, id)
	}
	for _, thread := range []int64{11, 22} {
		var ready int
		err := d.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=? AND text LIKE 'omp is ready.%'", d.chat, thread).Scan(&ready)
		if err != nil || ready != 1 {
			t.Fatalf("topic %d ready messages after restart = %d, error = %v", thread, ready, err)
		}
	}
	var warnings int
	err = d.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=? AND text LIKE '%Gateway restarted while the previous task was active%'", d.chat, 11).Scan(&warnings)
	if err != nil || warnings != 1 {
		t.Fatalf("interrupted topic warnings after restart = %d, error = %v", warnings, err)
	}
	d.command(33, "closed-topic-probe")
	if got := d.binding(33); got != closed || d.fake.has(33, "answer: closed-topic-probe") {
		t.Fatalf("closed topic was revived: %+v", got)
	}
	if state := d.state(uncertain); state != "uncertain" {
		t.Fatalf("uncertain task was replayed: %q", state)
	}
}

func TestDaemonRecoveryRetainsUncommittedStartupIntent(t *testing.T) {
	t.Run("group-topic", func(t *testing.T) { testRecoveryStartupIntent(t, -10, 11) })
	t.Run("private-chat", func(t *testing.T) { testRecoveryStartupIntent(t, 7, 0) })
}

func testRecoveryStartupIntent(t *testing.T, chat, thread int64) {
	t.Helper()
	d := newRecoveryDaemonForChat(t, 1, chat)
	d.command(thread, "/help")
	d.stop()
	db, err := store.Open(d.root)
	if err != nil {
		t.Fatal(err)
	}
	intent := store.StartIntent{Bot: 99, Chat: chat, Thread: thread, Kind: "new", Workspace: t.TempDir(), Generation: 1}
	if err = db.PrepareStart(store.Binding{Bot: 99, Chat: chat, Thread: thread}, intent); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	d.start()
	waitFor(t, func() bool { return d.fake.has(thread, "start was interrupted") })
	intents, err := d.db.PendingStarts(99)
	if err != nil || len(intents) != 1 || intents[0] != intent {
		t.Fatalf("recovered startup intents = %+v, error %v", intents, err)
	}
	d.command(thread, "/new "+t.TempDir())
	intents, err = d.db.PendingStarts(99)
	if err != nil || len(intents) != 1 || intents[0] != intent {
		t.Fatalf("new command replaced pending startup intent: %+v, error %v", intents, err)
	}
	d.command(thread, "/close")
	intents, err = d.db.PendingStarts(99)
	if err != nil || len(intents) != 0 {
		t.Fatalf("close did not cancel startup intent: %+v, error %v", intents, err)
	}
}

func TestDaemonRecoveryPrunesExpiredStartBeforeNew(t *testing.T) {
	d := newRecoveryDaemonForChat(t, 1, -10)
	d.command(11, "/help")
	d.stop()
	d.cfg.DatabaseRetentionDays = 90
	d.cfg.OMP = filepath.Join(t.TempDir(), "missing-omp")
	var err error
	d.db, err = store.Open(d.root)
	if err != nil {
		t.Fatal(err)
	}
	previous := store.Binding{Bot: 99, Chat: -10, Thread: 11}
	old := store.StartIntent{Bot: 99, Chat: -10, Thread: 11, Kind: "new", Workspace: t.TempDir(), Generation: 1}
	if err := d.db.PrepareStart(previous, old); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.DB.Exec("UPDATE startup_intents SET created_at=?", time.Now().AddDate(0, 0, -91).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := d.db.Close(); err != nil {
		t.Fatal(err)
	}
	d.start()
	waitFor(t, func() bool {
		intents, err := d.db.PendingStarts(99)
		return err == nil && len(intents) == 0
	})
	d.command(11, "/new "+t.TempDir())
	intents, err := d.db.PendingStarts(99)
	if err != nil || len(intents) != 1 || intents[0].Workspace == old.Workspace {
		t.Fatalf("expired startup intent blocked new session: %+v, %v", intents, err)
	}
}

func TestDaemonRecoveryPreservesPrivateChatWithoutReplayingTasks(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	d := newRecoveryDaemonForChat(t, 1, 7)
	d.command(0, "/new "+t.TempDir())
	before := d.binding(0)
	if !filepath.IsAbs(before.Session) || !before.Running {
		t.Fatal("private session did not persist absolute identity and running intent")
	}
	uncertain := d.send(0, "wait")
	waitFor(t, func() bool {
		var state string
		return d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", uncertain).Scan(&state) == nil && state == "submitted"
	})
	queued := d.send(0, "/review queued-before-restart")
	waitFor(t, func() bool {
		var state string
		return d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", queued).Scan(&state) == nil && state == "pending"
	})
	before = d.binding(0)
	d.stop()
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	d.start()
	d.cold(before)
	waitFor(t, func() bool { return d.fake.has(0, "Gateway restarted while the previous task was active") })
	if state := d.state(uncertain); state != "uncertain" {
		t.Fatalf("interrupted private submission became %q", state)
	}
	if state := d.state(queued); state != "cancelled" {
		t.Fatalf("queued private prompt became %q", state)
	}
	id := d.send(0, "cwd")
	waitFor(t, func() bool { return d.fake.has(0, "answer: "+before.Workspace) })
	waitInputDone(t, d.db, id)
}

func TestRecoverySkipsNonTopicGroupsAndUnauthorizedPrivateChats(t *testing.T) {
	for _, chat := range []int64{-10, 0, 7} {
		for _, startup := range []bool{false, true} {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			binding := store.Binding{Bot: 99, Chat: chat, Workspace: t.TempDir(), Session: "/missing/session.jsonl", SessionID: "deadbeef", Generation: 1, Running: true}
			if startup {
				intent := store.StartIntent{Bot: 99, Chat: chat, Kind: "new", Workspace: binding.Workspace, Generation: 1}
				err = db.PrepareStart(store.Binding{Bot: 99, Chat: chat}, intent)
			} else {
				err = db.Save(binding)
			}
			if err != nil {
				t.Fatal(err)
			}
			b := testBridge(t, &Bridge{cfg: config.Config{AllowedChats: []int64{-10, 0}, QueueCapacity: 4},
				db: db, bot: telegram.User{ID: 99}, tg: newTestTelegram(t),
				slots: make(chan struct{}, 1), fatal: make(chan error, 1)})
			ctx, cancel := context.WithCancel(context.Background())
			workers := make(map[target]*worker)
			err = b.restoreWorkers(ctx, workers)
			cancel()
			b.wg.Wait()
			if closeErr := db.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(workers) != 0 {
				t.Fatalf("recovered unsupported or unauthorized chat %d (startup=%v)", chat, startup)
			}
		}
	}
}

func TestDaemonRecoverySkipsRemovedChatAuthorization(t *testing.T) {
	d := newRecoveryDaemon(t, 1)
	d.command(11, "/new "+t.TempDir())
	before := d.binding(11)
	d.stop()
	d.cfg.AllowedChats = []int64{-20}
	d.start()
	// Processing an authorized command provides a startup barrier without
	// requesting or allocating an instance in the removed chat.
	d.nextID++
	u := update(d.nextID, 22, "/help")
	u.Message.Chat.ID = -20
	d.fake.updates <- u
	waitInputDone(t, d.db, d.nextID)
	if got := d.binding(11); got != before {
		t.Fatalf("unauthorized saved topic was changed: before=%+v after=%+v", before, got)
	}
}

func TestDaemonRecoverySkipsMissingSessionWithoutReplacement(t *testing.T) {
	d := newRecoveryDaemon(t, 1)
	d.command(11, "/new "+t.TempDir())
	before := d.binding(11)
	d.stop()
	if err := os.Remove(before.Session); err != nil {
		t.Fatal(err)
	}
	d.start()
	waitFor(t, func() bool { return !d.binding(11).Running })
	waitFor(t, func() bool { return d.fake.has(11, "startup restore was skipped") })
	after := d.binding(11)
	if after.Session != before.Session || after.Workspace != before.Workspace || after.Generation != before.Generation || after.Running {
		t.Fatalf("skipped restoration changed the saved binding: before=%+v after=%+v", before, after)
	}
	d.command(11, "missing-session-probe")
	if d.fake.has(11, "answer: missing-session-probe") {
		t.Fatal("missing session silently started a replacement")
	}
	if _, err := os.Stat(before.Session); !os.IsNotExist(err) {
		t.Fatalf("missing native session was recreated: %v", err)
	}
	// Closing the unavailable runtime must release the only process slot.
	d.command(22, "/new "+t.TempDir())
	if !d.binding(22).Running {
		t.Fatal("skipped restoration leaked the only process slot")
	}
	bindings, err := d.db.RunningBindings(99)
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings[0].Thread != 22 {
		t.Fatalf("skipped restoration left an ineligible binding running: %+v", bindings)
	}
}

func TestDaemonRecoveryMissingSessionAfterStartupReportsOnce(t *testing.T) {
	d := newRecoveryDaemon(t, 1)
	d.command(11, "/new "+t.TempDir())
	before := d.binding(11)
	d.stop()
	d.start()
	d.cold(before)
	if err := os.Remove(before.Session); err != nil {
		t.Fatal(err)
	}
	previous := d.outputCount(11)
	id := d.send(11, "cwd")
	waitInputDone(t, d.db, id)
	waitFor(t, func() bool { return d.fake.has(11, "Cannot restore the saved omp session.") })
	if got := d.outputCount(11); got != previous+1 {
		t.Fatalf("missing session replies = %d, want 1", got-previous)
	}
	if d.state(id) == "submitted" || d.binding(11) != before {
		t.Fatal("missing session submitted a prompt or changed the saved binding")
	}
}

func TestDaemonRecoveryRestoresArgsDefaultRoleWithoutSwitchingModel(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DEFAULT_ALIAS", "slow")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	d := newRecoveryDaemon(t, 1)
	d.command(11, "/new "+t.TempDir())
	before := d.binding(11)
	d.stop()
	d.cfg.OMPArgs = [][]string{{}, {"--config", testConfigOverlay(t)}}
	d.start()
	d.command(11, "/args 2")
	waitFor(t, func() bool { return d.fake.has(11, "Applied OMP argument preset 2") })
	d.stop()
	// OMP restores the concrete model. Reapplying @default would fail.
	t.Setenv("OMP_TELEGRAM_FIXTURE_RESTORED_MODEL", "deep")
	t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "model_role")
	d.start()
	d.command(11, "/model")
	waitFor(t, func() bool { return d.fake.has(11, "* default - @slow") })
	if !d.fake.has(11, "Current model: fixture/deep") || !sameBindingIdentity(before, d.binding(11)) {
		t.Fatal("recovery changed the model or session instead of restoring the role marker")
	}
}

func TestModelRoleSurvivesTopicDeletionAndResumeElsewhere(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DEFAULT_ALIAS", "slow")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	d := newRecoveryDaemon(t, 1)
	d.command(11, "/new "+t.TempDir())
	original := d.binding(11)
	d.stop()
	d.cfg.OMPArgs = [][]string{{}, {"--config", testConfigOverlay(t)}}
	d.start()
	d.command(11, "/args 2")
	waitFor(t, func() bool { return d.fake.has(11, "Applied OMP argument preset 2") })
	d.command(11, "/close")
	waitFor(t, func() bool { return !d.binding(11).Running })
	removed, err := d.db.DeleteClosedBinding(original.Bot, original.Chat, original.Thread, original.Generation)
	requireStoreOK(t, err)
	if !removed {
		t.Fatal("old topic binding was not removed")
	}
	d.stop()
	t.Setenv("OMP_TELEGRAM_FIXTURE_RESTORED_MODEL", "deep")
	t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "model_role")
	d.start()
	d.command(22, "/resume "+original.SessionID)
	d.command(22, "/model")
	waitFor(t, func() bool { return d.fake.has(22, "* default - @slow") })
	if d.binding(22).Session != original.Session || !d.fake.has(22, "Current model: fixture/deep") {
		t.Fatal("the new topic did not recover the original session and resolved model")
	}
}

func TestDaemonRecoveryStartsProcessesOnlyOnDemand(t *testing.T) {
	starts := filepath.Join(t.TempDir(), "starts.jsonl")
	sessions := t.TempDir()
	t.Setenv("OMP_TELEGRAM_FIXTURE_ARGV_TRACE", starts)
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", sessions)
	d := newRecoveryDaemon(t, 2)
	d.command(11, "/new "+t.TempDir())
	d.command(22, "/new "+t.TempDir())
	before := []store.Binding{d.binding(11), d.binding(22)}
	d.stop()
	d.cfg.MaxWorkers = 1
	d.start()
	// A bridge-only control confirms recovery and polling are ready without
	// waking a saved runtime, unlike the state-query checks below.
	d.command(33, "/help")
	// Cold topics must not launch persistent runtimes, but each daemon lifetime
	// legitimately starts one ephemeral menu discovery process.
	trace := readStringArgvTrace(t, starts)
	ephemeral, persistent := 0, 0
	for _, args := range trace {
		if slices.Contains(args, "--no-session") {
			ephemeral++
		} else {
			persistent++
		}
	}
	if ephemeral != 2 || persistent != 2 {
		t.Fatalf("cold recovery launches = ephemeral:%d persistent:%d, want two bootstraps and only the original two runtimes", ephemeral, persistent)
	}
	entries, err := os.ReadDir(sessions)
	if err != nil || len(entries) != 2 {
		t.Fatalf("cold recovery changed saved native history: %v, %v", entries, err)
	}
	for _, b := range before {
		d.cold(b)
	}
	d.command(33, "/resume "+before[1].SessionID)
	if _, err := d.db.Binding(99, d.chat, 33); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("resume of a cold session claimed by another topic created a binding: %v", err)
	}
	d.command(33, "/new "+t.TempDir())
	waitFor(t, func() bool { return d.fake.has(33, "omp is ready.") })
	blocked := d.send(11, "cwd")
	waitInputDone(t, d.db, blocked)
	waitFor(t, func() bool { return d.fake.has(11, "The active instance limit has been reached.") })
	if d.state(blocked) == "submitted" || d.fake.has(11, "answer: "+before[0].Workspace) || d.binding(11) != before[0] {
		t.Fatal("capacity failure submitted a prompt or replaced the saved session")
	}
	d.command(33, "/close")
	for _, b := range before {
		id := d.send(b.Thread, "cwd")
		waitFor(t, func() bool { return d.fake.has(b.Thread, "answer: "+b.Workspace) })
		waitInputDone(t, d.db, id)
		if after := d.binding(b.Thread); !sameBindingIdentity(after, b) {
			t.Fatalf("on-demand resume changed the saved binding: before=%+v after=%+v", b, after)
		}
		d.command(b.Thread, "/close")
	}
}

func TestDaemonRecoveryRejectsChangedNativeSessionIdentity(t *testing.T) {
	d := newRecoveryDaemon(t, 1)
	d.command(11, "/new "+t.TempDir())
	changed := d.binding(11)
	d.stop()
	changed.SessionID = "aaaaaaaa-0000-4000-8000-000000000001"
	db, err := store.Open(d.root)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Save(changed); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	d.start()
	for _, request := range []string{"/status", "cwd"} {
		previous := d.outputCount(11)
		id := d.send(11, request)
		waitInputDone(t, d.db, id)
		waitFor(t, func() bool { return d.fake.has(11, "omp did not restore the saved session identity") })
		if got := d.outputCount(11); got != previous+1 {
			t.Fatalf("identity mismatch replies for %s = %d, want 1", request, got-previous)
		}
		if d.state(id) == "submitted" || d.binding(11) != changed || d.fake.has(11, "answer: "+changed.Workspace) {
			t.Fatal("identity mismatch submitted a prompt or changed the saved session")
		}
	}
	d.command(22, "/new "+t.TempDir())
	if !d.binding(22).Running {
		t.Fatal("rejected runtime retained the process slot")
	}
}

func TestDaemonShutdownCancelsPendingQueue(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	orderPath := filepath.Join(t.TempDir(), "rpc-order")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_ORDER", orderPath)
	d := newRecoveryDaemon(t, 1)
	gate := make(chan struct{})
	photoData, documentData := []byte("fake image"), []byte("document")
	d.fake.mu.Lock()
	d.fake.files = map[string][]byte{"shutdown-photo": photoData, "shutdown-document": documentData}
	d.fake.downloadGate = gate
	d.fake.mu.Unlock()
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
		d.fake.mu.Lock()
		d.fake.downloadGate = nil
		d.fake.mu.Unlock()
	})
	d.command(11, "/new "+t.TempDir())
	active := d.send(11, "wait")
	waitFor(t, func() bool {
		var state string
		return d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", active).Scan(&state) == nil && state == "submitted"
	})
	queuedPath := d.send(11, "/followup /opt/tmp 是什么目录")
	queuedReview := d.send(11, "/review queued-before-shutdown")
	sendAttachment := func(fileID string, photo bool) int64 {
		d.nextID++
		u := update(d.nextID, 11, "")
		if photo {
			u.Message.Photo = []telegram.PhotoSize{{FileID: fileID, Width: 1, Height: 1, FileSize: int64(len(photoData))}}
		} else {
			u.Message.Document = &telegram.Document{FileID: fileID, FileName: "queued.txt", MimeType: "text/plain", FileSize: int64(len(documentData))}
		}
		d.fake.updates <- u
		return d.nextID
	}
	queuedPhoto := sendAttachment("shutdown-photo", true)
	queuedDocument := sendAttachment("shutdown-document", false)
	queued := []int64{queuedPath, queuedReview, queuedPhoto, queuedDocument}
	waitFor(t, func() bool {
		for _, id := range queued {
			var state string
			if err := d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state); err != nil || state != "pending" {
				return false
			}
		}
		d.fake.mu.Lock()
		defer d.fake.mu.Unlock()
		return d.fake.fileRequests == 2 && d.fake.downloadRequests == 2
	})
	d.stop()
	close(gate)
	d.fake.mu.Lock()
	d.fake.downloadGate = nil
	d.fake.mu.Unlock()
	d.start()
	if state := d.state(active); state != "uncertain" {
		t.Fatalf("active input after restart = %q, want uncertain", state)
	}
	for _, id := range queued {
		if state := d.state(id); state != "cancelled" {
			t.Errorf("queued input %d after restart = %q, want cancelled", id, state)
		}
	}
	d.command(11, "/status")
	rpcOrder, err := os.ReadFile(orderPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(rpcOrder) != "prompt\n" {
		t.Fatalf("prompt RPCs after shutdown and restart = %q, want only the original active prompt", rpcOrder)
	}
	d.fake.mu.Lock()
	fileRequests, downloadRequests := d.fake.fileRequests, d.fake.downloadRequests
	d.fake.mu.Unlock()
	if fileRequests != 2 || downloadRequests != 2 {
		t.Fatalf("attachment downloads after restart = metadata:%d download:%d, want no replay after the two original downloads", fileRequests, downloadRequests)
	}
}

func TestPendingAlbumIsCancelledOnRecovery(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner := update(1, 11, "")
	owner.Message.MediaGroupID = "album-recovery"
	owner.Message.Photo = []telegram.PhotoSize{{FileID: "photo-a", Width: 8, Height: 8}}
	member := update(2, 11, "")
	member.Message.MediaGroupID = "album-recovery"
	member.Message.Photo = []telegram.PhotoSize{{FileID: "photo-b", Width: 8, Height: 8}}
	for _, u := range []telegram.Update{owner, member} {
		raw, marshalErr := json.Marshal(u)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if err := db.Accept(u.UpdateID, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Mark(2, "done"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := testBridge(t, &Bridge{db: db, bot: telegram.User{ID: 99}, cfg: config.Config{AllowedChats: []int64{-10}}})
	workers := make(map[target]*worker)
	if err := b.restoreWorkers(ctx, workers); err != nil {
		t.Fatal(err)
	}
	var ownerState, memberState string
	if err := db.DB.QueryRow("SELECT state FROM inbox WHERE id=1").Scan(&ownerState); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&memberState); err != nil {
		t.Fatal(err)
	}
	if ownerState != "cancelled" || memberState != "done" {
		t.Fatalf("recovered album states = owner:%q member:%q", ownerState, memberState)
	}
}

func TestDaemonRecoveryAllowsSharedWorkspaceSessions(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	trace := filepath.Join(t.TempDir(), "rpc.trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	workspace := t.TempDir()
	d := newRecoveryDaemon(t, 2)
	d.command(11, "/new "+workspace)
	d.command(22, "/new "+workspace)
	before := []store.Binding{d.binding(11), d.binding(22)}
	for _, item := range []struct {
		thread int64
		text   string
	}{{11, "first shared-workspace prompt"}, {22, "second shared-workspace prompt"}} {
		d.command(item.thread, item.text)
		if researchTraceCount(trace, "prompt", item.text) != 1 {
			t.Fatalf("shared-workspace prompt count for topic %d before restart = %d, want 1", item.thread, researchTraceCount(trace, "prompt", item.text))
		}
	}
	d.stop()
	d.start()
	for _, item := range []struct {
		thread int64
		text   string
	}{{11, "first shared-workspace prompt after restart"}, {22, "second shared-workspace prompt after restart"}} {
		d.command(item.thread, item.text)
		if researchTraceCount(trace, "prompt", item.text) != 1 {
			t.Fatalf("shared-workspace prompt count for topic %d after restart = %d, want 1", item.thread, researchTraceCount(trace, "prompt", item.text))
		}
	}
	for _, old := range before {
		after := d.binding(old.Thread)
		if after.Session != old.Session || after.SessionID != old.SessionID || after.Generation != old.Generation || !after.Running {
			t.Fatalf("shared workspace recovery changed topic %d identity: before=%+v after=%+v", old.Thread, old, after)
		}
		if _, err := os.Stat(old.Session); err != nil {
			t.Fatalf("shared workspace recovery lost topic %d native history: %v", old.Thread, err)
		}
	}
}
func TestDaemonRecoveryRequiresWorkspaceRepairBeforeAutoresearchOff(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS", "autoresearch")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	trace := filepath.Join(t.TempDir(), "rpc.trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	d := newRecoveryDaemon(t, 2)
	root := t.TempDir()
	d.command(11, "/new "+root)
	d.command(11, "/autoresearch")
	d.command(22, "/new "+t.TempDir())
	before := d.binding(11)
	d.stop()
	requireStoreOK(t, os.RemoveAll(root))
	requireStoreOK(t, os.WriteFile(root, []byte("not a directory"), 0600))
	d.start()
	d.command(22, "unrelated unavailable-workspace recovery probe")
	recovered := d.binding(11)
	if recovered.Running || recovered.Session != before.Session || recovered.SessionID != before.SessionID || recovered.Workspace != before.Workspace || recovered.Generation != before.Generation || researchTraceCount(trace, "prompt", "unrelated unavailable-workspace recovery probe") != 1 {
		t.Fatal("invalid autoresearch workspace was not skipped while preserving identity and unrelated work")
	}
	off := d.send(11, "/autoresearch off")
	waitFor(t, func() bool {
		var state string
		return d.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", off).Scan(&state) == nil && state == "uncertain"
	})
	if researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
		t.Fatal("unavailable workspace pretended to confirm off")
	}
	requireStoreOK(t, os.Remove(root))
	requireStoreOK(t, os.Mkdir(root, 0700))
	d.command(11, "/autoresearch off")
	if researchTraceCount(trace, "prompt", "/autoresearch off") != 1 {
		t.Fatal("repaired session could not confirm autoresearch off")
	}
	if after := d.binding(11); after.Session != before.Session || after.SessionID != before.SessionID || after.Generation != before.Generation {
		t.Fatal("unavailable owner recovery replaced its durable identity")
	}
}

func TestDaemonRecoverySkipsInvalidOrdinaryWorkspaceWithoutBlockingOtherTopics(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	trace := filepath.Join(t.TempDir(), "rpc.trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	d := newRecoveryDaemon(t, 2)
	badRoot := t.TempDir()
	d.command(11, "/new "+badRoot)
	d.command(22, "/new "+t.TempDir())
	before := d.binding(11)
	requireStoreOK(t, os.RemoveAll(badRoot))
	requireStoreOK(t, os.WriteFile(badRoot, []byte("not a directory"), 0600))
	d.command(22, "unrelated live invalid-directory probe")
	if researchTraceCount(trace, "prompt", "unrelated live invalid-directory probe") != 1 {
		t.Fatal("invalid ordinary workspace blocked unrelated live work")
	}
	d.stop()
	d.start()
	waitFor(t, func() bool { return !d.binding(11).Running })
	d.command(22, "unrelated invalid-directory recovery probe")
	if researchTraceCount(trace, "prompt", "unrelated invalid-directory recovery probe") != 1 {
		t.Fatal("invalid ordinary workspace blocked unrelated recovery work")
	}
	after := d.binding(11)
	if after.Session != before.Session || after.SessionID != before.SessionID || after.Workspace != before.Workspace || after.Generation != before.Generation {
		t.Fatal("skipping invalid ordinary binding lost durable session identity")
	}
	if _, err := os.Stat(before.Session); err != nil {
		t.Fatal("skipping invalid ordinary binding lost native history", err)
	}
	d.command(11, "/foo invalid workspace must not execute")
	if researchTraceCount(trace, "prompt", "/foo invalid workspace must not execute") != 0 {
		t.Fatal("invalid closed binding executed a native command")
	}
}

func TestDaemonRecoveryReportsAbruptlyInterruptedTask(t *testing.T) {
	sessionRoot := t.TempDir()
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", sessionRoot)
	trace := filepath.Join(t.TempDir(), "rpc-trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	d := &recoveryDaemon{
		t: t, root: t.TempDir(), chat: -10,
		fake: &fakeHTTP{updates: make(chan telegram.Update, 32)},
		cfg: config.Config{Token: "fake", AllowedUsers: []int64{7}, AllowedChats: []int64{-10},
			WorkspaceRoot: t.TempDir(), OMP: exe, DataDir: t.TempDir(), MaxWorkers: 1, QueueCapacity: 4, OMPArgsFingerprint: strings.Repeat("d", 64)},
	}
	old := http.DefaultTransport
	http.DefaultTransport = d.fake
	t.Cleanup(func() {
		defer func() { http.DefaultTransport = old }()
		d.stop()
	})
	// Build crash residue: an accepted prompt that was already submitted to omp.
	preCrash, err := store.Open(d.root)
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	sessionID := "22222222-2222-4222-8222-222222222222"
	session := filepath.Join(sessionRoot, sessionID+".jsonl")
	header, err := json.Marshal(map[string]string{"type": "session", "id": sessionID, "cwd": workspace})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(session, header, 0600); err != nil {
		t.Fatal(err)
	}
	if err := preCrash.Save(store.Binding{Bot: 99, Chat: d.chat, Thread: 11, Workspace: workspace,
		Session: session, SessionID: sessionID, Generation: 1, Running: true}); err != nil {
		t.Fatal(err)
	}
	d.nextID++
	u := update(d.nextID, 11, "interrupted prompt")
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	if err := preCrash.Accept(d.nextID, raw); err != nil {
		t.Fatal(err)
	}
	if err := preCrash.Submit(d.nextID, 0); err != nil {
		t.Fatal(err)
	}
	if err := preCrash.Close(); err != nil {
		t.Fatal(err)
	}
	d.start()
	waitFor(t, func() bool { return d.fake.has(11, "Gateway restarted while the previous task was active") })
	if state := d.state(d.nextID); state != "uncertain" {
		t.Fatalf("abruptly interrupted submission became %q", state)
	}
	var notices int
	if err := d.db.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE chat=? AND thread=? AND text LIKE '%Gateway restarted while the previous task was active%'", d.chat, 11).Scan(&notices); err != nil || notices != 1 {
		t.Fatalf("abrupt restart notices = %d, error = %v", notices, err)
	}
	for _, request := range fixtureRPCTrace(trace) {
		if request.kind == "prompt" && strings.Contains(request.payload, "interrupted prompt") {
			t.Fatalf("abruptly interrupted prompt was replayed: %q", request.payload)
		}
	}
}
