package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

func openTestStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func requireStoreOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func requireNoActivityTable(t *testing.T, s *Store) {
	t.Helper()
	var count int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='activity_messages'").Scan(&count))
	if count != 0 {
		t.Fatalf("activity_messages tables = %d, want 0", count)
	}
}

func restoreSchema29(t *testing.T, s *Store) {
	t.Helper()
	_, err := s.DB.Exec(`DROP TABLE session_model_roles; PRAGMA user_version=29;`)
	requireStoreOK(t, err)
}

func restoreProgressSchema24(t *testing.T, s *Store) {
	t.Helper()
	restoreSchema29(t, s)
	_, err := s.DB.Exec(`ALTER TABLE inbox DROP COLUMN task_submission;
DROP TABLE omp_topic_args_selection;
ALTER TABLE bindings DROP COLUMN auto_session_name_pending;
ALTER TABLE topic_names DROP COLUMN explicit;
ALTER TABLE progress_messages DROP COLUMN retired;
ALTER TABLE progress_messages DROP COLUMN first_outbox_id;
ALTER TABLE progress_messages DROP COLUMN last_outbox_id;`)
	requireStoreOK(t, err)
}

func restoreLegacyProgressSchema(t *testing.T, s *Store) {
	t.Helper()
	restoreSchema29(t, s)
	_, err := s.DB.Exec(`ALTER TABLE inbox DROP COLUMN task_submission;
DROP TABLE omp_topic_args_selection;
ALTER TABLE bindings DROP COLUMN auto_session_name_pending;
ALTER TABLE topic_names DROP COLUMN explicit;
ALTER TABLE inbox ADD COLUMN progress_message_id INTEGER NOT NULL DEFAULT 0;
UPDATE inbox SET progress_message_id=COALESCE((SELECT MAX(message_id) FROM progress_messages WHERE inbox_id=inbox.id),0);
DROP TABLE progress_messages;
DROP INDEX idx_outbox_assistant_header;
DROP INDEX IF EXISTS idx_outbox_final_actions;
ALTER TABLE outbox DROP COLUMN header;
ALTER TABLE outbox DROP COLUMN message_id;
ALTER TABLE outbox DROP COLUMN header_pending;
ALTER TABLE outbox DROP COLUMN header_editable;`)
	requireStoreOK(t, err)
}

func TestBindingModelRoleUpgradeAndReplacement(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	b := Binding{Bot: 1, Chat: -2, Thread: 3, Generation: 1, Running: true, Workspace: "/work", Session: "/sessions/a.jsonl", SessionID: "a"}
	requireStoreOK(t, s.Save(b))
	restoreSchema29(t, s)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	check := func(binding Binding, want ModelRoleSelection) {
		t.Helper()
		got, err := s.ModelRole(binding)
		requireStoreOK(t, err)
		if got != want {
			t.Fatalf("saved role = %+v, want %+v", got, want)
		}
	}
	empty := ModelRoleSelection{}
	selected := ModelRoleSelection{Role: "default", Provider: "fixture", ModelID: "deep"}
	check(b, empty)
	requireStoreOK(t, s.SetModelRole(b, selected))
	peer := b
	peer.Thread++
	requireStoreOK(t, s.Save(peer))
	check(peer, selected)
	otherBot := b
	otherBot.Bot++
	check(otherBot, empty)
	next := b
	next.Generation++
	requireStoreOK(t, s.Save(next))
	check(next, selected)
	err := s.SetModelRole(b, empty)
	if !errors.Is(err, ErrStaleBinding) {
		t.Fatalf("stale clear: %v", err)
	}
	check(next, selected)
	other := next
	other.Session = "/other/a.jsonl"
	requireStoreOK(t, s.Save(other))
	check(other, empty)
	err = s.SetModelRole(next, empty)
	if !errors.Is(err, ErrStaleBinding) {
		t.Fatalf("old path changed the new selection: %v", err)
	}
	manual := ModelRoleSelection{Role: "slow", Provider: "fixture", ModelID: "deep"}
	requireStoreOK(t, s.SetModelRole(other, manual))
	requireStoreOK(t, s.Save(next))
	check(next, selected)
	check(other, manual)
	otherID := next
	otherID.SessionID = "another"
	check(otherID, empty)
	requireStoreOK(t, s.SetModelRole(next, empty))
	check(peer, empty)
	check(other, manual)
}

func TestSessionRoleCleanupAfterBindingRemoval(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	b := Binding{Bot: 1, Chat: -2, Thread: 3, Generation: 1, Running: true, Workspace: "/w", Session: "/a.jsonl", SessionID: "abc"}
	selected := ModelRoleSelection{Role: "default", Provider: "fixture", ModelID: "deep"}
	other := b
	other.Session = "/copy/a.jsonl"
	for _, binding := range []Binding{b, other} {
		requireStoreOK(t, s.Save(binding))
		requireStoreOK(t, s.SetModelRole(binding, selected))
		requireStoreOK(t, s.SetRunning(binding, false))
		removed, err := s.DeleteClosedBinding(binding.Bot, binding.Chat, binding.Thread, binding.Generation)
		requireStoreOK(t, err)
		if !removed {
			t.Fatal("closed binding was not removed")
		}
	}
	paths, err := s.SessionReferencePaths(t.Context(), b.Bot, "ABC", b.Session)
	requireStoreOK(t, err)
	if !slices.Contains(paths, b.Session) || !slices.Contains(paths, other.Session) {
		t.Fatal("role-only paths not considered for verified deletion")
	}
	_, err = s.DeleteSessionReferences(b.Bot, "ABC", []string{b.Session})
	requireStoreOK(t, err)
	deleted, err := s.ModelRole(b)
	requireStoreOK(t, err)
	preserved, err := s.ModelRole(other)
	requireStoreOK(t, err)
	if deleted != (ModelRoleSelection{}) || preserved != selected {
		t.Fatalf("session cleanup crossed file boundaries: deleted=%+v preserved=%+v", deleted, preserved)
	}
}

func TestSchemaVersionSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	var version int
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	if version != schemaVersion {
		t.Fatalf("new database version = %d, want %d", version, schemaVersion)
	}
	var selectionTableCount int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='omp_args_selection'").Scan(&selectionTableCount))
	if selectionTableCount != 1 {
		t.Fatalf("fresh database args selection table count = %d, want 1", selectionTableCount)
	}
	requireNoActivityTable(t, s)
	var legacyColumns, progressTables int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM pragma_table_info('inbox') WHERE name='progress_message_id'").Scan(&legacyColumns))
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='progress_messages'").Scan(&progressTables))
	if legacyColumns != 0 || progressTables != 1 {
		t.Fatalf("progress schema = legacy columns %d, tables %d, want 0/1", legacyColumns, progressTables)
	}
	var indexCount int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name='idx_outbox_inbox_state'").Scan(&indexCount))
	if indexCount != 1 {
		t.Fatalf("new database progress association index count = %d, want 1", indexCount)
	}
	var favoriteTableCount int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='session_favorites'").Scan(&favoriteTableCount))
	if favoriteTableCount != 1 {
		t.Fatalf("session favorites table count = %d, want 1", favoriteTableCount)
	}
	requireStoreOK(t, s.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	requireNoActivityTable(t, s)
	pending, err := s.Pending(256)
	requireStoreOK(t, err)
	if len(pending) != 1 || pending[0].ID != 10 {
		t.Fatal("reopening the current schema lost existing input")
	}
}

func TestTopicArgsSelectionMigratesAndInheritsOnlyMissingChoices(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	restoreSchema29(t, s)
	_, err := s.DB.Exec("ALTER TABLE inbox DROP COLUMN task_submission; DROP TABLE omp_topic_args_selection; PRAGMA user_version=27")
	requireStoreOK(t, err)
	requireStoreOK(t, s.SetOMPArgsSelection(2, "original", 3))
	insertBinding := func(thread int64) {
		t.Helper()
		_, err := s.DB.Exec("INSERT INTO bindings(bot,chat,thread,workspace,session,generation) VALUES(99,-10,?,'/workspace','/session',1)", thread)
		requireStoreOK(t, err)
	}
	insertBinding(11)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	global, rows, err := s.LoadArgsSelections(99, "original", 3, true)
	requireStoreOK(t, err)
	if want := []TopicArgsSelection{{Chat: -10, Thread: 11, Index: 2}}; !slices.Equal(rows, want) {
		t.Fatalf("first opt-in: selections = %+v, want %+v", rows, want)
	}
	requireStoreOK(t, s.SetTopicAndGlobalArgsSelection(99, -10, 12, 3, "original"))
	_, err = s.DB.Exec(`CREATE TRIGGER reject_global_preset BEFORE INSERT ON omp_args_selection BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
	requireStoreOK(t, err)
	if err := s.SetTopicAndGlobalArgsSelection(99, -10, 12, 1, "original"); err == nil {
		t.Fatal("failed global update unexpectedly saved the topic selection")
	}
	_, err = s.DB.Exec("DROP TRIGGER reject_global_preset")
	requireStoreOK(t, err)
	insertBinding(13)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	global, rows, err = s.LoadArgsSelections(99, "original", 3, true)
	requireStoreOK(t, err)
	if global != 3 || len(rows) != 3 {
		t.Fatalf("restart: global=%d selections=%+v, want global=3 and three choices", global, rows)
	}
	for _, want := range []TopicArgsSelection{{Chat: -10, Thread: 11, Index: 2}, {Chat: -10, Thread: 12, Index: 3}, {Chat: -10, Thread: 13, Index: 3}} {
		if !slices.Contains(rows, want) {
			t.Fatalf("restart: missing %+v in %+v", want, rows)
		}
	}
	global, rows, err = s.LoadArgsSelections(99, "changed", 3, true)
	requireStoreOK(t, err)
	first := TopicArgsSelection{Chat: -10, Thread: 11, Index: 1}
	second := TopicArgsSelection{Chat: -10, Thread: 13, Index: 1}
	if global != 1 || len(rows) != 2 || !slices.Contains(rows, first) || !slices.Contains(rows, second) {
		t.Fatalf("changed presets: global=%d selections=%+v, want preset 1 for both bindings", global, rows)
	}
}

func TestTopicArgsSelectionMigrationRejectsConflictingTable(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	restoreSchema29(t, s)
	const conflictingTable = "CREATE TABLE omp_topic_args_selection(bot INTEGER,chat INTEGER,thread INTEGER,preset_index INTEGER)"
	_, err := s.DB.Exec("ALTER TABLE inbox DROP COLUMN task_submission; DROP TABLE omp_topic_args_selection; " + conflictingTable + `;
INSERT INTO omp_topic_args_selection VALUES(99,-10,22,2);
PRAGMA user_version=27;`)
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	if migrated, err := Open(dir); err == nil {
		migrated.Close()
		t.Fatal("v27 migration accepted an incompatible topic preset table")
	}
	path := url.URL{Scheme: "file", Path: filepath.Join(dir, "omp-telegram.db"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", path.String())
	requireStoreOK(t, err)
	defer db.Close()
	var version, preset int
	var schema string
	requireStoreOK(t, db.QueryRow("PRAGMA user_version").Scan(&version))
	requireStoreOK(t, db.QueryRow("SELECT sql FROM sqlite_schema WHERE name='omp_topic_args_selection'").Scan(&schema))
	requireStoreOK(t, db.QueryRow("SELECT preset_index FROM omp_topic_args_selection WHERE bot=99 AND chat=-10 AND thread=22").Scan(&preset))
	if version != 27 || schema != conflictingTable || preset != 2 {
		t.Fatalf("rejected migration changed the database: version=%d table=%q preset=%d", version, schema, preset)
	}
}

func TestLoadArgsSelectionsGlobalModePrunesInvalidTopicRows(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	_, err := s.DB.Exec(`INSERT INTO omp_topic_args_selection(bot,chat,thread,preset_index,args_fingerprint) VALUES
(99,-10,11,2,'current'),(99,-10,12,3,'current'),(99,-10,13,'malformed','current'),(99,-10,14,1,'stale'),(100,-10,11,1,'stale')`)
	requireStoreOK(t, err)
	_, selections, err := s.LoadArgsSelections(99, "current", 2, false)
	requireStoreOK(t, err)
	if len(selections) != 0 {
		t.Fatalf("global mode loaded topic choices: %+v", selections)
	}
	var total, retained int
	requireStoreOK(t, s.DB.QueryRow(`SELECT COUNT(*), COUNT(CASE
WHEN (bot=99 AND chat=-10 AND thread=11 AND preset_index=2 AND args_fingerprint='current')
OR (bot=100 AND chat=-10 AND thread=11 AND preset_index=1 AND args_fingerprint='stale') THEN 1 END)
FROM omp_topic_args_selection`).Scan(&total, &retained))
	if total != 2 || retained != 2 {
		t.Fatalf("topic rows after pruning: total=%d retained=%d, want only the valid choice and the other bot's choice", total, retained)
	}
}

func TestLoadArgsSelectionsRollsBackOnTopicSeedFailure(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.Save(Binding{Bot: 99, Chat: -10, Thread: 11, Workspace: "/workspace", Session: "/session", Generation: 1}))
	requireStoreOK(t, s.SetTopicAndGlobalArgsSelection(99, -10, 11, 2, "original"))
	_, err := s.DB.Exec(`CREATE TRIGGER reject_topic_seed BEFORE INSERT ON omp_topic_args_selection BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
	requireStoreOK(t, err)
	if _, _, err := s.LoadArgsSelections(99, "changed", 2, true); err == nil {
		t.Fatal("topic seed unexpectedly succeeded")
	}
	var global, topic int
	var globalFingerprint, topicFingerprint string
	requireStoreOK(t, s.DB.QueryRow("SELECT preset_index,args_fingerprint FROM omp_args_selection").Scan(&global, &globalFingerprint))
	requireStoreOK(t, s.DB.QueryRow("SELECT preset_index,args_fingerprint FROM omp_topic_args_selection WHERE bot=99 AND chat=-10 AND thread=11").Scan(&topic, &topicFingerprint))
	if global != 2 || topic != 2 || globalFingerprint != "original" || topicFingerprint != "original" {
		t.Fatalf("failed seed changed selections: global=(%d,%q) topic=(%d,%q)", global, globalFingerprint, topic, topicFingerprint)
	}
}

func TestOMPArgsSelectionPersistenceAndReset(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	var columns []string
	rows, err := s.DB.Query("PRAGMA table_info(omp_args_selection)")
	requireStoreOK(t, err)
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		requireStoreOK(t, rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey))
		columns = append(columns, name)
	}
	requireStoreOK(t, rows.Err())
	requireStoreOK(t, rows.Close())
	if len(columns) != 2 || columns[0] != "preset_index" || columns[1] != "args_fingerprint" {
		t.Fatalf("args selection columns = %v, want only preset_index and args_fingerprint", columns)
	}

	index, _, err := s.LoadArgsSelections(99, "fingerprint-a", 3, false)
	requireStoreOK(t, err)
	if index != 1 {
		t.Fatalf("initial preset index = %d, want 1", index)
	}
	if _, err := s.DB.Exec("INSERT INTO omp_args_selection(preset_index,args_fingerprint) VALUES(3,'unexpected')"); err == nil {
		t.Fatal("args selection table accepted a second row")
	}
	requireStoreOK(t, s.SetOMPArgsSelection(2, "fingerprint-a", 3))
	index, _, err = s.LoadArgsSelections(99, "fingerprint-a", 3, false)
	requireStoreOK(t, err)
	if index != 2 {
		t.Fatalf("retained preset index = %d, want 2", index)
	}
	index, _, err = s.LoadArgsSelections(99, "fingerprint-b", 3, false)
	requireStoreOK(t, err)
	if index != 1 {
		t.Fatalf("changed fingerprint preset index = %d, want 1", index)
	}
	_, err = s.DB.Exec("UPDATE omp_args_selection SET preset_index=4")
	requireStoreOK(t, err)
	index, _, err = s.LoadArgsSelections(99, "fingerprint-b", 3, false)
	requireStoreOK(t, err)
	if index != 1 {
		t.Fatalf("out-of-range preset index = %d, want reset to 1", index)
	}
	_, err = s.DB.Exec("UPDATE omp_args_selection SET preset_index='malformed'")
	requireStoreOK(t, err)
	index, _, err = s.LoadArgsSelections(99, "fingerprint-b", 3, false)
	requireStoreOK(t, err)
	if index != 1 {
		t.Fatalf("malformed preset index = %d, want reset to 1", index)
	}
	var storedIndex int
	var storedFingerprint string
	requireStoreOK(t, s.DB.QueryRow("SELECT preset_index,args_fingerprint FROM omp_args_selection").Scan(&storedIndex, &storedFingerprint))
	if storedIndex != 1 || storedFingerprint != "fingerprint-b" {
		t.Fatalf("reset selection = (%d, %q), want (1, fingerprint-b)", storedIndex, storedFingerprint)
	}
	if _, _, err := s.LoadArgsSelections(99, "", 3, false); err == nil {
		t.Fatal("empty fingerprint was accepted")
	}
	if _, _, err := s.LoadArgsSelections(99, "fingerprint-b", 0, false); err == nil {
		t.Fatal("zero preset count was accepted")
	}
	if err := s.SetOMPArgsSelection(1, "", 3); err == nil {
		t.Fatal("empty Set fingerprint was accepted")
	}
	if err := s.SetOMPArgsSelection(1, "fingerprint-b", 0); err == nil {
		t.Fatal("zero Set preset count was accepted")
	}
	if err := s.SetOMPArgsSelection(0, "fingerprint-b", 3); err == nil {
		t.Fatal("zero preset index was accepted")
	}
	if err := s.SetOMPArgsSelection(4, "fingerprint-b", 3); err == nil {
		t.Fatal("out-of-range preset index was accepted")
	}
}

func TestVersionSixteenMigratesOMPArgsSelection(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	restoreLegacyProgressSchema(t, s)
	_, err := s.DB.Exec("DROP TABLE topic_name_reservations; DROP TABLE topic_names; DROP TABLE interface_language; DROP TABLE migrations; DROP TABLE omp_args_selection; PRAGMA user_version=16")
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	var version, tableCount int
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='omp_args_selection'").Scan(&tableCount))
	if version != schemaVersion || tableCount != 1 {
		t.Fatalf("v16 migration version/table count = %d/%d, want %d/1", version, tableCount, schemaVersion)
	}
	index, _, err := s.LoadArgsSelections(99, "migration-fingerprint", 2, false)
	requireStoreOK(t, err)
	if index != 1 {
		t.Fatalf("migrated preset index = %d, want 1", index)
	}
}

func TestVersionSeventeenDropsWorkspaceTrackingTables(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	restoreLegacyProgressSchema(t, s)
	_, err := s.DB.Exec(`CREATE TABLE workspace_users(root TEXT,bot INTEGER,chat INTEGER,thread INTEGER,session TEXT);
CREATE TABLE workspace_leases(root TEXT,bot INTEGER,chat INTEGER,thread INTEGER,session TEXT);
INSERT INTO workspace_users VALUES('/root',1,2,3,'session');
INSERT INTO workspace_leases VALUES('/root',1,2,3,'session');
DROP TABLE migrations;
DROP TABLE interface_language;
DROP TABLE topic_name_reservations;
DROP TABLE topic_names;
PRAGMA user_version=17;`)
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	var version int
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	if version != schemaVersion {
		t.Fatalf("v17 migration version = %d, want %d", version, schemaVersion)
	}
	for _, table := range []string{"workspace_users", "workspace_leases"} {
		var count int
		requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name=?", table).Scan(&count))
		if count != 0 {
			t.Fatalf("legacy workspace tracking table %q remains after migration", table)
		}
	}
}

func TestOMPArgsSelectionFailedSetRollsBack(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.SetOMPArgsSelection(2, "fingerprint-a", 3))
	_, err := s.DB.Exec(`CREATE TRIGGER reject_omp_args_selection_insert BEFORE INSERT ON omp_args_selection
BEGIN SELECT RAISE(ABORT, 'blocked'); END;`)
	requireStoreOK(t, err)
	if err := s.SetOMPArgsSelection(3, "fingerprint-b", 3); err == nil {
		t.Fatal("triggered selection update unexpectedly succeeded")
	}
	var index int
	var fingerprint string
	requireStoreOK(t, s.DB.QueryRow("SELECT preset_index,args_fingerprint FROM omp_args_selection").Scan(&index, &fingerprint))
	if index != 2 || fingerprint != "fingerprint-a" {
		t.Fatalf("selection after failed update = (%d, %q), want (2, fingerprint-a)", index, fingerprint)
	}
}

func TestVersionElevenMigratesToCurrent(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Save(Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspace", Session: "/session", Generation: 1}))
	requireStoreOK(t, s.Accept(10, []byte(`{}`)))
	requireStoreOK(t, s.Submit(10, 42))
	restoreLegacyProgressSchema(t, s)
	_, err := s.DB.Exec("DROP TABLE topic_name_reservations; DROP TABLE topic_names; DROP TABLE interface_language; DROP TABLE migrations; DROP TABLE omp_args_selection; ALTER TABLE startup_intents DROP COLUMN created_at; PRAGMA user_version=11")
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	var version int
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	if version != schemaVersion {
		t.Fatalf("version 11 reopened as %d, want %d", version, schemaVersion)
	}
	requireNoActivityTable(t, s)
	binding, err := s.Binding(1, 2, 3)
	requireStoreOK(t, err)
	if binding.Workspace != "/workspace" || binding.Session != "/session" {
		t.Fatalf("v11 migration lost workspace/session binding: %+v", binding)
	}
	var state string
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != string(InboxUncertain) {
		t.Fatalf("v11 migration lost submitted input: state=%q", state)
	}
}

func TestVersionTwelveMigrationRollsBackOnFailure(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Save(Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspace", Session: "/session", Generation: 1}))
	restoreLegacyProgressSchema(t, s)
	_, err := s.DB.Exec(`DROP TABLE topic_name_reservations; DROP TABLE topic_names; DROP TABLE interface_language; DROP TABLE migrations; DROP TABLE omp_args_selection; ALTER TABLE startup_intents DROP COLUMN created_at; CREATE TABLE activity_messages(inbox_id INTEGER NOT NULL,chat INTEGER NOT NULL,message_id INTEGER NOT NULL,PRIMARY KEY(inbox_id,message_id)); PRAGMA user_version=12; DROP TABLE inbox`)
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	if reopened, err := Open(dir); err == nil {
		reopened.Close()
		t.Fatal("v12 missing inbox was accepted")
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "omp-telegram.db"))
	requireStoreOK(t, err)
	defer db.Close()
	var version, activityTables int
	var workspace, session string
	requireStoreOK(t, db.QueryRow("PRAGMA user_version").Scan(&version))
	requireStoreOK(t, db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='activity_messages'").Scan(&activityTables))
	requireStoreOK(t, db.QueryRow("SELECT workspace,session FROM bindings WHERE bot=1 AND chat=2 AND thread=3").Scan(&workspace, &session))
	if version != 12 || activityTables != 1 || workspace != "/workspace" || session != "/session" {
		t.Fatalf("failed v12 migration changed data: version=%d activity=%d workspace=%q session=%q", version, activityTables, workspace, session)
	}
}

func TestVersionTwelveMigratesToCurrentWithoutOtherDataLoss(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Save(Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspace", Session: "/session", Generation: 1}))
	requireStoreOK(t, s.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, s.Submit(10, 42))
	requireStoreOK(t, s.SetProgressMessage(10, 2, 99))
	restoreLegacyProgressSchema(t, s)
	_, err := s.DB.Exec(`DROP TABLE omp_args_selection; INSERT INTO outbox(inbox_id,chat,thread,text,state) VALUES (10,2,3,'pending reply','pending');
CREATE TABLE activity_messages(inbox_id INTEGER NOT NULL,chat INTEGER NOT NULL,message_id INTEGER NOT NULL,PRIMARY KEY(inbox_id,message_id));
INSERT INTO activity_messages(inbox_id,chat,message_id) VALUES (10,2,91);
ALTER TABLE startup_intents DROP COLUMN created_at;
DROP TABLE migrations;
DROP TABLE interface_language;
DROP TABLE topic_name_reservations;
DROP TABLE topic_names;
PRAGMA user_version=12;`)
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	var version int
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	if version != schemaVersion {
		t.Fatalf("version 12 reopened as %d, want %d", version, schemaVersion)
	}
	requireNoActivityTable(t, s)
	binding, err := s.Binding(1, 2, 3)
	requireStoreOK(t, err)
	if binding.Workspace != "/workspace" || binding.Session != "/session" {
		t.Fatalf("v12 migration lost workspace/session binding: %+v", binding)
	}
	var state string
	var raw []byte
	requireStoreOK(t, s.DB.QueryRow("SELECT state,raw FROM inbox WHERE id=10").Scan(&state, &raw))
	if state != string(InboxUncertain) || string(raw) != `{"update_id":10}` {
		t.Fatalf("v12 migration lost inbox metadata: state=%q raw=%q", state, raw)
	}
	var progress ProgressMessage
	requireStoreOK(t, s.DB.QueryRow("SELECT inbox_id,chat,message_id FROM progress_messages WHERE inbox_id=10").Scan(&progress.InboxID, &progress.Chat, &progress.MessageID))
	if progress != (ProgressMessage{InboxID: 10, Chat: 2, MessageID: 99}) {
		t.Fatalf("v12 migration lost progress: %+v", progress)
	}
	var text, outboxState string
	requireStoreOK(t, s.DB.QueryRow("SELECT text,state FROM outbox WHERE inbox_id=10").Scan(&text, &outboxState))
	if text != "pending reply" || outboxState != string(OutboxPending) {
		t.Fatalf("v12 migration lost pending outbox: text=%q state=%q", text, outboxState)
	}
}

func TestVersionThirteenStartsRetentionAtMigration(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	previous := Binding{Bot: 1, Chat: 2, Thread: 3}
	intent := StartIntent{Bot: 1, Chat: 2, Thread: 3, Kind: "new", Workspace: "/new", Generation: 1}
	requireStoreOK(t, s.PrepareStart(previous, intent))
	restoreLegacyProgressSchema(t, s)
	_, err := s.DB.Exec("DROP TABLE topic_name_reservations; DROP TABLE topic_names; DROP TABLE interface_language; DROP TABLE migrations; DROP TABLE omp_args_selection; ALTER TABLE startup_intents DROP COLUMN created_at; PRAGMA user_version=13")
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	var createdAt int64
	requireStoreOK(t, s.DB.QueryRow("SELECT created_at FROM startup_intents WHERE bot=1 AND chat=2 AND thread=3").Scan(&createdAt))
	if createdAt < time.Now().Add(-time.Minute).Unix() || createdAt > time.Now().Unix() {
		t.Fatalf("legacy intent creation time = %d, want migration time", createdAt)
	}
	count, err := s.CleanupExpiredStarts(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if count != 0 {
		t.Fatal("migration immediately removed legacy intent")
	}
	intents, err := s.PendingStarts(1)
	requireStoreOK(t, err)
	if len(intents) != 1 || intents[0] != intent {
		t.Fatalf("migration lost legacy intent: %+v", intents)
	}
}

func TestVersionTwelveMissingTableLeavesDataUntouched(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Accept(10, []byte(`{}`)))
	requireStoreOK(t, s.Submit(10, 42))
	restoreLegacyProgressSchema(t, s)
	_, err := s.DB.Exec("DROP TABLE topic_name_reservations; DROP TABLE topic_names; DROP TABLE interface_language; DROP TABLE migrations; DROP TABLE omp_args_selection; PRAGMA user_version=12")
	requireStoreOK(t, err)
	requireStoreOK(t, s.Close())
	if reopened, err := Open(dir); err == nil {
		reopened.Close()
		t.Fatal("version 12 without Activity table was accepted")
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "omp-telegram.db"))
	requireStoreOK(t, err)
	defer db.Close()
	var version, tables int
	var state string
	requireStoreOK(t, db.QueryRow("PRAGMA user_version").Scan(&version))
	requireStoreOK(t, db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='activity_messages'").Scan(&tables))
	requireStoreOK(t, db.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if version != 12 || tables != 0 || state != string(InboxSubmitted) {
		t.Fatalf("rejected v12 changed data: version=%d tables=%d state=%q", version, tables, state)
	}
}

func TestOpenEscapesQuestionMarkInDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state?one")
	s := openTestStore(t, dir)
	if err := s.Accept(10, []byte(`{"update_id":10}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "omp-telegram.db"))
	if err != nil || info.Size() == 0 {
		t.Fatalf("database in question-mark directory was not opened: info=%v error=%v", info, err)
	}
}

func TestUnsupportedSchemaLeavesDataUntouched(t *testing.T) {
	for name, version := range map[string]int{"unversioned": 0, "future": schemaVersion + 1} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			db, err := sql.Open("sqlite", filepath.Join(dir, "omp-telegram.db"))
			requireStoreOK(t, err)
			defer db.Close()
			_, err = db.Exec("CREATE TABLE saved(value TEXT); INSERT INTO saved VALUES('keep'); PRAGMA user_version=" + strconv.Itoa(version))
			requireStoreOK(t, err)
			if s, err := Open(dir); err == nil {
				s.Close()
				t.Fatal("unsupported database was accepted")
			}
			var value string
			var actual, objects int
			requireStoreOK(t, db.QueryRow("SELECT value FROM saved").Scan(&value))
			requireStoreOK(t, db.QueryRow("PRAGMA user_version").Scan(&actual))
			requireStoreOK(t, db.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%'").Scan(&objects))
			if value != "keep" || actual != version || objects != 1 {
				t.Fatalf("rejected database was modified: value=%q version=%d objects=%d", value, actual, objects)
			}
		})
	}
}

func TestVersionOneMigratesStartupIntents(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "omp-telegram.db"))
	requireStoreOK(t, err)
	_, err = db.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY,value INTEGER NOT NULL);
CREATE TABLE bindings(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT NOT NULL,session TEXT NOT NULL,generation INTEGER NOT NULL,running INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(bot,chat,thread));
CREATE TABLE history(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT,session TEXT,generation INTEGER);
CREATE TABLE inbox(id INTEGER PRIMARY KEY,raw BLOB NOT NULL,state TEXT NOT NULL);
CREATE TABLE outbox(id INTEGER PRIMARY KEY AUTOINCREMENT,chat INTEGER,thread INTEGER,text TEXT NOT NULL,state TEXT NOT NULL,kind TEXT NOT NULL DEFAULT 'text',path TEXT NOT NULL DEFAULT '',name TEXT NOT NULL DEFAULT '');
CREATE INDEX idx_inbox_state ON inbox(state,id);
CREATE INDEX idx_outbox_state ON outbox(state,id);
PRAGMA user_version=1;`)
	requireStoreOK(t, err)
	requireStoreOK(t, db.Close())
	s := openTestStore(t, dir)
	var version int
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	if version != schemaVersion {
		t.Fatalf("migrated version = %d, want %d", version, schemaVersion)
	}
	requireNoActivityTable(t, s)
	if _, err := s.PendingStarts(1); err != nil {
		t.Fatalf("startup intent migration missing table: %v", err)
	}
}

func TestCompletionRollsBackEveryReplyAndInputState(t *testing.T) {
	for name, trigger := range map[string]string{
		"reply-write":  `CREATE TRIGGER reject_reply BEFORE INSERT ON outbox WHEN NEW.text='second' BEGIN SELECT RAISE(FAIL,'injected reply failure'); END`,
		"input-update": `CREATE TRIGGER reject_done BEFORE UPDATE OF state ON inbox WHEN NEW.state='done' BEGIN SELECT RAISE(FAIL,'injected completion failure'); END`,
	} {
		t.Run(name, func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			requireStoreOK(t, s.Accept(10, []byte(`{"update_id":10}`)))
			requireStoreOK(t, s.Mark(10, "submitted"))
			_, err := s.DB.Exec(trigger)
			requireStoreOK(t, err)
			if err := s.CompleteInboxWithReplies(context.Background(), 10, 1, 2, []string{"first", "second"}); err == nil {
				t.Fatal("completion ignored a persistence failure")
			}
			var state string
			requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
			if state != "submitted" {
				t.Fatalf("failed completion changed input to %q", state)
			}
			if _, err := s.NextOutput(); err != sql.ErrNoRows {
				t.Fatalf("failed completion left a deliverable reply: %v", err)
			}
		})
	}
}

func TestInterruptTaskSettlesInputAndReplies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prior   []string
		replies []string
	}{
		{name: "no-replies"},
		{name: "split", replies: []string{"first", "second"}},
		{name: "after-append", prior: []string{"earlier"}, replies: []string{"remaining"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			b := Binding{Bot: 1, Chat: -10, Thread: 11, Generation: 7, Running: true}
			requireStoreOK(t, s.Save(b))
			requireStoreOK(t, s.Accept(10, []byte(`{}`)))
			requireStoreOK(t, s.Submit(10, 42))
			if len(tc.prior) != 0 {
				requireStoreOK(t, s.AppendInboxReplies(t.Context(), 10, b.Chat, b.Thread, tc.prior))
			}
			requireStoreOK(t, s.InterruptTask(t.Context(), b, 10, tc.replies))
			var state InboxState
			requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
			got, err := s.Binding(b.Bot, b.Chat, b.Thread)
			requireStoreOK(t, err)
			b.Interrupted = true
			if state != InboxUncertain || got != b {
				t.Fatalf("interrupted task: state=%q binding=%+v", state, got)
			}
			replyTo := int64(42)
			for _, text := range slices.Concat(tc.prior, tc.replies) {
				out, err := s.NextOutput()
				requireStoreOK(t, err)
				if out.InboxID != 10 || out.Chat != b.Chat || out.Thread != b.Thread || out.Text != text || out.ReplyTo != replyTo || out.HeaderEditable || out.AssistantBody {
					t.Fatalf("interrupted reply = %+v, want %q replying to %d", out, text, replyTo)
				}
				replyTo = 0
				requireStoreOK(t, s.MarkOutput(out.ID, OutboxSending))
				requireStoreOK(t, s.MarkOutput(out.ID, OutboxDone))
			}
			if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("unexpected extra interruption output: %v", err)
			}
		})
	}
}

func TestInterruptTaskRollsBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger string
		stale   bool
		stopped bool
		pending bool
	}{
		{name: "input", trigger: `CREATE TRIGGER reject_input BEFORE UPDATE OF state ON inbox BEGIN SELECT RAISE(FAIL,'input failure'); END`},
		{name: "second-reply", trigger: `CREATE TRIGGER reject_reply BEFORE INSERT ON outbox WHEN NEW.text='second' BEGIN SELECT RAISE(FAIL,'reply failure'); END`},
		{name: "binding", trigger: `CREATE TRIGGER reject_binding AFTER UPDATE OF interrupted ON bindings BEGIN SELECT RAISE(FAIL,'binding failure'); END`},
		{name: "replacement-generation", stale: true},
		{name: "stopped", stopped: true},
		{name: "not-submitted", pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			b := Binding{Bot: 1, Chat: -10, Thread: 11, Generation: 7, Running: true}
			current := b
			if tc.stale {
				current.Generation++
			}
			current.Running = !tc.stopped
			requireStoreOK(t, s.Save(current))
			requireStoreOK(t, s.Accept(10, []byte(`{}`)))
			want := InboxPending
			if !tc.pending {
				requireStoreOK(t, s.Submit(10, 42))
				want = InboxSubmitted
			}
			if tc.trigger != "" {
				_, err := s.DB.Exec(tc.trigger)
				requireStoreOK(t, err)
			}
			err := s.InterruptTask(t.Context(), b, 10, []string{"first", "second"})
			if err == nil || (tc.stale || tc.stopped) && !errors.Is(err, ErrStaleBinding) {
				t.Fatalf("unexpected interruption result: %v", err)
			}
			got, err := s.Binding(b.Bot, b.Chat, b.Thread)
			requireStoreOK(t, err)
			var state InboxState
			var count int
			requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
			requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&count))
			if state != want || count != 0 || got != current {
				t.Fatalf("failed interruption: state=%q outputs=%d binding=%+v", state, count, got)
			}
		})
	}
}

func TestCompletionSurvivesRestartWithOrderedReplies(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, s.Mark(10, "submitted"))
	requireStoreOK(t, s.CompleteInboxWithReplies(context.Background(), 10, 1, 2, []string{"first", "second"}))
	if err := s.CompleteInboxWithReplies(context.Background(), 10, 1, 2, []string{"duplicate"}); err == nil {
		t.Fatal("already completed input accepted a second result")
	}
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	var state string
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "done" {
		t.Fatalf("committed completion became %q after restart", state)
	}
	for _, expected := range []string{"first", "second"} {
		out, err := s.NextOutput()
		requireStoreOK(t, err)
		if out.Text != expected {
			t.Fatalf("next reply = %q, want %q", out.Text, expected)
		}
		requireStoreOK(t, s.MarkOutput(out.ID, "sending"))
		requireStoreOK(t, s.MarkOutput(out.ID, "done"))
	}
	if _, err := s.NextOutput(); err != sql.ErrNoRows {
		t.Fatalf("duplicate reply became deliverable: %v", err)
	}
}

func TestRootReplyTargetSurvivesCompletionAndRestart(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, s.Submit(10, 42))
	requireStoreOK(t, s.CompleteInboxWithReplies(context.Background(), 10, 1, 2, []string{"first", "second"}))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	for i, want := range []string{"first", "second"} {
		out, err := s.NextOutput()
		requireStoreOK(t, err)
		var replyTo int64
		if i == 0 {
			replyTo = 42
		}
		if out.Text != want || out.ReplyTo != replyTo {
			t.Fatalf("durable reply target = %+v, want text %q replying to %d", out, want, replyTo)
		}
		requireStoreOK(t, s.MarkOutput(out.ID, "sending"))
		requireStoreOK(t, s.MarkOutput(out.ID, "done"))
	}
}

func TestMarkOutputRequiresSendingState(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.Enqueue(1, 2, "reply"))
	out, err := s.NextOutput()
	requireStoreOK(t, err)
	if err = s.MarkOutput(out.ID, OutboxDone); !errors.Is(err, ErrOutboxStateTransition) {
		t.Fatalf("pending to done error = %v, want %v", err, ErrOutboxStateTransition)
	}
	requireStoreOK(t, s.MarkOutput(out.ID, OutboxSending))
	requireStoreOK(t, s.MarkOutput(out.ID, OutboxDone))
}

func TestProgressMessageWaitsForAllFinalReplies(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, s.Submit(10, 42))
	requireStoreOK(t, s.SetProgressMessage(10, 7, 98))
	requireStoreOK(t, s.SetProgressMessage(10, 7, 99))
	requireStoreOK(t, s.SetProgressMessage(10, 7, 99))
	if targets, err := s.CompletedProgressMessages(10); err != nil || len(targets) != 0 {
		t.Fatalf("running progress cleanup = %+v, err=%v", targets, err)
	}
	requireStoreOK(t, s.CompleteInboxWithReplies(context.Background(), 10, 7, 8, []string{"first", "second"}))
	if targets, err := s.CompletedProgressMessages(10); err != nil || len(targets) != 0 {
		t.Fatalf("pending progress cleanup = %+v, err=%v", targets, err)
	}
	first, err := s.NextOutput()
	requireStoreOK(t, err)
	if first.InboxID != 10 {
		t.Fatalf("first output inbox = %d, want 10", first.InboxID)
	}
	requireStoreOK(t, s.MarkOutput(first.ID, "sending"))
	requireStoreOK(t, s.MarkOutput(first.ID, "done"))
	if targets, err := s.CompletedProgressMessages(10); err != nil || len(targets) != 0 {
		t.Fatalf("partial progress cleanup = %+v, err=%v", targets, err)
	}
	second, err := s.NextOutput()
	requireStoreOK(t, err)
	requireStoreOK(t, s.MarkOutput(second.ID, "sending"))
	if targets, err := s.CompletedProgressMessages(0); err != nil || len(targets) != 0 {
		t.Fatalf("sending progress cleanup = %+v, err=%v", targets, err)
	}
	requireStoreOK(t, s.MarkOutput(second.ID, "done"))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	for _, inboxID := range []int64{0, 10} {
		targets, err := s.CompletedProgressMessages(inboxID)
		requireStoreOK(t, err)
		if len(targets) != 2 || targets[0] != (ProgressMessage{InboxID: 10, Chat: 7, MessageID: 98}) || targets[1] != (ProgressMessage{InboxID: 10, Chat: 7, MessageID: 99}) {
			t.Fatalf("restarted progress targets for %d = %+v", inboxID, targets)
		}
	}
	requireStoreOK(t, s.ClearProgressMessage(10, 98))
	requireStoreOK(t, s.ClearProgressMessage(11, 99))
	targets, err := s.CompletedProgressMessages(10)
	requireStoreOK(t, err)
	if len(targets) != 1 || targets[0].MessageID != 99 {
		t.Fatalf("precise progress cleanup = %+v", targets)
	}
	requireStoreOK(t, s.ClearProgressMessage(10, 99))
	if targets, err := s.CompletedProgressMessages(0); err != nil || len(targets) != 0 {
		t.Fatalf("cleared progress cleanup = %+v, err=%v", targets, err)
	}
}

func TestVersionTwentyOneMigratesProgressChatsWithoutGuessing(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	cases := []struct {
		id   int64
		raw  string
		chat int64
	}{
		{id: 1, raw: `{}`, chat: 7},
		{id: 2, raw: `{"message":{"chat":{"id":-9}}}`, chat: -9},
		{id: 3, raw: `{"callback_query":{"message":{"chat":{"id":8}}}}`, chat: 8},
		{id: 4, raw: `{}`},
		{id: 5, raw: `{}`},
		{id: 6, raw: `{"message":{"chat":{"id":7}}}`},
		{id: 7, raw: `malformed`, chat: 9},
		{id: 8, raw: `{"message":{"chat":{"id":7}},"callback_query":{"message":{"chat":{"id":8}}}}`},
		{id: 9, raw: `{"message":{"chat":{"id":0}}}`},
	}
	for _, tc := range cases {
		requireStoreOK(t, s.Accept(tc.id, []byte(tc.raw)))
		requireStoreOK(t, s.Mark(tc.id, InboxDone))
	}
	restoreLegacyProgressSchema(t, s)
	_, err := s.DB.Exec(`UPDATE inbox SET progress_message_id=id+100;
INSERT INTO outbox(inbox_id,chat,text,state) VALUES(1,7,'final body','done'),(1,7,'second final body','done'),(5,7,'ambiguous one','done'),(5,8,'ambiguous two','done'),(6,8,'conflicting context','done'),(7,9,'malformed raw fallback','done'),(9,0,'unknown zero chat','done');
INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(1,7,0,'/workspace','/native-history.jsonl',3);
PRAGMA user_version=21;`)
	requireStoreOK(t, err)
	old := time.Now().AddDate(0, 0, -91).Unix()
	requireStoreOK(t, setMessageTimes(s, old, old, nil, nil))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	var legacyColumns int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM pragma_table_info('inbox') WHERE name='progress_message_id'").Scan(&legacyColumns))
	if legacyColumns != 0 {
		t.Fatalf("migration kept %d legacy progress columns", legacyColumns)
	}
	var nondefaultHeaders int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE header<>'' OR message_id<>0 OR header_pending<>0").Scan(&nondefaultHeaders))
	if nondefaultHeaders != 0 {
		t.Fatalf("migration invented assistant headers or Telegram IDs for %d outputs", nondefaultHeaders)
	}
	for _, tc := range cases {
		var chat sql.NullInt64
		var messageID int64
		var raw []byte
		requireStoreOK(t, s.DB.QueryRow("SELECT p.chat,p.message_id,i.raw FROM progress_messages p JOIN inbox i ON i.id=p.inbox_id WHERE i.id=?", tc.id).Scan(&chat, &messageID, &raw))
		if chat.Valid != (tc.chat != 0) || chat.Int64 != tc.chat || messageID != tc.id+100 || string(raw) != tc.raw {
			t.Fatalf("migrated progress %d = chat %+v, message %d, raw %q", tc.id, chat, messageID, raw)
		}
	}
	targets, err := s.CompletedProgressMessages(0)
	requireStoreOK(t, err)
	if len(targets) != 2 || targets[0].InboxID != 1 || targets[1].InboxID != 7 {
		t.Fatalf("migrated cleanup must require known chat and delivered text: %+v", targets)
	}
	result, err := s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 0 || result.Outbox != 0 {
		t.Fatalf("migration retention discarded progress/context: %+v", result)
	}
	var historySession, finalBody string
	requireStoreOK(t, s.DB.QueryRow("SELECT session FROM history WHERE bot=1 AND chat=7").Scan(&historySession))
	requireStoreOK(t, s.DB.QueryRow("SELECT text FROM outbox WHERE inbox_id=1 ORDER BY id LIMIT 1").Scan(&finalBody))
	if historySession != "/native-history.jsonl" || finalBody != "final body" {
		t.Fatalf("migration changed history/body: %q/%q", historySession, finalBody)
	}
	_, err = s.DB.Exec("INSERT INTO outbox(inbox_id,chat,text,state) VALUES(4,-10,'new reliable context','done')")
	requireStoreOK(t, err)
	targets, err = s.CompletedProgressMessages(4)
	requireStoreOK(t, err)
	if len(targets) != 1 || targets[0] != (ProgressMessage{InboxID: 4, Chat: -10, MessageID: 104}) {
		t.Fatalf("unknown chat did not recover from reliable context: %+v", targets)
	}
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	targets, err = s.CompletedProgressMessages(4)
	requireStoreOK(t, err)
	if len(targets) != 1 || targets[0].Chat != -10 {
		t.Fatalf("recovered chat did not survive restart: %+v", targets)
	}
}

func TestTerminalProgressWaitsForFinalReplyDelivery(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	for _, tc := range []struct {
		id    int64
		state string
	}{
		{id: 20, state: "cancelled"},
		{id: 21, state: "uncertain"},
	} {
		requireStoreOK(t, s.Accept(tc.id, []byte(`{}`)))
		requireStoreOK(t, s.Mark(tc.id, "submitted"))
		var err error
		if tc.state == "cancelled" {
			err = s.CompleteInboxCancelledWithReplies(context.Background(), tc.id, 7, 8, []string{"terminal"})
		} else {
			err = s.CompleteInboxUncertainWithReplies(context.Background(), tc.id, 7, 8, []string{"terminal"})
		}
		requireStoreOK(t, err)
		requireStoreOK(t, s.SetProgressMessage(tc.id, 7, tc.id+100))
		if targets, err := s.CompletedProgressMessages(tc.id); err != nil || len(targets) != 0 {
			t.Fatalf("%s progress became ready before delivery: %+v, err=%v", tc.state, targets, err)
		}
		out, err := s.NextOutput()
		requireStoreOK(t, err)
		requireStoreOK(t, s.MarkOutput(out.ID, OutboxSending))
		requireStoreOK(t, s.MarkOutput(out.ID, OutboxDone))
		targets, err := s.CompletedProgressMessages(tc.id)
		requireStoreOK(t, err)
		if len(targets) != 1 || targets[0].InboxID != tc.id || targets[0].MessageID != tc.id+100 {
			t.Fatalf("%s progress after delivery = %+v", tc.state, targets)
		}
	}
}

func TestFinishSubmittedTransitions(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.Accept(90, []byte(`{}`)))
	for i, target := range []InboxState{InboxDone, InboxCancelled, InboxFailed, InboxUncertain} {
		id := int64(100 + i)
		requireStoreOK(t, s.Accept(id, []byte(`{}`)))
		requireStoreOK(t, s.Mark(id, InboxSubmitted))
		requireStoreOK(t, s.FinishSubmitted(id, target))
		var got string
		requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&got))
		if got != string(target) {
			t.Fatalf("inbox %d after settlement = %q, want %q", id, got, target)
		}
	}
	var pending string
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=90").Scan(&pending))
	if pending != string(InboxPending) {
		t.Fatalf("unrelated inbox state = %q, want pending", pending)
	}
}

func TestFinishSubmittedRejectsWrongSourceAndTarget(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	for _, tc := range []struct {
		name   string
		id     int64
		source InboxState
		target InboxState
	}{
		{name: "pending to done", id: 100, source: InboxPending, target: InboxDone},
		{name: "terminal to failed", id: 101, source: InboxDone, target: InboxFailed},
		{name: "submitted to ignored", id: 102, source: InboxSubmitted, target: InboxIgnored},
		{name: "submitted to submitted", id: 103, source: InboxSubmitted, target: InboxSubmitted},
		{name: "submitted to invalid state", id: 104, source: InboxSubmitted, target: InboxState("unexpected")},
		{name: "missing row", id: 105, target: InboxCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.source != "" {
				requireStoreOK(t, s.Accept(tc.id, []byte(`{}`)))
				if tc.source != InboxPending {
					requireStoreOK(t, s.Mark(tc.id, tc.source))
				}
			}
			if err := s.FinishSubmitted(tc.id, tc.target); !errors.Is(err, ErrInboxStateTransition) {
				t.Fatalf("settlement error = %v, want ErrInboxStateTransition", err)
			}
			if tc.source != "" {
				var got string
				requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=?", tc.id).Scan(&got))
				if got != string(tc.source) {
					t.Fatalf("rejected settlement changed state to %q, want %q", got, tc.source)
				}
			}
		})
	}
	requireStoreOK(t, s.Accept(106, []byte(`{}`)))
	requireStoreOK(t, s.Mark(106, InboxSubmitted))
	if err := s.Mark(106, InboxFailed); !errors.Is(err, ErrInboxStateTransition) {
		t.Fatalf("root submitted-to-failed mark error = %v, want ErrInboxStateTransition", err)
	}
	var state string
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=106").Scan(&state))
	if state != string(InboxSubmitted) {
		t.Fatalf("rejected root mark changed state to %q", state)
	}
}

func TestRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, s.Accept(11, []byte(`{"update_id":11}`)))
	requireStoreOK(t, s.Mark(11, "submitted"))
	requireStoreOK(t, s.Enqueue(1, 2, "possibly delivered"))
	first, err := s.NextOutput()
	requireStoreOK(t, err)
	requireStoreOK(t, s.MarkOutput(first.ID, "sending"))
	requireStoreOK(t, s.Enqueue(1, 2, "not sent"))
	requireStoreOK(t, s.Close())

	s = openTestStore(t, dir)
	pending, err := s.Pending(256)
	requireStoreOK(t, err)
	if len(pending) != 1 || pending[0].ID != 10 || string(pending[0].Raw) != `{"update_id":10}` {
		t.Fatalf("pending after restart: %+v", pending)
	}
	n, err := s.Uncertain()
	requireStoreOK(t, err)
	if n != 2 {
		t.Fatalf("uncertain = %d, want submitted input and sending output", n)
	}
	out, err := s.NextOutput()
	requireStoreOK(t, err)
	if out.Text != "not sent" || out.Chat != 1 || out.Thread != 2 {
		t.Fatalf("replayed uncertain output: %+v", out)
	}
	requireStoreOK(t, s.MarkOutput(out.ID, "sending"))
	requireStoreOK(t, s.MarkOutput(out.ID, "sent"))
	if _, err = s.NextOutput(); err != sql.ErrNoRows {
		t.Fatalf("uncertain output became deliverable: %v", err)
	}
	requireStoreOK(t, s.Accept(11, []byte(`{"duplicate":true}`)))
	pending, err = s.Pending(256)
	requireStoreOK(t, err)
	if len(pending) != 1 || pending[0].ID != 10 {
		t.Fatalf("duplicate revived uncertain input: %+v", pending)
	}
}

func TestClaimNextOutputDoesNotBlockOtherConversations(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.Enqueue(-10, 11, "rate limited"))
	requireStoreOK(t, s.Enqueue(-10, 11, "same conversation"))
	requireStoreOK(t, s.Enqueue(-10, 22, "independent conversation"))
	now := time.Now().Unix()
	first, err := s.ClaimNextOutput(context.Background(), now)
	requireStoreOK(t, err)
	if first.Chat != -10 || first.Thread != 11 || first.AttemptCount != 1 {
		t.Fatalf("first claim = %+v", first)
	}
	requireStoreOK(t, s.RetryOutput(first.ID, now+60))
	other, err := s.ClaimNextOutput(context.Background(), now)
	requireStoreOK(t, err)
	if other.Chat != -10 || other.Thread != 22 || other.Text != "independent conversation" {
		t.Fatalf("independent claim = %+v", other)
	}
	requireStoreOK(t, s.MarkOutput(other.ID, OutboxDone))
	if _, err = s.ClaimNextOutput(context.Background(), now); err != sql.ErrNoRows {
		t.Fatalf("same conversation bypassed retry deadline: %v", err)
	}
	if _, err = s.ClaimNextOutput(context.Background(), now+60); err != nil {
		t.Fatalf("rate-limited output did not become claimable: %v", err)
	}
}

func TestHasPendingOutputsScopesActiveAndRetryingDeliveries(t *testing.T) {
	for _, state := range []string{"pending", "sending", "retry-pending", "done", "failed", "uncertain", "cancelled", "sent"} {
		t.Run(state, func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			requireStoreOK(t, s.Enqueue(-10, 11, "queued body"))
			out, err := s.NextOutput()
			requireStoreOK(t, err)
			if state != "pending" {
				requireStoreOK(t, s.MarkOutput(out.ID, OutboxSending))
				if state == "retry-pending" {
					requireStoreOK(t, s.RetryOutput(out.ID, time.Now().Add(time.Hour).Unix()))
				} else if state != "sending" {
					requireStoreOK(t, s.MarkOutput(out.ID, OutboxState(state)))
				}
			}
			pending, err := s.HasPendingOutputs(-10, 11)
			requireStoreOK(t, err)
			want := state == "pending" || state == "sending" || state == "retry-pending"
			if pending != want {
				t.Fatalf("HasPendingOutputs = %t, want %t for %s", pending, want, state)
			}
			for _, other := range [][2]int64{{-10, 22}, {-20, 11}} {
				pending, err := s.HasPendingOutputs(other[0], other[1])
				requireStoreOK(t, err)
				if pending {
					t.Fatalf("another conversation inherited pending delivery: %v", other)
				}
			}
		})
	}
}

func TestAttachmentRestartRecovery(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.EnqueueAttachment(1, 2, "photo", "/spool/photo", "picture.png", "possibly delivered"))
	first, err := s.NextOutput()
	requireStoreOK(t, err)
	requireStoreOK(t, s.MarkOutput(first.ID, "sending"))
	want := Output{ID: first.ID + 1, Chat: 3, Thread: 4, Kind: "document", Path: "/spool/document", Name: "report.pdf", Text: "report caption"}
	requireStoreOK(t, s.EnqueueAttachment(want.Chat, want.Thread, want.Kind, want.Path, want.Name, want.Text))
	requireStoreOK(t, s.Close())

	s = openTestStore(t, dir)
	out, err := s.NextOutput()
	requireStoreOK(t, err)
	if out.ID != want.ID || out.Chat != want.Chat || out.Thread != want.Thread || out.Kind != want.Kind || out.Path != want.Path || out.Name != want.Name || out.Text != want.Text || out.NextAttemptAt <= 0 || out.AttemptCount != 0 {
		t.Fatalf("staged attachment after restart = %+v, want durable fields %+v", out, want)
	}
	n, err := s.Uncertain()
	requireStoreOK(t, err)
	if n != 1 {
		t.Fatalf("uncertain attachments = %d, want 1", n)
	}
	var state string
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM outbox WHERE id=?", first.ID).Scan(&state))
	if state != "uncertain" {
		t.Fatalf("in-flight attachment state = %q", state)
	}
	requireStoreOK(t, s.MarkOutput(out.ID, "sending"))
	requireStoreOK(t, s.MarkOutput(out.ID, "sent"))
	if _, err = s.NextOutput(); err != sql.ErrNoRows {
		t.Fatalf("ambiguous attachment was replayed: %v", err)
	}
}

func TestRejectUnsupportedAttachmentKind(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	for _, kind := range []string{"", "text", "voice", "PHOTO"} {
		if err := s.EnqueueAttachment(1, 2, kind, "/spool/file", "file", "caption"); err == nil {
			t.Fatalf("accepted attachment kind %q", kind)
		}
	}
	if out, err := s.NextOutput(); err != sql.ErrNoRows {
		t.Fatalf("invalid attachment entered outbox: %+v, %v", out, err)
	}
}

func TestAcceptAtomicDedupAndOffset(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.Accept(20, []byte(`{"original":true}`)))
	requireStoreOK(t, s.Accept(20, []byte(`{"replacement":true}`)))
	requireStoreOK(t, s.Accept(19, []byte(`{}`)))
	pending, err := s.Pending(256)
	requireStoreOK(t, err)
	if len(pending) != 2 || pending[1].ID != 20 || string(pending[1].Raw) != `{"original":true}` {
		t.Fatalf("dedup changed original input: %+v", pending)
	}
	offset, err := s.Offset()
	requireStoreOK(t, err)
	if offset != 21 {
		t.Fatalf("offset regressed: %d", offset)
	}
	if err = s.Accept(30, nil); err == nil {
		t.Fatal("accepted input without durable payload")
	}
	offset, err = s.Offset()
	requireStoreOK(t, err)
	if offset != 21 {
		t.Fatalf("failed payload advanced offset: %d", offset)
	}
	_, err = s.DB.Exec(`CREATE TRIGGER reject_offset BEFORE UPDATE ON meta WHEN NEW.key='offset' BEGIN SELECT RAISE(ABORT,'offset failure'); END`)
	requireStoreOK(t, err)
	if err = s.Accept(40, []byte(`{}`)); err == nil {
		t.Fatal("accepted input despite offset write failure")
	}
	pending, err = s.Pending(256)
	requireStoreOK(t, err)
	if len(pending) != 2 {
		t.Fatalf("offset failure left partially committed input: %+v", pending)
	}
}

func TestAcceptIgnoredAtomicMinimalDedupAndOffset(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	update := []byte(`{"update_id":20,"message":{"from":{"id":123},"chat":{"id":456},"text":"private"}}`)
	requireStoreOK(t, s.Accept(20, update))
	requireStoreOK(t, s.AcceptIgnored(30))

	var rawType, state string
	var rawLength int
	var replyTo, createdAt, updatedAt int64
	requireStoreOK(t, s.DB.QueryRow("SELECT typeof(raw),length(raw),state,reply_to,created_at,updated_at FROM inbox WHERE id=30").Scan(
		&rawType, &rawLength, &state, &replyTo, &createdAt, &updatedAt,
	))
	if rawType != "blob" || rawLength != 0 || state != string(InboxIgnored) || replyTo != 0 || createdAt <= 0 || updatedAt != createdAt {
		t.Fatalf("ignored row retained data or missed receive time: raw=%s/%d state=%s reply=%d created=%d updated=%d", rawType, rawLength, state, replyTo, createdAt, updatedAt)
	}
	offset, err := s.Offset()
	requireStoreOK(t, err)
	if offset != 31 {
		t.Fatalf("ignored update offset = %d, want 31", offset)
	}

	// Neither flavor of duplicate may rewrite the first durable decision.
	requireStoreOK(t, s.AcceptIgnored(20))
	requireStoreOK(t, s.Accept(30, update))
	var originalRaw []byte
	requireStoreOK(t, s.DB.QueryRow("SELECT raw,state FROM inbox WHERE id=20").Scan(&originalRaw, &state))
	if string(originalRaw) != string(update) || state != string(InboxPending) {
		t.Fatalf("ignored duplicate rewrote authorized row: state=%s raw=%s", state, originalRaw)
	}
	requireStoreOK(t, s.DB.QueryRow("SELECT length(raw),state FROM inbox WHERE id=30").Scan(&rawLength, &state))
	if rawLength != 0 || state != string(InboxIgnored) {
		t.Fatalf("authorized duplicate rewrote ignored row: state=%s raw length=%d", state, rawLength)
	}
	offset, err = s.Offset()
	requireStoreOK(t, err)
	if offset != 31 {
		t.Fatalf("duplicate update changed offset to %d", offset)
	}
	// A pending update can become unauthorized before routing after a config change.
	requireStoreOK(t, s.Mark(20, InboxIgnored))
	requireStoreOK(t, s.DB.QueryRow("SELECT length(raw),state FROM inbox WHERE id=20").Scan(&rawLength, &state))
	if rawLength != 0 || state != string(InboxIgnored) {
		t.Fatalf("late ignored update retained payload: state=%s raw length=%d", state, rawLength)
	}

	_, err = s.DB.Exec(`CREATE TRIGGER reject_ignored_offset BEFORE UPDATE ON meta WHEN NEW.key='offset' BEGIN SELECT RAISE(ABORT,'offset failure'); END`)
	requireStoreOK(t, err)
	if err = s.AcceptIgnored(40); err == nil {
		t.Fatal("accepted ignored update despite offset failure")
	}
	var count int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM inbox WHERE id=40").Scan(&count))
	if count != 0 {
		t.Fatal("offset failure left partially committed ignored update")
	}
	offset, err = s.Offset()
	requireStoreOK(t, err)
	if offset != 31 {
		t.Fatalf("failed ignored update advanced offset to %d", offset)
	}

	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	requireStoreOK(t, s.DB.QueryRow("SELECT length(raw),state FROM inbox WHERE id=30").Scan(&rawLength, &state))
	if rawLength != 0 || state != string(InboxIgnored) {
		t.Fatalf("restart lost minimal ignored row: state=%s raw length=%d", state, rawLength)
	}
	offset, err = s.Offset()
	requireStoreOK(t, err)
	if offset != 31 {
		t.Fatalf("restart lost ignored offset: %d", offset)
	}
}

func TestPendingBatchesAreBoundedAndOrdered(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	for id := int64(10); id <= 14; id++ {
		requireStoreOK(t, s.Accept(id, []byte(`{}`)))
	}
	if _, err := s.Pending(0); err == nil {
		t.Fatal("accepted a non-positive pending page size")
	}
	first, err := s.Pending(2)
	requireStoreOK(t, err)
	if len(first) != 2 || first[0].ID != 10 || first[1].ID != 11 {
		t.Fatalf("first pending page = %+v", first)
	}
	second, err := s.PendingAfter(first[len(first)-1].ID, 14, 2)
	requireStoreOK(t, err)
	if len(second) != 2 || second[0].ID != 12 || second[1].ID != 13 {
		t.Fatalf("second pending page = %+v", second)
	}
	last, err := s.PendingAfter(second[len(second)-1].ID, 14, 2)
	requireStoreOK(t, err)
	if len(last) != 1 || last[0].ID != 14 {
		t.Fatalf("last pending page = %+v", last)
	}
	if empty, err := s.PendingAfter(14, 14, 2); err != nil || len(empty) != 0 {
		t.Fatalf("pending page past high-water = %+v, error %v", empty, err)
	}
	pendingIDs, err := s.UnsettledIDs([]int64{10, 12, 14, 99})
	requireStoreOK(t, err)
	if len(pendingIDs) != 3 {
		t.Fatalf("still-pending IDs = %v", pendingIDs)
	}
	requireStoreOK(t, s.Mark(12, InboxIgnored))
	requireStoreOK(t, s.Submit(14, 0))
	pendingIDs, err = s.UnsettledIDs([]int64{10, 12, 14, 99})
	requireStoreOK(t, err)
	if _, ok := pendingIDs[12]; ok || len(pendingIDs) != 2 {
		t.Fatalf("terminal input remained pending: %v", pendingIDs)
	}
}

func TestBotIdentitySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	requireStoreOK(t, s.CheckBot(42))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	if err := s.CheckBot(43); err == nil {
		t.Fatal("accepted a different bot's data directory")
	}
	requireStoreOK(t, s.CheckBot(42))
}

func TestLatestBindingAndHistorySurviveRestart(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	first := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspaces/first", Session: "/sessions/first.jsonl", SessionID: "11111111", Generation: 1}
	second := first
	second.Workspace, second.Session, second.SessionID, second.Generation = "/workspaces/second", "/sessions/second.jsonl", "22222222", 2
	third := second
	third.Session, third.SessionID, third.Generation = "/sessions/third.jsonl", "33333333", 3
	other := Binding{Bot: 1, Chat: 2, Thread: 4, Workspace: "/workspaces/other", Session: "/sessions/other.jsonl", SessionID: "44444444", Generation: 1}
	for _, b := range []Binding{first, other, second, third} {
		requireStoreOK(t, s.Save(b))
	}
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	for _, want := range []Binding{third, other} {
		got, err := s.Binding(want.Bot, want.Chat, want.Thread)
		requireStoreOK(t, err)
		if got != want {
			t.Fatalf("restored %+v, want %+v", got, want)
		}
	}
	rows, err := s.DB.Query("SELECT bot,chat,thread,workspace,session,generation FROM history ORDER BY generation")
	requireStoreOK(t, err)
	defer rows.Close()
	for _, persisted := range []Binding{first, second} {
		if !rows.Next() {
			t.Fatalf("lost historical binding %+v: %v", persisted, rows.Err())
		}
		var got Binding
		requireStoreOK(t, rows.Scan(&got.Bot, &got.Chat, &got.Thread, &got.Workspace, &got.Session, &got.Generation))
		persisted.SessionID = ""
		if got != persisted {
			t.Fatalf("history = %+v, want %+v", got, persisted)
		}
	}
	if rows.Next() {
		t.Fatal("unexpected historical binding")
	}
	requireStoreOK(t, rows.Err())
}

func TestPrivateStorePermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	requireStoreOK(t, os.Mkdir(dir, 0755))
	requireStoreOK(t, os.Chmod(dir, 0755))
	path := filepath.Join(dir, "omp-telegram.db")
	requireStoreOK(t, os.WriteFile(path, nil, 0644))
	s := openTestStore(t, dir)
	requireStoreOK(t, s.Accept(1, []byte(`{"sensitive":"prompt"}`)))
	for path, want := range map[string]os.FileMode{dir: 0755, path: 0600} {
		info, err := os.Stat(path)
		requireStoreOK(t, err)
		if info.Mode().Perm() != want {
			t.Fatalf("%s permissions = %o, want %o", path, info.Mode().Perm(), want)
		}
	}
}

func TestRejectDatabaseSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	requireStoreOK(t, os.WriteFile(target, []byte("unrelated"), 0600))
	requireStoreOK(t, os.Symlink(target, filepath.Join(dir, "omp-telegram.db")))
	if s, err := Open(dir); err == nil {
		s.Close()
		t.Fatal("opened symlink as database")
	}
	contents, err := os.ReadFile(target)
	requireStoreOK(t, err)
	if string(contents) != "unrelated" {
		t.Fatalf("database open modified symlink target: %q", contents)
	}
}

func TestBindingReplacementRollsBackHistory(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	old := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspaces/project", Session: "/sessions/original.jsonl", Generation: 1}
	requireStoreOK(t, s.Save(old))
	_, err := s.DB.Exec(`CREATE TRIGGER reject_binding BEFORE UPDATE ON bindings BEGIN SELECT RAISE(ABORT,'binding failure'); END`)
	requireStoreOK(t, err)
	next := old
	next.Session, next.Generation, next.Running = "/sessions/new.jsonl", 2, true
	if err = s.Save(next); err == nil {
		t.Fatal("binding replacement unexpectedly succeeded")
	}
	got, err := s.Binding(old.Bot, old.Chat, old.Thread)
	requireStoreOK(t, err)
	if got != old {
		t.Fatalf("failed save replaced binding: %+v", got)
	}
	var count int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM history").Scan(&count))
	if count != 0 {
		t.Fatalf("failed save created %d historical bindings", count)
	}
}

func TestStartupIntentCommitsReplacementAtomically(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	old := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspaces/old", Session: "/sessions/old.jsonl", Generation: 1, LastUsedAt: 123, Running: true}
	requireStoreOK(t, s.Save(old))
	intent := StartIntent{Bot: old.Bot, Chat: old.Chat, Thread: old.Thread, Kind: "new", Workspace: "/workspaces/new", Generation: 2}
	requireStoreOK(t, s.PrepareStart(old, intent))
	stored, err := s.Binding(old.Bot, old.Chat, old.Thread)
	requireStoreOK(t, err)
	if stored.Running {
		t.Fatal("prepare retained replacement eligibility")
	}
	intents, err := s.PendingStarts(old.Bot)
	requireStoreOK(t, err)
	if len(intents) != 1 || intents[0] != intent {
		t.Fatalf("prepared intents = %+v, want %+v", intents, []StartIntent{intent})
	}
	conflict := intent
	conflict.Workspace = "/workspaces/other"
	if err = s.PrepareStart(stored, conflict); err == nil {
		t.Fatal("prepared startup intent was overwritten")
	}
	intents, err = s.PendingStarts(old.Bot)
	requireStoreOK(t, err)
	if len(intents) != 1 || intents[0] != intent {
		t.Fatalf("conflicting startup intent changed durable state: %+v", intents)
	}
	next := Binding{Bot: old.Bot, Chat: old.Chat, Thread: old.Thread, Workspace: intent.Workspace, Session: "/sessions/new.jsonl", Generation: intent.Generation, Running: true}
	requireStoreOK(t, s.CommitStart(next))
	stored, err = s.Binding(old.Bot, old.Chat, old.Thread)
	expected := next
	expected.LastUsedAt = old.LastUsedAt
	if stored != expected {
		t.Fatalf("committed binding = %+v, want %+v", stored, expected)
	}
	intents, err = s.PendingStarts(old.Bot)
	requireStoreOK(t, err)
	if len(intents) != 0 {
		t.Fatalf("committed startup intent remained: %+v", intents)
	}
}

func TestStartupIntentRetentionPreservesFreshAndPreviousBinding(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	previous := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/old", Session: "/old/session", Generation: 1, Running: true}
	requireStoreOK(t, s.Save(previous))
	old := StartIntent{Bot: 1, Chat: 2, Thread: 3, Kind: "new", Workspace: "/next", Generation: 2}
	requireStoreOK(t, s.PrepareStart(previous, old))
	fresh := StartIntent{Bot: 1, Chat: 2, Thread: 4, Kind: "new", Workspace: "/fresh", Generation: 1}
	requireStoreOK(t, s.PrepareStart(Binding{Bot: 1, Chat: 2, Thread: 4}, fresh))
	cutoff := time.Now().AddDate(0, 0, -90).Unix()
	_, err := s.DB.Exec("UPDATE startup_intents SET created_at=? WHERE bot=1 AND chat=2 AND thread=3", cutoff-1)
	requireStoreOK(t, err)
	if removed, err := s.ExpireStart(context.Background(), StartIntent{Bot: 1, Chat: 2, Thread: 3, Generation: 3}, cutoff); err != nil || removed {
		t.Fatalf("stale generation expired intent: removed=%t, error=%v", removed, err)
	}
	count, err := s.CleanupExpiredStarts(context.Background(), cutoff)
	requireStoreOK(t, err)
	if count != 1 {
		t.Fatalf("expired start count = %d, want 1", count)
	}
	intents, err := s.PendingStarts(1)
	requireStoreOK(t, err)
	if len(intents) != 1 || intents[0] != fresh {
		t.Fatalf("fresh intent lost or expired intent remained: %+v", intents)
	}
	stored, err := s.Binding(1, 2, 3)
	requireStoreOK(t, err)
	previous.Running = false
	if stored != previous {
		t.Fatalf("retention changed previous session binding: %+v", stored)
	}
}

func TestStartupIntentExpiresOnlyAfterCutoff(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	intent := StartIntent{Bot: 1, Chat: 2, Thread: 3, Kind: "resume", Workspace: "/old", Session: "/old/session", Generation: 1}
	requireStoreOK(t, s.PrepareStart(Binding{Bot: 1, Chat: 2, Thread: 3}, intent))
	cutoff := time.Now().AddDate(0, 0, -90).Unix()
	_, err := s.DB.Exec("UPDATE startup_intents SET created_at=? WHERE bot=1 AND chat=2 AND thread=3", cutoff)
	requireStoreOK(t, err)
	if expired, err := s.ExpireStart(context.Background(), intent, cutoff); err != nil || expired {
		t.Fatalf("intent at cutoff expired: %t, %v", expired, err)
	}
	if expired, err := s.ExpireStart(context.Background(), intent, cutoff+1); err != nil || !expired {
		t.Fatalf("intent older than cutoff retained: %t, %v", expired, err)
	}
}

func TestRunningBindingsSurviveRestartAndStayScoped(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	first := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspaces/project", Session: "/sessions/first.jsonl", Generation: 1, Running: true}
	second := first
	second.Thread, second.Session = 4, "/sessions/second.jsonl"
	third := first
	third.Chat, third.Thread, third.Session = 3, 1, "/sessions/third.jsonl"
	closed := first
	closed.Thread, closed.Running = 1, false
	otherBot := first
	otherBot.Bot = 2
	for _, b := range []Binding{third, closed, second, otherBot, first} {
		requireStoreOK(t, s.Save(b))
	}
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	got, err := s.RunningBindings(first.Bot)
	requireStoreOK(t, err)
	want := []Binding{first, second, third}
	if len(got) != len(want) {
		t.Fatalf("running bindings = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("running binding %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if err := s.SetRunning(first, false); err != nil {
		t.Fatalf("current binding close failed: %v", err)
	}
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	got, err = s.RunningBindings(first.Bot)
	requireStoreOK(t, err)
	if len(got) != 2 || got[0] != second || got[1] != third {
		t.Fatalf("closed binding eligible after restart: %+v", got)
	}
	got, err = s.RunningBindings(otherBot.Bot)
	requireStoreOK(t, err)
	if len(got) != 1 || got[0] != otherBot {
		t.Fatalf("other bot changed by close: %+v", got)
	}
}

func TestSetRunningCannotDisableReplacementGeneration(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	old := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspace", Session: "/sessions/old.jsonl", Generation: 1, Running: true}
	requireStoreOK(t, s.Save(old))
	next := old
	next.Session, next.Generation = "/sessions/new.jsonl", 2
	requireStoreOK(t, s.Save(next))
	if err := s.SetRunning(old, false); err != ErrStaleBinding {
		t.Fatalf("stale binding error = %v, want %v", err, ErrStaleBinding)
	}
	got, err := s.RunningBindings(1)
	requireStoreOK(t, err)
	if len(got) != 1 || got[0] != next {
		t.Fatalf("stale exit disabled replacement: %+v", got)
	}
	requireStoreOK(t, s.SetRunning(next, false))
	got, err = s.RunningBindings(1)
	requireStoreOK(t, err)
	if len(got) != 0 {
		t.Fatalf("current exit left running binding: %+v", got)
	}
	if err := s.SetRunning(old, true); err != ErrStaleBinding {
		t.Fatalf("stale binding error = %v, want %v", err, ErrStaleBinding)
	}
	got, err = s.RunningBindings(1)
	requireStoreOK(t, err)
	if len(got) != 0 {
		t.Fatalf("stale generation revived closed replacement: %+v", got)
	}
	requireStoreOK(t, s.SetRunning(next, true))
	got, err = s.RunningBindings(1)
	requireStoreOK(t, err)
	if len(got) != 1 || got[0] != next {
		t.Fatalf("current generation could not resume: %+v", got)
	}
}

func TestVersionThreeMigratesMessageTimestamps(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "omp-telegram.db"))
	requireStoreOK(t, err)
	_, err = db.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY,value INTEGER NOT NULL);
CREATE TABLE bindings(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT NOT NULL,session TEXT NOT NULL,generation INTEGER NOT NULL,running INTEGER NOT NULL DEFAULT 0,interrupted INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(bot,chat,thread));
CREATE TABLE startup_intents(bot INTEGER,chat INTEGER,thread INTEGER,kind TEXT NOT NULL CHECK(kind IN ('new','resume')),workspace TEXT NOT NULL,session TEXT NOT NULL,generation INTEGER NOT NULL,PRIMARY KEY(bot,chat,thread));
CREATE TABLE history(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT,session TEXT,generation INTEGER);
CREATE TABLE inbox(id INTEGER PRIMARY KEY,raw BLOB NOT NULL,state TEXT NOT NULL);
CREATE TABLE outbox(id INTEGER PRIMARY KEY AUTOINCREMENT,chat INTEGER,thread INTEGER,text TEXT NOT NULL,state TEXT NOT NULL,kind TEXT NOT NULL DEFAULT 'text',path TEXT NOT NULL DEFAULT '',name TEXT NOT NULL DEFAULT '');
CREATE INDEX idx_inbox_state ON inbox(state,id);
CREATE INDEX idx_outbox_state ON outbox(state,id);
INSERT INTO bindings(bot,chat,thread,workspace,session,generation,running) VALUES(1,2,3,'/workspace','/sessions/2026-09-17T14-39-46-235Z_01a0afcf-303b-775f-adda-fe30af90a116.jsonl',1,1);
INSERT INTO inbox VALUES(1,'input','done');
INSERT INTO outbox(chat,thread,text,state) VALUES(2,3,'output','sent');
PRAGMA user_version=3;`)
	requireStoreOK(t, err)
	requireStoreOK(t, db.Close())
	s := openTestStore(t, dir)
	requireNoActivityTable(t, s)
	var version int
	var inboxCreated, inboxUpdated, outboxCreated, outboxUpdated, inboxReplyTo, outboxReplyTo int64
	var sessionID string
	var progressMessageID, outboxInboxID int64
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	requireStoreOK(t, s.DB.QueryRow("SELECT created_at,updated_at FROM inbox WHERE id=1").Scan(&inboxCreated, &inboxUpdated))
	requireStoreOK(t, s.DB.QueryRow("SELECT created_at,updated_at FROM outbox WHERE id=1").Scan(&outboxCreated, &outboxUpdated))
	requireStoreOK(t, s.DB.QueryRow("SELECT reply_to FROM inbox WHERE id=1").Scan(&inboxReplyTo))
	requireStoreOK(t, s.DB.QueryRow("SELECT reply_to FROM outbox WHERE id=1").Scan(&outboxReplyTo))
	requireStoreOK(t, s.DB.QueryRow("SELECT session_id FROM bindings WHERE bot=1 AND chat=2 AND thread=3").Scan(&sessionID))
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM progress_messages WHERE inbox_id=1").Scan(&progressMessageID))
	requireStoreOK(t, s.DB.QueryRow("SELECT inbox_id FROM outbox WHERE id=1").Scan(&outboxInboxID))
	if version != schemaVersion || inboxCreated <= 0 || inboxUpdated <= 0 || outboxCreated <= 0 || outboxUpdated <= 0 || inboxReplyTo != 0 || outboxReplyTo != 0 || progressMessageID != 0 || outboxInboxID != 0 || sessionID != "01a0afcf-303b-775f-adda-fe30af90a116" {
		t.Fatalf("version/message migration = version=%d times=%d/%d/%d/%d replies=%d/%d progress=%d/%d session=%q", version, inboxCreated, inboxUpdated, outboxCreated, outboxUpdated, inboxReplyTo, outboxReplyTo, progressMessageID, outboxInboxID, sessionID)
	}
	var indexCount int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name='idx_outbox_inbox_state'").Scan(&indexCount))
	if indexCount != 1 {
		t.Fatalf("migrated progress association index count = %d, want 1", indexCount)
	}
	result, err := s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 0 || result.Outbox != 0 {
		t.Fatalf("migration-time records were immediately pruned: %+v", result)
	}
}

func TestAlreadyMigratedBindingBackfillsSessionID(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	path := "/sessions/2026-09-17T14-39-46-235Z_01a0afcf-303b-775f-adda-fe30af90a116.jsonl"
	requireStoreOK(t, s.Save(Binding{Bot: 1, Chat: 2, Thread: 3, Session: path, Generation: 1, Running: true}))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	got, err := s.Binding(1, 2, 3)
	requireStoreOK(t, err)
	if got.SessionID != "01a0afcf-303b-775f-adda-fe30af90a116" {
		t.Fatalf("backfilled session ID = %q", got.SessionID)
	}
}

func TestCleanupMessagesProtectsNonterminalAndRecentRows(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	binding := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/workspace", Session: "/session", Generation: 1}
	requireStoreOK(t, s.Save(binding))
	for _, id := range []int64{1, 2, 3, 4, 5, 6, 7, 8} {
		requireStoreOK(t, s.Accept(id, []byte(`{}`)))
	}
	for _, id := range []int64{2, 3} {
		requireStoreOK(t, s.Mark(id, InboxSubmitted))
	}
	for id, state := range map[int64]InboxState{1: InboxDone, 2: InboxUncertain, 3: InboxUncertain, 4: InboxIgnored, 5: InboxCancelled, 7: InboxSubmitted, 8: InboxDone} {
		requireStoreOK(t, s.Mark(id, state))
	}
	for range 7 {
		requireStoreOK(t, s.Enqueue(2, 3, "message"))
	}
	for id, state := range map[int64]OutboxState{1: OutboxDone, 2: OutboxFailed, 3: OutboxUncertain, 4: OutboxCancelled, 6: OutboxSending, 7: OutboxDone} {
		if state != OutboxSending {
			requireStoreOK(t, s.MarkOutput(id, OutboxSending))
		}
		requireStoreOK(t, s.MarkOutput(id, state))
	}
	old := time.Now().AddDate(0, 0, -91).Unix()
	requireStoreOK(t, setMessageTimes(s, old, old, []int64{1, 2, 3, 4, 5, 6, 7}, []int64{1, 2, 3, 4, 5, 6}))
	result, err := s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 5 || result.Outbox != 4 {
		t.Fatalf("cleanup counts = %+v, want inbox=5 outbox=4", result)
	}
	for _, id := range []int64{6, 7, 8} {
		var state string
		requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state))
	}
	for _, id := range []int64{5, 6, 7} {
		var state string
		requireStoreOK(t, s.DB.QueryRow("SELECT state FROM outbox WHERE id=?", id).Scan(&state))
	}
	if _, err = s.Binding(binding.Bot, binding.Chat, binding.Thread); err != nil {
		t.Fatalf("message cleanup removed binding: %v", err)
	}
}

func TestCleanupMessagesRetainsProgressAssociationWithActiveOutbox(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.Accept(1, []byte(`{}`)))
	requireStoreOK(t, s.Mark(1, "submitted"))
	requireStoreOK(t, s.CompleteInboxWithReplies(context.Background(), 1, 2, 3, []string{"reply"}))
	requireStoreOK(t, s.SetProgressMessage(1, 2, 77))
	out, err := s.NextOutput()
	requireStoreOK(t, err)
	old := time.Now().AddDate(0, 0, -91).Unix()
	requireStoreOK(t, setMessageTimes(s, old, old, []int64{1}, []int64{out.ID}))
	result, err := s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 0 || result.Outbox != 0 {
		t.Fatalf("cleanup removed active progress association: %+v", result)
	}
	requireStoreOK(t, s.MarkOutput(out.ID, OutboxSending))
	requireStoreOK(t, s.MarkOutput(out.ID, "uncertain"))
	requireStoreOK(t, setMessageTimes(s, old, old, nil, []int64{out.ID}))
	result, err = s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 0 || result.Outbox != 0 {
		t.Fatalf("retention discarded undeleted terminal progress: %+v", result)
	}
	requireStoreOK(t, s.ClearProgressMessage(1, 77))
	result, err = s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 1 || result.Outbox != 1 {
		t.Fatalf("cleanup after progress deletion = %+v, want inbox=1 outbox=1", result)
	}
}

func TestCleanupMessagesRetainsExpiredTerminalProgressUntilDeletion(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	cases := []struct {
		id          int64
		state       string
		outboxState OutboxState
	}{
		{id: 1, state: "cancelled", outboxState: OutboxCancelled},
		{id: 2, state: "uncertain", outboxState: OutboxUncertain},
		{id: 3, state: "done", outboxState: OutboxFailed},
		{id: 4, state: "done", outboxState: OutboxUncertain},
	}
	old := time.Now().AddDate(0, 0, -91).Unix()
	for _, tc := range cases {
		requireStoreOK(t, s.Accept(tc.id, []byte(`{}`)))
		requireStoreOK(t, s.Mark(tc.id, "submitted"))
		var err error
		switch tc.state {
		case "cancelled":
			err = s.CompleteInboxCancelledWithReplies(context.Background(), tc.id, 7, 8, []string{"terminal"})
		case "uncertain":
			err = s.CompleteInboxUncertainWithReplies(context.Background(), tc.id, 7, 8, []string{"terminal"})
		default:
			err = s.CompleteInboxWithReplies(context.Background(), tc.id, 7, 8, []string{"terminal"})
		}
		requireStoreOK(t, err)
		out, err := s.NextOutput()
		requireStoreOK(t, err)
		requireStoreOK(t, s.MarkOutput(out.ID, OutboxSending))
		requireStoreOK(t, s.MarkOutput(out.ID, tc.outboxState))
		requireStoreOK(t, s.SetProgressMessage(tc.id, 7, tc.id+100))
		requireStoreOK(t, s.SetProgressMessage(tc.id, 7, tc.id+200))
		requireStoreOK(t, setMessageTimes(s, old, old, []int64{tc.id}, []int64{out.ID}))
	}
	result, err := s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 0 || result.Outbox != 0 {
		t.Fatalf("expired terminal progress was discarded: %+v", result)
	}
	for _, tc := range cases {
		requireStoreOK(t, s.ClearProgressMessage(tc.id, tc.id+100))
	}
	result, err = s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 0 || result.Outbox != 0 {
		t.Fatalf("retention discarded a root with another preview: %+v", result)
	}
	for _, tc := range cases {
		requireStoreOK(t, s.ClearProgressMessage(tc.id, tc.id+200))
	}
	result, err = s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != int64(len(cases)) || result.Outbox != int64(len(cases)) {
		t.Fatalf("expired terminal progress cleanup = %+v, want inbox=%d outbox=%d", result, len(cases), len(cases))
	}
	var remaining int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM progress_messages").Scan(&remaining))
	if remaining != 0 {
		t.Fatalf("expired progress associations remained: %d", remaining)
	}
}

func TestCleanupMessagesUsesLatestStateTransitionAndBatches(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	for id := int64(1); id <= 2_502; id++ {
		requireStoreOK(t, s.Accept(id, []byte(`{}`)))
		requireStoreOK(t, s.Mark(id, "done"))
	}
	old := time.Now().AddDate(0, 0, -120).Unix()
	requireStoreOK(t, setMessageTimes(s, old, old, nil, nil))
	updated := time.Now().Unix()
	_, err := s.DB.Exec("UPDATE inbox SET updated_at=? WHERE id=2502", updated)
	requireStoreOK(t, err)
	result, err := s.CleanupMessages(context.Background(), time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 2_501 || result.Outbox != 0 {
		t.Fatalf("batched cleanup result = %+v", result)
	}
	var state string
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=2502").Scan(&state))
}

func TestVersionSevenMigratesLastUsedAtWithoutChangingHistory(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "omp-telegram.db"))
	requireStoreOK(t, err)
	_, err = db.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY,value INTEGER NOT NULL);
CREATE TABLE bindings(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT NOT NULL,session TEXT NOT NULL,session_id TEXT NOT NULL DEFAULT '',generation INTEGER NOT NULL,running INTEGER NOT NULL DEFAULT 0,interrupted INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(bot,chat,thread));
CREATE TABLE startup_intents(bot INTEGER,chat INTEGER,thread INTEGER,kind TEXT NOT NULL CHECK(kind IN ('new','resume')),workspace TEXT NOT NULL,session TEXT NOT NULL,generation INTEGER NOT NULL,PRIMARY KEY(bot,chat,thread));
CREATE TABLE history(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT,session TEXT,generation INTEGER);
CREATE TABLE inbox(id INTEGER PRIMARY KEY,raw BLOB NOT NULL,state TEXT NOT NULL,reply_to INTEGER NOT NULL DEFAULT 0,progress_message_id INTEGER NOT NULL DEFAULT 0,created_at INTEGER NOT NULL DEFAULT 0,updated_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE outbox(id INTEGER PRIMARY KEY AUTOINCREMENT,inbox_id INTEGER NOT NULL DEFAULT 0,chat INTEGER,thread INTEGER,text TEXT NOT NULL,state TEXT NOT NULL,reply_to INTEGER NOT NULL DEFAULT 0,kind TEXT NOT NULL DEFAULT 'text',path TEXT NOT NULL DEFAULT '',name TEXT NOT NULL DEFAULT '',created_at INTEGER NOT NULL DEFAULT 0,updated_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX idx_inbox_state ON inbox(state,id);
CREATE INDEX idx_outbox_state ON outbox(state,id);
CREATE INDEX idx_outbox_inbox_state ON outbox(inbox_id,state);
INSERT INTO bindings(bot,chat,thread,workspace,session,session_id,generation,running,interrupted) VALUES(1,2,3,'/workspace','/sessions/old.jsonl','old-session',7,0,0);
INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(1,2,3,'/previous','/sessions/previous.jsonl',6);
PRAGMA user_version=7;`)
	requireStoreOK(t, err)
	requireStoreOK(t, db.Close())
	s := openTestStore(t, dir)
	requireNoActivityTable(t, s)
	var version int
	var lastUsed int64
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	requireStoreOK(t, s.DB.QueryRow("SELECT last_used_at FROM bindings WHERE bot=1 AND chat=2 AND thread=3").Scan(&lastUsed))
	if version != schemaVersion || lastUsed != 0 {
		t.Fatalf("v7 migration = version=%d last_used_at=%d, want version=%d and zero timestamp", version, lastUsed, schemaVersion)
	}
	var favoriteTableCount int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name='session_favorites'").Scan(&favoriteTableCount))
	if favoriteTableCount != 1 {
		t.Fatalf("v7 migration did not create session favorites table")
	}
	binding, err := s.Binding(1, 2, 3)
	requireStoreOK(t, err)
	if binding.Workspace != "/workspace" || binding.Session != "/sessions/old.jsonl" || binding.Generation != 7 {
		t.Fatalf("migration changed binding: %+v", binding)
	}
	var history int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=1 AND chat=2 AND thread=3").Scan(&history))
	if history != 1 {
		t.Fatalf("migration changed history row count: %d", history)
	}
}

func TestVersionTenMigratesServerRetryCountIndependently(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "omp-telegram.db"))
	requireStoreOK(t, err)
	_, err = db.Exec(`CREATE TABLE bindings(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT NOT NULL,session TEXT NOT NULL,session_id TEXT NOT NULL DEFAULT '',generation INTEGER NOT NULL,last_used_at INTEGER NOT NULL DEFAULT 0,running INTEGER NOT NULL DEFAULT 0,interrupted INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(bot,chat,thread));
CREATE TABLE startup_intents(bot INTEGER,chat INTEGER,thread INTEGER,kind TEXT NOT NULL CHECK(kind IN ('new','resume')),workspace TEXT NOT NULL,session TEXT NOT NULL,generation INTEGER NOT NULL,PRIMARY KEY(bot,chat,thread));
CREATE TABLE inbox(id INTEGER PRIMARY KEY,raw BLOB NOT NULL,state TEXT NOT NULL,reply_to INTEGER NOT NULL DEFAULT 0,progress_message_id INTEGER NOT NULL DEFAULT 0,created_at INTEGER NOT NULL DEFAULT 0,updated_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE outbox(id INTEGER PRIMARY KEY AUTOINCREMENT,inbox_id INTEGER NOT NULL DEFAULT 0,chat INTEGER,thread INTEGER,text TEXT NOT NULL,state TEXT NOT NULL,reply_to INTEGER NOT NULL DEFAULT 0,kind TEXT NOT NULL DEFAULT 'text',path TEXT NOT NULL DEFAULT '',name TEXT NOT NULL DEFAULT '',created_at INTEGER NOT NULL DEFAULT 0,updated_at INTEGER NOT NULL DEFAULT 0,next_attempt_at INTEGER NOT NULL DEFAULT 0,attempt_count INTEGER NOT NULL DEFAULT 0);
INSERT INTO outbox(id,chat,thread,text,state,next_attempt_at,attempt_count) VALUES(1,-10,11,'legacy retry','pending',123,11);
PRAGMA user_version=10;`)
	requireStoreOK(t, err)
	requireStoreOK(t, db.Close())
	s := openTestStore(t, dir)
	requireNoActivityTable(t, s)
	var version int
	requireStoreOK(t, s.DB.QueryRow("PRAGMA user_version").Scan(&version))
	out, err := s.NextOutput()
	requireStoreOK(t, err)
	if version != schemaVersion || out.ID != 1 || out.AttemptCount != 11 || out.ServerRetryCount != 0 || out.NextAttemptAt != 123 || out.Header != "" || out.MessageID != 0 {
		t.Fatalf("v10 retry migration = version %d, output %+v, want separate retry count initialized to zero", version, out)
	}
}

func TestBindingsForChatMergesPendingIntents(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	old := Binding{Bot: 1, Chat: 2, Thread: 10, Workspace: "/old", Session: "/sessions/old.jsonl", SessionID: "old-session", Generation: 3, LastUsedAt: time.Now().Add(-12 * 24 * time.Hour).Unix(), Running: true}
	requireStoreOK(t, s.Save(old))
	requireStoreOK(t, s.PrepareStart(old, StartIntent{Bot: 1, Chat: 2, Thread: 10, Kind: "resume", Workspace: "/old", Session: "old-session", Generation: 4}))
	requireStoreOK(t, s.PrepareStart(Binding{Bot: 1, Chat: 2, Thread: 20}, StartIntent{Bot: 1, Chat: 2, Thread: 20, Kind: "new", Workspace: "/new", Generation: 1}))
	requireStoreOK(t, s.Save(Binding{Bot: 1, Chat: 99, Thread: 30, Workspace: "/other", Generation: 1}))
	entries, err := s.BindingsForChat(1, 2)
	requireStoreOK(t, err)
	if len(entries) != 2 || entries[0].Binding == nil || entries[0].Intent == nil || entries[1].Binding != nil || entries[1].Intent == nil {
		t.Fatalf("merged binding entries = %+v", entries)
	}
	if entries[0].Binding.Thread != 10 || entries[0].Intent.Kind != "resume" || entries[0].Binding.LastUsedAt != old.LastUsedAt {
		t.Fatalf("pending resume entry = %+v", entries[0])
	}
	if entries[1].Intent.Thread != 20 || entries[1].Intent.Kind != "new" || entries[1].Intent.Workspace != "/new" {
		t.Fatalf("pending new entry = %+v", entries[1])
	}
}

func TestTouchAndDeleteClosedBindingFenceGeneration(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	first := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/one", Session: "/sessions/one.jsonl", Generation: 1}
	requireStoreOK(t, s.Save(first))
	second := first
	second.Generation = 2
	second.Session = "/sessions/two.jsonl"
	requireStoreOK(t, s.SetPinnedSession(1, 2, 3, "/one", "pinned-session", true))
	requireStoreOK(t, s.Save(second))
	usedAt := int64(1_000_000_123)
	changed, err := s.TouchBinding(1, 2, 3, first.Generation, usedAt)
	requireStoreOK(t, err)
	if changed {
		t.Fatal("stale generation was touched")
	}
	changed, err = s.TouchBinding(1, 2, 3, second.Generation, usedAt)
	requireStoreOK(t, err)
	if !changed {
		t.Fatal("current generation was not touched")
	}
	current, err := s.Binding(1, 2, 3)
	requireStoreOK(t, err)
	if current.LastUsedAt != usedAt {
		t.Fatalf("touch persisted timestamp %d, want %d", current.LastUsedAt, usedAt)
	}
	deleted, err := s.DeleteClosedBinding(1, 2, 3, first.Generation)
	requireStoreOK(t, err)
	if deleted {
		t.Fatal("stale generation deleted current binding")
	}
	deleted, err = s.DeleteClosedBinding(1, 2, 3, second.Generation)
	requireStoreOK(t, err)
	if !deleted {
		t.Fatal("closed binding was not deleted")
	}
	if _, err = s.Binding(1, 2, 3); err != sql.ErrNoRows {
		t.Fatalf("deleted binding lookup = %v", err)
	}
	var history int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=1 AND chat=2 AND thread=3").Scan(&history))
	if history != 0 {
		t.Fatalf("binding history survived deletion: %d", history)
	}
	pinned, err := s.PinnedSessions(1, 2, 3, "/one")
	requireStoreOK(t, err)
	if len(pinned) != 0 {
		t.Fatalf("binding deletion left pinned sessions: %+v", pinned)
	}
	third := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/three", Session: "/sessions/three.jsonl", Generation: 3}
	requireStoreOK(t, s.Save(third))
	requireStoreOK(t, s.PrepareStart(third, StartIntent{Bot: 1, Chat: 2, Thread: 3, Kind: "new", Workspace: "/four", Generation: 4}))
	deleted, err = s.DeleteClosedBinding(1, 2, 3, third.Generation)
	requireStoreOK(t, err)
	if deleted {
		t.Fatal("pending transition binding was deleted")
	}
	if _, err = s.Binding(1, 2, 3); err != nil {
		t.Fatalf("pending binding disappeared: %v", err)
	}
}

func TestPinnedSessionsAreScopedAndIdempotent(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.SetPinnedSession(1, 2, 3, "/workspace", "ABCD-SESSION", true))
	requireStoreOK(t, s.SetPinnedSession(1, 2, 3, "/workspace", "abcd-session", true))
	pinned, err := s.PinnedSessions(1, 2, 3, "/workspace")
	requireStoreOK(t, err)
	if len(pinned) != 1 {
		t.Fatalf("duplicate pinned session rows = %d, want 1", len(pinned))
	}
	if _, ok := pinned["abcd-session"]; !ok {
		t.Fatalf("pinned session identity = %+v", pinned)
	}
	for _, scope := range []struct {
		bot, chat, thread int64
		workspace         string
	}{{1, 2, 4, "/workspace"}, {1, 2, 3, "/other"}, {2, 2, 3, "/workspace"}} {
		scoped, err := s.PinnedSessions(scope.bot, scope.chat, scope.thread, scope.workspace)
		requireStoreOK(t, err)
		if len(scoped) != 0 {
			t.Fatalf("pinned session leaked into scope %+v: %+v", scope, scoped)
		}
	}
	requireStoreOK(t, s.SetPinnedSession(1, 2, 3, "/workspace", "ABCD-SESSION", false))
	pinned, err = s.PinnedSessions(1, 2, 3, "/workspace")
	requireStoreOK(t, err)
	if len(pinned) != 0 {
		t.Fatalf("unpinned session remained: %+v", pinned)
	}
}

func TestDeleteSessionReferencesRemovesReleasedBindingsAndMetadata(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	first := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/one", Session: "/sessions/abcd-session.jsonl", SessionID: "abcd-session", Generation: 1}
	second := Binding{Bot: 1, Chat: 4, Thread: 5, Workspace: "/two", Session: "/alias/abcd-session.jsonl", SessionID: "ABCD-SESSION", Generation: 2}
	other := Binding{Bot: 1, Chat: 6, Thread: 7, Workspace: "/other", Session: "/copies/abcd-session.jsonl", SessionID: "abcd-session", Generation: 3}
	otherBot := Binding{Bot: 2, Chat: 2, Thread: 3, Workspace: "/bot-two", Session: "/sessions/abcd-session.jsonl", SessionID: "abcd-session", Generation: 1}
	otherID := Binding{Bot: 1, Chat: 2, Thread: 4, Workspace: "/one", Session: first.Session, SessionID: "different-id", Generation: 1}
	historyOnly := "/history-alias/ABCD-SESSION.jsonl"
	for _, binding := range []Binding{first, second, other, otherBot, otherID} {
		requireStoreOK(t, s.Save(binding))
	}
	for _, row := range []struct {
		bot, chat, thread int64
		workspace, path   string
		generation        int64
	}{
		{1, 2, 3, "/one", "/sessions/abcd-session.jsonl", 1},
		{1, 4, 5, "/two", historyOnly, 1},
		{1, 2, 3, "/one", "/sessions/previous.jsonl", 0},
		{1, 6, 7, "/other", "/copies/abcd-session.jsonl", 3},
		{2, 2, 3, "/bot-two", "/sessions/abcd-session.jsonl", 1},
		{2, 4, 5, "/bot-two", "/other-bot/abcd-session.jsonl", 1},
	} {
		_, err := s.DB.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) VALUES(?,?,?,?,?,?)", row.bot, row.chat, row.thread, row.workspace, row.path, row.generation)
		requireStoreOK(t, err)
	}
	for _, scope := range []struct {
		bot, chat, thread int64
		workspace         string
	}{
		{1, 2, 3, "/one"},
		{1, 4, 5, "/two"},
		{1, 6, 7, "/other"},
		{2, 2, 3, "/bot-two"},
	} {
		requireStoreOK(t, s.SetPinnedSession(scope.bot, scope.chat, scope.thread, scope.workspace, "abcd-session", true))
	}
	_, err := s.DB.Exec("INSERT INTO session_favorites(bot,chat,thread,workspace,session_id) VALUES(?,?,?,?,?)", 1, 4, 5, "/two", "ABCD-SESSION")
	requireStoreOK(t, err)
	requireStoreOK(t, s.SetPinnedSession(1, 2, 3, "/one", "other-session", true))
	candidates, err := s.SessionReferencePaths(context.Background(), 1, "AbCd-SeSsIoN", first.Session)
	requireStoreOK(t, err)
	wantCandidates := []string{first.Session, second.Session, other.Session, historyOnly}
	slices.Sort(candidates)
	slices.Sort(wantCandidates)
	if !slices.Equal(candidates, wantCandidates) {
		t.Fatalf("saved path candidates = %v, want %v", candidates, wantCandidates)
	}
	deleted, err := s.DeleteSessionReferences(1, "AbCd-SeSsIoN", []string{first.Session, second.Session, historyOnly})
	requireStoreOK(t, err)
	if deleted != 2 {
		t.Fatalf("deleted bindings = %d, want 2", deleted)
	}
	if _, err := s.DeleteSessionReferences(1, "", []string{first.Session}); err == nil {
		t.Fatal("empty session ID accepted")
	}
	if _, err := s.DeleteSessionReferences(1, first.SessionID, []string{""}); err == nil {
		t.Fatal("unknown file path accepted")
	}
	for _, binding := range []Binding{first, second} {
		if _, err := s.Binding(binding.Bot, binding.Chat, binding.Thread); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("deleted binding %+v remained: %v", binding, err)
		}
	}
	for _, binding := range []Binding{other, otherBot, otherID} {
		got, err := s.Binding(binding.Bot, binding.Chat, binding.Thread)
		requireStoreOK(t, err)
		if got != binding {
			t.Fatalf("unrelated binding changed from %+v to %+v", binding, got)
		}
	}
	var count int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM session_favorites WHERE bot=1 AND session_id=? COLLATE NOCASE", "abcd-session").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Fatalf("ID-only pins = %d, want all four to survive deletion", count)
	}
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM session_favorites WHERE bot=2 AND session_id=? COLLATE NOCASE", "abcd-session").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("other bot pins = %d, want 1", count)
	}
	for _, check := range []struct {
		bot  int64
		path string
		want int
	}{
		{1, "/sessions/abcd-session.jsonl", 0},
		{1, second.Session, 0},
		{1, historyOnly, 0},
		{1, "/sessions/previous.jsonl", 1},
		{1, "/copies/abcd-session.jsonl", 1},
		{2, "/sessions/abcd-session.jsonl", 1},
	} {
		if err := s.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", check.bot, check.path).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != check.want {
			t.Fatalf("history rows for bot=%d path=%q = %d, want %d", check.bot, check.path, count, check.want)
		}
	}
	got, err := s.PinnedSessions(1, 2, 3, "/one")
	requireStoreOK(t, err)
	if len(got) != 2 {
		t.Fatalf("native deletion changed ID-only pins: %+v", got)
	}
	if _, ok := got["other-session"]; !ok {
		t.Fatalf("unrelated pin missing: %+v", got)
	}
}

func TestDeleteSessionReferencesLargeBatchPreservesExactPaths(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	first := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/one", Session: "/sessions/quote\"-\\.jsonl", SessionID: "abcd1234", Generation: 1}
	last := Binding{Bot: 1, Chat: 2, Thread: 4, Workspace: "/two", Session: "/sessions/byte-\xff.jsonl", SessionID: first.SessionID, Generation: 1}
	other := Binding{Bot: 1, Chat: 2, Thread: 5, Workspace: "/two", Session: "/sessions/byte-\uFFFD.jsonl", SessionID: first.SessionID, Generation: 1}
	for _, b := range []Binding{first, last, other} {
		requireStoreOK(t, s.Save(b))
		requireStoreOK(t, s.Save(b)) // Archive each path as well.
	}
	// Exceed SQLite's default variable limit; both ends of the batch must be considered.
	paths := make([]string, 33_000)
	for i := range paths {
		paths[i] = "/other/" + strconv.Itoa(i)
	}
	paths[0], paths[1], paths[len(paths)-1] = first.Session, first.Session, last.Session
	count, err := s.DeleteSessionReferences(first.Bot, first.SessionID, paths)
	requireStoreOK(t, err)
	if count != 2 {
		t.Fatalf("removed %d bindings, want 2", count)
	}
	for _, b := range []Binding{first, last} {
		if _, err := s.Binding(b.Bot, b.Chat, b.Thread); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("binding for %q remained: %v", b.Session, err)
		}
	}
	got, err := s.Binding(other.Bot, other.Chat, other.Thread)
	requireStoreOK(t, err)
	if got != other {
		t.Fatalf("unlisted binding changed: %+v", got)
	}
	var historyPath string
	var historyCount int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*), MIN(session) FROM history").Scan(&historyCount, &historyPath))
	if historyCount != 1 || historyPath != other.Session {
		t.Fatalf("history = %d rows, first path %q; want only %q", historyCount, historyPath, other.Session)
	}
}

func TestDeleteSessionReferencesRollsBackAcrossAliases(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	first := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/one", Session: "/native/abcd1234.jsonl", SessionID: "abcd1234", Generation: 1}
	second := Binding{Bot: 1, Chat: 2, Thread: 4, Workspace: "/two", Session: "/alias/abcd1234.jsonl", SessionID: "abcd1234", Generation: 1}
	for _, b := range []Binding{first, second} {
		requireStoreOK(t, s.Save(b))
		requireStoreOK(t, s.Save(b)) // Archive one previous binding for each path.
		requireStoreOK(t, s.SetPinnedSession(b.Bot, b.Chat, b.Thread, b.Workspace, b.SessionID, true))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if count, err := s.DeleteMissingSessionReferences(ctx, first.Bot, first.SessionID, first.Session); count != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled missing-file cleanup = %d, %v", count, err)
	}
	if count, err := s.DeleteMissingSessionReferences(context.Background(), first.Bot, first.SessionID, first.Session); count != 0 || !errors.Is(err, ErrSessionPathConflict) {
		t.Fatalf("conflicting missing-file cleanup = %d, %v", count, err)
	}
	if count, err := s.DeleteBoundSessionReferences(first.Bot, first.SessionID, first.Session); count != 0 || !errors.Is(err, ErrSessionPathConflict) {
		t.Fatalf("conflicting bound cleanup = %d, %v", count, err)
	}
	_, err := s.DB.Exec(`CREATE TRIGGER fail_alias_cleanup BEFORE DELETE ON bindings WHEN OLD.thread=4 BEGIN SELECT RAISE(ABORT, 'alias cleanup failed'); END`)
	requireStoreOK(t, err)
	if count, err := s.DeleteSessionReferences(1, first.SessionID, []string{first.Session, second.Session}); err == nil || count != 0 {
		t.Fatalf("failed alias cleanup = %d, %v", count, err)
	}
	for _, b := range []Binding{first, second} {
		got, err := s.Binding(b.Bot, b.Chat, b.Thread)
		requireStoreOK(t, err)
		if got != b {
			t.Fatalf("binding changed when alias cleanup failed: %+v", got)
		}
		var history int
		requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", b.Bot, b.Session).Scan(&history))
		if history != 1 {
			t.Fatalf("history for %q = %d, want 1", b.Session, history)
		}
		pins, err := s.PinnedSessions(b.Bot, b.Chat, b.Thread, b.Workspace)
		requireStoreOK(t, err)
		if _, ok := pins[b.SessionID]; !ok {
			t.Fatalf("pin for %q lost across failed cleanup", b.Session)
		}
	}
}

func TestSettleSessionReferencesAcquiresSQLiteWriterBeforeVerification(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	b := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: dir, Session: filepath.Join(dir, "session"), SessionID: "abcd1234", Generation: 1}
	requireStoreOK(t, s.Save(b))
	// This is a different connection and file-level writer, not a checkout
	// of the store's sole connection. A deferred BEGIN could still verify.
	writer, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(dir, "omp-telegram.db")}).String())
	requireStoreOK(t, err)
	defer writer.Close()
	conn, err := writer.Conn(t.Context())
	requireStoreOK(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	requireStoreOK(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	count, paths, err := s.SettleSessionReferences(ctx, b.Bot, b.SessionID, []string{b.Session}, true, func(string, bool) (bool, error) {
		t.Error("accepted a filesystem verification while another connection was the SQLite writer")
		return true, nil
	}, func() error {
		t.Error("attempted to publish reference cleanup without the write reservation")
		return nil
	})
	if err == nil || count != 0 || len(paths) != 0 {
		t.Fatalf("settlement without a write reservation returned %d, %v, %v", count, paths, err)
	}
	_, err = conn.ExecContext(t.Context(), "ROLLBACK")
	requireStoreOK(t, err)
	saved, err := s.Binding(b.Bot, b.Chat, b.Thread)
	requireStoreOK(t, err)
	if saved != b {
		t.Fatalf("contended settlement changed the binding: %+v", saved)
	}
	count, paths, err = s.SettleSessionReferences(t.Context(), b.Bot, b.SessionID, []string{b.Session}, true, func(path string, primary bool) (bool, error) {
		return path == b.Session && primary, nil
	}, func() error { return nil })
	requireStoreOK(t, err)
	if count != 1 || !slices.Equal(paths, []string{b.Session}) {
		t.Fatalf("settlement after writer released returned %d, %v", count, paths)
	}
}

func TestSettleSessionReferencesConsumesEachProofBeforeContinuingAndRollsBack(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	files := []string{"/primary/session", "/alias/session", "/later/session"}
	var bindings []Binding
	for i, path := range files {
		b := Binding{Bot: 1, Chat: 2, Thread: int64(i + 1), Workspace: "/workspace", Session: path, SessionID: "abcd1234", Generation: 1}
		requireStoreOK(t, s.Save(b))
		requireStoreOK(t, s.Save(b)) // Archive each path as well.
		bindings = append(bindings, b)
	}
	_, err := s.DB.Exec(`CREATE TRIGGER fail_session_alias BEFORE DELETE ON bindings WHEN OLD.thread=2 BEGIN SELECT RAISE(ABORT, 'alias cleanup failed'); END`)
	requireStoreOK(t, err)
	var proved []string
	count, settled, err := s.SettleSessionReferences(t.Context(), 1, bindings[0].SessionID, files, false, func(path string, _ bool) (bool, error) {
		proved = append(proved, path)
		return true, nil
	}, func() error {
		t.Error("attempted to publish reference cleanup after the alias DELETE failed")
		return nil
	})
	if err == nil || count != 0 || len(settled) != 0 || !slices.Equal(proved, files[:2]) {
		t.Fatalf("failed alias settlement returned %d, %v, %v after verifying %v", count, settled, err, proved)
	}
	for _, b := range bindings {
		saved, err := s.Binding(b.Bot, b.Chat, b.Thread)
		requireStoreOK(t, err)
		var history int
		requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM history WHERE bot=? AND session=?", b.Bot, b.Session).Scan(&history))
		if saved != b || history != 1 {
			t.Errorf("failed alias cleanup partly committed for %q: %+v, %d history rows", b.Session, saved, history)
		}
	}
}

func TestPinnedSessionGenerationFence(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	first := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/one", Generation: 1}
	requireStoreOK(t, s.Save(first))
	changed, err := s.SetPinnedSessionIfGeneration(1, 2, 3, 1, "/one", "abcd-session", true)
	requireStoreOK(t, err)
	if !changed {
		t.Fatal("current generation did not update pinned session")
	}
	second := first
	second.Generation = 2
	second.Workspace = "/two"
	requireStoreOK(t, s.Save(second))
	changed, err = s.SetPinnedSessionIfGeneration(1, 2, 3, 1, "/one", "abcd-session", false)
	requireStoreOK(t, err)
	if changed {
		t.Fatal("stale generation changed pinned session")
	}
	pinned, err := s.PinnedSessions(1, 2, 3, "/one")
	requireStoreOK(t, err)
	if _, ok := pinned["abcd-session"]; !ok {
		t.Fatalf("stale generation removed pinned session: %+v", pinned)
	}
}

func TestPrepareStartRejectsDeletedClosedBinding(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	previous := Binding{Bot: 1, Chat: 2, Thread: 3, Workspace: "/one", Session: "/sessions/one.jsonl", Generation: 1}
	requireStoreOK(t, s.Save(previous))
	deleted, err := s.DeleteClosedBinding(previous.Bot, previous.Chat, previous.Thread, previous.Generation)
	requireStoreOK(t, err)
	if !deleted {
		t.Fatal("closed binding was not deleted")
	}
	intent := StartIntent{Bot: previous.Bot, Chat: previous.Chat, Thread: previous.Thread, Kind: "resume", Workspace: previous.Workspace, Session: "old-session", Generation: 2}
	if err = s.PrepareStart(previous, intent); err == nil {
		t.Fatal("startup intent recreated a deleted binding")
	}
	intents, err := s.PendingStarts(previous.Bot)
	requireStoreOK(t, err)
	if len(intents) != 0 {
		t.Fatalf("failed stale start left pending intents: %+v", intents)
	}

	first := Binding{Bot: 1, Chat: 2, Thread: 4}
	newIntent := StartIntent{Bot: first.Bot, Chat: first.Chat, Thread: first.Thread, Kind: "new", Workspace: "/new", Generation: 1}
	requireStoreOK(t, s.PrepareStart(first, newIntent))

	existing := Binding{Bot: 1, Chat: 2, Thread: 5, Generation: 1}
	requireStoreOK(t, s.Save(existing))
	if err = s.PrepareStart(Binding{Bot: existing.Bot, Chat: existing.Chat, Thread: existing.Thread}, StartIntent{Bot: existing.Bot, Chat: existing.Chat, Thread: existing.Thread, Kind: "new", Workspace: "/other", Generation: 1}); err == nil {
		t.Fatal("generation-zero startup ignored an existing binding")
	}
}

func setMessageTimes(s *Store, created, updated int64, inbox, outbox []int64) error {
	if inbox == nil {
		_, err := s.DB.Exec("UPDATE inbox SET created_at=?,updated_at=?", created, updated)
		if err != nil {
			return err
		}
	} else {
		for _, id := range inbox {
			if _, err := s.DB.Exec("UPDATE inbox SET created_at=?,updated_at=? WHERE id=?", created, updated, id); err != nil {
				return err
			}
		}
	}
	if outbox == nil {
		return nil
	}
	for _, id := range outbox {
		if _, err := s.DB.Exec("UPDATE outbox SET created_at=?,updated_at=? WHERE id=?", created, updated, id); err != nil {
			return err
		}
	}
	return nil
}

func TestOnlyFirstTextReplyQuotesRootAcrossAppendsAndCompletion(t *testing.T) {
	for _, assistant := range []bool{false, true} {
		t.Run(strconv.FormatBool(assistant), func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			ctx := context.Background()
			requireStoreOK(t, s.Accept(10, []byte(`{}`)))
			requireStoreOK(t, s.Submit(10, 42))
			appendReplies := func(replies []string) error {
				if assistant {
					_, err := s.AppendAssistantReplies(ctx, 10, 7, 8, replies, "status")
					return err
				}
				return s.AppendInboxReplies(ctx, 10, 7, 8, replies)
			}
			requireStoreOK(t, appendReplies(nil))
			_, err := s.DB.Exec(`CREATE TRIGGER reject_quote_reply BEFORE INSERT ON outbox WHEN NEW.text='rejected' BEGIN SELECT RAISE(FAIL,'injected reply failure'); END`)
			requireStoreOK(t, err)
			if err := appendReplies([]string{"rolled back append", "rejected"}); err == nil {
				t.Fatal("append ignored a failed split part")
			}
			if err := s.CompleteInboxWithReplies(ctx, 10, 7, 8, []string{"rolled back completion", "rejected"}); err == nil {
				t.Fatal("completion ignored a failed split part")
			}
			consume := func(replies []string, firstReplyTo int64) {
				t.Helper()
				for i, text := range replies {
					out, err := s.ClaimNextOutput(ctx, time.Now().Unix())
					requireStoreOK(t, err)
					var replyTo int64
					if i == 0 {
						replyTo = firstReplyTo
					}
					if out.Text != text || out.ReplyTo != replyTo || out.InboxID != 10 {
						t.Fatalf("text reply = %+v, want %q replying to %d with original owner", out, text, replyTo)
					}
					requireStoreOK(t, s.MarkOutputDelivered(out.ID, out.ID+100, out.Header, ""))
				}
			}
			first := []string{"first body", "first split part"}
			requireStoreOK(t, appendReplies(first))
			consume(first, 42)
			second := []string{"second body", "second split part"}
			requireStoreOK(t, appendReplies(second))
			final := []string{"final body", "final split part"}
			requireStoreOK(t, s.CompleteInboxWithReplies(ctx, 10, 7, 8, final))
			consume(second, 0)
			consume(final, 0)
			var rootReplyTo int64
			requireStoreOK(t, s.DB.QueryRow("SELECT reply_to FROM inbox WHERE id=10").Scan(&rootReplyTo))
			if rootReplyTo != 42 {
				t.Fatalf("presentation policy changed root identity: %d", rootReplyTo)
			}
		})
	}
}

func TestAssistantHeaderUpdatesBeforeDuringAndAfterSend(t *testing.T) {
	for _, transition := range []struct {
		name, initial, updated string
	}{
		{"replace", "initial", "updated"},
		{"add", "", "updated"},
		{"remove", "initial", ""},
	} {
		for _, stage := range []string{"before", "during", "after"} {
			t.Run(transition.name+"/"+stage, func(t *testing.T) {
				s := openTestStore(t, t.TempDir())
				ctx := context.Background()
				requireStoreOK(t, s.Accept(10, []byte(`{}`)))
				requireStoreOK(t, s.Submit(10, 42))
				const body = "  immutable 正文🙂\n\nlast line  "
				id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{body, "second page"}, transition.initial)
				requireStoreOK(t, err)
				if id <= 0 {
					t.Fatalf("assistant output ID = %d", id)
				}
				if stage == "before" {
					requireStoreOK(t, s.SetAssistantHeader(ctx, id, transition.updated))
				}
				out, err := s.ClaimNextOutput(ctx, time.Now().Unix())
				requireStoreOK(t, err)
				wantHeader := transition.initial
				if stage == "before" {
					wantHeader = transition.updated
				}
				if out.ID != id || out.Text != body || out.Header != wantHeader || !out.HeaderEditable || out.ReplyTo != 42 || out.MessageID != 0 {
					t.Fatalf("claimed assistant output = %+v", out)
				}
				if stage == "during" {
					requireStoreOK(t, s.SetAssistantHeader(ctx, id, transition.updated))
				}
				requireStoreOK(t, s.MarkOutputDelivered(id, 100, out.Header, ""))
				if stage == "after" {
					requireStoreOK(t, s.SetAssistantHeader(ctx, id, transition.updated))
				}
				header, err := s.NextAssistantHeader()
				if stage == "before" {
					if !errors.Is(err, sql.ErrNoRows) {
						t.Fatalf("already-sent latest header became pending: %+v, %v", header, err)
					}
				} else {
					requireStoreOK(t, err)
					if header.ID != id || header.Text != body || header.Header != transition.updated || !header.HeaderEditable || header.MessageID != 100 {
						t.Fatalf("status-only delivery = %+v", header)
					}
					requireStoreOK(t, s.MarkAssistantHeaderDelivered(id, header.Header, ""))
				}
				var storedBody, state string
				requireStoreOK(t, s.DB.QueryRow("SELECT text FROM outbox WHERE id=?", id).Scan(&storedBody))
				requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
				if storedBody != body || state != "submitted" {
					t.Fatalf("header delivery changed body/owner: %q/%q", storedBody, state)
				}
				second, err := s.ClaimNextOutput(ctx, time.Now().Unix())
				requireStoreOK(t, err)
				if second.Text != "second page" || second.Header != "" || second.HeaderEditable || second.ReplyTo != 0 {
					t.Fatalf("continuation page acquired a header or repeated the original quote: %+v", second)
				}
				if err := s.SetAssistantHeader(ctx, second.ID, "not first"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("split continuation accepted header: %v", err)
				}
				requireStoreOK(t, s.MarkOutputDelivered(second.ID, 101, "", ""))
				if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("body was replayed after header update: %v", err)
				}
				if _, err := s.NextAssistantHeader(); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("settled header remained pending: %v", err)
				}
				if err := s.MarkOutputDelivered(id, 102, transition.updated, ""); !errors.Is(err, ErrOutboxStateTransition) {
					t.Fatalf("duplicate body delivery transition = %v", err)
				}
			})
		}
	}
}

func TestAssistantHeaderSnapshotCASAndRestart(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	ctx := context.Background()
	requireStoreOK(t, s.Accept(10, []byte(`{}`)))
	requireStoreOK(t, s.Submit(10, 42))
	var ids []int64
	for _, body := range []string{"first immutable body", "second immutable body"} {
		id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{body}, "initial")
		requireStoreOK(t, err)
		ids = append(ids, id)
		out, err := s.ClaimNextOutput(ctx, time.Now().Unix())
		requireStoreOK(t, err)
		requireStoreOK(t, s.MarkOutputDelivered(out.ID, id+100, out.Header, ""))
		requireStoreOK(t, s.SetAssistantHeader(ctx, id, "snapshot one"))
	}
	first, err := s.NextAssistantHeader()
	requireStoreOK(t, err)
	if first.ID != ids[0] {
		t.Fatalf("oldest header = %+v, want ID %d", first, ids[0])
	}
	requireStoreOK(t, s.SetAssistantHeader(ctx, first.ID, "snapshot two"))
	requireStoreOK(t, s.MarkAssistantHeaderDelivered(first.ID, first.Header, ""))
	first, err = s.NextAssistantHeader()
	requireStoreOK(t, err)
	if first.ID != ids[0] || first.Header != "snapshot two" {
		t.Fatalf("old snapshot cleared a new update: %+v", first)
	}
	requireStoreOK(t, s.MarkAssistantHeaderDelivered(first.ID, first.Header, ""))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	second, err := s.NextAssistantHeader()
	requireStoreOK(t, err)
	if second.ID != ids[1] || second.Text != "second immutable body" || second.Header != "snapshot one" || second.MessageID != second.ID+100 {
		t.Fatalf("restarted header delivery = %+v", second)
	}
	requireStoreOK(t, s.MarkAssistantHeaderDelivered(second.ID, second.Header, ""))
	if _, err := s.NextAssistantHeader(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("settled status header remained pending: %v", err)
	}
	if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("restart replayed delivered assistant body: %v", err)
	}
}

func TestAssistantHeaderSendingRecoveryDoesNotGuessDelivery(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir)
	ctx := context.Background()
	requireStoreOK(t, s.Accept(10, []byte(`{}`)))
	requireStoreOK(t, s.Submit(10, 42))
	id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{"possibly delivered body"}, "initial")
	requireStoreOK(t, err)
	_, err = s.ClaimNextOutput(ctx, time.Now().Unix())
	requireStoreOK(t, err)
	requireStoreOK(t, s.SetAssistantHeader(ctx, id, "late status"))
	requireStoreOK(t, s.Close())
	s = openTestStore(t, dir)
	var state, body string
	var messageID int64
	requireStoreOK(t, s.DB.QueryRow("SELECT state,text,message_id FROM outbox WHERE id=?", id).Scan(&state, &body, &messageID))
	if state != "uncertain" || body != "possibly delivered body" || messageID != 0 {
		t.Fatalf("ambiguous recovery guessed delivery: %q/%q/%d", state, body, messageID)
	}
	if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ambiguous body was replayed: %v", err)
	}
	if _, err := s.NextAssistantHeader(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("header edit guessed a Telegram message ID: %v", err)
	}
	old := time.Now().AddDate(0, 0, -91).Unix()
	requireStoreOK(t, setMessageTimes(s, old, old, []int64{10}, []int64{id}))
	result, err := s.CleanupMessages(ctx, time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Inbox != 1 || result.Outbox != 1 {
		t.Fatalf("ambiguous body did not expire after recovery: %+v", result)
	}
}

func TestCleanupMessagesReleasesUndeliverableAssistantHeaders(t *testing.T) {
	for _, state := range []OutboxState{OutboxFailed, OutboxUncertain, OutboxCancelled, OutboxSent, OutboxDone} {
		for _, stage := range []string{"before", "after"} {
			for _, update := range []string{"status", "completion"} {
				t.Run(string(state)+"/"+stage+"/"+update, func(t *testing.T) {
					s := openTestStore(t, t.TempDir())
					ctx := context.Background()
					requireStoreOK(t, s.Accept(10, []byte(`{}`)))
					requireStoreOK(t, s.Submit(10, 42))
					id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{"undeliverable body"}, "initial")
					requireStoreOK(t, err)
					_, err = s.ClaimNextOutput(ctx, time.Now().Unix())
					requireStoreOK(t, err)
					if stage == "after" {
						requireStoreOK(t, s.MarkOutput(id, state))
					}
					if update == "completion" {
						_, err = s.CompleteInboxWithAssistantHeader(ctx, 10, 7, 8, id, "final", nil)
						requireStoreOK(t, err)
					} else {
						requireStoreOK(t, s.SetAssistantHeader(ctx, id, "final"))
						requireStoreOK(t, s.FinishSubmitted(10, InboxDone))
					}
					if stage == "before" {
						requireStoreOK(t, s.MarkOutput(id, state))
					}
					if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
						t.Fatalf("terminal assistant body became replayable: %v", err)
					}
					if _, err := s.NextAssistantHeader(); !errors.Is(err, sql.ErrNoRows) {
						t.Fatalf("undeliverable body acquired an editable header: %v", err)
					}
					old := time.Now().AddDate(0, 0, -91).Unix()
					requireStoreOK(t, setMessageTimes(s, old, old, []int64{10}, []int64{id}))
					result, err := s.CleanupMessages(ctx, time.Now().AddDate(0, 0, -90).Unix())
					requireStoreOK(t, err)
					if result.Inbox != 1 || result.Outbox != 1 {
						t.Fatalf("undeliverable assistant body did not expire: %+v", result)
					}
				})
			}
		}
	}
}

func TestCleanupMessagesRetainsActiveAssistantBodies(t *testing.T) {
	for _, state := range []OutboxState{OutboxPending, OutboxSending} {
		t.Run(string(state), func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			ctx := context.Background()
			requireStoreOK(t, s.Accept(10, []byte(`{}`)))
			requireStoreOK(t, s.Submit(10, 42))
			id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{"active immutable body"}, "initial")
			requireStoreOK(t, err)
			if state == OutboxSending {
				_, err = s.ClaimNextOutput(ctx, time.Now().Unix())
				requireStoreOK(t, err)
			}
			_, err = s.CompleteInboxWithAssistantHeader(ctx, 10, 7, 8, id, "final", nil)
			requireStoreOK(t, err)
			old := time.Now().AddDate(0, 0, -91).Unix()
			requireStoreOK(t, setMessageTimes(s, old, old, []int64{10}, []int64{id}))
			result, err := s.CleanupMessages(ctx, time.Now().AddDate(0, 0, -90).Unix())
			requireStoreOK(t, err)
			if result.Outbox != 0 {
				t.Fatalf("active assistant body expired: %+v", result)
			}
			if state == OutboxPending {
				out, err := s.ClaimNextOutput(ctx, time.Now().Unix())
				requireStoreOK(t, err)
				if out.ID != id || out.Text != "active immutable body" || out.Header != "final" {
					t.Fatalf("retained pending body changed: %+v", out)
				}
			} else {
				requireStoreOK(t, s.MarkOutputDelivered(id, 100, "initial", ""))
				out, err := s.NextAssistantHeader()
				requireStoreOK(t, err)
				if out.ID != id || out.Text != "active immutable body" || out.Header != "final" || out.MessageID != 100 {
					t.Fatalf("retained sending body lost its header update: %+v", out)
				}
			}
		})
	}
}

func TestAssistantHeaderDoesNotModifyOrdinaryOutputAndSurvivesRetention(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	ctx := context.Background()
	requireStoreOK(t, s.Enqueue(7, 8, "ordinary text"))
	ordinary, err := s.ClaimNextOutput(ctx, time.Now().Unix())
	requireStoreOK(t, err)
	if err := s.SetAssistantHeader(ctx, ordinary.ID, "not assistant"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ordinary output accepted assistant header: %v", err)
	}
	requireStoreOK(t, s.MarkOutputDelivered(ordinary.ID, 90, "", ""))
	requireStoreOK(t, s.Accept(10, []byte(`{}`)))
	requireStoreOK(t, s.Submit(10, 42))
	id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{"retained immutable body"}, "initial")
	requireStoreOK(t, err)
	out, err := s.ClaimNextOutput(ctx, time.Now().Unix())
	requireStoreOK(t, err)
	requireStoreOK(t, s.MarkOutputDelivered(id, 100, out.Header, ""))
	requireStoreOK(t, s.SetAssistantHeader(ctx, id, "updated"))
	requireStoreOK(t, s.FinishSubmitted(10, InboxDone))
	old := time.Now().AddDate(0, 0, -91).Unix()
	requireStoreOK(t, setMessageTimes(s, old, old, []int64{10}, []int64{id}))
	result, err := s.CleanupMessages(ctx, time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Outbox != 0 {
		t.Fatalf("retention discarded pending status header: %+v", result)
	}
	header, err := s.NextAssistantHeader()
	requireStoreOK(t, err)
	if header.ID != id || header.Text != "retained immutable body" {
		t.Fatalf("retained header lost body: %+v", header)
	}
	requireStoreOK(t, s.MarkAssistantHeaderDelivered(id, header.Header, ""))
	result, err = s.CleanupMessages(ctx, time.Now().AddDate(0, 0, -90).Unix())
	requireStoreOK(t, err)
	if result.Outbox != 1 {
		t.Fatalf("settled header was not released for retention: %+v", result)
	}
}

func TestAssistantReplyAppendAndHeaderCompletionAreAtomic(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	ctx := context.Background()
	for _, id := range []int64{10, 11} {
		requireStoreOK(t, s.Accept(id, []byte(`{}`)))
		requireStoreOK(t, s.Submit(id, 42))
	}
	_, err := s.DB.Exec(`CREATE TRIGGER reject_assistant_reply BEFORE INSERT ON outbox WHEN NEW.text='rejected' BEGIN SELECT RAISE(FAIL,'injected reply failure'); END`)
	requireStoreOK(t, err)
	if id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{"first", "rejected"}, "initial"); err == nil || id != 0 {
		t.Fatalf("failed append returned success/ID: %d, %v", id, err)
	}
	if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed assistant append left partial body: %v", err)
	}
	if targetID, err := s.CompleteInboxWithAssistantHeader(ctx, 10, 7, 8, 0, "final", []string{"first final part", "rejected"}); err == nil || targetID != 0 {
		t.Fatalf("failed final completion returned success/ID: %d, %v", targetID, err)
	}
	var rootState string
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&rootState))
	if rootState != "submitted" {
		t.Fatalf("failed final completion changed owner to %q", rootState)
	}
	if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed final completion left its first header/body: %v", err)
	}
	id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{"immutable body"}, "initial")
	requireStoreOK(t, err)
	if targetID, err := s.CompleteInboxWithAssistantHeader(ctx, 10, 7, 8, id, "done", []string{"rejected"}); err == nil || targetID != 0 {
		t.Fatalf("failed reply insertion returned success/ID: %d, %v", targetID, err)
	}
	if targetID, err := s.CompleteInboxWithAssistantHeader(ctx, 11, 7, 8, id, "wrong root", []string{"must roll back"}); !errors.Is(err, sql.ErrNoRows) || targetID != 0 {
		t.Fatalf("wrong-owner completion returned success/ID: %d, %v", targetID, err)
	}
	_, err = s.DB.Exec(`CREATE TRIGGER reject_assistant_header BEFORE UPDATE OF header ON outbox WHEN NEW.header='rejected header' BEGIN SELECT RAISE(FAIL,'injected header failure'); END`)
	requireStoreOK(t, err)
	if targetID, err := s.CompleteInboxWithAssistantHeader(ctx, 10, 7, 8, id, "rejected header", []string{"must also roll back"}); err == nil || targetID != 0 {
		t.Fatalf("failed header update returned success/ID: %d, %v", targetID, err)
	}
	var count, pending int
	var body, header, state string
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&count))
	requireStoreOK(t, s.DB.QueryRow("SELECT text,header,header_pending FROM outbox WHERE id=?", id).Scan(&body, &header, &pending))
	if count != 1 || body != "immutable body" || header != "initial" || pending != 0 {
		t.Fatalf("failed completion changed outbox: %d/%q/%q/%d", count, body, header, pending)
	}
	for _, inboxID := range []int64{10, 11} {
		requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=?", inboxID).Scan(&state))
		if state != "submitted" {
			t.Fatalf("failed completion changed owner %d to %q", inboxID, state)
		}
	}
	targetID, err := s.CompleteInboxWithAssistantHeader(ctx, 10, 7, 8, id, "done", []string{"final notice"})
	requireStoreOK(t, err)
	if targetID != id {
		t.Fatalf("completion header target = %d, want %d", targetID, id)
	}
	requireStoreOK(t, s.DB.QueryRow("SELECT text,header,header_pending FROM outbox WHERE id=?", id).Scan(&body, &header, &pending))
	requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if body != "immutable body" || header != "done" || pending != 1 || state != "done" {
		t.Fatalf("atomic completion = %q/%q/%d/%q", body, header, pending, state)
	}
	var replyTo int64
	requireStoreOK(t, s.DB.QueryRow("SELECT header,reply_to FROM outbox WHERE inbox_id=10 AND id<>?", id).Scan(&header, &replyTo))
	if header != "" || replyTo != 0 {
		t.Fatalf("final notice acquired header/reply target: %q/%d", header, replyTo)
	}
	targetID, err = s.CompleteInboxWithAssistantHeader(ctx, 11, 7, 8, 0, "", []string{"headerless assistant completion"})
	requireStoreOK(t, err)
	if targetID == 0 {
		t.Fatal("headerless assistant completion lost its editable target")
	}
	if _, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{"late body"}, "late"); err == nil {
		t.Fatal("terminal owner accepted new assistant body")
	}
}

func TestFinalAssistantHeaderTargetsFirstNewBody(t *testing.T) {
	for _, prior := range []bool{false, true} {
		t.Run(strconv.FormatBool(prior), func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			ctx := context.Background()
			requireStoreOK(t, s.Accept(10, []byte(`{}`)))
			requireStoreOK(t, s.Submit(10, 42))
			var priorID int64
			if prior {
				id, err := s.AppendAssistantReplies(ctx, 10, 7, 8, []string{"intermediate body"}, "intermediate header")
				requireStoreOK(t, err)
				priorID = id
				out, err := s.ClaimNextOutput(ctx, time.Now().Unix())
				requireStoreOK(t, err)
				requireStoreOK(t, s.MarkOutputDelivered(out.ID, 100, out.Header, ""))
			}
			targetID, err := s.CompleteInboxWithAssistantHeader(ctx, 10, 7, 8, 0, "final header", []string{"final body", "final split part"})
			requireStoreOK(t, err)
			if targetID == 0 || targetID == priorID {
				t.Fatalf("new final body did not acquire its own target: %d", targetID)
			}
			var state string
			requireStoreOK(t, s.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
			if state != "done" {
				t.Fatalf("final header did not complete its owner: %q", state)
			}
			for i, text := range []string{"final body", "final split part"} {
				out, err := s.ClaimNextOutput(ctx, time.Now().Unix())
				requireStoreOK(t, err)
				var header string
				var replyTo int64
				if i == 0 {
					header = "final header"
					if !prior {
						replyTo = 42
					}
					if out.ID != targetID {
						t.Fatalf("final header target = %d, first body = %d", targetID, out.ID)
					}
				}
				if out.InboxID != 10 || out.Text != text || out.Header != header || out.ReplyTo != replyTo {
					t.Fatalf("final part = %+v, want %q/%q/%d", out, text, header, replyTo)
				}
				requireStoreOK(t, s.MarkOutputDelivered(out.ID, out.ID+100, out.Header, ""))
			}
			requireStoreOK(t, s.SetAssistantHeader(ctx, targetID, "updated final header"))
			out, err := s.NextAssistantHeader()
			requireStoreOK(t, err)
			if out.ID != targetID || out.Text != "final body" || out.Header != "updated final header" || out.MessageID != targetID+100 {
				t.Fatalf("late final header lost immutable body/target: %+v", out)
			}
			if prior {
				var body, header string
				requireStoreOK(t, s.DB.QueryRow("SELECT text,header FROM outbox WHERE id=?", priorID).Scan(&body, &header))
				if body != "intermediate body" || header != "intermediate header" {
					t.Fatalf("final completion changed intermediate output: %q/%q", body, header)
				}
			}
			if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("late final header replayed a delivered body: %v", err)
			}
		})
	}
}

func TestFinalCompletionWithoutBodyDoesNotCreateStatusOutput(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	requireStoreOK(t, s.Accept(10, []byte(`{}`)))
	requireStoreOK(t, s.Submit(10, 42))
	targetID, err := s.CompleteInboxWithAssistantHeader(context.Background(), 10, 7, 8, 0, "unused header", nil)
	requireStoreOK(t, err)
	if targetID != 0 {
		t.Fatalf("completion without body returned target %d", targetID)
	}
	if _, err := s.NextOutput(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("completion without body created output: %v", err)
	}
}
func TestMoveBindingUpdatesWorkspaceSessionHistoryAndFavorite(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	previous := Binding{Bot: 1, Chat: -2, Thread: 3, Workspace: "/workspace/old", Session: "/sessions/old.jsonl", SessionID: "abcd0000", Generation: 4, LastUsedAt: 10, Running: true}
	requireStoreOK(t, s.Save(previous))
	requireStoreOK(t, s.SetPinnedSession(previous.Bot, previous.Chat, previous.Thread, previous.Workspace, previous.SessionID, true))
	next := previous
	next.Workspace, next.Session, next.Generation, next.LastUsedAt = "/workspace/new", "/sessions/new/old.jsonl", 5, 11
	selected := ModelRoleSelection{Role: "default", Provider: "fixture", ModelID: "deep"}
	requireStoreOK(t, s.SetModelRole(previous, selected))
	requireStoreOK(t, s.MoveBinding(previous, next))
	oldRole, err := s.ModelRole(previous)
	requireStoreOK(t, err)
	newRole, err := s.ModelRole(next)
	requireStoreOK(t, err)
	if oldRole != (ModelRoleSelection{}) || newRole != selected {
		t.Fatalf("move roles: old=%+v new=%+v", oldRole, newRole)
	}
	got, err := s.Binding(next.Bot, next.Chat, next.Thread)
	requireStoreOK(t, err)
	if got != next {
		t.Fatalf("moved binding = %+v, want %+v", got, next)
	}
	var historyWorkspace, historySession string
	var historyGeneration int64
	requireStoreOK(t, s.DB.QueryRow("SELECT workspace,session,generation FROM history").Scan(&historyWorkspace, &historySession, &historyGeneration))
	if historyWorkspace != previous.Workspace || historySession != previous.Session || historyGeneration != previous.Generation {
		t.Fatalf("move history = %q %q %d, want original binding", historyWorkspace, historySession, historyGeneration)
	}
	oldPins, err := s.PinnedSessions(next.Bot, next.Chat, next.Thread, previous.Workspace)
	requireStoreOK(t, err)
	newPins, err := s.PinnedSessions(next.Bot, next.Chat, next.Thread, next.Workspace)
	requireStoreOK(t, err)
	if len(oldPins) != 0 || len(newPins) != 1 {
		t.Fatalf("move pins old=%v new=%v", oldPins, newPins)
	}
}

func TestTrackPlanRequiresRunningGeneration(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	b := Binding{Bot: 1, Chat: -2, Thread: 3, Generation: 4, Running: true}
	if err := s.TrackPlan(b, true); !errors.Is(err, ErrStaleBinding) {
		t.Fatalf("missing binding accepted Plan: %v", err)
	}
	requireStoreOK(t, s.Save(b))
	requireStoreOK(t, s.TrackPlan(b, true))
	requireStoreOK(t, s.TrackPlan(b, true))
	stale := b
	stale.Generation--
	if err := s.TrackPlan(stale, true); !errors.Is(err, ErrStaleBinding) {
		t.Fatalf("stale generation accepted Plan: %v", err)
	}
	requireStoreOK(t, s.SetRunning(b, false))
	if err := s.TrackPlan(b, true); !errors.Is(err, ErrStaleBinding) {
		t.Fatalf("stopped binding accepted Plan: %v", err)
	}
}

func TestEnsurePlanResetOnlyReportsCommittedNotice(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	b := Binding{Bot: 1, Chat: -2, Thread: 3, Generation: 4, Running: true}
	requireStoreOK(t, s.Save(b))
	pending, enqueued, err := s.EnsurePlanReset(b, "untracked")
	requireStoreOK(t, err)
	if pending || enqueued {
		t.Fatal("untracked session required a Plan choice")
	}
	requireStoreOK(t, s.TrackPlan(b, true))
	_, err = s.DB.Exec("CREATE TRIGGER reject_reset BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT,'notice failure'); END")
	requireStoreOK(t, err)
	if _, enqueued, err = s.EnsurePlanReset(b, "failed"); err == nil || enqueued {
		t.Fatalf("failed notice reported as committed: enqueued=%v err=%v", enqueued, err)
	}
	_, err = s.DB.Exec("DROP TRIGGER reject_reset")
	requireStoreOK(t, err)
	for _, first := range []bool{true, false} {
		pending, enqueued, err = s.EnsurePlanReset(b, "reset")
		requireStoreOK(t, err)
		if !pending || enqueued != first {
			t.Fatalf("first=%v pending=%v enqueued=%v", first, pending, enqueued)
		}
	}
	var count int
	requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE text='reset'").Scan(&count))
	if count != 1 {
		t.Fatalf("Plan reset notices = %d", count)
	}
}

func TestStartPlanCheckReleasesConnectionAndRejectsReplacedSource(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	before := Binding{Bot: 1, Chat: -2, Thread: 3, Workspace: "/work", Session: "/old.jsonl", SessionID: "abcd0000", Generation: 4, Running: true}
	requireStoreOK(t, s.Save(before))
	requireStoreOK(t, s.TrackPlan(before, true))
	after := before
	after.Generation++
	after.Session, after.SessionID = "/next.jsonl", "abcd1111"
	intent := StartIntent{Bot: before.Bot, Chat: before.Chat, Thread: before.Thread, Kind: "resume", Session: before.SessionID, Workspace: before.Workspace, Generation: after.Generation}
	requireStoreOK(t, s.PrepareStart(before, intent))
	check, err := s.CheckStartPlan(after, func(previous Binding) bool {
		// Unrelated database users must not block on filesystem verification.
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var generation int64
		requireStoreOK(t, s.DB.QueryRowContext(ctx, "SELECT generation FROM bindings").Scan(&generation))
		return generation == previous.Generation
	})
	requireStoreOK(t, err)
	replacement := before
	replacement.Session, replacement.Running = "/copy.jsonl", false
	requireStoreOK(t, s.Save(replacement))
	if err := s.CommitCheckedStart(check, 0, ""); !errors.Is(err, ErrStaleBinding) {
		t.Fatalf("verified continuation committed over a same-ID replacement: %v", err)
	}
	got, err := s.Binding(before.Bot, before.Chat, before.Thread)
	requireStoreOK(t, err)
	if got != replacement {
		t.Fatalf("stale start replaced the binding: %+v", got)
	}
}

func TestCommitStartPlanIdentity(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "session.jsonl")
	alias := filepath.Join(dir, "alias.jsonl")
	duplicate := filepath.Join(dir, "copy.jsonl")
	requireStoreOK(t, os.WriteFile(file, nil, 0600))
	requireStoreOK(t, os.Symlink(file, alias))
	requireStoreOK(t, os.WriteFile(duplicate, nil, 0600))
	for _, tc := range []struct {
		name, kind, path, id string
		carry                bool
	}{
		{"same", "resume", file, "abcd0000", true},
		{"alias", "resume", alias, "ABCD0000", true},
		{"copy", "resume", duplicate, "abcd0000", false},
		{"changed ID", "resume", file, "abcd1111", false},
		{"new", "new", file, "abcd0000", false},
	} {
		for _, state := range []string{"active", "notified"} {
			t.Run(tc.name+"/"+state, func(t *testing.T) {
				s := openTestStore(t, t.TempDir())
				before := Binding{Bot: 1, Chat: -2, Thread: 3, Workspace: dir, Session: file, SessionID: "abcd0000", Generation: 4, Running: true}
				requireStoreOK(t, s.Save(before))
				requireStoreOK(t, s.TrackPlan(before, true))
				if state == "notified" {
					pending, err := s.NotifyPlanReset(before, "original notice")
					requireStoreOK(t, err)
					if !pending {
						t.Fatal("reset did not require a choice")
					}
				}
				after := before
				after.Session, after.SessionID, after.Generation = tc.path, tc.id, before.Generation+1
				intent := StartIntent{Bot: before.Bot, Chat: before.Chat, Thread: before.Thread, Kind: tc.kind, Workspace: dir, Generation: after.Generation}
				if tc.kind == "resume" {
					intent.Session = tc.id
				}
				requireStoreOK(t, s.PrepareStart(before, intent))
				requireStoreOK(t, s.CommitStartWithArgsPreset(after, 1, "preset"))
				pending, err := s.NotifyPlanReset(after, "notice after start")
				requireStoreOK(t, err)
				var notices, markers int
				requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE text='notice after start'").Scan(&notices))
				requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM meta WHERE key=?", planKey(after)).Scan(&markers))
				wantNotices := 0
				if tc.carry && state == "active" {
					wantNotices = 1
				}
				if pending != tc.carry || notices != wantNotices || (markers != 0) != tc.carry {
					t.Fatalf("after start: pending=%t new notices=%d markers=%d", pending, notices, markers)
				}
			})
		}
	}
}

func TestCommitStartPlanRollback(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	before := Binding{Bot: 1, Chat: -2, Thread: 3, Workspace: "/work", Session: "/work/s.jsonl", SessionID: "abcd0000", Generation: 4, Running: true}
	requireStoreOK(t, s.Save(before))
	requireStoreOK(t, s.TrackPlan(before, true))
	after := before
	after.Generation++
	intent := StartIntent{Bot: before.Bot, Chat: before.Chat, Thread: before.Thread, Kind: "resume", Session: before.SessionID, Workspace: before.Workspace, Generation: after.Generation}
	requireStoreOK(t, s.PrepareStart(before, intent))
	if err := s.CommitStartWithArgsPreset(after, -1, "invalid"); err == nil {
		t.Fatal("invalid preset committed")
	}
	var marker int64
	requireStoreOK(t, s.DB.QueryRow("SELECT value FROM meta WHERE key=?", planKey(before)).Scan(&marker))
	if marker != before.Generation {
		t.Fatalf("failed start changed Plan generation to %d", marker)
	}
	requireStoreOK(t, s.CommitStart(after))
	pending, err := s.NotifyPlanReset(after, "notice after retry")
	requireStoreOK(t, err)
	if !pending {
		t.Fatal("retry lost the tracked Plan")
	}
}

func TestDeleteBindingClearsPlanBeforeGenerationReuse(t *testing.T) {
	for _, method := range []string{"closed", "session"} {
		for _, state := range []string{"active", "notified"} {
			t.Run(method+"/"+state, func(t *testing.T) {
				s := openTestStore(t, t.TempDir())
				b := Binding{Bot: 5000000001, Chat: -100000000002, Thread: 3, Workspace: "/work", Session: "/work/s.jsonl", SessionID: "abcd0000", Generation: 1, Running: true}
				other := b
				other.Thread++
				other.Session = "/copy/s.jsonl"
				for _, binding := range []Binding{b, other} {
					requireStoreOK(t, s.Save(binding))
					requireStoreOK(t, s.TrackPlan(binding, true))
				}
				if state == "notified" {
					pending, err := s.NotifyPlanReset(b, "original notice")
					requireStoreOK(t, err)
					if !pending {
						t.Fatal("reset did not require a choice")
					}
				}
				requireStoreOK(t, s.SetRunning(b, false))
				if method == "closed" {
					deleted, err := s.DeleteClosedBinding(b.Bot, b.Chat, b.Thread, b.Generation)
					requireStoreOK(t, err)
					if !deleted {
						t.Fatal("closed binding not deleted")
					}
				} else {
					deleted, err := s.DeleteSessionReferences(b.Bot, b.SessionID, []string{b.Session})
					requireStoreOK(t, err)
					if deleted != 1 {
						t.Fatalf("deleted %d bindings", deleted)
					}
				}
				b.Session, b.SessionID = "/work/new.jsonl", "abcd1111"
				requireStoreOK(t, s.Save(b))
				pending, err := s.NotifyPlanReset(b, "unexpected notice")
				requireStoreOK(t, err)
				if pending {
					t.Fatal("recreated binding inherited deleted Plan")
				}
				pending, err = s.NotifyPlanReset(other, "unrelated notice")
				requireStoreOK(t, err)
				if !pending {
					t.Fatal("deletion cleared another conversation's Plan")
				}
			})
		}
	}
}

func TestMoveBindingCarriesPlanResetAtomically(t *testing.T) {
	for _, mode := range []string{"active", "already notified", "stale", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			before := Binding{Bot: 1, Chat: -2, Thread: 3, Workspace: "/old", Session: "/old/s.jsonl", SessionID: "abcd0000", Generation: 4, Running: true}
			requireStoreOK(t, s.Save(before))
			requireStoreOK(t, s.TrackPlan(before, true))
			switch mode {
			case "already notified":
				pending, err := s.NotifyPlanReset(before, "original notice")
				requireStoreOK(t, err)
				if !pending {
					t.Fatal("reset did not require a choice")
				}
			case "stale":
				before.Generation++
				requireStoreOK(t, s.Save(before))
			case "rollback":
				_, err := s.DB.Exec(`CREATE TRIGGER reject_marker BEFORE UPDATE ON meta BEGIN SELECT RAISE(ABORT, 'marker unavailable'); END`)
				requireStoreOK(t, err)
			}
			after := before
			after.Workspace, after.Session, after.Generation = "/new", "/new/s.jsonl", before.Generation+1
			err := s.MoveBinding(before, after)
			if mode == "rollback" {
				if err == nil {
					t.Fatal("move ignored the Plan write failure")
				}
				got, readErr := s.Binding(before.Bot, before.Chat, before.Thread)
				requireStoreOK(t, readErr)
				if got != before {
					t.Fatal("Plan failure committed a partial move")
				}
				return
			}
			requireStoreOK(t, err)
			pending, err := s.NotifyPlanReset(after, "notice after move")
			requireStoreOK(t, err)
			var count int
			requireStoreOK(t, s.DB.QueryRow("SELECT COUNT(*) FROM outbox WHERE text='notice after move'").Scan(&count))
			wantNotice := 0
			if mode == "active" {
				wantNotice = 1
			}
			if pending != (mode != "stale") || count != wantNotice {
				t.Fatalf("after move: pending=%t new notices=%d", pending, count)
			}
		})
	}
}

func TestMoveBindingPreservesAutoSessionNamePending(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	previous := Binding{Bot: 1, Chat: -2, Thread: 3, Workspace: "/workspace/old", Session: "/sessions/old.jsonl", SessionID: "abcd0000", Generation: 4, Running: true, AutoSessionNamePending: true}
	requireStoreOK(t, s.Save(previous))
	next := previous
	next.Workspace, next.Session, next.Generation = "/workspace/new", "/sessions/new/old.jsonl", 5
	if err := s.MoveBinding(previous, next); err != nil {
		t.Fatal(err)
	}
	got, err := s.Binding(next.Bot, next.Chat, next.Thread)
	requireStoreOK(t, err)
	if got != next || !got.AutoSessionNamePending {
		t.Fatalf("move binding = %+v, want eligibility preserved in %+v", got, next)
	}
}

func TestMoveBindingRejectsChangingAutoSessionNamePending(t *testing.T) {
	s := openTestStore(t, t.TempDir())
	previous := Binding{Bot: 1, Chat: -2, Thread: 3, Workspace: "/workspace/old", Session: "/sessions/old.jsonl", SessionID: "abcd0000", Generation: 4, Running: true, AutoSessionNamePending: true}
	requireStoreOK(t, s.Save(previous))
	next := previous
	next.Workspace, next.Session, next.Generation = "/workspace/new", "/sessions/new/old.jsonl", 5
	next.AutoSessionNamePending = false
	if err := s.MoveBinding(previous, next); err == nil {
		t.Fatal("move accepted a change to one-shot auto-naming eligibility")
	}
	got, err := s.Binding(previous.Bot, previous.Chat, previous.Thread)
	requireStoreOK(t, err)
	if got != previous {
		t.Fatalf("rejected move changed binding: %+v", got)
	}
}

func TestMoveBindingRejectsSharedAndStaleSessionReferences(t *testing.T) {
	for _, scenario := range []string{"shared", "stale"} {
		t.Run(scenario, func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			previous := Binding{Bot: 1, Chat: -2, Thread: 3, Workspace: "/workspace/old", Session: "/sessions/old.jsonl", SessionID: "abcd0000", Generation: 4, Running: true}
			requireStoreOK(t, s.Save(previous))
			if scenario == "shared" {
				other := Binding{Bot: 1, Chat: -2, Thread: 4, Workspace: "/workspace/other", Session: "/sessions/old.jsonl", SessionID: previous.SessionID, Generation: 1}
				requireStoreOK(t, s.Save(other))
			}
			next := previous
			next.Workspace, next.Session, next.Generation = "/workspace/new", "/sessions/new/old.jsonl", 5
			if scenario == "stale" {
				previous.Generation++
				next.Generation = previous.Generation + 1
			}
			err := s.MoveBinding(previous, next)
			if scenario == "shared" && !errors.Is(err, ErrSessionShared) {
				t.Fatalf("shared session move error = %v", err)
			}
			if scenario == "stale" && !errors.Is(err, ErrStaleBinding) {
				t.Fatalf("stale binding move error = %v", err)
			}
			current, readErr := s.Binding(1, -2, 3)
			requireStoreOK(t, readErr)
			if current.Workspace != "/workspace/old" || current.Session != "/sessions/old.jsonl" || current.Generation != 4 {
				t.Fatalf("rejected move changed binding: %+v", current)
			}
		})
	}
}
