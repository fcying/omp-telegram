package bridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

func deletePickerButton(t *testing.T, f *fakeHTTP, row int) map[string]any {
	t.Helper()
	_, rows := pickerView(t, f)
	if row >= len(rows)-1 || len(rows[row]) != 3 || rows[row][2]["text"] != "Delete "+rows[row][0]["text"].(string) || rows[row][2]["style"] != "danger" {
		t.Fatalf("resume picker has no destructive delete for row %d: %v", row, rows)
	}
	return rows[row][2]
}

func clickSessionButton(w *worker, f *fakeHTTP, user int64, data string) {
	w.callback(&telegram.CallbackQuery{ID: "session-delete", From: telegram.User{ID: user}, Message: &telegram.Message{MessageID: int64(f.messageCount())}, Data: data})
}

func awaitSessionDelete(t *testing.T, w *worker) sessionDeleteResult {
	t.Helper()
	select {
	case result := <-w.deleteResults:
		return result
	case <-time.After(8 * time.Second):
		t.Fatal("native session deletion did not finish")
		return sessionDeleteResult{}
	}
}

func requireSessionDeleteNotice(t *testing.T, w *worker, want string) {
	t.Helper()
	var notice string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&notice))
	if notice != want {
		t.Fatalf("deletion notice = %q, want %q", notice, want)
	}
}

func TestSessionDeleteConfirmsAndRefreshesWithoutChangingWorkspace(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	root := t.TempDir()
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", root)
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	original := w.binding
	sessions := setResumeFixtures(t, original.Workspace, 2)
	saved := filepath.Join(root, sessions[0].ID+".jsonl")
	aliasDir := filepath.Join(t.TempDir(), "session-alias")
	requireStoreOK(t, os.Symlink(root, aliasDir))
	alias := store.Binding{Bot: original.Bot, Chat: original.Chat, Thread: 22, Workspace: original.Workspace, Session: filepath.Join(aliasDir, filepath.Base(saved)), SessionID: sessions[0].ID, Generation: 1}
	copyBinding := alias
	copyBinding.Thread = 33
	copyBinding.Session = filepath.Join(t.TempDir(), filepath.Base(saved))
	content, err := os.ReadFile(saved)
	requireStoreOK(t, err)
	requireStoreOK(t, os.WriteFile(copyBinding.Session, content, 0600))
	hardlinkBinding := alias
	hardlinkBinding.Thread = 44
	hardlinkBinding.Session = filepath.Join(t.TempDir(), filepath.Base(saved))
	requireStoreOK(t, os.Link(saved, hardlinkBinding.Session))
	requireStoreOK(t, w.b.db.Save(hardlinkBinding))
	reappeared := alias
	reappeared.Thread = 55
	reappearedDir := filepath.Join(t.TempDir(), "reappeared-alias")
	requireStoreOK(t, os.Symlink(root, reappearedDir))
	reappeared.Session = filepath.Join(reappearedDir, filepath.Base(saved))
	released := &worker{b: w.b, binding: alias}
	if !released.claimSessionAt(alias.Session, reappeared.Session, alias.SessionID) {
		t.Fatal("failed to reserve the saved and reported aliases for the released conversation")
	}
	requireStoreOK(t, w.b.db.Save(reappeared))
	for _, binding := range []store.Binding{alias, copyBinding, hardlinkBinding, reappeared} {
		_, err := w.b.db.DB.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(?,?,?,?,?,?)", binding.Bot, binding.Chat, binding.Thread, binding.Workspace, binding.Session, binding.Generation)
		requireStoreOK(t, err)
	}
	requireStoreOK(t, w.b.db.Save(alias))
	requireStoreOK(t, w.b.db.Save(copyBinding))
	requireStoreOK(t, w.b.db.SetPinnedSession(copyBinding.Bot, copyBinding.Chat, copyBinding.Thread, copyBinding.Workspace, copyBinding.SessionID, true))
	marker := filepath.Join(original.Workspace, "keep.txt")
	if err := os.WriteFile(marker, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	requireStoreOK(t, w.b.db.SetPinnedSession(w.b.bot.ID, w.key.chat, w.key.thread, original.Workspace, sessions[0].ID, true))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	// Pinned entries sort first; the selected ID remains the native full ID.
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	text, rows := pickerView(t, f)
	if !strings.Contains(text, "ID: "+sessions[0].ID) || !strings.Contains(text, "artifacts") || !strings.Contains(text, "workspace files will not be deleted") || len(rows) != 1 || len(rows[0]) != 2 || rows[0][0]["style"] != "danger" || rows[0][1]["text"] != "Cancel" {
		t.Fatalf("delete confirmation omitted identity, warning, or destructive button: %q; %v", text, rows)
	}
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	// An alias that resolves to a different file by settlement must be preserved.
	requireStoreOK(t, os.Remove(reappearedDir))
	requireStoreOK(t, os.Symlink(filepath.Dir(copyBinding.Session), reappearedDir))
	w.sessionDeleteFinished(result)
	requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeleted))
	w.resumeListed(finishResumeList(t, w))
	text, rows = pickerView(t, f)
	if strings.Contains(text, sessions[0].ID) || !strings.Contains(text, sessions[1].ID) || len(rows) != 2 {
		t.Fatalf("refreshed picker still lists deleted session: %q; %v", text, rows)
	}
	if _, err := os.Stat(saved); !os.IsNotExist(err) {
		t.Fatalf("native session file still exists: %v", err)
	}
	var aliasHistory int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", alias.Bot, alias.Session).Scan(&aliasHistory))
	if aliasHistory != 0 {
		t.Fatal("deletion retained history for the verified directory alias")
	}
	if _, err := w.b.db.Binding(alias.Bot, alias.Chat, alias.Thread); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted file's binding was not cleared: %v", err)
	}
	for _, expected := range []store.Binding{copyBinding, hardlinkBinding, reappeared} {
		if data, err := os.ReadFile(expected.Session); err != nil || string(data) != string(content) {
			t.Fatalf("deletion changed a different directory entry: %q, %v", data, err)
		}
		if got, err := w.b.db.Binding(expected.Bot, expected.Chat, expected.Thread); err != nil || got != expected {
			t.Fatalf("deletion changed another path's binding: %+v, %v", got, err)
		}
		var history int
		requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", expected.Bot, expected.Session).Scan(&history))
		if history != 1 {
			t.Fatalf("deletion removed a different path's history: %d", history)
		}
	}
	copyPins, err := w.b.db.PinnedSessions(copyBinding.Bot, copyBinding.Chat, copyBinding.Thread, copyBinding.Workspace)
	requireStoreOK(t, err)
	if _, found := copyPins[pinnedSessionKey(copyBinding.SessionID)]; !found {
		t.Fatal("deletion removed the other topic's pin")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "untouched" {
		t.Fatalf("workspace file changed: %q, %v", data, err)
	}
	pinned, err := w.b.db.PinnedSessions(w.b.bot.ID, w.key.chat, w.key.thread, original.Workspace)
	requireStoreOK(t, err)
	_, found := pinned[pinnedSessionKey(sessions[0].ID)]
	if busy, _ := w.b.sessionDeleteStatus(w, sessions[0].ID); !found || !sameBindingIdentity(w.binding, original) || w.deleteCancel != nil || busy {
		t.Fatal("deletion changed an ID-only pin or the current binding, or retained the reservation")
	}
	competitor := &worker{b: w.b}
	if competitor.claimSession(reappeared.Session, "deadbeef") {
		t.Fatal("deletion released the claim for the known-live alias")
	}
	if !competitor.claimSession(alias.Session, "deadbeef") {
		t.Fatal("deletion kept the claim for the verified absent alias")
	}
	competitor.releaseSession()
}

func TestSessionDeleteAfterCloseReleasesAliasedSessionClaims(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	sessionID, sessionFile, workspace := w.sessionID, w.binding.Session, w.binding.Workspace
	alias := sessionFile + ".claim-alias"
	if err := os.Symlink(sessionFile, alias); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(alias) })
	if !sameSessionFile(sessionFile, alias) || !w.claimSession(alias, sessionID) {
		t.Fatal("could not reproduce a second path claim for the same native session")
	}
	command("/close")
	// A released runtime may still own both paths even though the alternate
	// path does not qualify as an exact alias for reference cleanup.
	released := &worker{b: w.b}
	if !released.claimSessionAt(sessionFile, alias, sessionID) {
		t.Fatal("could not reserve the runtime-only alias")
	}
	_, err := w.b.db.DB.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(?,?,?,?,?,?)", w.b.bot.ID, w.key.chat, 22, workspace, alias, 1)
	requireStoreOK(t, err)

	data, err := json.Marshal([]resumeFixtureSession{{ID: sessionID, CWD: workspace, Title: "closed-session"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(data))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	button := deletePickerButton(t, f, 0)
	clickSessionButton(w, f, 7, button["callback_data"].(string))
	text, rows := pickerView(t, f)
	if !strings.Contains(text, "Delete omp session?") || len(rows) != 1 || len(rows[0]) != 2 {
		t.Fatalf("closed session was not offered for deletion: %q; %v", text, rows)
	}
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	w.sessionDeleteFinished(result)
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("closed native session was not deleted: %v", err)
	}
	if _, err := os.Lstat(alias); err != nil {
		t.Fatalf("settlement removed the dangling symlink: %v", err)
	}
	competitor := &worker{b: w.b}
	if !competitor.claimSession(alias, "deadbeef") {
		t.Fatal("dangling runtime-only alias remained claimed")
	}
	competitor.releaseSession()
	var history int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", w.b.bot.ID, alias).Scan(&history))
	if history != 1 {
		t.Fatal("runtime-only claim cleanup removed reference metadata")
	}
}

func TestBindingSessionDeleteSettlesRuntimeOnlyAliasClaims(t *testing.T) {
	for _, state := range []string{"dangling", "redirected", "unverifiable"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
			root := t.TempDir()
			t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", root)
			w, _, _ := setupWorkspaceWorker(t)
			binding := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 22, Generation: 1, Workspace: t.TempDir(), SessionID: "abcd0000-0000-4000-8000-000000000000"}
			base := binding.SessionID + ".jsonl"
			binding.Session = filepath.Join(root, base)
			header, err := json.Marshal(map[string]string{"type": "session", "id": binding.SessionID, "cwd": binding.Workspace})
			requireStoreOK(t, err)
			requireStoreOK(t, os.WriteFile(binding.Session, header, 0600))
			requireStoreOK(t, w.b.db.Save(binding))
			alias := filepath.Join(t.TempDir(), base)
			requireStoreOK(t, os.Symlink(binding.Session, alias))
			for _, path := range []string{binding.Session, alias} {
				_, err := w.b.db.DB.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(?,?,?,?,?,?)", binding.Bot, binding.Chat, binding.Thread, binding.Workspace, path, binding.Generation)
				requireStoreOK(t, err)
			}
			released := &worker{b: w.b}
			if !released.claimSessionAt(binding.Session, alias, binding.SessionID) {
				t.Fatal("could not reserve the runtime-only alias")
			}
			w.beginBindingSessionDelete(confirmation{generation: -1}, binding)
			result := awaitSessionDelete(t, w)
			requireStoreOK(t, result.err)
			switch state {
			case "redirected":
				live := filepath.Join(t.TempDir(), base)
				requireStoreOK(t, os.WriteFile(live, header, 0600))
				requireStoreOK(t, os.Remove(alias))
				requireStoreOK(t, os.Symlink(live, alias))
			case "unverifiable":
				requireStoreOK(t, os.Remove(alias))
				requireStoreOK(t, os.Symlink(alias, alias))
			}
			w.sessionDeleteFinished(result)
			requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SavedBindingAndSessionDeleted))
			if _, err := w.b.db.Binding(binding.Bot, binding.Chat, binding.Thread); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("primary binding remained after successful deletion: %v", err)
			}
			competitor := &worker{b: w.b}
			for _, path := range []string{binding.Session, alias} {
				wantClaimable := path == binding.Session || state == "dangling"
				if got := competitor.claimSession(path, "deadbeef"); got != wantClaimable {
					t.Errorf("claimable at %q = %t, want %t", path, got, wantClaimable)
				}
				competitor.releaseSession()
				var history int
				requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", binding.Bot, path).Scan(&history))
				wantHistory := 0
				if path == alias {
					wantHistory = 1
				}
				if history != wantHistory {
					t.Errorf("unexpected history count at %q: %d", path, history)
				}
			}
			if state != "dangling" {
				w.b.sessionMu.Lock()
				claim := w.b.sessionClaims[alias]
				w.b.sessionMu.Unlock()
				if claim.owner != released || claim.savedPath != "" {
					t.Fatal("retained alias claim was not detached from the settled path")
				}
			}
		})
	}
}

func TestSessionDeleteRemovesReleasedBindingFromAnotherTopic(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	w, f, command := setupWorkspaceWorker(t)
	w.b.slots = make(chan struct{}, 2)
	command("/new test")
	workspace := w.binding.Workspace
	other := testWorker(t, &worker{b: w.b, key: target{chat: w.key.chat, thread: 22}, ctx: w.ctx, cancel: func() {}, confirms: make(map[string]confirmation)})
	t.Cleanup(func() { other.teardownWorker(true); other.background.Wait() })
	other.start(false, workspace, "", false)
	if other.client == nil {
		t.Fatal("old topic session did not start")
	}
	sessionID, sessionFile := other.sessionID, other.binding.Session
	nativeAlias := filepath.Join(t.TempDir(), "alias.jsonl")
	requireStoreOK(t, os.Symlink(sessionFile, nativeAlias))
	t.Setenv("OMP_TELEGRAM_FIXTURE_ABSOLUTE_RESUME_ALIAS_FOR", sessionFile)
	t.Setenv("OMP_TELEGRAM_FIXTURE_ABSOLUTE_RESUME_ALIAS", nativeAlias)
	other.releaseRuntime(true)
	_, err := other.ensureRuntime()
	requireStoreOK(t, err)
	competitor := &worker{b: w.b}
	other.releaseRuntime(true)
	if other.client != nil || other.runtime != runtimeReleased || !other.binding.Running {
		t.Fatal("old topic runtime was not released with its binding preserved")
	}
	for _, path := range []string{nativeAlias, sessionFile} {
		_, err := os.Stat(path)
		requireStoreOK(t, err)
		if competitor.claimSession(path, "deadbeef") {
			t.Fatalf("verified restore did not retain the claim for %q after runtime release", path)
		}
	}

	data, err := json.Marshal([]resumeFixtureSession{{ID: sessionID, CWD: workspace, Title: "released-session"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(data))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	listText, _ := pickerView(t, f)
	if strings.Contains(listText, "[in use elsewhere]") {
		t.Fatalf("released session was still marked in use elsewhere: %q", listText)
	}
	button := deletePickerButton(t, f, 0)
	clickSessionButton(w, f, 7, button["callback_data"].(string))
	text, rows := pickerView(t, f)
	if !strings.Contains(text, "Delete omp session?") || len(rows) != 1 || len(rows[0]) != 2 {
		t.Fatalf("released session in another topic was not offered for deletion: %q; %v", text, rows)
	}
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	w.sessionDeleteFinished(result)
	if _, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, 22); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted session binding remained on the released topic: %v", err)
	}
	if w.b.sessionInUse(sessionID) {
		t.Fatal("released session claim remained after deletion")
	}
	claimed := competitor.claimSession(nativeAlias, "deadbeef")
	if !claimed {
		t.Fatal("deletion retained the released runtime's native alias reservation")
	}
	competitor.releaseSession()
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("released session was not deleted: %v", err)
	}
	if _, err := other.ensureRuntime(); err == nil || !strings.Contains(err.Error(), "Cannot restore the saved omp session") {
		t.Fatalf("released topic did not report its missing session on resume: %v", err)
	}
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("failed resume recreated deleted session: %v", err)
	}
	w.b.fatal = make(chan error, 1)
	if !other.closeLogicalSession() {
		t.Fatal("/close failed after another topic deleted the released session binding")
	}
	if other.binding.Running {
		t.Fatal("close retained running state for a deleted binding")
	}
	select {
	case err := <-w.b.fatal:
		t.Fatalf("closing a stale binding failed the bridge: %v", err)
	default:
	}

}

func TestLazyResumeDoesNotStartWhileSessionDeleteIsReserved(t *testing.T) {
	sessionRoot := t.TempDir()
	startMarker := filepath.Join(t.TempDir(), "omp-started")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", sessionRoot)
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_START_MARKER", startMarker)
	w, _, command := setupWorkspaceWorker(t)
	command("/new test")
	if _, err := os.Stat(startMarker); err != nil {
		t.Fatalf("initial OMP process did not start: %v", err)
	}
	if err := os.Remove(startMarker); err != nil {
		t.Fatal(err)
	}
	sessionID := w.binding.SessionID
	w.b.cfg.IdleTimeout = time.Minute
	w.lastActivity = time.Now().Add(-2 * time.Minute)
	w.releaseIdleRuntime(time.Now())
	if w.client != nil || w.runtime != runtimeReleased || !w.binding.Running {
		t.Fatal("idle release did not retain the logical session")
	}
	deleter := testWorker(t, &worker{b: w.b, key: target{chat: w.key.chat, thread: 22}, ctx: w.ctx, cancel: func() {}, confirms: make(map[string]confirmation)})
	t.Cleanup(func() {
		w.b.releaseDelete(deleter)
		deleter.teardownWorker(true)
		deleter.background.Wait()
	})
	if !w.b.reserveDelete(deleter, sessionID) {
		t.Fatal("delete reservation was not acquired for the released session")
	}
	if _, err := w.ensureRuntime(); err == nil || !strings.Contains(err.Error(), "being deleted") {
		t.Fatalf("lazy resume ignored the delete reservation: %v", err)
	}
	if _, err := os.Stat(startMarker); !os.IsNotExist(err) {
		t.Fatalf("lazy resume launched OMP while deletion was reserved: %v", err)
	}
	if w.client != nil || w.runtime != runtimeReleased || w.sessionRuntimeStarting.Load() {
		t.Fatal("rejected lazy resume changed runtime state")
	}
}

func TestLazyResumeStartFailureReleasesSessionClaim(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.slots = make(chan struct{}, 1)
	command("/new test")
	sessionID := w.binding.SessionID
	w.b.cfg.IdleTimeout = time.Minute
	w.lastActivity = time.Now().Add(-2 * time.Minute)
	w.releaseIdleRuntime(time.Now())
	w.b.cfg.OMP = filepath.Join(t.TempDir(), "missing-omp")
	if _, err := w.ensureRuntime(); err == nil {
		t.Fatal("lazy resume succeeded with a missing OMP executable")
	}
	if w.b.sessionInUse(sessionID) || w.sessionRuntimeStarting.Load() || w.sessionRuntimeActive.Load() {
		t.Fatal("failed lazy resume retained its session claim or runtime state")
	}
}

func TestLazyResumeRejectsReportedSameIDCopy(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new test")
	binding := w.binding
	content, err := os.ReadFile(binding.Session)
	requireStoreOK(t, err)
	copyFile := filepath.Join(t.TempDir(), "same-id-copy.jsonl")
	requireStoreOK(t, os.WriteFile(copyFile, content, 0600))
	trace := filepath.Join(t.TempDir(), "rpc-trace")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	t.Setenv("OMP_TELEGRAM_FIXTURE_ABSOLUTE_RESUME_ALIAS", copyFile)
	t.Setenv("OMP_TELEGRAM_FIXTURE_ABSOLUTE_RESUME_ALIAS_FOR", copyFile)
	w.releaseRuntime(true)
	if _, err := w.ensureRuntime(); err != nil {
		t.Fatalf("override for another absolute resume path affected this runtime: %v", err)
	}
	w.releaseRuntime(true)

	t.Setenv("OMP_TELEGRAM_FIXTURE_ABSOLUTE_RESUME_ALIAS_FOR", binding.Session)
	client, err := w.ensureRuntime()
	want := w.tr(i18n.Msg.OmpDidNotRestoreSavedSessionFileInstanceClosed)
	if client != nil || err == nil || err.Error() != want {
		t.Fatalf("resume did not reject the same-ID copy at the file identity check: %v", err)
	}
	waitFixtureRPCTrace(t, trace, "get_state_alias", binding.SessionID+" "+copyFile)
	if w.client != nil || w.runtime != runtimeReleased || w.sessionRuntimeStarting.Load() || w.sessionRuntimeActive.Load() || w.b.sessionInUse(binding.SessionID) {
		t.Fatal("rejected restore retained a runtime or claim")
	}
	saved, err := w.b.db.Binding(binding.Bot, binding.Chat, binding.Thread)
	if err != nil || !sameBindingIdentity(saved, binding) {
		t.Fatalf("rejected restore changed the saved binding: %+v, %v", saved, err)
	}
	for _, path := range []string{binding.Session, copyFile} {
		if data, err := os.ReadFile(path); err != nil || string(data) != string(content) {
			t.Fatalf("rejected restore changed native history: %q, %v", data, err)
		}
	}
}

func TestSessionDeleteAllowsRestoredReleasedBinding(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	w, f, command := setupWorkspaceWorker(t)
	w.b.slots = make(chan struct{}, 2)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	sessionFile := filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), session.ID+".jsonl")
	binding := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 22, Workspace: w.binding.Workspace, Session: sessionFile, SessionID: session.ID, Generation: 1, Running: true}
	requireStoreOK(t, w.b.db.Save(binding))
	other := testWorker(t, &worker{b: w.b, key: target{chat: w.key.chat, thread: 22}, ctx: w.ctx, cancel: func() {}, binding: binding, runtimeLifecycle: runtimeLifecycle{restoring: true}, confirms: make(map[string]confirmation)})
	t.Cleanup(func() { other.teardownWorker(true); other.background.Wait() })
	if !other.claimPersistedSession() {
		t.Fatal("startup could not restore the old topic's logical session claim")
	}
	other.restoreBinding()
	if other.sessionRuntimeActive.Load() || other.sessionRuntimeStarting.Load() || other.runtime != runtimeReleased {
		t.Fatal("restored logical binding was treated as an open OMP runtime")
	}

	data, err := json.Marshal([]resumeFixtureSession{{ID: session.ID, CWD: w.binding.Workspace, Title: "restored-released-session"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(data))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	button := deletePickerButton(t, f, 0)
	clickSessionButton(w, f, 7, button["callback_data"].(string))
	text, rows := pickerView(t, f)
	if !strings.Contains(text, "Delete omp session?") || len(rows) != 1 || len(rows[0]) != 2 {
		t.Fatalf("restored released session was not offered for deletion: %q; %v", text, rows)
	}
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	w.sessionDeleteFinished(result)
	if _, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, 22); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted session binding remained after restored-topic deletion: %v", err)
	}
	if w.b.sessionInUse(session.ID) {
		t.Fatal("restored session claim remained after deletion")
	}
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("restored released session was not deleted: %v", err)
	}
}

func TestIdleReleasedSessionCanBeDeleted(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	sessionID, sessionFile, workspace := w.sessionID, w.binding.Session, w.binding.Workspace
	w.b.cfg.IdleTimeout = time.Minute
	w.lastActivity = time.Now().Add(-2 * time.Minute)
	w.releaseIdleRuntime(time.Now())
	if w.client != nil || w.runtime != runtimeReleased || !w.binding.Running {
		t.Fatal("idle release did not preserve the logical session")
	}
	data, err := json.Marshal([]resumeFixtureSession{{ID: sessionID, CWD: workspace, Title: "idle-session"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(data))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	button := deletePickerButton(t, f, 0)
	clickSessionButton(w, f, 7, button["callback_data"].(string))
	text, rows := pickerView(t, f)
	if !strings.Contains(text, "Delete omp session?") || len(rows) != 1 || len(rows[0]) != 2 {
		t.Fatalf("idle-released session was not offered for deletion: %q; %v", text, rows)
	}
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	w.sessionDeleteFinished(result)
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("native session file remains after deletion: %v", err)
	}
	if _, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted session binding remained: %v", err)
	}
	if w.b.sessionInUse(sessionID) {
		t.Fatal("deleted session identity remains claimed")
	}
}

func TestSessionDeleteCancelAndRejectedTargetsKeepNativeFile(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	for _, scenario := range []string{"cancel", "wrong-user", "current", "stale-epoch", "wrong-workspace", "other-active"} {
		t.Run(scenario, func(t *testing.T) {
			w, f, command := setupWorkspaceWorker(t)
			w.b.slots = make(chan struct{}, 2)
			command("/new test")
			sessions := setResumeFixtures(t, w.binding.Workspace, 1)
			selected := sessions[0]
			if scenario == "current" {
				selected.ID = w.sessionID
			} else if scenario == "other-active" {
				other := testWorker(t, &worker{b: w.b, key: target{chat: -10, thread: 22}, ctx: w.ctx, cancel: func() {}, confirms: make(map[string]confirmation)})
				other.start(false, w.binding.Workspace, "", false)
				if other.client == nil {
					t.Fatal("other topic did not start")
				}
				t.Cleanup(func() { other.teardownWorker(true); other.background.Wait() })
				selected.ID = other.sessionID
			}
			if scenario == "current" || scenario == "other-active" {
				data, _ := json.Marshal([]resumeFixtureSession{{ID: selected.ID, CWD: w.binding.Workspace, Title: "in-use", UpdatedAt: selected.UpdatedAt}})
				t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(data))
			}
			saved := filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), selected.ID+".jsonl")
			command("/resume")
			w.resumeListed(finishResumeList(t, w))
			if scenario == "other-active" {
				text, _ := pickerView(t, f)
				if !strings.Contains(text, "[in use elsewhere]") {
					t.Fatalf("picker did not mark the session used by another topic: %q", text)
				}
			}
			button := deletePickerButton(t, f, 0)
			if scenario == "wrong-workspace" {
				for token, c := range w.confirms {
					c.sessions[0].CWD = t.TempDir()
					w.confirms[token] = c
				}
			}
			if scenario == "wrong-user" {
				clickSessionButton(w, f, 8, button["callback_data"].(string))
				if _, err := os.Stat(saved); err != nil || w.deleteCancel != nil {
					t.Fatal("unauthorized callback changed native session")
				}
				return
			}
			clickSessionButton(w, f, 7, button["callback_data"].(string))
			if scenario == "current" || scenario == "current-research" || scenario == "other-active" || scenario == "wrong-workspace" {
				if _, err := os.Stat(saved); err != nil || w.deleteCancel != nil {
					t.Fatal("ineligible native session was deleted")
				}
				if scenario == "other-active" {
					var reply string
					if err := w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&reply); err != nil || !strings.Contains(reply, "another conversation") {
						t.Fatalf("cross-conversation rejection was unclear: %q, %v", reply, err)
					}
				}
				return
			}
			_, rows := pickerView(t, f)
			if scenario == "stale-epoch" {
				w.b.bindingsEpoch.Add(1)
			}
			index := 0
			if scenario == "cancel" {
				index = 1
			}
			clickSessionButton(w, f, 7, rows[0][index]["callback_data"].(string))
			if scenario == "cancel" {
				text, rows := pickerView(t, f)
				if !strings.Contains(text, selected.ID) || len(rows) != 0 {
					t.Fatalf("cancelled delete lost its target identity or retained choices: %q; %v", text, rows)
				}
			}
			if _, err := os.Stat(saved); err != nil || w.deleteCancel != nil || w.b.sessionInUse(selected.ID) {
				t.Fatal("cancelled or stale confirmation deleted or reserved a session")
			}
		})
	}
}

func TestSessionDeleteRechecksLiveSessionAtConfirmation(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	w, f, command := setupWorkspaceWorker(t)
	w.b.slots = make(chan struct{}, 2)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	_, rows := pickerView(t, f)
	saved := filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), session.ID+".jsonl")
	other := testWorker(t, &worker{b: w.b, key: target{chat: w.key.chat, thread: 22}, ctx: w.ctx, cancel: func() {}, confirms: make(map[string]confirmation)})
	t.Cleanup(func() { other.teardownWorker(true); other.background.Wait() })
	other.start(true, session.ID, w.binding.Workspace, false)
	if other.client == nil || !other.sessionRuntimeActive.Load() {
		t.Fatal("second topic did not open the selected native session")
	}
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	if _, err := os.Stat(saved); err != nil || w.deleteCancel != nil {
		t.Fatal("confirmed delete ignored newly active session")
	}
	var reply string
	if err := w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&reply); err != nil || !strings.Contains(reply, "currently active or being processed") {
		t.Fatalf("active-session rejection was unclear: %q, %v", reply, err)
	}
}

func TestSessionDeleteUnknownRunningBindingOnlyBlocksItsWorkspace(t *testing.T) {
	for _, sameWorkspace := range []bool{false, true} {
		name := "different-workspace"
		if sameWorkspace {
			name = "same-workspace"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
			w, f, command := setupWorkspaceWorker(t)
			command("/new test")
			session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
			workspace := t.TempDir()
			if sameWorkspace {
				workspace = w.binding.Workspace
			}
			legacy := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 22, Workspace: workspace, Session: filepath.Join(workspace, "legacy-session.jsonl"), Generation: 1, Running: true}
			requireStoreOK(t, w.b.db.Save(legacy))
			command("/resume")
			w.resumeListed(finishResumeList(t, w))
			clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
			_, rows := pickerView(t, f)
			if sameWorkspace {
				if len(rows) != 2 || w.deleteCancel != nil {
					t.Fatal("unknown running binding in the same workspace allowed deletion")
				}
				return
			}
			if len(rows) != 1 || len(rows[0]) != 2 {
				t.Fatal("unrelated unknown running binding blocked deletion confirmation")
			}
			clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
			result := awaitSessionDelete(t, w)
			if result.err != nil {
				t.Fatal(result.err)
			}
			w.sessionDeleteFinished(result)
			if _, err := os.Stat(filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), session.ID+".jsonl")); !os.IsNotExist(err) {
				t.Fatalf("unrelated unknown binding prevented native deletion: %v", err)
			}
			stored, err := w.b.db.Binding(legacy.Bot, legacy.Chat, legacy.Thread)
			requireStoreOK(t, err)
			if stored != legacy {
				t.Fatalf("native deletion changed unrelated running binding: %+v", stored)
			}
		})
	}
}

func TestSessionDeleteReservationBlocksResumeExportAndSecondDelete(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	trace := filepath.Join(t.TempDir(), "rpc.log")
	gate := filepath.Join(t.TempDir(), "allow-delete")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE_GATE", gate)
	w, f, command := setupWorkspaceWorker(t)
	w.b.slots = make(chan struct{}, 2)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	_, rows := pickerView(t, f)
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	waitFixtureRPCTrace(t, trace, "session_delete", session.ID)
	other := testWorker(t, &worker{b: w.b, key: target{chat: -10, thread: 22}, ctx: w.ctx, confirms: make(map[string]confirmation)})
	t.Cleanup(func() { other.teardownWorker(true); other.background.Wait() })
	if !w.b.sessionInUse(session.ID) || w.b.reserveDelete(other, session.ID) || w.b.reserveExport(other, session.ID) || other.claimSession(filepath.Join(w.binding.Workspace, "other.jsonl"), session.ID) {
		t.Fatal("native session became claimable while deletion was in progress")
	}
	if message := other.startInternal(true, session.ID, "", false, 0, false, 0); message == "" || other.client != nil {
		t.Fatal("delete reservation allowed another conversation to resume")
	}
	intents, err := w.b.db.PendingStarts(w.b.bot.ID)
	if err != nil || len(intents) != 0 {
		t.Fatalf("blocked resume persisted a startup intent: %+v, %v", intents, err)
	}
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	w.sessionDeleteFinished(result)
	if w.b.sessionInUse(session.ID) {
		t.Fatal("delete reservation survived completion")
	}
	w.resumeListed(finishResumeList(t, w))
}

func TestSessionDeleteFailureRetainsPinAndReleasesReservation(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "fail")
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	requireStoreOK(t, w.b.db.SetPinnedSession(w.b.bot.ID, w.key.chat, w.key.thread, w.binding.Workspace, session.ID, true))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	_, rows := pickerView(t, f)
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	before := w.b.bindingsEpoch.Load()
	result := awaitSessionDelete(t, w)
	if result.err == nil {
		t.Fatal("rejected native command was treated as deletion")
	}
	w.sessionDeleteFinished(result)
	if got := w.b.bindingsEpoch.Load(); got != before {
		t.Fatalf("failed native deletion invalidated picker snapshots: epoch %d, want %d", got, before)
	}
	pinned, err := w.b.db.PinnedSessions(w.b.bot.ID, w.key.chat, w.key.thread, w.binding.Workspace)
	requireStoreOK(t, err)
	if _, exists := pinned[pinnedSessionKey(session.ID)]; !exists || w.b.sessionInUse(session.ID) || w.deleteCancel != nil {
		t.Fatal("failed deletion cleared pin or leaked reservation")
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), session.ID+".jsonl")); err != nil {
		t.Fatal("failed deletion removed native file")
	}
}

func TestSessionDeleteMissingFileAfterFailedRPCInvalidatesOldPicker(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "deleted_bad_ack")
	w, f, command := setupWorkspaceWorker(t)
	w.b.slots = make(chan struct{}, 2)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	requireStoreOK(t, w.b.db.SetPinnedSession(w.b.bot.ID, w.key.chat, w.key.thread, w.binding.Workspace, session.ID, true))
	peerBinding := w.binding
	peerBinding.Thread = 22
	peerBinding.Running = false
	peerBinding.Session = ""
	peerBinding.SessionID = ""
	requireStoreOK(t, w.b.db.Save(peerBinding))
	peer := testWorker(t, &worker{b: w.b, key: target{chat: w.key.chat, thread: 22}, ctx: w.ctx, confirms: make(map[string]confirmation), binding: peerBinding, resumeResults: make(chan resumeListResult, 1)})
	t.Cleanup(func() { peer.teardownWorker(true); peer.background.Wait() })
	peer.requestResumeList(7)
	peer.resumeListed(finishResumeList(t, peer))
	_, peerRows := pickerView(t, f)
	oldButton := peerRows[0][0]["callback_data"].(string)
	oldMessageID := int64(f.messageCount())

	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	_, rows := pickerView(t, f)
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	result := awaitSessionDelete(t, w)
	if result.err == nil {
		t.Fatal("failed RPC acknowledgement was treated as confirmed deletion")
	}
	file := filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), session.ID+".jsonl")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("native session file was not removed: %v", err)
	}
	epoch := w.b.bindingsEpoch.Load()
	w.sessionDeleteFinished(result)
	if w.b.bindingsEpoch.Load() != epoch+1 || w.b.sessionInUse(session.ID) {
		t.Fatal("missing native file did not invalidate old menus and release reservation")
	}
	pinned, err := w.b.db.PinnedSessions(w.b.bot.ID, w.key.chat, w.key.thread, w.binding.Workspace)
	requireStoreOK(t, err)
	if _, exists := pinned[pinnedSessionKey(session.ID)]; !exists {
		t.Fatal("uncertain deletion was treated as confirmed pin cleanup")
	}
	marker := filepath.Join(t.TempDir(), "unexpected-rpc-start")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_START_MARKER", marker)
	peer.callback(&telegram.CallbackQuery{ID: "old-resume-after-failed-delete", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: oldMessageID}, Data: oldButton})
	intents, err := w.b.db.PendingStarts(w.b.bot.ID)
	if err != nil || len(intents) != 0 || peer.startIntent != nil || peer.client != nil {
		t.Fatalf("old picker resumed missing native session: %+v, %v", intents, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("old picker launched OMP after uncertain deletion: %v", err)
	}
}

func TestSessionDeleteUnverifiedNativeReportInvalidatesPickers(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	root := t.TempDir()
	bound := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 22, Workspace: root, Session: filepath.Join(root, "deleted.jsonl"), SessionID: "abcd0000-0000-4000-8000-000000000000", Generation: 1}
	requireStoreOK(t, w.b.db.Save(bound))
	reserved := w.b.reserveDelete(w, bound.SessionID)
	if !reserved {
		t.Fatal("could not reserve deletion")
	}
	w.deleteContext, w.deleteCancel = context.WithCancel(w.ctx)
	w.deleteRequest++
	epoch := w.b.bindingsEpoch.Load()
	w.sessionDeleteFinished(sessionDeleteResult{request: w.deleteRequest, epoch: epoch, sessionID: bound.SessionID,
		err: errors.Join(context.DeadlineExceeded, omp.ErrNativeDeletionReported)})
	requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeletionReportedButNotVerified))
	if w.b.bindingsEpoch.Load() != epoch+1 || w.b.sessionInUse(bound.SessionID) {
		t.Fatal("unverified native report did not invalidate pickers and release the deletion reservation")
	}
	saved, err := w.b.db.Binding(bound.Bot, bound.Chat, bound.Thread)
	if err != nil || saved != bound {
		t.Fatalf("unverified native report changed binding: %+v, %v", saved, err)
	}
}

func TestSessionDeleteWaitsForDatabaseBeforeProvingAbsence(t *testing.T) {
	for _, restoreAlias := range []bool{false, true} {
		name := "restore-primary"
		if restoreAlias {
			name = "restore-alias"
		}
		t.Run(name, func(t *testing.T) {
			w, _, _ := setupWorkspaceWorker(t)
			root := t.TempDir()
			primary := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 22, Workspace: root, Session: filepath.Join(root, "primary"), SessionID: "abcd0000-0000-4000-8000-000000000000", Generation: 1}
			alias := primary
			alias.Thread, alias.Session = 23, filepath.Join(root, "alias")
			for _, b := range []store.Binding{primary, alias} {
				requireStoreOK(t, w.b.db.Save(b))
				_, err := w.b.db.DB.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(?,?,?,?,?,?)", b.Bot, b.Chat, b.Thread, b.Workspace, b.Session, b.Generation)
				requireStoreOK(t, err)
			}
			reserved := w.b.reserveDelete(w, primary.SessionID)
			if !reserved {
				t.Fatal("could not reserve deletion")
			}
			w.deleteContext, w.deleteCancel = context.WithCancel(w.ctx)
			w.deleteRequest++
			result := sessionDeleteResult{request: w.deleteRequest, generation: -1, epoch: w.b.bindingsEpoch.Load(), sessionID: primary.SessionID, sessionFile: primary.Session, sessionAliases: []string{alias.Session}}
			conn, err := w.b.db.DB.Conn(context.Background())
			requireStoreOK(t, err)
			waitCount := w.b.db.DB.Stats().WaitCount
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.sessionDeleteFinished(result)
			}()
			defer func() {
				_ = conn.Close()
				<-done
			}()
			waitFor(t, func() bool { return w.b.db.DB.Stats().WaitCount > waitCount })
			restored := primary.Session
			if restoreAlias {
				restored = alias.Session
			}
			requireStoreOK(t, os.WriteFile(restored, []byte("restored"), 0600))
			requireStoreOK(t, conn.Close())
			<-done
			for _, b := range []store.Binding{primary, alias} {
				cleared := restoreAlias && b == primary
				saved, err := w.b.db.Binding(b.Bot, b.Chat, b.Thread)
				if cleared && !errors.Is(err, sql.ErrNoRows) || !cleared && (err != nil || saved != b) {
					t.Fatalf("cleanup of %q (want cleared %t): %+v, %v", b.Session, cleared, saved, err)
				}
				var history int
				requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", b.Bot, b.Session).Scan(&history))
				if (history == 0) != cleared {
					t.Fatalf("unexpected history for %q: %d", b.Session, history)
				}
			}
		})
	}
}

func TestSessionDeleteInvalidatesPickersWhenReferenceCleanupFails(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	peer := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 22, Workspace: w.binding.Workspace, Session: filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), session.ID+".jsonl"), SessionID: session.ID, Generation: 1}
	requireStoreOK(t, w.b.db.Save(peer))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	_, rows := pickerView(t, f)
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	_, err := w.b.db.DB.Exec("CREATE TRIGGER reject_reference_cleanup BEFORE DELETE ON bindings BEGIN SELECT RAISE(ABORT, 'blocked'); END")
	requireStoreOK(t, err)
	before := w.b.bindingsEpoch.Load()
	w.sessionDeleteFinished(result)
	if got, err := w.b.db.Binding(peer.Bot, peer.Chat, peer.Thread); err != nil || got != peer {
		t.Fatalf("cleanup failure did not retain the binding: %+v, %v", got, err)
	}
	if got := w.b.bindingsEpoch.Load(); got != before+1 {
		t.Fatalf("reference cleanup failure suppressed deletion invalidation: epoch %d, want %d", got, before+1)
	}
	if w.resumeCancel == nil {
		t.Fatal("owner picker was not refreshed after native deletion")
	}
	w.resumeListed(finishResumeList(t, w))
}

func TestSessionDeleteRechecksPathsAtSettlement(t *testing.T) {
	for _, scenario := range []string{"primary-reappeared", "primary-recreated-during-alias-probe", "unverifiable-alias"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
			root := t.TempDir()
			t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", root)
			w, f, command := setupWorkspaceWorker(t)
			command("/new test")
			session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
			base := session.ID + ".jsonl"
			primary := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 22, Workspace: session.CWD, Session: filepath.Join(root, base), SessionID: session.ID, Generation: 1}
			absentAlias, uncertainAlias := primary, primary
			absentAlias.Thread, uncertainAlias.Thread = 33, 44
			absentParent, uncertainParent := filepath.Join(t.TempDir(), "absent"), filepath.Join(t.TempDir(), "unverified")
			requireStoreOK(t, os.Symlink(root, absentParent))
			requireStoreOK(t, os.Symlink(root, uncertainParent))
			absentAlias.Session, uncertainAlias.Session = filepath.Join(absentParent, base), filepath.Join(uncertainParent, base)
			bindings := []store.Binding{primary, absentAlias, uncertainAlias}
			for _, binding := range bindings {
				requireStoreOK(t, w.b.db.Save(binding))
				_, err := w.b.db.DB.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(?,?,?,?,?,?)", binding.Bot, binding.Chat, binding.Thread, binding.Workspace, binding.Session, binding.Generation)
				requireStoreOK(t, err)
			}
			released := &worker{b: w.b, binding: primary}
			if !released.claimSessionAt(primary.Session, uncertainAlias.Session, primary.SessionID) {
				t.Fatal("could not claim the saved and reported paths")
			}
			command("/resume")
			w.resumeListed(finishResumeList(t, w))
			clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
			_, rows := pickerView(t, f)
			clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
			result := awaitSessionDelete(t, w)
			requireStoreOK(t, result.err)
			if _, err := os.Lstat(primary.Session); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("native delete did not remove the primary path: %v", err)
			}
			const replacement = "user data created after native deletion"
			wantNotice := w.tr(i18n.Msg.SessionDeletedButFailedClearReferences)
			replacementFile := primary.Session
			partial := scenario == "unverifiable-alias"
			if partial {
				requireStoreOK(t, os.Remove(uncertainParent))
				replacementFile = uncertainParent
				wantNotice = w.tr(i18n.Msg.SessionDeletedButAliasReferencesUnverified, 1)
			}
			recreateDuringProbe := scenario == "primary-recreated-during-alias-probe"
			if !recreateDuringProbe {
				requireStoreOK(t, os.WriteFile(replacementFile, []byte(replacement), 0600))
			}
			if partial {
				if _, err := os.Lstat(uncertainAlias.Session); !errors.Is(err, syscall.ENOTDIR) {
					t.Fatalf("fixture did not produce an unverifiable alias: %v", err)
				}
			}
			epoch := w.b.bindingsEpoch.Load()
			if recreateDuringProbe {
				w.sessionDeleteFinishedWithProbe(result, context.WithTimeout, func(path string, follow bool) error {
					err := statSessionDeletePath(path, follow)
					if path == absentAlias.Session && errors.Is(err, os.ErrNotExist) {
						if writeErr := os.WriteFile(primary.Session, []byte(replacement), 0600); writeErr != nil {
							return writeErr
						}
					}
					return err
				})
			} else {
				w.sessionDeleteFinished(result)
			}
			requireSessionDeleteNotice(t, w, wantNotice)
			if data, err := os.ReadFile(replacementFile); err != nil || string(data) != replacement {
				t.Fatalf("cleanup changed the replacement file: %q, %v", data, err)
			}
			for _, binding := range bindings {
				cleared := partial && binding != uncertainAlias
				saved, err := w.b.db.Binding(binding.Bot, binding.Chat, binding.Thread)
				if (cleared && !errors.Is(err, sql.ErrNoRows)) || (!cleared && (err != nil || saved != binding)) {
					t.Fatalf("unexpected binding after settlement (want cleared %t): %+v, %v", cleared, saved, err)
				}
				var history int
				requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", binding.Bot, binding.Session).Scan(&history))
				wantHistory := 1
				if cleared {
					wantHistory = 0
				}
				if history != wantHistory {
					t.Fatalf("history count = %d, want %d", history, wantHistory)
				}
			}
			competitor := &worker{b: w.b}
			if competitor.claimSession(uncertainAlias.Session, "deadbeef") || competitor.claimSession(primary.Session, "deadbeef") != partial {
				t.Fatal("claims were not retained exactly for paths left unsettled")
			}
			competitor.releaseSession()
			if busy, _ := w.b.sessionDeleteStatus(w, session.ID); busy || w.deleteCancel != nil || w.b.bindingsEpoch.Load() != epoch+1 || w.resumeCancel == nil {
				t.Fatal("settlement retained a delete reservation or did not invalidate and refresh pickers")
			}
			w.resumeListed(finishResumeList(t, w))
		})
	}
}

func prepareSessionDeleteSettlement(t *testing.T, w *worker, paths ...string) ([]store.Binding, sessionDeleteResult) {
	t.Helper()
	result := sessionDeleteResult{request: 1, generation: -1, epoch: w.b.bindingsEpoch.Load(), sessionID: "abcd0000-0000-4000-8000-000000000000", sessionFile: paths[0], sessionAliases: paths[1:]}
	var bindings []store.Binding
	w.b.sessionClaims = make(map[string]sessionClaim)
	for i, path := range paths {
		b := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: int64(i + 21), Workspace: filepath.Dir(path), Session: path, SessionID: result.sessionID, Generation: 1}
		requireStoreOK(t, w.b.db.Save(b))
		_, err := w.b.db.DB.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(?,?,?,?,?,?)", b.Bot, b.Chat, b.Thread, b.Workspace, path, b.Generation)
		requireStoreOK(t, err)
		w.b.sessionClaims[path] = sessionClaim{owner: &worker{b: w.b}, id: result.sessionID}
		bindings = append(bindings, b)
	}
	if !w.b.reserveDelete(w, result.sessionID) {
		t.Fatal("could not reserve deletion")
	}
	w.deleteContext, w.deleteCancel = context.WithCancel(w.ctx)
	w.deleteRequest = result.request
	return bindings, result
}

func requireSessionDeleteReferences(t *testing.T, w *worker, b store.Binding, cleared bool) {
	t.Helper()
	saved, err := w.b.db.Binding(b.Bot, b.Chat, b.Thread)
	if cleared && !errors.Is(err, sql.ErrNoRows) || !cleared && (err != nil || saved != b) {
		t.Errorf("binding at %q (want cleared %t): %+v, %v", b.Session, cleared, saved, err)
	}
	var history int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", b.Bot, b.Session).Scan(&history))
	w.b.sessionMu.Lock()
	_, claimed := w.b.sessionClaims[b.Session]
	w.b.sessionMu.Unlock()
	if cleared && history != 0 || !cleared && history != 1 || claimed == cleared {
		t.Errorf("history/claim at %q (want cleared %t): %d rows, claimed=%t", b.Session, cleared, history, claimed)
	}
}

func TestSessionDeleteRestoredAliasDuringPrimaryProbe(t *testing.T) {
	for _, blockSecondPrimary := range []bool{false, true} {
		name := "first-primary"
		if blockSecondPrimary {
			name = "after-old-second-alias-check"
		}
		t.Run(name, func(t *testing.T) {
			w, _, _ := setupWorkspaceWorker(t)
			root, aliasRoot := t.TempDir(), t.TempDir()
			primary, alias := filepath.Join(root, "session"), filepath.Join(aliasRoot, "session")
			bindings, result := prepareSessionDeleteSettlement(t, w, primary, alias)
			primaryBlocked := make(chan struct{})
			allowPrimary := make(chan struct{})
			finishPrimary := sync.OnceFunc(func() { close(allowPrimary) })
			done := make(chan struct{})
			go func() {
				defer close(done)
				var primaryProbes int
				w.sessionDeleteFinishedWithProbe(result, context.WithTimeout, func(path string, follow bool) error {
					if path == primary {
						primaryProbes++
						if primaryProbes == 1 && !blockSecondPrimary || primaryProbes == 2 && blockSecondPrimary {
							close(primaryBlocked)
							<-allowPrimary
						}
					}
					return statSessionDeletePath(path, follow)
				})
			}()
			defer func() { finishPrimary(); <-done }()
			var restored bool
			select {
			case <-primaryBlocked:
				// The old group-wide algorithm reached a second primary
				// probe *after* observing this alias absent twice. Restoring
				// the alias here must not let it reuse that earlier proof.
				requireStoreOK(t, os.WriteFile(alias, []byte("restored"), 0600))
				restored = true
				finishPrimary()
			case <-done:
				if !blockSecondPrimary {
					t.Fatal("settlement never checked the primary")
				}
				// With per-path proofs there is no second primary check.
			case <-time.After(5 * time.Second):
				t.Fatal("settlement neither reached the primary nor finished")
			}
			<-done
			requireSessionDeleteReferences(t, w, bindings[0], true)
			requireSessionDeleteReferences(t, w, bindings[1], !restored)
			if restored {
				requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeletedButAliasReferencesUnverified, 1))
			} else {
				requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeleted))
			}
		})
	}
}

func TestSessionDeleteSkipsAuxClaimSnapshotUnderContention(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	root := t.TempDir()
	primary, alias, aux := filepath.Join(root, "primary"), filepath.Join(root, "alias"), filepath.Join(root, "aux")
	bindings, result := prepareSessionDeleteSettlement(t, w, primary, alias)
	owner := &worker{b: w.b}
	w.b.sessionClaims[aux] = sessionClaim{owner: owner, id: result.sessionID, savedPath: primary}
	aliasStarted, primaryStarted, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	allowAlias, allowPrimary := make(chan struct{}), make(chan struct{})
	finishAlias, finishPrimary := sync.OnceFunc(func() { close(allowAlias) }), sync.OnceFunc(func() { close(allowPrimary) })
	auxProbed := make(chan struct{}, 1)
	go func() {
		defer close(done)
		var sawAlias, sawPrimary bool
		w.sessionDeleteFinishedWithProbe(result, context.WithTimeout, func(path string, follow bool) error {
			switch path {
			case alias:
				if !sawAlias {
					sawAlias = true
					close(aliasStarted)
					<-allowAlias
				}
			case primary:
				if !sawPrimary {
					sawPrimary = true
					close(primaryStarted)
					<-allowPrimary
				}
			case aux:
				select {
				case auxProbed <- struct{}{}:
				default:
				}
			}
			return statSessionDeletePath(path, follow)
		})
	}()
	defer func() { finishAlias(); finishPrimary(); <-done }()
	select {
	case <-aliasStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("settlement did not start its preliminary alias probe")
	}
	w.b.sessionMu.Lock()
	unlock := sync.OnceFunc(w.b.sessionMu.Unlock)
	defer unlock()
	finishAlias()
	select {
	case <-primaryStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("optional claim snapshot blocked access to the primary proof")
	}
	unlock()
	finishPrimary()
	<-done
	select {
	case <-auxProbed:
		t.Error("probed the auxiliary claim despite skipping its snapshot")
	default:
	}
	for _, b := range bindings {
		requireSessionDeleteReferences(t, w, b, true)
	}
	w.b.sessionMu.Lock()
	claim, present := w.b.sessionClaims[aux]
	w.b.sessionMu.Unlock()
	if !present || claim.owner != owner || claim.savedPath != "" {
		t.Fatalf("skipped auxiliary claim was not retained and detached: %+v", claim)
	}
	requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeleted))
}

func TestSessionDeleteDiscardsContendedPrimaryProof(t *testing.T) {
	for _, scenario := range []string{"primary-recreated", "alias-recreated", "primary-still-absent", "settlement-budget-expired"} {
		t.Run(scenario, func(t *testing.T) {
			w, _, _ := setupWorkspaceWorker(t)
			root := t.TempDir()
			primary, absentAlias, unverifiedAlias := filepath.Join(root, "primary"), filepath.Join(root, "absent"), filepath.Join(root, "unverified")
			bindings, result := prepareSessionDeleteSettlement(t, w, primary, absentAlias, unverifiedAlias)
			w.deleteCancel() // The confirmed delete still settles with fresh proof.
			otherBinding := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 30, Workspace: root, Session: filepath.Join(root, "other"), SessionID: "feedbeef", Generation: 1}
			requireStoreOK(t, w.b.db.Save(otherBinding))
			competitor := &worker{b: w.b, key: target{chat: otherBinding.Chat, thread: otherBinding.Thread}, binding: otherBinding}

			firstProbe := make(chan error, 1)
			retryStarted, settled := make(chan struct{}), make(chan struct{})
			returnFirst, returnRetry := make(chan struct{}), make(chan struct{})
			finishFirst := sync.OnceFunc(func() { close(returnFirst) })
			finishRetry := sync.OnceFunc(func() { close(returnRetry) })
			var expireSettlement context.CancelFunc
			go func() {
				defer close(settled)
				var primaryProbes int
				w.sessionDeleteFinishedWithProbe(result, func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(parent)
					if expireSettlement == nil {
						expireSettlement = cancel
					}
					return ctx, cancel
				}, func(path string, follow bool) error {
					switch path {
					case primary:
						primaryProbes++
						switch primaryProbes {
						case 1:
							err := statSessionDeletePath(path, follow)
							firstProbe <- err
							<-returnFirst
							return err
						case 2:
							close(retryStarted)
							<-returnRetry
						}
					case unverifiedAlias:
						return syscall.ENOTDIR
					}
					return statSessionDeletePath(path, follow)
				})
			}()
			defer func() {
				finishFirst()
				finishRetry()
				select {
				case <-settled:
				case <-time.After(5 * time.Second):
					t.Error("delete settlement did not finish")
				}
			}()
			select {
			case err := <-firstProbe:
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("first primary probe did not see absence: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("settlement did not reach the primary probe")
			}
			// beginSessionRestore takes sessionMu and then asks for the sole
			// connection while the deletion attempt holds it. That worker must
			// finish before any fresh proof starts, not be trapped behind a retry.
			waitCount := w.b.db.DB.Stats().WaitCount
			resumed := make(chan bool, 1)
			go func() { resumed <- competitor.beginSessionRestore(otherBinding.SessionID) }()
			waitFor(t, func() bool { return w.b.db.DB.Stats().WaitCount > waitCount })
			finishFirst()
			select {
			case ok := <-resumed:
				if !ok {
					t.Fatal("competing worker could not restore its unrelated session")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("retry kept the connection while another worker needed it")
			}
			select {
			case <-retryStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("settlement did not discard the contended proof and retry")
			}
			// The paused retry owns the only SQLite connection. Inspect just
			// the reservation here, not the database-backed session status.
			w.b.sessionMu.Lock()
			reserved := w.b.deleteMatchesLocked(result.sessionID)
			w.b.sessionMu.Unlock()
			if !reserved {
				t.Fatal("deletion reservation was lost during the retry")
			}
			const replacement = "recreated session data"
			switch scenario {
			case "primary-recreated":
				requireStoreOK(t, os.WriteFile(primary, []byte(replacement), 0600))
			case "alias-recreated":
				requireStoreOK(t, os.WriteFile(absentAlias, []byte(replacement), 0600))
			case "settlement-budget-expired":
				expireSettlement() // Expire the original settlement budget during the retry.
			}
			finishRetry()
			select {
			case <-settled:
			case <-time.After(5 * time.Second):
				t.Fatal("settlement did not finish after contention cleared")
			}

			if scenario == "primary-recreated" {
				if data, err := os.ReadFile(primary); err != nil || string(data) != replacement {
					t.Fatalf("cleanup changed the recreated session: %q, %v", data, err)
				}
			}
			fresh := scenario == "primary-still-absent" || scenario == "alias-recreated"
			for _, binding := range bindings {
				wantCleared := fresh && (binding.Session == primary || binding.Session == absentAlias && scenario != "alias-recreated")
				requireSessionDeleteReferences(t, w, binding, wantCleared)
			}
			wantNotice := w.tr(i18n.Msg.SessionDeletedButFailedClearReferences)
			if fresh {
				wantNotice = w.tr(i18n.Msg.SessionDeletedButAliasReferencesUnverified, 1)
				if scenario == "alias-recreated" {
					wantNotice = w.tr(i18n.Msg.SessionDeletedButAliasReferencesUnverified, 2)
				}
			}
			requireSessionDeleteNotice(t, w, wantNotice)
			if busy, _ := w.b.sessionDeleteStatus(w, result.sessionID); busy || w.deleteCancel != nil || w.b.bindingsEpoch.Load() != result.epoch+1 {
				t.Fatal("settlement leaked a reservation or incorrectly invalidated picker epochs")
			}
		})
	}
}

func TestSessionDeleteBlockedSettlementProbeKeepsReservationAndIgnoresLateResult(t *testing.T) {
	for _, outcome := range []string{"confirmed-alias-blocked", "confirmed-alias-retargeted", "confirmed-claim-blocked", "confirmed-primary-blocked", "missing"} {
		t.Run(outcome, func(t *testing.T) {
			w, _, _ := setupWorkspaceWorker(t)
			root := t.TempDir()
			missing := outcome == "missing"
			retargetAlias := outcome == "confirmed-alias-retargeted"
			aliasBlocked := outcome == "confirmed-alias-blocked" || retargetAlias
			claimBlocked := outcome == "confirmed-claim-blocked"
			optionalBlocked := aliasBlocked || claimBlocked
			primary := filepath.Join(root, "primary")
			absent, live, blocked, unprobed := filepath.Join(root, "absent"), filepath.Join(root, "live"), filepath.Join(root, "blocked"), filepath.Join(root, "unprobed")
			result := sessionDeleteResult{request: 1, generation: -1, epoch: w.b.bindingsEpoch.Load(), sessionID: "abcd0000-0000-4000-8000-000000000000", sessionFile: primary}
			switch {
			case missing:
				blocked = primary
				result.bindingDelete = &confirmation{}
				result.err = omp.ErrBoundSessionMissing
			case aliasBlocked:
				result.sessionAliases = []string{absent, live, blocked, unprobed}
			default:
				result.sessionAliases = []string{absent, live}
				if !claimBlocked {
					blocked = primary
				}
			}
			paths := append([]string{primary}, result.sessionAliases...)
			w.b.sessionClaims = make(map[string]sessionClaim, len(paths))
			for i, path := range paths {
				b := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: int64(i + 21), Workspace: root, Session: path, SessionID: result.sessionID, Generation: 1}
				requireStoreOK(t, w.b.db.Save(b))
				_, err := w.b.db.DB.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(?,?,?,?,?,?)", b.Bot, b.Chat, b.Thread, b.Workspace, b.Session, b.Generation)
				requireStoreOK(t, err)
				savedPath := primary // Auxiliary claims must survive if their aliases cannot be settled.
				if path == primary {
					savedPath = ""
				}
				w.b.sessionClaims[path] = sessionClaim{owner: &worker{b: w.b}, id: b.SessionID, savedPath: savedPath}
			}
			if claimBlocked {
				w.b.sessionClaims[blocked] = sessionClaim{owner: &worker{b: w.b}, id: result.sessionID, savedPath: primary}
			}
			if !w.b.reserveDelete(w, result.sessionID) {
				t.Fatal("could not reserve deletion")
			}
			ctx, cancel := context.WithCancel(w.ctx)
			defer cancel()
			w.deleteContext, w.deleteCancel, w.deleteRequest = ctx, cancel, result.request
			if !missing {
				cancel() // The confirmed result must still settle what can be verified.
			}
			type probeState struct{ lockFree, reserved bool }
			started := make(chan probeState, 1)
			release, finished, settled := make(chan struct{}), make(chan struct{}), make(chan struct{})
			releaseProbe := sync.OnceFunc(func() { close(release) })
			defer releaseProbe()
			unexpectedProbe := make(chan string, 1)
			expireBudget := make(chan context.CancelFunc, 3)
			go func() {
				defer close(settled)
				w.sessionDeleteFinishedWithProbe(result, func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
					ctx, cancelBudget := context.WithCancel(parent)
					expireBudget <- cancelBudget
					return ctx, cancelBudget
				}, func(path string, follow bool) error {
					switch path {
					case blocked:
						state := probeState{lockFree: w.b.sessionMu.TryLock()}
						if state.lockFree {
							state.reserved = w.b.deleteMatchesLocked(result.sessionID)
							w.b.sessionMu.Unlock()
						}
						started <- state
						<-release
						defer close(finished)
					case absent:
						return statSessionDeletePath(path, follow)
					case live:
						return nil
					case unprobed:
						if aliasBlocked {
							unexpectedProbe <- path
						}
					}
					return os.ErrNotExist
				})
			}()
			select {
			case state := <-started:
				if !state.lockFree || !state.reserved {
					t.Errorf("blocked probe: sessionMu free=%t, reservation held=%t", state.lockFree, state.reserved)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("settlement did not reach the blocked probe")
			}
			if retargetAlias {
				requireStoreOK(t, os.WriteFile(absent, []byte("restored while another alias was blocked"), 0600))
			}
			if missing {
				cancel()
			} else {
				cancelSettlement, cancelAliases := <-expireBudget, <-expireBudget
				if claimBlocked {
					select {
					case cancelOptional := <-expireBudget:
						cancelOptional() // Claim-only proofs run after durable reference cleanup.
					case <-time.After(5 * time.Second):
						t.Fatal("claim proof did not use the optional final budget")
					}
				} else if optionalBlocked {
					cancelAliases() // The remaining budget still covers the primary.
				} else {
					cancelSettlement()
				}
			}
			select {
			case <-settled:
			case <-time.After(5 * time.Second):
				t.Fatal("settlement did not finish while an absence probe was blocked")
			}
			checkReferences := func() {
				t.Helper()
				for i, path := range paths {
					wantCleared := optionalBlocked && (path == primary || path == absent && !retargetAlias)
					saved, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, int64(i+21))
					if wantCleared && !errors.Is(err, sql.ErrNoRows) || !wantCleared && (err != nil || saved.Session != path) {
						t.Errorf("unexpected binding for %q (want cleared %t): %+v, %v", path, wantCleared, saved, err)
					}
					var history int
					requireStoreOK(t, w.b.db.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", w.b.bot.ID, path).Scan(&history))
					competitor := &worker{b: w.b}
					claimed := competitor.claimSession(path, "deadbeef")
					competitor.releaseSession()
					if history != 0 && wantCleared || history != 1 && !wantCleared || claimed != wantCleared {
						t.Errorf("unexpected history/claim for %q (want cleared %t): %d rows, claimable=%t", path, wantCleared, history, claimed)
					}
				}
				if claimBlocked {
					w.b.sessionMu.Lock()
					claim, retained := w.b.sessionClaims[blocked]
					w.b.sessionMu.Unlock()
					if !retained || claim.savedPath != "" {
						t.Error("blocked claim-only alias was not retained and detached")
					}
				}
			}
			checkReferences()
			switch {
			case retargetAlias:
				requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeletedButAliasReferencesUnverified, 3))
			case aliasBlocked:
				requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeletedButAliasReferencesUnverified, 2))
			case claimBlocked:
				requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeleted))
			case !missing:
				requireSessionDeleteNotice(t, w, w.tr(i18n.Msg.SessionDeletedButFailedClearReferences))
			}
			wantEpoch := result.epoch
			if !missing {
				wantEpoch++
			}
			if busy, _ := w.b.sessionDeleteStatus(w, result.sessionID); busy || w.b.bindingsEpoch.Load() != wantEpoch {
				t.Fatal("settlement leaked a reservation or incorrectly invalidated picker epochs")
			}
			releaseProbe()
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("released absence probe did not finish")
			}
			select {
			case path := <-unexpectedProbe:
				t.Fatalf("attempted to probe %q after the budget expired", path)
			default:
			}
			checkReferences()
		})
	}
}

func TestSessionDeleteInvalidatesOtherConversationPickersAndPendingLists(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	trace := filepath.Join(t.TempDir(), "rpc.log")
	gate := filepath.Join(t.TempDir(), "allow-delete")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE_GATE", gate)
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	other := func(thread int64) *worker {
		binding := w.binding
		binding.Thread = thread
		binding.Running = false
		binding.Session = ""
		binding.SessionID = ""
		requireStoreOK(t, w.b.db.Save(binding))
		peer := testWorker(t, &worker{b: w.b, key: target{chat: w.key.chat, thread: thread}, ctx: w.ctx, confirms: make(map[string]confirmation), binding: binding, resumeResults: make(chan resumeListResult, 1)})
		t.Cleanup(func() { peer.teardownWorker(true); peer.background.Wait() })
		return peer
	}
	stale := other(22)
	listing := other(33)
	stale.requestResumeList(7)
	stale.resumeListed(finishResumeList(t, stale))
	_, staleRows := pickerView(t, f)
	stalePin := staleRows[0][1]["callback_data"].(string)
	staleMessageID := int64(f.messageCount())
	listing.requestResumeList(7)
	pending := finishResumeList(t, listing)
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	_, rows := pickerView(t, f)
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	waitFixtureRPCTrace(t, trace, "session_delete", session.ID)
	before := w.b.bindingsEpoch.Load()
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	w.sessionDeleteFinished(result)
	if w.b.bindingsEpoch.Load() != before+1 {
		t.Fatal("successful native delete did not invalidate global picker snapshots")
	}
	count := f.messageCount()
	listing.resumeListed(pending)
	if len(listing.confirms) != 0 || f.messageCount() != count {
		t.Fatal("pre-deletion native list published a picker in another conversation")
	}
	stale.callback(&telegram.CallbackQuery{ID: "stale-pin", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: staleMessageID}, Data: stalePin})
	pinned, err := w.b.db.PinnedSessions(w.b.bot.ID, stale.key.chat, stale.key.thread, w.binding.Workspace)
	requireStoreOK(t, err)
	if _, exists := pinned[pinnedSessionKey(session.ID)]; exists {
		t.Fatal("pre-deletion picker re-pinned a deleted session in another conversation")
	}
	w.resumeListed(finishResumeList(t, w))
}

func TestSessionDeleteFencesResumeAfterPickerCallbackPassedEpochCheck(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	trace := filepath.Join(t.TempDir(), "rpc.log")
	deleteGate := filepath.Join(t.TempDir(), "allow-delete")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE_GATE", deleteGate)
	w, f, command := setupWorkspaceWorker(t)
	w.b.slots = make(chan struct{}, 2)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	binding := w.binding
	binding.Thread = 22
	binding.Running = false
	binding.Session = ""
	binding.SessionID = ""
	requireStoreOK(t, w.b.db.Save(binding))
	peer := testWorker(t, &worker{b: w.b, key: target{chat: w.key.chat, thread: 22}, ctx: w.ctx, confirms: make(map[string]confirmation), binding: binding, resumeResults: make(chan resumeListResult, 1)})
	t.Cleanup(func() { peer.teardownWorker(true); peer.background.Wait() })
	peer.requestResumeList(7)
	peer.resumeListed(finishResumeList(t, peer))
	_, peerRows := pickerView(t, f)
	oldButton := peerRows[0][0]["callback_data"].(string)
	oldMessageID := int64(f.messageCount())

	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	_, rows := pickerView(t, f)
	clickSessionButton(w, f, 7, rows[0][0]["callback_data"].(string))
	waitFixtureRPCTrace(t, trace, "session_delete", session.ID)

	pickerGate := make(chan struct{})
	defer func() {
		select {
		case <-pickerGate:
		default:
			close(pickerGate)
		}
	}()
	pickerEntered := make(chan struct{})
	var enteredOnce sync.Once
	http.DefaultTransport = logTestTransport(func(r *http.Request) (*http.Response, error) {
		if filepath.Base(r.URL.Path) == "editMessageText" {
			enteredOnce.Do(func() { close(pickerEntered) })
			select {
			case <-pickerGate:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return f.RoundTrip(r)
	})
	callbackDone := make(chan struct{})
	go func() {
		defer close(callbackDone)
		peer.callback(&telegram.CallbackQuery{ID: "stale-resume", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: oldMessageID}, Data: oldButton})
	}()
	select {
	case <-pickerEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("picker callback did not reach its decision edit")
	}
	if err := os.WriteFile(deleteGate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	w.sessionDeleteFinished(result)
	marker := filepath.Join(t.TempDir(), "unexpected-rpc-start")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_START_MARKER", marker)
	close(pickerGate)
	select {
	case <-callbackDone:
	case <-time.After(8 * time.Second):
		t.Fatal("stale picker callback did not complete")
	}
	intents, err := w.b.db.PendingStarts(w.b.bot.ID)
	if err != nil || len(intents) != 0 || peer.startIntent != nil {
		t.Fatalf("deleted session was prepared for resume: %+v, %v", intents, err)
	}
	if peer.client != nil || peer.runtime == runtimeStarting {
		t.Fatal("stale picker started a runtime")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("stale picker spawned OMP: %v", err)
	}
}

func TestSessionDeletePendingStartPreventsExecution(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	session := setResumeFixtures(t, w.binding.Workspace, 1)[0]
	previous := store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: 22}
	intent := store.StartIntent{Bot: previous.Bot, Chat: previous.Chat, Thread: previous.Thread, Kind: "resume", Workspace: w.binding.Workspace, Session: session.ID, Generation: 1}
	requireStoreOK(t, w.b.db.PrepareStart(previous, intent))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	clickSessionButton(w, f, 7, deletePickerButton(t, f, 0)["callback_data"].(string))
	for _, c := range w.confirms {
		if c.action == "session_delete" {
			t.Fatal("pending resume intent allowed a deletion confirmation")
		}
	}
	if w.deleteCancel != nil {
		t.Fatal("delete started against a pending resume intent")
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), session.ID+".jsonl")); err != nil {
		t.Fatalf("native file changed during pending resume: %v", err)
	}
}

func TestSessionDeleteContentPageKeepsGlobalIdentity(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	w, f, command := setupWorkspaceWorker(t)
	command("/new test")
	sessions := setResumeFixtures(t, w.binding.Workspace, 3)
	for i := range sessions {
		sessions[i].Title = strings.Repeat("标题😀", 80)
	}
	listing, err := json.Marshal(sessions)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS", string(listing))
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	click := func(data string) {
		t.Helper()
		token, _, _ := strings.Cut(data, ":")
		c, ok := w.confirms[token]
		if !ok {
			t.Fatalf("session callback has no active confirmation: %q", data)
		}
		w.callback(&telegram.CallbackQuery{ID: "content-page-delete", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: c.messageID}, Data: data})
	}
	_, rows := pickerView(t, f)
	requirePickerFooter(t, rows, "Next", "Cancel")
	click(rows[len(rows)-1][0]["callback_data"].(string))
	_, rows = pickerView(t, f)
	if rows[0][0]["text"] != "2" || rows[0][2]["text"] != "Delete 2" {
		t.Fatalf("content page delete lost its global session number: %v", rows)
	}
	click(deletePickerButton(t, f, 0)["callback_data"].(string))
	text, rows := pickerView(t, f)
	if !strings.Contains(text, sessions[1].ID) || strings.Contains(text, sessions[0].ID) || strings.Contains(text, sessions[2].ID) {
		t.Fatalf("second-page delete confirmed a different native session: %q", text)
	}
	confirmationToken, _, _ := strings.Cut(rows[0][0]["callback_data"].(string), ":")
	deletion := w.confirms[confirmationToken]
	if deletion.action != "session_delete" || len(deletion.sessions) != 1 || deletion.sessions[0].ID != sessions[1].ID {
		t.Fatalf("second-page action did not enter native deletion confirmation: %+v", deletion)
	}
	click(rows[0][0]["callback_data"].(string))
	result := awaitSessionDelete(t, w)
	if result.err != nil {
		t.Fatal(result.err)
	}
	w.sessionDeleteFinished(result)
	w.resumeListed(finishResumeList(t, w))
	for i, session := range sessions {
		_, err := os.Stat(filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), session.ID+".jsonl"))
		if i == 1 && !os.IsNotExist(err) || i != 1 && err != nil {
			t.Fatalf("numbered delete changed the wrong native file %s: %v", session.ID, err)
		}
	}
}
