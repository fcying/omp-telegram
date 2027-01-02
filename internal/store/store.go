package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const schemaVersion = 30
const messageCleanupBatchSize = 1000
const pendingIDQueryBatchSize = 500

// InboxState identifies the durable lifecycle state of an incoming update.
type InboxState string

const (
	InboxPending   InboxState = "pending"
	InboxSubmitted InboxState = "submitted"
	InboxDone      InboxState = "done"
	InboxCancelled InboxState = "cancelled"
	InboxFailed    InboxState = "failed"
	InboxIgnored   InboxState = "ignored"
	InboxUncertain InboxState = "uncertain"
)

// OutboxState identifies the durable lifecycle state of a Telegram delivery.
type OutboxState string

const (
	OutboxPending   OutboxState = "pending"
	OutboxSending   OutboxState = "sending"
	OutboxDone      OutboxState = "done"
	OutboxFailed    OutboxState = "failed"
	OutboxUncertain OutboxState = "uncertain"
	OutboxCancelled OutboxState = "cancelled"
	OutboxSent      OutboxState = "sent"
)

var (
	ErrInboxStateTransition  = errors.New("inbox state transition rejected")
	ErrOutboxStateTransition = errors.New("outbox state transition rejected")
	ErrStaleBinding          = errors.New("stale binding")
	ErrQuickCheckFailed      = errors.New("sqlite quick check failed")
	ErrSessionPathConflict   = errors.New("session references use different file paths")
	ErrSessionShared         = errors.New("native session is bound to another conversation")
)

type Store struct {
	DB *sql.DB
}
type Binding struct {
	Bot, Chat, Thread             int64
	Workspace, Session, SessionID string
	Generation                    int64
	LastUsedAt                    int64
	Running                       bool
	Interrupted                   bool
	AutoSessionNamePending        bool
}
type BindingListEntry struct {
	Binding     *Binding
	Intent      *StartIntent
	SessionName string // Resolved native metadata; never persisted by the bridge.
}
type bindingKey struct{ bot, chat, thread int64 }
type StartIntent struct {
	Bot, Chat, Thread  int64
	Kind               string
	Workspace, Session string
	Generation         int64
}
type Input struct {
	ID  int64
	Raw json.RawMessage
}

type Output struct {
	ID, InboxID, Chat, Thread, ReplyTo int64
	Text                               string
	Kind, Path, Name                   string
	NextAttemptAt, AttemptCount        int64
	ServerRetryCount                   int64
	Header                             string
	HeaderEditable                     bool
	MessageID                          int64
	AssistantBody                      bool
	FinalActions                       string
}

type ProgressMessage struct {
	InboxID, Chat, MessageID int64
}

type CleanupResult struct {
	Inbox, Outbox, Followups int64
	AttachmentPaths          []string
}
type DeliveryCounts struct {
	Pending, Sending, Uncertain int64
}

type DeliveryDiagnostics struct {
	Topic, Global                                   DeliveryCounts
	OldestPendingAt                                 int64
	HeadState                                       OutboxState
	HeadCreatedAt, HeadUpdatedAt, HeadNextAttemptAt int64
}

func (s *Store) QuickCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return quickCheckError(err)
	}
	defer rows.Close()
	var result string
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return quickCheckError(err)
		}
		return errors.New("sqlite quick check unavailable")
	}
	if err := rows.Scan(&result); err != nil {
		return quickCheckError(err)
	}
	if result != "ok" {
		return ErrQuickCheckFailed
	}
	if rows.Next() {
		return errors.New("sqlite quick check unavailable")
	}
	if err := rows.Err(); err != nil {
		return quickCheckError(err)
	}
	return nil
}

func quickCheckError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errors.New("sqlite quick check unavailable")
}

func (s *Store) InboxUncertainCount(ctx context.Context) (int64, error) {
	var count int64
	err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM inbox WHERE state='uncertain'").Scan(&count)
	return count, err
}

// DeliveryDiagnostics reads queue metadata in one SQLite statement snapshot.
func (s *Store) DeliveryDiagnostics(ctx context.Context, chat, thread int64) (DeliveryDiagnostics, error) {
	var diagnostics DeliveryDiagnostics
	err := s.DB.QueryRowContext(ctx, `
WITH topic_counts AS (
 SELECT COUNT(CASE WHEN state='pending' THEN 1 END) AS pending,
        COUNT(CASE WHEN state='sending' THEN 1 END) AS sending,
        COUNT(CASE WHEN state='uncertain' THEN 1 END) AS uncertain,
        COALESCE(MIN(CASE WHEN state='pending' THEN created_at END),0) AS oldest_pending_at
 FROM outbox WHERE chat IS ? AND thread IS ? AND state IN ('pending','sending','uncertain')
), global_counts AS (
 SELECT COUNT(CASE WHEN state='pending' THEN 1 END) AS pending,
        COUNT(CASE WHEN state='sending' THEN 1 END) AS sending,
        COUNT(CASE WHEN state='uncertain' THEN 1 END) AS uncertain
 FROM outbox WHERE state IN ('pending','sending','uncertain')
), head AS (
 SELECT state,created_at,updated_at,next_attempt_at
 FROM outbox
 WHERE chat IS ? AND thread IS ? AND state IN ('pending','sending')
 ORDER BY id LIMIT 1
)
SELECT topic_counts.pending,topic_counts.sending,topic_counts.uncertain,
       global_counts.pending,global_counts.sending,global_counts.uncertain,
       topic_counts.oldest_pending_at,
       COALESCE(head.state,''),COALESCE(head.created_at,0),
       COALESCE(head.updated_at,0),COALESCE(head.next_attempt_at,0)
FROM topic_counts CROSS JOIN global_counts LEFT JOIN head ON 1=1`, chat, thread, chat, thread).Scan(
		&diagnostics.Topic.Pending, &diagnostics.Topic.Sending, &diagnostics.Topic.Uncertain,
		&diagnostics.Global.Pending, &diagnostics.Global.Sending, &diagnostics.Global.Uncertain,
		&diagnostics.OldestPendingAt,
		&diagnostics.HeadState, &diagnostics.HeadCreatedAt,
		&diagnostics.HeadUpdatedAt, &diagnostics.HeadNextAttemptAt,
	)
	return diagnostics, err
}

func Open(dir string) (*Store, error) {
	if e := os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	if info, e := os.Stat(dir); e != nil || !info.IsDir() {
		if e != nil {
			return nil, e
		}
		return nil, fmt.Errorf("data directory must be a directory")
	} else if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("data directory must not be group- or world-writable")
	}
	// Existing directories may be the user's project root; preserve their permissions.
	path := filepath.Join(dir, "omp-telegram.db")
	if info, e := os.Lstat(path); e == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("database must be a regular file")
	} else if e != nil && !os.IsNotExist(e) {
		return nil, e
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = f.Chmod(0600); e != nil {
		f.Close()
		return nil, e
	}
	if e = f.Close(); e != nil {
		return nil, e
	}
	db, e := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String())
	if e != nil {
		return nil, e
	}
	// Keep one connection for a simple, ordered SQLite lifecycle. Context-aware diagnostic queries may still cause a bounded stall here; a second connection would not remove SQLite file-lock contention without measurements.
	db.SetMaxOpenConns(1)
	_, e = db.Exec(`PRAGMA busy_timeout=5000;`)
	if e == nil {
		e = initialize(db)
	}
	if e != nil {
		db.Close()
		return nil, e
	}
	return &Store{DB: db}, nil
}

func initialize(db *sql.DB) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	newDatabase := version == 0
	if version < 0 || version > schemaVersion {
		return fmt.Errorf("unsupported database schema version %d; this binary supports version %d", version, schemaVersion)
	}
	if version == 0 {
		var populated bool
		if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name NOT LIKE 'sqlite_%')").Scan(&populated); err != nil {
			return err
		}
		if populated {
			return fmt.Errorf("unversioned database is unsupported; back it up and use a fresh data directory")
		}
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if version == 0 {
		_, e = tx.Exec(`
 CREATE TABLE meta (key TEXT PRIMARY KEY,value INTEGER NOT NULL);
 CREATE TABLE bindings(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT NOT NULL,session TEXT NOT NULL,session_id TEXT NOT NULL DEFAULT '',generation INTEGER NOT NULL,last_used_at INTEGER NOT NULL DEFAULT 0,running INTEGER NOT NULL DEFAULT 0,interrupted INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(bot,chat,thread));
 CREATE TABLE startup_intents(bot INTEGER,chat INTEGER,thread INTEGER,kind TEXT NOT NULL CHECK(kind IN ('new','resume')),workspace TEXT NOT NULL,session TEXT NOT NULL,generation INTEGER NOT NULL,created_at INTEGER NOT NULL,PRIMARY KEY(bot,chat,thread));
 CREATE TABLE history(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT,session TEXT,generation INTEGER);
 CREATE TABLE session_favorites(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT NOT NULL,session_id TEXT NOT NULL,PRIMARY KEY(bot,chat,thread,workspace,session_id));
 CREATE TABLE inbox(id INTEGER PRIMARY KEY,raw BLOB NOT NULL,state TEXT NOT NULL,reply_to INTEGER NOT NULL DEFAULT 0,progress_message_id INTEGER NOT NULL DEFAULT 0,created_at INTEGER NOT NULL DEFAULT 0,updated_at INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE outbox(id INTEGER PRIMARY KEY AUTOINCREMENT,inbox_id INTEGER NOT NULL DEFAULT 0,chat INTEGER,thread INTEGER,text TEXT NOT NULL,state TEXT NOT NULL,reply_to INTEGER NOT NULL DEFAULT 0,kind TEXT NOT NULL DEFAULT 'text',path TEXT NOT NULL DEFAULT '',name TEXT NOT NULL DEFAULT '',created_at INTEGER NOT NULL DEFAULT 0,updated_at INTEGER NOT NULL DEFAULT 0,next_attempt_at INTEGER NOT NULL DEFAULT 0,attempt_count INTEGER NOT NULL DEFAULT 0,server_retry_count INTEGER NOT NULL DEFAULT 0);
 CREATE INDEX idx_inbox_state ON inbox(state,id);
 CREATE INDEX idx_outbox_state ON outbox(state,id);
 CREATE INDEX idx_outbox_inbox_state ON outbox(inbox_id,state);
 CREATE INDEX idx_outbox_delivery ON outbox(state,next_attempt_at,id);
 CREATE INDEX idx_outbox_conversation ON outbox(chat,thread,state,id);
 CREATE TABLE omp_args_selection(preset_index INTEGER NOT NULL,args_fingerprint TEXT NOT NULL);
 CREATE UNIQUE INDEX idx_omp_args_selection_singleton ON omp_args_selection((1));`)
		if e != nil {
			return e
		}
		if _, e = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); e != nil {
			return e
		}
	}
	if version == 1 {
		_, e = tx.Exec("CREATE TABLE startup_intents(bot INTEGER,chat INTEGER,thread INTEGER,kind TEXT NOT NULL CHECK(kind IN ('new','resume')),workspace TEXT NOT NULL,session TEXT NOT NULL,generation INTEGER NOT NULL,PRIMARY KEY(bot,chat,thread))")
		if e != nil {
			return e
		}
		version = 2
	}
	if version == 2 {
		_, e = tx.Exec("ALTER TABLE bindings ADD COLUMN interrupted INTEGER NOT NULL DEFAULT 0")
		if e != nil {
			return e
		}
		version = 3
	}
	if version == 3 {
		for _, query := range []string{
			"ALTER TABLE inbox ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0",
			"ALTER TABLE inbox ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0",
			"ALTER TABLE outbox ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0",
			"ALTER TABLE outbox ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0",
		} {
			if _, e = tx.Exec(query); e != nil {
				return e
			}
		}
		now := time.Now().Unix()
		if _, e = tx.Exec("UPDATE inbox SET created_at=?,updated_at=? WHERE created_at=0 OR updated_at=0", now, now); e != nil {
			return e
		}
		if _, e = tx.Exec("UPDATE outbox SET created_at=?,updated_at=? WHERE created_at=0 OR updated_at=0", now, now); e != nil {
			return e
		}
		version = 4
	}
	if version == 4 {
		for _, query := range []string{
			"ALTER TABLE inbox ADD COLUMN reply_to INTEGER NOT NULL DEFAULT 0",
			"ALTER TABLE outbox ADD COLUMN reply_to INTEGER NOT NULL DEFAULT 0",
		} {
			if _, e = tx.Exec(query); e != nil {
				return e
			}
		}
		version = 5
	}
	if version == 5 {
		if _, e = tx.Exec("ALTER TABLE bindings ADD COLUMN session_id TEXT NOT NULL DEFAULT ''"); e != nil {
			return e
		}
		version = 6
	}
	if version == 6 {
		for _, query := range []string{
			"ALTER TABLE inbox ADD COLUMN progress_message_id INTEGER NOT NULL DEFAULT 0",
			"ALTER TABLE outbox ADD COLUMN inbox_id INTEGER NOT NULL DEFAULT 0",
			"CREATE INDEX idx_outbox_inbox_state ON outbox(inbox_id,state)",
		} {
			if _, e = tx.Exec(query); e != nil {
				return e
			}
		}
		version = 7
	}
	if version == 7 {
		if _, e = tx.Exec("ALTER TABLE bindings ADD COLUMN last_used_at INTEGER NOT NULL DEFAULT 0"); e != nil {
			return e
		}
		version = 8
	}
	if version == 8 {
		_, e = tx.Exec("CREATE TABLE session_favorites(bot INTEGER,chat INTEGER,thread INTEGER,workspace TEXT NOT NULL,session_id TEXT NOT NULL,PRIMARY KEY(bot,chat,thread,workspace,session_id))")
		if e != nil {
			return e
		}
		version = 9
	}
	if version == 9 {
		for _, query := range []string{
			"ALTER TABLE outbox ADD COLUMN next_attempt_at INTEGER NOT NULL DEFAULT 0",
			"ALTER TABLE outbox ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0",
			"CREATE INDEX idx_outbox_delivery ON outbox(state,next_attempt_at,id)",
			"CREATE INDEX idx_outbox_conversation ON outbox(chat,thread,state,id)",
		} {
			if _, e = tx.Exec(query); e != nil {
				return e
			}
		}
		version = 10
	}
	if version == 10 {
		if _, e = tx.Exec("ALTER TABLE outbox ADD COLUMN server_retry_count INTEGER NOT NULL DEFAULT 0"); e != nil {
			return e
		}
		version = 11
	}
	if version == 11 {
		if _, e = tx.Exec(`CREATE TABLE activity_messages(inbox_id INTEGER NOT NULL,chat INTEGER NOT NULL,message_id INTEGER NOT NULL,PRIMARY KEY(inbox_id,message_id))`); e != nil {
			return e
		}
		version = 12
	}
	if version == 12 {
		if _, e = tx.Exec("DROP TABLE activity_messages"); e != nil {
			return e
		}
		version = 13
	}
	if version == 13 {
		if _, e = tx.Exec("ALTER TABLE startup_intents ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0"); e != nil {
			return e
		}
		if _, e = tx.Exec("UPDATE startup_intents SET created_at=?", time.Now().Unix()); e != nil {
			return e
		}
		version = 14
	}
	if version == 0 || version == 14 || version == 15 {
		version = 16
	}
	if version == 16 {
		if !newDatabase {
			if _, e = tx.Exec(`CREATE TABLE omp_args_selection(preset_index INTEGER NOT NULL,args_fingerprint TEXT NOT NULL);
CREATE UNIQUE INDEX idx_omp_args_selection_singleton ON omp_args_selection((1));`); e != nil {
				return e
			}
		}
		version = 17
	}
	if version == 17 {
		if _, e = tx.Exec("DROP TABLE IF EXISTS workspace_leases; DROP TABLE IF EXISTS workspace_users"); e != nil {
			return e
		}
		version = 18
	}
	if version == 18 {
		if _, e = tx.Exec(migrationSchema); e != nil {
			return e
		}
		version = 19
	}
	if version == 19 {
		if _, e = tx.Exec(`CREATE TABLE interface_language(id INTEGER PRIMARY KEY CHECK(id=1),language TEXT NOT NULL CHECK(language IN ('en','zh')))`); e != nil {
			return e
		}
		version = 20
	}
	if version == 20 {
		if _, e = tx.Exec(`CREATE TABLE topic_names(bot INTEGER NOT NULL,chat INTEGER NOT NULL,thread INTEGER NOT NULL,name TEXT NOT NULL,revision INTEGER NOT NULL,PRIMARY KEY(bot,chat,thread));
CREATE INDEX idx_topic_names_name ON topic_names(bot,chat,name);
CREATE TABLE topic_name_reservations(bot INTEGER NOT NULL,chat INTEGER NOT NULL,thread INTEGER NOT NULL,name TEXT NOT NULL,revision INTEGER NOT NULL,active INTEGER NOT NULL CHECK(active IN (0,1)),PRIMARY KEY(bot,chat,thread,revision));
CREATE INDEX idx_topic_name_reservations_name ON topic_name_reservations(bot,chat,name);`); e != nil {
			return e
		}
		version = 21
	}
	if version == 21 {
		if _, e = tx.Exec(`CREATE TABLE progress_messages(inbox_id INTEGER NOT NULL,chat INTEGER,message_id INTEGER NOT NULL,PRIMARY KEY(inbox_id,message_id));
INSERT INTO progress_messages(inbox_id,message_id) SELECT id,progress_message_id FROM inbox WHERE progress_message_id>0;
ALTER TABLE inbox DROP COLUMN progress_message_id;
ALTER TABLE outbox ADD COLUMN header TEXT NOT NULL DEFAULT '';
ALTER TABLE outbox ADD COLUMN message_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE outbox ADD COLUMN header_pending INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_outbox_assistant_header ON outbox(id) WHERE state='done' AND header_pending=1 AND message_id>0 AND header<>'';`); e != nil {
			return e
		}
		version = 22
	}
	if version == 22 {
		if _, e = tx.Exec(`ALTER TABLE outbox ADD COLUMN header_editable INTEGER NOT NULL DEFAULT 0 CHECK(header_editable IN (0,1));
UPDATE outbox SET header_editable=1 WHERE kind='text' AND header<>'';
DROP INDEX idx_outbox_assistant_header;
CREATE INDEX idx_outbox_assistant_header ON outbox(id) WHERE state='done' AND header_editable=1 AND header_pending=1 AND message_id>0;`); e != nil {
			return e
		}
		version = 23
	}
	if version == 23 {
		if e = createFinalActionsSchema(tx); e != nil {
			return e
		}
		if e = createFollowupSchema(tx); e != nil {
			return e
		}
		version = 24
	}
	if version == 24 {
		if _, e = tx.Exec(`ALTER TABLE progress_messages ADD COLUMN retired INTEGER NOT NULL DEFAULT 0;
ALTER TABLE progress_messages ADD COLUMN first_outbox_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE progress_messages ADD COLUMN last_outbox_id INTEGER NOT NULL DEFAULT 0;`); e != nil {
			return e
		}
		version = 25
	}
	if version == 25 {
		if _, e = tx.Exec("ALTER TABLE topic_names ADD COLUMN explicit INTEGER NOT NULL DEFAULT 0 CHECK(explicit IN (0,1))"); e != nil {
			return e
		}
		version = 26
	}
	if version == 26 {
		if _, e = tx.Exec("ALTER TABLE bindings ADD COLUMN auto_session_name_pending INTEGER NOT NULL DEFAULT 0 CHECK(auto_session_name_pending IN (0,1))"); e != nil {
			return e
		}
		version = 27
	}
	if version == 27 {
		if _, e = tx.Exec(`CREATE TABLE omp_topic_args_selection(
bot INTEGER NOT NULL,chat INTEGER NOT NULL,thread INTEGER NOT NULL,
preset_index INTEGER NOT NULL CHECK(preset_index>=1),args_fingerprint TEXT NOT NULL,PRIMARY KEY(bot,chat,thread))`); e != nil {
			return e
		}
		version = 28
	}
	if version == 28 {
		// Legacy submissions cannot distinguish controls from tasks. Preserve
		// their existing restart warning on the first open after upgrade.
		_, e = tx.Exec(`ALTER TABLE inbox ADD COLUMN task_submission INTEGER NOT NULL DEFAULT 0 CHECK(task_submission IN (0,1));
UPDATE inbox SET task_submission=1 WHERE state='submitted';`)
		if e != nil {
			return e
		}
		version = 29
	}
	if version == 29 {
		_, e = tx.Exec(`CREATE TABLE session_model_roles(
 bot INTEGER NOT NULL, session_id TEXT NOT NULL COLLATE NOCASE, session TEXT NOT NULL,
 model_role TEXT NOT NULL, provider TEXT NOT NULL, model_id TEXT NOT NULL,
 PRIMARY KEY(bot,session_id,session))`)
		if e != nil {
			return e
		}
	}
	if e = backfillProgressChats(tx); e != nil {
		return e
	}

	if e = backfillSessionIDs(tx); e != nil {
		return e
	}
	if _, e = tx.Exec(deleteBindingPlanTrigger); e != nil {
		return e
	}
	if _, e = tx.Exec(`CREATE INDEX IF NOT EXISTS idx_followup_expiry ON followup_requests(expires_at);
CREATE INDEX IF NOT EXISTS idx_final_actions_claim ON final_actions(consumed_by);
DROP INDEX IF EXISTS idx_final_actions_consumed;`); e != nil {
		return e
	}
	if version != 0 {
		if _, e = tx.Exec(fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); e != nil {
			return e
		}
	}
	now := time.Now().Unix()
	if e = markSubmittedBindingsInterrupted(tx); e != nil {
		return e
	}
	if _, e = tx.Exec(`UPDATE inbox SET state='uncertain',updated_at=? WHERE state='submitted';
 UPDATE inbox SET state='cancelled',updated_at=? WHERE state='pending' AND EXISTS(SELECT 1 FROM final_actions WHERE consumed=1 AND consumed_by=inbox.id);
 UPDATE outbox SET state='uncertain',updated_at=? WHERE state='sending';
 UPDATE outbox SET actions_pending=0 WHERE actions_pending=2;
 UPDATE topic_name_reservations SET active=0 WHERE active=1;`, now, now, now); e != nil {
		return e
	}
	if e = recoverFinalActionReservations(tx); e != nil {
		return e
	}
	return tx.Commit()
}

// markSubmittedBindingsInterrupted durably records the conversations whose
// prompt was already submitted when the previous daemon stopped abruptly.
// The notice then survives another exit before it reaches the outbox.
func markSubmittedBindingsInterrupted(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT raw FROM inbox WHERE state='submitted' AND task_submission=1")
	if err != nil {
		return err
	}
	defer rows.Close()
	type conversation struct{ chat, thread int64 }
	var targets []conversation
	seen := make(map[conversation]bool)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		chat, thread, ok := updateConversation(raw)
		if !ok {
			continue
		}
		key := conversation{chat, thread}
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, target := range targets {
		if _, err := tx.Exec("UPDATE bindings SET interrupted=1 WHERE chat=? AND thread=? AND running=1", target.chat, target.thread); err != nil {
			return err
		}
	}
	return nil
}

// updateConversation resolves the conversation addressed by a supported
// update. Callback-triggered tasks carry their chat and topic in
// callback_query.message, so they are resolved the same way as messages.
func updateConversation(raw []byte) (chat, thread int64, ok bool) {
	var update struct {
		Message *struct {
			Chat struct {
				ID int64 `json:"id"`
			} `json:"chat"`
			MessageThreadID int64 `json:"message_thread_id"`
		} `json:"message"`
		CallbackQuery *struct {
			Message *struct {
				Chat struct {
					ID int64 `json:"id"`
				} `json:"chat"`
				MessageThreadID int64 `json:"message_thread_id"`
			} `json:"message"`
		} `json:"callback_query"`
	}
	if json.Unmarshal(raw, &update) != nil {
		return 0, 0, false
	}
	if update.Message != nil && update.Message.Chat.ID != 0 {
		return update.Message.Chat.ID, update.Message.MessageThreadID, true
	}
	if update.CallbackQuery != nil && update.CallbackQuery.Message != nil && update.CallbackQuery.Message.Chat.ID != 0 {
		return update.CallbackQuery.Message.Chat.ID, update.CallbackQuery.Message.MessageThreadID, true
	}
	return 0, 0, false
}

// Unknown legacy chats remain durable until their own inbox/outbox context identifies them.
func backfillProgressChats(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT i.id,i.raw,MIN(NULLIF(o.chat,0)),MAX(NULLIF(o.chat,0))
FROM inbox i JOIN progress_messages p ON p.inbox_id=i.id
LEFT JOIN outbox o ON o.inbox_id=i.id
WHERE p.chat IS NULL GROUP BY i.id,i.raw`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var resolved []ProgressMessage
	for rows.Next() {
		var inboxID int64
		var raw []byte
		var minimum, maximum sql.NullInt64
		if err := rows.Scan(&inboxID, &raw, &minimum, &maximum); err != nil {
			return err
		}
		if minimum != maximum {
			continue
		}
		chat := minimum.Int64
		var update struct {
			Message *struct {
				Chat struct{ ID int64 } `json:"chat"`
			} `json:"message"`
			CallbackQuery *struct {
				Message *struct {
					Chat struct{ ID int64 } `json:"chat"`
				} `json:"message"`
			} `json:"callback_query"`
		}
		if json.Unmarshal(raw, &update) == nil {
			var messageChat, callbackChat int64
			if update.Message != nil {
				messageChat = update.Message.Chat.ID
			}
			if update.CallbackQuery != nil && update.CallbackQuery.Message != nil {
				callbackChat = update.CallbackQuery.Message.Chat.ID
			}
			if messageChat != 0 {
				if chat != 0 && chat != messageChat {
					continue
				}
				chat = messageChat
			}
			if callbackChat != 0 {
				if chat != 0 && chat != callbackChat {
					continue
				}
				chat = callbackChat
			}
		}
		if chat != 0 {
			resolved = append(resolved, ProgressMessage{InboxID: inboxID, Chat: chat})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, message := range resolved {
		if _, err := tx.Exec("UPDATE progress_messages SET chat=? WHERE inbox_id=? AND chat IS NULL", message.Chat, message.InboxID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) Close() error { return s.DB.Close() }

// LoadArgsSelections resets an invalid global choice and prunes invalid topic
// choices atomically. Only per-topic mode loads choices and seeds missing ones.
func (s *Store) LoadArgsSelections(bot int64, fingerprint string, presetCount int, perTopic bool) (int, []TopicArgsSelection, error) {
	if fingerprint == "" {
		return 0, nil, errors.New("OMP arguments fingerprint must not be empty")
	}
	if presetCount < 1 {
		return 0, nil, errors.New("OMP argument preset count must be at least one")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	index, err := loadOrResetOMPArgsSelection(tx, fingerprint, presetCount)
	if err != nil {
		return 0, nil, err
	}
	if _, err := tx.Exec(`DELETE FROM omp_topic_args_selection WHERE bot=? AND
(args_fingerprint<>? OR typeof(preset_index)<>'integer' OR preset_index NOT BETWEEN 1 AND ?)`, bot, fingerprint, presetCount); err != nil {
		return 0, nil, err
	}
	var selections []TopicArgsSelection
	if perTopic {
		selections, err = loadTopicArgsSelections(tx, bot, fingerprint, index)
		if err != nil {
			return 0, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return index, selections, nil
}

func loadOrResetOMPArgsSelection(tx *sql.Tx, fingerprint string, presetCount int) (int, error) {
	rows, err := tx.Query("SELECT preset_index,args_fingerprint FROM omp_args_selection")
	if err != nil {
		return 0, err
	}
	var storedIndex, storedFingerprint any
	rowCount := 0
	if rows.Next() {
		rowCount = 1
		if err = rows.Scan(&storedIndex, &storedFingerprint); err != nil {
			rows.Close()
			return 0, err
		}
		if rows.Next() {
			rowCount = 2
			for rows.Next() {
			}
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err = rows.Close(); err != nil {
		return 0, err
	}
	if rowCount == 1 {
		index, indexOK := storedIndex.(int64)
		savedFingerprint, fingerprintOK := storedFingerprint.(string)
		if indexOK && fingerprintOK && savedFingerprint == fingerprint && index >= 1 && index <= int64(presetCount) {
			return int(index), nil
		}
	}
	if err := replaceOMPArgsSelection(tx, 1, fingerprint); err != nil {
		return 0, err
	}
	return 1, nil
}

func (s *Store) SetOMPArgsSelection(index int, fingerprint string, presetCount int) error {
	if fingerprint == "" {
		return errors.New("OMP arguments fingerprint must not be empty")
	}
	if presetCount < 1 {
		return errors.New("OMP argument preset count must be at least one")
	}
	if index < 1 || index > presetCount {
		return fmt.Errorf("OMP argument preset index must be between 1 and %d", presetCount)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := replaceOMPArgsSelection(tx, index, fingerprint); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceOMPArgsSelection(tx *sql.Tx, index int, fingerprint string) error {
	if _, err := tx.Exec("DELETE FROM omp_args_selection"); err != nil {
		return err
	}
	_, err := tx.Exec("INSERT INTO omp_args_selection(preset_index,args_fingerprint) VALUES(?,?)", index, fingerprint)
	return err
}

type TopicArgsSelection struct {
	Chat, Thread int64
	Index        int
}

// loadTopicArgsSelections gives existing bindings without a valid choice the global preset.
func loadTopicArgsSelections(tx *sql.Tx, bot int64, fingerprint string, globalIndex int) ([]TopicArgsSelection, error) {
	_, err := tx.Exec(`INSERT INTO omp_topic_args_selection(bot,chat,thread,preset_index,args_fingerprint)
SELECT b.bot,b.chat,b.thread,?,? FROM bindings b WHERE b.bot=? AND NOT EXISTS(
SELECT 1 FROM omp_topic_args_selection p WHERE p.bot=b.bot AND p.chat=b.chat AND p.thread=b.thread)`, globalIndex, fingerprint, bot)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query("SELECT chat,thread,preset_index FROM omp_topic_args_selection WHERE bot=?", bot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var selections []TopicArgsSelection
	for rows.Next() {
		var selection TopicArgsSelection
		if err := rows.Scan(&selection.Chat, &selection.Thread, &selection.Index); err != nil {
			return nil, err
		}
		selections = append(selections, selection)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return selections, nil
}

func (s *Store) SetTopicAndGlobalArgsSelection(bot, chat, thread int64, index int, fingerprint string) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO omp_topic_args_selection(bot,chat,thread,preset_index,args_fingerprint) VALUES(?,?,?,?,?)
ON CONFLICT(bot,chat,thread) DO UPDATE SET preset_index=excluded.preset_index,args_fingerprint=excluded.args_fingerprint`, bot, chat, thread, index, fingerprint)
	if err != nil {
		return err
	}
	if err := replaceOMPArgsSelection(tx, index, fingerprint); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Offset() (int64, error) {
	var n int64
	e := s.DB.QueryRow("SELECT value FROM meta WHERE key='offset'").Scan(&n)
	if e == sql.ErrNoRows {
		return 0, nil
	}
	return n, e
}
func (s *Store) CheckBot(id int64) error {
	if _, e := s.DB.Exec("INSERT INTO meta(key,value) VALUES('bot',?) ON CONFLICT(key) DO NOTHING", id); e != nil {
		return e
	}
	var old int64
	e := s.DB.QueryRow("SELECT value FROM meta WHERE key='bot'").Scan(&old)
	if e == nil && old != id {
		return fmt.Errorf("data directory belongs to another bot")
	}
	return e
}
func (s *Store) Accept(id int64, raw []byte) error {
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	if _, e = tx.Exec("INSERT INTO inbox(id,raw,state,created_at,updated_at) VALUES(?,?, 'pending',?,?) ON CONFLICT(id) DO NOTHING", id, raw, now, now); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO meta VALUES('offset',?) ON CONFLICT(key) DO UPDATE SET value=MAX(value,excluded.value)", id+1); e != nil {
		return e
	}
	return tx.Commit()
}

// AcceptIgnored durably records an unauthorized update without retaining its payload.
func (s *Store) AcceptIgnored(id int64) error {
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	if _, e = tx.Exec("INSERT INTO inbox(id,raw,state,created_at,updated_at) VALUES(?,X'','ignored',?,?) ON CONFLICT(id) DO NOTHING", id, now, now); e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO meta VALUES('offset',?) ON CONFLICT(key) DO UPDATE SET value=MAX(value,excluded.value)", id+1); e != nil {
		return e
	}
	return tx.Commit()
}

// Pending returns at most limit pending inputs from the beginning of the inbox.
func (s *Store) Pending(limit int) ([]Input, error) {
	return s.PendingAfter(-1, int64(^uint64(0)>>1), limit)
}

// PendingAfter returns a bounded page of pending inputs within a stable ID window.
func (s *Store) PendingAfter(afterID, throughID int64, limit int) ([]Input, error) {
	if limit <= 0 {
		return nil, errors.New("pending input limit must be positive")
	}
	rows, err := s.DB.Query("SELECT id,raw FROM inbox WHERE state='pending' AND id>? AND id<=? ORDER BY id LIMIT ?", afterID, throughID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Input
	for rows.Next() {
		var input Input
		if err = rows.Scan(&input.ID, &input.Raw); err != nil {
			return nil, err
		}
		out = append(out, input)
	}
	return out, rows.Err()
}

// UnsettledIDs keeps dispatch ownership across a busy rejection: a submitted
// prompt can become pending again without leaving its worker.
func (s *Store) UnsettledIDs(ids []int64) (map[int64]struct{}, error) {
	pending := make(map[int64]struct{}, len(ids))
	for start := 0; start < len(ids); start += pendingIDQueryBatchSize {
		end := start + pendingIDQueryBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := s.DB.Query("SELECT id FROM inbox WHERE state IN ('pending','submitted') AND id IN ("+placeholders+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			pending[id] = struct{}{}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err = rows.Close(); err != nil {
			return nil, err
		}
	}
	return pending, nil
}
func (s *Store) Mark(id int64, state InboxState) error {
	var expected string
	switch state {
	case InboxSubmitted:
		expected = "'pending'"
	case InboxDone:
		expected = "'pending','submitted'"
	case InboxCancelled:
		expected = "'pending','submitted'"
	case InboxFailed:
		expected = "'pending'"
	case InboxIgnored:
		expected = "'pending'"
	case InboxUncertain:
		expected = "'submitted'"
	default:
		return fmt.Errorf("%w: %s", ErrInboxStateTransition, state)
	}
	columns := "state=?,updated_at=?"
	if state == InboxIgnored {
		columns += ",raw=X''"
	}
	result, err := s.DB.Exec("UPDATE inbox SET "+columns+" WHERE id=? AND state IN ("+expected+")", string(state), time.Now().Unix(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("%w: %s", ErrInboxStateTransition, state)
	}
	return nil
}

// FinishSubmitted settles a submitted inbox row without changing root-task transitions.
func (s *Store) FinishSubmitted(id int64, state InboxState) error {
	switch state {
	case InboxDone, InboxCancelled, InboxFailed, InboxUncertain:
	default:
		return fmt.Errorf("%w: %s", ErrInboxStateTransition, state)
	}
	result, err := s.DB.Exec("UPDATE inbox SET state=?,updated_at=? WHERE id=? AND state='submitted'", string(state), time.Now().Unix(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("%w: %s", ErrInboxStateTransition, state)
	}
	return nil
}

// ReopenSubmission returns a submitted inbox row to pending after omp refused the prompt before admitting it.
func (s *Store) ReopenSubmission(id int64) error {
	result, err := s.DB.Exec("UPDATE inbox SET state='pending',task_submission=0,updated_at=? WHERE id=? AND state='submitted' AND task_submission=1", time.Now().Unix(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrInboxStateTransition
	}
	return nil
}

// Submit records a task and its reply target before sending it to OMP.
func (s *Store) Submit(id, replyTo int64) error {
	return s.submitInput(id, replyTo, true)
}

// SubmitControl records a control with a reply target, without a task warning on restart.
func (s *Store) SubmitControl(id, replyTo int64) error {
	return s.submitInput(id, replyTo, false)
}

func (s *Store) submitInput(id, replyTo int64, task bool) error {
	if replyTo < 0 {
		return errors.New("invalid reply target")
	}
	result, err := s.DB.Exec("UPDATE inbox SET state='submitted',reply_to=?,task_submission=?,updated_at=? WHERE id=? AND state='pending'", replyTo, task, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrInboxStateTransition
	}
	return nil
}
func (s *Store) Binding(bot, chat, thread int64) (Binding, error) {
	b := Binding{Bot: bot, Chat: chat, Thread: thread}
	err := s.DB.QueryRow("SELECT workspace,session,session_id,generation,last_used_at,running,interrupted,auto_session_name_pending FROM bindings WHERE bot=? AND chat=? AND thread=?", bot, chat, thread).Scan(&b.Workspace, &b.Session, &b.SessionID, &b.Generation, &b.LastUsedAt, &b.Running, &b.Interrupted, &b.AutoSessionNamePending)
	return b, err
}

func scanBinding(scanner interface{ Scan(...any) error }) (Binding, error) {
	var b Binding
	err := scanner.Scan(&b.Bot, &b.Chat, &b.Thread, &b.Workspace, &b.Session, &b.SessionID, &b.Generation, &b.LastUsedAt, &b.Running, &b.Interrupted, &b.AutoSessionNamePending)
	return b, err
}

// ModelRoleSelection is display metadata, not a request to configure OMP.
// The native ID and path identify the session, even after its last topic is deleted.
type ModelRoleSelection struct {
	Role, Provider, ModelID string
}

func (s *Store) ModelRole(b Binding) (ModelRoleSelection, error) {
	var selected ModelRoleSelection
	err := s.DB.QueryRow(`SELECT model_role,provider,model_id FROM session_model_roles
 WHERE bot=? AND session_id=? AND session=?`, b.Bot, b.SessionID, b.Session).Scan(&selected.Role, &selected.Provider, &selected.ModelID)
	if err == sql.ErrNoRows {
		return ModelRoleSelection{}, nil
	}
	return selected, err
}

// The running binding authorizes a write but does not own the marker. A direct
// model selection (zero value) clears it for all future resumes of this session.
func (s *Store) SetModelRole(b Binding, selected ModelRoleSelection) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM bindings
 WHERE bot=? AND chat=? AND thread=? AND generation=? AND session=? AND session_id=? AND running=1
 AND session<>'' AND session_id<>'' AND NOT EXISTS (SELECT 1 FROM migrations WHERE bot=? AND chat=? AND thread=?))`,
		b.Bot, b.Chat, b.Thread, b.Generation, b.Session, b.SessionID, b.Bot, b.Chat, b.Thread).Scan(&current)
	if err != nil {
		return err
	}
	if !current {
		return ErrStaleBinding
	}
	if selected == (ModelRoleSelection{}) {
		_, err = tx.Exec(`DELETE FROM session_model_roles WHERE bot=? AND session_id=? AND session=?`, b.Bot, b.SessionID, b.Session)
	} else {
		_, err = tx.Exec(`INSERT INTO session_model_roles(bot,session_id,session,model_role,provider,model_id)
 VALUES(?,?,?,?,?,?) ON CONFLICT(bot,session_id,session) DO UPDATE SET
 model_role=excluded.model_role,provider=excluded.provider,model_id=excluded.model_id`,
			b.Bot, b.SessionID, b.Session, selected.Role, selected.Provider, selected.ModelID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ConsumeAutoSessionName claims the current binding's one-shot naming eligibility.
func (s *Store) ConsumeAutoSessionName(b Binding) (bool, error) {
	if !b.AutoSessionNamePending {
		return false, nil
	}
	result, err := s.DB.Exec(`UPDATE bindings SET auto_session_name_pending=0
WHERE bot=? AND chat=? AND thread=? AND generation=? AND session_id=? AND session=? AND workspace=? AND auto_session_name_pending=1
AND NOT EXISTS (SELECT 1 FROM migrations WHERE bot=? AND chat=? AND thread=?)
AND NOT EXISTS (SELECT 1 FROM startup_intents WHERE bot=? AND chat=? AND thread=?)`,
		b.Bot, b.Chat, b.Thread, b.Generation, b.SessionID, b.Session, b.Workspace, b.Bot, b.Chat, b.Thread, b.Bot, b.Chat, b.Thread)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (s *Store) PinnedSessions(bot, chat, thread int64, workspace string) (map[string]struct{}, error) {
	rows, err := s.DB.Query("SELECT session_id FROM session_favorites WHERE bot=? AND chat=? AND thread=? AND workspace=?", bot, chat, thread, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pinned := make(map[string]struct{})
	for rows.Next() {
		var sessionID string
		if err := rows.Scan(&sessionID); err != nil {
			return nil, err
		}
		pinned[strings.ToLower(sessionID)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return pinned, nil
}

func (s *Store) SetPinnedSession(bot, chat, thread int64, workspace, sessionID string, pinned bool) error {
	if workspace == "" || sessionID == "" {
		return errors.New("invalid pinned session")
	}
	if pinned {
		_, err := s.DB.Exec("INSERT INTO session_favorites(bot,chat,thread,workspace,session_id) VALUES(?,?,?,?,?) ON CONFLICT(bot,chat,thread,workspace,session_id) DO NOTHING", bot, chat, thread, workspace, strings.ToLower(sessionID))
		return err
	}
	_, err := s.DB.Exec("DELETE FROM session_favorites WHERE bot=? AND chat=? AND thread=? AND workspace=? AND session_id=?", bot, chat, thread, workspace, strings.ToLower(sessionID))
	return err
}

const conflictingSessionPathQuery = `SELECT EXISTS(SELECT 1 FROM bindings WHERE bot=? AND session_id=? COLLATE NOCASE AND session<>?)`

// CheckSessionReferencePath rejects same-ID bindings to a different or unknown file.
func (s *Store) CheckSessionReferencePath(ctx context.Context, bot int64, sessionID, sessionFile string) error {
	return checkSessionReferencePath(s.DB.QueryRowContext(ctx, conflictingSessionPathQuery, bot, sessionID, sessionFile))
}

func checkSessionReferencePath(row *sql.Row) error {
	var conflicting bool
	if err := row.Scan(&conflicting); err != nil {
		return err
	}
	if conflicting {
		return ErrSessionPathConflict
	}
	return nil
}

// SessionReferencePaths returns candidate saved paths for picker deletion. History
// has no saved session ID; a matching basename is only a candidate until OMP
// proves the same directory entry. No filesystem inspection occurs here.
func (s *Store) SessionReferencePaths(ctx context.Context, bot int64, sessionID, sessionFile string) ([]string, error) {
	suffix := string(filepath.Separator) + filepath.Base(sessionFile)
	rows, err := s.DB.QueryContext(ctx, `SELECT session FROM bindings WHERE bot=? AND session_id=? COLLATE NOCASE
UNION SELECT session FROM session_model_roles WHERE bot=? AND session_id=?
UNION SELECT session FROM history WHERE bot=? AND substr(session, -length(?))=? COLLATE NOCASE`, bot, sessionID, bot, sessionID, bot, suffix, suffix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

// DeleteSessionReferences atomically settles the native file and its proved,
// still-absent aliases despite caller cancellation.
func (s *Store) DeleteSessionReferences(bot int64, sessionID string, sessionFiles []string) (int64, error) {
	return s.deleteSessionReferences(context.Background(), bot, sessionID, sessionFiles, false)
}

// DeleteBoundSessionReferences also rejects conflicting same-ID bindings before cleanup.
func (s *Store) DeleteBoundSessionReferences(bot int64, sessionID, sessionFile string) (int64, error) {
	return s.deleteSessionReferences(context.Background(), bot, sessionID, []string{sessionFile}, true)
}

// DeleteMissingSessionReferences requires every same-ID binding to use the missing file.
// The caller must verify the file is absent and reserve the session against use.
func (s *Store) DeleteMissingSessionReferences(ctx context.Context, bot int64, sessionID, sessionFile string) (int64, error) {
	return s.deleteSessionReferences(ctx, bot, sessionID, []string{sessionFile}, true)
}

// SettleSessionReferences verifies and removes one path at a time inside a
// write transaction. If verify declines the first path, nothing is committed.
// Other unverified paths are skipped. Conflicts or errors roll back the entire
// group. Neither callback may access the database or wait for a lock whose
// holder could need the database.
// beforeCommit runs after the last DELETE, with no more filesystem proofs to
// collect; no count or paths are returned until commit succeeds.
func (s *Store) SettleSessionReferences(ctx context.Context, bot int64, sessionID string, files []string, requireSameFile bool, verify func(path string, primary bool) (bool, error), beforeCommit func() error) (int64, []string, error) {
	encoded, err := sessionCleanupPaths(sessionID, files)
	if err != nil {
		return 0, nil, err
	}
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		// SQLite's busy handler can outlast context cancellation. Cap its
		// wait to the remaining settlement budget, only on this connection.
		var busyMS int64
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyMS); err != nil {
			return 0, nil, err
		}
		if remaining := max(0, time.Until(deadline).Milliseconds()); remaining < busyMS {
			defer func() {
				if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout=%d", busyMS)); err != nil {
					_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				}
			}()
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", remaining)); err != nil {
				return 0, nil, err
			}
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	// A zero-row write acquires SQLite's writer reservation (like BEGIN
	// IMMEDIATE), without modifying data or firing row triggers. BeginTx alone
	// would leave the transaction deferred past the filesystem proofs.
	if _, err := tx.ExecContext(ctx, `UPDATE bindings SET session=session WHERE 0`); err != nil {
		return 0, nil, err
	}
	// Check the whole candidate group before deleting any rows, including
	// migration locks on aliases discoverable only from history.
	if err := checkSessionCleanup(ctx, tx, bot, sessionID, files[0], encoded, requireSameFile); err != nil {
		return 0, nil, err
	}
	var count int64
	var settled []string
	for i, file := range files {
		one := encoded
		if len(files) > 1 {
			one, err = marshalCleanupSessionFiles(files[i : i+1])
			if err != nil {
				return 0, nil, err
			}
		}
		absent, err := verify(file, i == 0)
		if err != nil || i == 0 && !absent {
			return 0, nil, err
		}
		if !absent {
			continue
		}
		removed, err := removeSessionReferences(ctx, tx, bot, sessionID, one)
		if err != nil {
			return 0, nil, err
		}
		count += removed
		settled = append(settled, file)
	}
	if err := beforeCommit(); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return count, settled, nil
}

// JSON carries the whole path set in one parameter. Use a hex wrapper only for
// paths that cannot round-trip as SQLite JSON strings without losing bytes.
func marshalCleanupSessionFiles(files []string) ([]byte, error) {
	var escaped []any
	for i, file := range files {
		if !filepath.IsAbs(file) {
			return nil, errors.New("invalid session file")
		}
		if !utf8.ValidString(file) || strings.IndexByte(file, 0) >= 0 {
			if escaped == nil {
				escaped = make([]any, len(files))
				for j, prev := range files[:i] {
					escaped[j] = prev
				}
			}
			escaped[i] = [1]string{hex.EncodeToString([]byte(file))}
		} else if escaped != nil {
			escaped[i] = file
		}
	}
	if escaped != nil {
		return json.Marshal(escaped)
	}
	return json.Marshal(files)
}

const cleanupSessionFilesCTE = `WITH files(path) AS (
 SELECT CASE type WHEN 'array' THEN CAST(unhex(value ->> 0) AS TEXT) ELSE value END
 FROM json_each(CAST(?1 AS TEXT))
) `

func (s *Store) deleteSessionReferences(ctx context.Context, bot int64, sessionID string, sessionFiles []string, requireSameFile bool) (int64, error) {
	paths, err := sessionCleanupPaths(sessionID, sessionFiles)
	if err != nil {
		return 0, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := checkSessionCleanup(ctx, tx, bot, sessionID, sessionFiles[0], paths, requireSameFile); err != nil {
		return 0, err
	}
	count, err := removeSessionReferences(ctx, tx, bot, sessionID, paths)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

func sessionCleanupPaths(sessionID string, files []string) ([]byte, error) {
	if sessionID == "" {
		return nil, errors.New("invalid session ID")
	}
	if len(files) == 0 {
		return nil, errors.New("missing session file")
	}
	return marshalCleanupSessionFiles(files)
}

func checkSessionCleanup(ctx context.Context, tx *sql.Tx, bot int64, sessionID, primary string, paths []byte, requireSameFile bool) error {
	var locked bool
	if err := tx.QueryRowContext(ctx, cleanupSessionFilesCTE+`SELECT EXISTS(
 SELECT 1 FROM migrations WHERE bot=?2 AND (
  session_id=?3 COLLATE NOCASE OR candidate_id=?3 COLLATE NOCASE
  OR session IN (SELECT path FROM files) OR candidate_file IN (SELECT path FROM files)
 ))`, paths, bot, sessionID).Scan(&locked); err != nil {
		return err
	}
	if locked {
		return ErrMigrationLocked
	}
	if requireSameFile {
		return checkSessionReferencePath(tx.QueryRowContext(ctx, conflictingSessionPathQuery, bot, sessionID, primary))
	}
	return nil
}

func removeSessionReferences(ctx context.Context, tx *sql.Tx, bot int64, sessionID string, paths []byte) (int64, error) {
	if _, err := tx.ExecContext(ctx, cleanupSessionFilesCTE+`DELETE FROM history WHERE bot=?2 AND session IN (SELECT path FROM files)`, paths, bot); err != nil {
		return 0, err
	}
	_, err := tx.ExecContext(ctx, cleanupSessionFilesCTE+`DELETE FROM session_model_roles WHERE bot=?2 AND session_id=?3 AND session IN (SELECT path FROM files)`, paths, bot, sessionID)
	if err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, cleanupSessionFilesCTE+`DELETE FROM bindings WHERE bot=?2 AND session_id=?3 COLLATE NOCASE AND session IN (SELECT path FROM files)`, paths, bot, sessionID)
	if err != nil {
		return 0, err
	}
	// Pins store only IDs; they cannot distinguish a copy in another preset.
	return result.RowsAffected()
}

// SetPinnedSessionIfGeneration changes a favorite only while the conversation
// still has the picker generation that produced the action.
func (s *Store) SetPinnedSessionIfGeneration(bot, chat, thread, generation int64, workspace, sessionID string, pinned bool) (bool, error) {
	if workspace == "" || sessionID == "" {
		return false, errors.New("invalid pinned session")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current int64
	if err = tx.QueryRow("SELECT generation FROM bindings WHERE bot=? AND chat=? AND thread=?", bot, chat, thread).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if current != generation {
		return false, nil
	}
	if pinned {
		_, err = tx.Exec("INSERT INTO session_favorites(bot,chat,thread,workspace,session_id) VALUES(?,?,?,?,?) ON CONFLICT(bot,chat,thread,workspace,session_id) DO NOTHING", bot, chat, thread, workspace, strings.ToLower(sessionID))
	} else {
		_, err = tx.Exec("DELETE FROM session_favorites WHERE bot=? AND chat=? AND thread=? AND workspace=? AND session_id=?", bot, chat, thread, workspace, strings.ToLower(sessionID))
	}
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) Save(b Binding) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := migrationGuard(tx, b.Bot, b.Chat, b.Thread); err != nil {
		return err
	}
	if err := migrationSessionGuard(tx, b.Bot, b.Session, b.SessionID); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) SELECT bot,chat,thread,workspace,session,generation FROM bindings WHERE bot=? AND chat=? AND thread=?", b.Bot, b.Chat, b.Thread); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO bindings(bot,chat,thread,workspace,session,session_id,generation,last_used_at,running,interrupted,auto_session_name_pending) VALUES(?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(bot,chat,thread) DO UPDATE SET workspace=excluded.workspace,session=excluded.session,session_id=excluded.session_id,generation=excluded.generation,last_used_at=excluded.last_used_at,running=excluded.running,interrupted=excluded.interrupted,
auto_session_name_pending=CASE WHEN bindings.workspace=excluded.workspace AND bindings.session=excluded.session AND bindings.session_id=excluded.session_id AND bindings.generation=excluded.generation THEN bindings.auto_session_name_pending ELSE 0 END`, b.Bot, b.Chat, b.Thread, b.Workspace, b.Session, b.SessionID, b.Generation, b.LastUsedAt, b.Running, b.Interrupted, b.AutoSessionNamePending); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) MoveBinding(previous, next Binding) error {
	if previous.Bot <= 0 || previous.Chat == 0 || previous.Thread < 0 || previous.Generation <= 0 ||
		!previous.Running || !filepath.IsAbs(previous.Workspace) || !filepath.IsAbs(previous.Session) ||
		next.Bot != previous.Bot || next.Chat != previous.Chat || next.Thread != previous.Thread ||
		next.Generation != previous.Generation+1 || !strings.EqualFold(next.SessionID, previous.SessionID) ||
		!next.Running || next.Interrupted || next.AutoSessionNamePending != previous.AutoSessionNamePending || !filepath.IsAbs(next.Workspace) || !filepath.IsAbs(next.Session) {
		return errors.New("invalid session binding move")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := migrationGuard(tx, previous.Bot, previous.Chat, previous.Thread); err != nil {
		return err
	}
	if err := migrationSessionGuard(tx, previous.Bot, previous.Session, previous.SessionID); err != nil {
		return err
	}
	current, err := scanBinding(tx.QueryRow("SELECT bot,chat,thread,workspace,session,session_id,generation,last_used_at,running,interrupted,auto_session_name_pending FROM bindings WHERE bot=? AND chat=? AND thread=?", previous.Bot, previous.Chat, previous.Thread))
	if err != nil {
		return err
	}
	if current != previous {
		return ErrStaleBinding
	}
	var shared bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM bindings WHERE bot=? AND session_id=? COLLATE NOCASE AND NOT(chat=? AND thread=?))", previous.Bot, previous.SessionID, previous.Chat, previous.Thread).Scan(&shared); err != nil {
		return err
	}
	if shared {
		return ErrSessionShared
	}
	if _, err = tx.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) SELECT bot,chat,thread,workspace,session,generation FROM bindings WHERE bot=? AND chat=? AND thread=?", previous.Bot, previous.Chat, previous.Thread); err != nil {
		return err
	}
	result, err := tx.Exec(`UPDATE bindings SET workspace=?,session=?,session_id=?,generation=?,last_used_at=?,running=1,interrupted=0,auto_session_name_pending=? WHERE bot=? AND chat=? AND thread=? AND generation=? AND session_id=? COLLATE NOCASE AND session=? AND workspace=?`,
		next.Workspace, next.Session, next.SessionID, next.Generation, next.LastUsedAt, next.AutoSessionNamePending, previous.Bot, previous.Chat, previous.Thread, previous.Generation, previous.SessionID, previous.Session, previous.Workspace)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrStaleBinding
	}
	if err = carryPlan(tx, previous.Generation, next); err != nil {
		return err
	}
	if previous.Session != next.Session {
		// A historical record at the destination must not override the moved session.
		_, err = tx.Exec(`DELETE FROM session_model_roles WHERE bot=? AND session_id=? AND session=?`, next.Bot, next.SessionID, next.Session)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE session_model_roles SET session=? WHERE bot=? AND session_id=? AND session=?`,
			next.Session, previous.Bot, previous.SessionID, previous.Session)
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`INSERT INTO session_favorites(bot,chat,thread,workspace,session_id)
SELECT bot,chat,thread,?,session_id FROM session_favorites WHERE bot=? AND chat=? AND thread=? AND workspace=? AND session_id=? COLLATE NOCASE
ON CONFLICT(bot,chat,thread,workspace,session_id) DO NOTHING`, next.Workspace, previous.Bot, previous.Chat, previous.Thread, previous.Workspace, previous.SessionID); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM session_favorites WHERE bot=? AND chat=? AND thread=? AND workspace=? AND session_id=? COLLATE NOCASE", previous.Bot, previous.Chat, previous.Thread, previous.Workspace, previous.SessionID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) HasOtherSessionBinding(bot, chat, thread int64, sessionID string) (bool, error) {
	if bot <= 0 || chat == 0 || thread < 0 || sessionID == "" {
		return false, errors.New("invalid session binding lookup")
	}
	var shared bool
	err := s.DB.QueryRow("SELECT EXISTS(SELECT 1 FROM bindings WHERE bot=? AND session_id=? COLLATE NOCASE AND NOT(chat=? AND thread=?))", bot, sessionID, chat, thread).Scan(&shared)
	return shared, err
}

func (s *Store) BindingsForChat(bot, chat int64) ([]BindingListEntry, error) {
	rows, err := s.DB.Query("SELECT bot,chat,thread,workspace,session,session_id,generation,last_used_at,running,interrupted,auto_session_name_pending FROM bindings WHERE bot=? AND chat=? ORDER BY thread", bot, chat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	entries := make(map[bindingKey]BindingListEntry)
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, err
		}
		copy := b
		entries[bindingKey{bot: b.Bot, chat: b.Chat, thread: b.Thread}] = BindingListEntry{Binding: &copy}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	intentRows, err := s.DB.Query("SELECT bot,chat,thread,kind,workspace,session,generation FROM startup_intents WHERE bot=? AND chat=? ORDER BY thread", bot, chat)
	if err != nil {
		return nil, err
	}
	defer intentRows.Close()
	for intentRows.Next() {
		var intent StartIntent
		if err = intentRows.Scan(&intent.Bot, &intent.Chat, &intent.Thread, &intent.Kind, &intent.Workspace, &intent.Session, &intent.Generation); err != nil {
			return nil, err
		}
		copy := intent
		key := bindingKey{bot: intent.Bot, chat: intent.Chat, thread: intent.Thread}
		entry := entries[key]
		entry.Intent = &copy
		entries[key] = entry
	}
	if err = intentRows.Err(); err != nil {
		return nil, err
	}
	keys := make([]bindingKey, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(left, right bindingKey) int {
		if left.thread < right.thread {
			return -1
		}
		if left.thread > right.thread {
			return 1
		}
		return 0
	})
	result := make([]BindingListEntry, 0, len(keys))
	for _, key := range keys {
		result = append(result, entries[key])
	}
	return result, nil
}

func (s *Store) TouchBinding(bot, chat, thread, generation, usedAt int64) (bool, error) {
	result, err := s.DB.Exec("UPDATE bindings SET last_used_at=? WHERE bot=? AND chat=? AND thread=? AND generation=? AND NOT EXISTS (SELECT 1 FROM migrations WHERE bot=? AND chat=? AND thread=?)", usedAt, bot, chat, thread, generation, bot, chat, thread)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

func (s *Store) DeleteClosedBinding(bot, chat, thread, generation int64) (bool, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.Exec("DELETE FROM bindings WHERE bot=? AND chat=? AND thread=? AND generation=? AND running=0 AND NOT EXISTS (SELECT 1 FROM startup_intents WHERE bot=? AND chat=? AND thread=?) AND NOT EXISTS (SELECT 1 FROM migrations WHERE bot=? AND chat=? AND thread=?)", bot, chat, thread, generation, bot, chat, thread, bot, chat, thread)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed != 1 {
		return false, nil
	}
	if _, err = tx.Exec("DELETE FROM history WHERE bot=? AND chat=? AND thread=?", bot, chat, thread); err != nil {
		return false, err
	}
	if _, err = tx.Exec("DELETE FROM session_favorites WHERE bot=? AND chat=? AND thread=?", bot, chat, thread); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) RunningBindings(bot int64) ([]Binding, error) {
	rows, err := s.DB.Query("SELECT bot,chat,thread,workspace,session,session_id,generation,last_used_at,running,interrupted,auto_session_name_pending FROM bindings WHERE bot=? AND running=1 ORDER BY chat,thread", bot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bindings []Binding
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, b)
	}
	return bindings, rows.Err()
}

func backfillSessionIDs(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT bot,chat,thread,session FROM bindings WHERE session_id='' ")
	if err != nil {
		return err
	}
	type bindingKey struct{ bot, chat, thread int64 }
	ids := make(map[bindingKey]string)
	for rows.Next() {
		var key bindingKey
		var session string
		if err = rows.Scan(&key.bot, &key.chat, &key.thread, &session); err != nil {
			rows.Close()
			return err
		}
		if id := sessionIDFromPath(session); id != "" {
			ids[key] = id
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for key, id := range ids {
		if _, err = tx.Exec("UPDATE bindings SET session_id=? WHERE bot=? AND chat=? AND thread=?", id, key.bot, key.chat, key.thread); err != nil {
			return err
		}
	}
	return nil
}

func sessionIDFromPath(session string) string {
	base := strings.TrimSuffix(filepath.Base(session), ".jsonl")
	if id := validSessionID(base); id != "" {
		return id
	}
	if separator := strings.LastIndexByte(base, '_'); separator >= 0 {
		return validSessionID(base[separator+1:])
	}
	return ""
}

func validSessionID(id string) string {
	if len(id) < 8 || len(id) > 64 || strings.HasPrefix(id, "-") || strings.HasSuffix(id, "-") {
		return ""
	}
	for _, r := range id {
		if r != '-' && !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') && !(r >= 'A' && r <= 'F') {
			return ""
		}
	}
	return id
}

func (s *Store) SetRunning(b Binding, running bool) error {
	result, err := s.DB.Exec("UPDATE bindings SET running=? WHERE bot=? AND chat=? AND thread=? AND generation=? AND NOT EXISTS (SELECT 1 FROM migrations WHERE bot=? AND chat=? AND thread=?)", running, b.Bot, b.Chat, b.Thread, b.Generation, b.Bot, b.Chat, b.Thread)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrStaleBinding
	}
	return nil
}

// InterruptTask atomically settles a submitted task as uncertain, queues any
// remaining replies and marks the running generation for a restart notice.
func (s *Store) InterruptTask(ctx context.Context, b Binding, id int64, replies []string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := completeInboxWithRepliesTx(ctx, tx, id, b.Chat, b.Thread, InboxUncertain, replies, 0, "", false, nil, false); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE bindings SET interrupted=1 WHERE bot=? AND chat=? AND thread=? AND generation=? AND running=1", b.Bot, b.Chat, b.Thread, b.Generation)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrStaleBinding
	}
	return tx.Commit()
}

func (s *Store) CleanupMessages(ctx context.Context, cutoff int64) (CleanupResult, error) {
	var result CleanupResult
	for {
		count, err := s.cleanupInboxBatch(ctx, cutoff)
		if err != nil {
			return result, err
		}
		result.Inbox += count
		if count < messageCleanupBatchSize {
			break
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
	}
	for {
		count, paths, err := s.cleanupOutboxBatch(ctx, cutoff)
		if err != nil {
			return result, err
		}
		result.Outbox += count
		result.AttachmentPaths = append(result.AttachmentPaths, paths...)
		if count < messageCleanupBatchSize {
			break
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
	}
	for {
		count, err := s.CleanupFollowupRequests(ctx, cutoff)
		if err != nil {
			return result, err
		}
		result.Followups += count
		if count < messageCleanupBatchSize {
			return result, nil
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
	}
}

func (s *Store) OutboxAttachmentPaths(ctx context.Context) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, "SELECT path FROM outbox WHERE kind IN ('photo','document') AND path != ''")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

func (s *Store) cleanupInboxBatch(ctx context.Context, cutoff int64) (int64, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM inbox WHERE id IN (SELECT id FROM inbox WHERE state IN ('done','cancelled','ignored','failed','uncertain') AND NOT EXISTS (SELECT 1 FROM progress_messages WHERE inbox_id=inbox.id) AND updated_at<? AND NOT EXISTS (SELECT 1 FROM migrations WHERE inbox_id=inbox.id) ORDER BY id LIMIT ?)", cutoff, messageCleanupBatchSize)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return count, tx.Commit()
}

func (s *Store) cleanupOutboxBatch(ctx context.Context, cutoff int64) (int64, []string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	// Deliverable metadata and reserved actions keep their source body until settled.
	const query = "SELECT candidate.id FROM outbox AS candidate WHERE candidate.state IN ('done','sent','failed','uncertain','cancelled') AND NOT (candidate.state='done' AND candidate.message_id>0 AND ((candidate.header_editable=1 AND candidate.header_pending=1) OR candidate.actions_pending IN (1,2))) AND candidate.updated_at<? AND NOT EXISTS (SELECT 1 FROM progress_messages WHERE inbox_id=candidate.inbox_id) AND NOT EXISTS (SELECT 1 FROM final_actions WHERE outbox_id=candidate.id AND consumed=0 AND consumed_by<>0) ORDER BY candidate.id LIMIT ?"
	rows, err := tx.QueryContext(ctx, "SELECT path FROM outbox WHERE id IN ("+query+") AND kind IN ('photo','document')", cutoff, messageCleanupBatchSize)
	if err != nil {
		return 0, nil, err
	}
	var paths []string
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			rows.Close()
			return 0, nil, err
		}
		paths = append(paths, path)
	}
	if err = rows.Close(); err != nil {
		return 0, nil, err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM outbox WHERE id IN ("+query+")", cutoff, messageCleanupBatchSize)
	if err != nil {
		return 0, nil, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, nil, err
	}
	if err = tx.Commit(); err != nil {
		return 0, nil, err
	}
	return count, paths, nil
}
func (s *Store) PrepareStart(previous Binding, intent StartIntent) error {
	if previous.Generation < 0 || (intent.Kind != "new" && intent.Kind != "resume") || intent.Generation != previous.Generation+1 || intent.Bot != previous.Bot || intent.Chat != previous.Chat || intent.Thread != previous.Thread {
		return errors.New("invalid startup intent")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := migrationGuard(tx, previous.Bot, previous.Chat, previous.Thread); err != nil {
		return err
	}
	if err := migrationSessionGuard(tx, intent.Bot, intent.Session, sessionIDFromPath(intent.Session)); err != nil {
		return err
	}
	if previous.Running {
		result, err := tx.Exec("UPDATE bindings SET running=0 WHERE bot=? AND chat=? AND thread=? AND generation=? AND running=1", previous.Bot, previous.Chat, previous.Thread, previous.Generation)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return errors.New("startup binding changed")
		}
	}
	where := "NOT EXISTS (SELECT 1 FROM bindings WHERE bot=? AND chat=? AND thread=?)"
	args := []any{intent.Bot, intent.Chat, intent.Thread, intent.Kind, intent.Workspace, intent.Session, intent.Generation, time.Now().Unix(), previous.Bot, previous.Chat, previous.Thread}
	if previous.Generation > 0 {
		where = "EXISTS (SELECT 1 FROM bindings WHERE bot=? AND chat=? AND thread=? AND generation=?)"
		args = append(args, previous.Generation)
	}
	query := "INSERT INTO startup_intents(bot,chat,thread,kind,workspace,session,generation,created_at) SELECT ?,?,?,?,?,?,?,? WHERE " + where
	result, err := tx.Exec(query, args...)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return errors.New("startup binding changed")
	}
	return tx.Commit()
}
func (s *Store) CommitStart(b Binding) error {
	return s.CommitStartWithArgsPreset(b, 0, "")
}

// IDs can be shared by copies in different presets. Accept an alias only
// for the very same file, and a changed ID only for a native continuation.
func sameNativeSession(previous, next Binding, continues func(previous Binding) bool) bool {
	if previous.SessionID == "" || previous.Session == "" || next.Session == "" {
		return false
	}
	if !strings.EqualFold(previous.SessionID, next.SessionID) {
		return continues != nil && continues(previous)
	}
	if previous.Session == next.Session {
		return true
	}
	a, err := os.Stat(previous.Session)
	if err != nil {
		return false
	}
	b, err := os.Stat(next.Session)
	return err == nil && os.SameFile(a, b)
}

// StartPlanCheck binds a filesystem check to the exact source and destination
// identities. Only a resume of a marked generation needs filesystem work.
type StartPlanCheck struct {
	previous, next Binding
	carry          bool
}

// CheckStartPlan releases the single SQLite connection before checking aliases
// or asking the bridge to verify a native continuation with a different ID.
func (s *Store) CheckStartPlan(next Binding, continues func(previous Binding) bool) (StartPlanCheck, error) {
	check := StartPlanCheck{next: next}
	if next.Generation <= 1 {
		return check, nil
	}
	previous := &check.previous
	err := s.DB.QueryRow(`SELECT b.generation,b.session,b.session_id FROM bindings b
		JOIN startup_intents i USING(bot,chat,thread)
		JOIN meta m ON m.key=? AND m.value IN (b.generation,~b.generation)
		WHERE b.bot=? AND b.chat=? AND b.thread=? AND i.kind='resume' AND i.generation=?`,
		planKey(next), next.Bot, next.Chat, next.Thread, next.Generation).Scan(&previous.Generation, &previous.Session, &previous.SessionID)
	if err == sql.ErrNoRows {
		return check, nil
	}
	if err != nil {
		return check, err
	}
	if previous.Generation+1 != next.Generation {
		return check, ErrStaleBinding
	}
	check.carry = sameNativeSession(*previous, next, continues)
	return check, nil
}

// CommitStartWithArgsPreset also saves an inherited topic preset, if nonzero.
func (s *Store) CommitStartWithArgsPreset(b Binding, index int, fingerprint string) error {
	check, err := s.CheckStartPlan(b, nil)
	if err != nil {
		return err
	}
	return s.CommitCheckedStart(check, index, fingerprint)
}

// CommitCheckedStart revalidates the source of the Plan check in the same
// transaction that publishes the binding, marker and inherited preset.
func (s *Store) CommitCheckedStart(check StartPlanCheck, index int, fingerprint string) error {
	b := check.next
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var generation int64
	var kind string
	var marker sql.NullInt64
	if err = tx.QueryRow(`SELECT generation,kind,(SELECT value FROM meta WHERE key=?)
		FROM startup_intents WHERE bot=? AND chat=? AND thread=?`, planKey(b), b.Bot, b.Chat, b.Thread).Scan(&generation, &kind, &marker); err != nil {
		return err
	}
	if generation != b.Generation {
		return errors.New("startup intent changed")
	}
	if kind != "new" {
		b.AutoSessionNamePending = false
	}
	lastUsedAt := b.LastUsedAt
	var previous Binding
	if err = tx.QueryRow(`SELECT last_used_at,generation,session,session_id FROM bindings WHERE bot=? AND chat=? AND thread=?`,
		b.Bot, b.Chat, b.Thread).Scan(&lastUsedAt, &previous.Generation, &previous.Session, &previous.SessionID); err != nil && err != sql.ErrNoRows {
		return err
	}
	if check.previous.Generation != 0 && previous != check.previous {
		return ErrStaleBinding
	}
	if marker.Valid {
		resume := kind == "resume" && (marker.Int64 == previous.Generation || marker.Int64 == ^previous.Generation)
		if resume && check.previous.Generation == 0 {
			return ErrStaleBinding
		}
		if resume && check.carry {
			err = carryPlan(tx, previous.Generation, b)
		} else {
			_, err = tx.Exec("DELETE FROM meta WHERE key=?", planKey(b))
		}
		if err != nil {
			return err
		}
	}
	if _, err = tx.Exec("INSERT INTO history(bot,chat,thread,workspace,session,generation) SELECT bot,chat,thread,workspace,session,generation FROM bindings WHERE bot=? AND chat=? AND thread=?", b.Bot, b.Chat, b.Thread); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO bindings(bot,chat,thread,workspace,session,session_id,generation,last_used_at,running,interrupted,auto_session_name_pending) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(bot,chat,thread) DO UPDATE SET workspace=excluded.workspace,session=excluded.session,session_id=excluded.session_id,generation=excluded.generation,last_used_at=excluded.last_used_at,running=excluded.running,interrupted=excluded.interrupted,auto_session_name_pending=excluded.auto_session_name_pending", b.Bot, b.Chat, b.Thread, b.Workspace, b.Session, b.SessionID, b.Generation, lastUsedAt, b.Running, b.Interrupted, b.AutoSessionNamePending); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM startup_intents WHERE bot=? AND chat=? AND thread=? AND generation=?", b.Bot, b.Chat, b.Thread, b.Generation); err != nil {
		return err
	}
	if index != 0 {
		_, err = tx.Exec("INSERT INTO omp_topic_args_selection(bot,chat,thread,preset_index,args_fingerprint) VALUES(?,?,?,?,?)", b.Bot, b.Chat, b.Thread, index, fingerprint)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) CancelStart(intent StartIntent) error {
	_, err := s.retireStartupIntents(context.Background(), "i.bot=? AND i.chat=? AND i.thread=? AND i.generation=?", intent.Bot, intent.Chat, intent.Thread, intent.Generation)
	return err
}

func (s *Store) CleanupExpiredStarts(ctx context.Context, cutoff int64) (int64, error) {
	return s.retireStartupIntents(ctx, "i.created_at>0 AND i.created_at<?", cutoff)
}

func (s *Store) ExpireStart(ctx context.Context, intent StartIntent, cutoff int64) (bool, error) {
	count, err := s.retireStartupIntents(ctx, "i.bot=? AND i.chat=? AND i.thread=? AND i.generation=? AND i.created_at>0 AND i.created_at<?", intent.Bot, intent.Chat, intent.Thread, intent.Generation, cutoff)
	return count != 0, err
}

// retireStartupIntents removes only intents matching the supplied predicate.
func (s *Store) retireStartupIntents(ctx context.Context, predicate string, args ...any) (int64, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM startup_intents WHERE rowid IN (SELECT i.rowid FROM startup_intents AS i WHERE "+predicate+")", args...)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Store) PendingStarts(bot int64) ([]StartIntent, error) {
	rows, err := s.DB.Query("SELECT bot,chat,thread,kind,workspace,session,generation FROM startup_intents WHERE bot=? ORDER BY chat,thread", bot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var intents []StartIntent
	for rows.Next() {
		var intent StartIntent
		if err = rows.Scan(&intent.Bot, &intent.Chat, &intent.Thread, &intent.Kind, &intent.Workspace, &intent.Session, &intent.Generation); err != nil {
			return nil, err
		}
		intents = append(intents, intent)
	}
	return intents, rows.Err()
}

// EnqueueInterruptedNotice atomically queues the interruption notice and
// clears the binding's interrupted marker, so the notice survives another
// exit and is not enqueued twice.
func (s *Store) EnqueueInterruptedNotice(b Binding, chat, thread int64, parts []string) error {
	now := time.Now().Unix()
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec("UPDATE bindings SET interrupted=0 WHERE bot=? AND chat=? AND thread=? AND generation=? AND interrupted=1", b.Bot, b.Chat, b.Thread, b.Generation)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrStaleBinding
	}
	for _, part := range parts {
		if _, err := tx.Exec("INSERT INTO outbox(chat,thread,text,state,created_at,updated_at,next_attempt_at,attempt_count) VALUES(?,?,?,'pending',?,?,?,0)", chat, thread, part, now, now, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Enqueue(chat, thread int64, text string) error {
	now := time.Now().Unix()
	_, e := s.DB.Exec("INSERT INTO outbox(chat,thread,text,state,created_at,updated_at,next_attempt_at,attempt_count) VALUES(?,?,?,'pending',?,?,?,0)", chat, thread, text, now, now, now)
	return e
}

// AppendInboxReplies durably queues completed replies without completing their owner.
// A failed transaction leaves both the submitted input and its output unchanged.
func (s *Store) AppendInboxReplies(ctx context.Context, id, chat, thread int64, replies []string) error {
	_, err := s.appendInboxReplies(ctx, id, chat, thread, replies, "", false, 0)
	return err
}

// AppendAssistantReplies queues immutable assistant bodies with a separately editable first header.
func (s *Store) AppendAssistantReplies(ctx context.Context, id, chat, thread int64, replies []string, header string) (int64, error) {
	return s.appendInboxReplies(ctx, id, chat, thread, replies, header, true, len(replies))
}

// AppendAssistantBodyReplies excludes a trailing synthetic truncation notice from body targets.
func (s *Store) AppendAssistantBodyReplies(ctx context.Context, id, chat, thread int64, replies []string, header string, bodyParts int) (int64, error) {
	return s.appendInboxReplies(ctx, id, chat, thread, replies, header, true, bodyParts)
}

func (s *Store) appendInboxReplies(ctx context.Context, id, chat, thread int64, replies []string, header string, headerEditable bool, bodyParts int) (int64, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var replyTo int64
	if err := tx.QueryRowContext(ctx, "SELECT CASE WHEN EXISTS (SELECT 1 FROM outbox WHERE inbox_id=inbox.id AND kind='text') THEN 0 ELSE reply_to END FROM inbox WHERE id=? AND state='submitted'", id).Scan(&replyTo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("input is not submitted")
		}
		return 0, err
	}
	now := time.Now().Unix()
	var firstID int64
	for i, reply := range replies {
		body := i < bodyParts
		result, err := tx.ExecContext(ctx, "INSERT INTO outbox(inbox_id,chat,thread,text,header,header_editable,assistant_body,state,reply_to,created_at,updated_at,next_attempt_at,attempt_count) VALUES(?,?,?,?,?,?,?,'pending',?,?,?,?,0)", id, chat, thread, reply, header, headerEditable, body, replyTo, now, now, now)
		if err != nil {
			return 0, err
		}
		replyTo = 0
		if i == 0 {
			firstID, err = result.LastInsertId()
			if err != nil {
				return 0, err
			}
			header = ""
			headerEditable = false
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return firstID, nil
}

// SetAssistantHeader changes only the status header of the captured assistant output.
func (s *Store) SetAssistantHeader(ctx context.Context, id int64, header string) error {
	result, err := s.DB.ExecContext(ctx, "UPDATE outbox SET header=?,header_pending=CASE WHEN header<>? THEN 1 ELSE header_pending END,updated_at=? WHERE id=? AND kind='text' AND header_editable=1", header, header, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// CompleteInboxWithReplies commits the complete final result and input completion together.
// A failed transaction leaves the submitted input and outbox unchanged.
func (s *Store) CompleteInboxWithReplies(ctx context.Context, id, chat, thread int64, replies []string) error {
	_, err := s.completeInboxWithReplies(ctx, id, chat, thread, InboxDone, replies, 0, "", false, nil, false)
	return err
}

// CompleteInboxWithAssistantHeader atomically settles the owner, replies, and final status header.
// An existing target must be editable and belong to the owner; new replies remain noneditable.
// Without a target, the first new reply is editable even when its header is empty.
// It returns the final header target after commit, or zero when no target exists or any step failed.
func (s *Store) CompleteInboxWithAssistantHeader(ctx context.Context, id, chat, thread, targetID int64, header string, replies []string) (int64, error) {
	return s.completeInboxWithReplies(ctx, id, chat, thread, InboxDone, replies, targetID, header, true, nil, false)
}

// CompleteInboxUncertainWithReplies commits a terminal result that cannot be confirmed.
// A failed transaction leaves the submitted input and outbox unchanged.
func (s *Store) CompleteInboxUncertainWithReplies(ctx context.Context, id, chat, thread int64, replies []string) error {
	_, err := s.completeInboxWithReplies(ctx, id, chat, thread, InboxUncertain, replies, 0, "", false, nil, false)
	return err
}

// CompleteInboxCancelledWithReplies commits an aborted terminal result and its replies together.
// A failed transaction leaves the submitted input and outbox unchanged.
func (s *Store) CompleteInboxCancelledWithReplies(ctx context.Context, id, chat, thread int64, replies []string) error {
	_, err := s.completeInboxWithReplies(ctx, id, chat, thread, InboxCancelled, replies, 0, "", false, nil, false)
	return err
}

// CompleteInboxCancelledWithUIReceipt atomically retires progress when no task reply is needed.
func (s *Store) CompleteInboxCancelledWithUIReceipt(ctx context.Context, id, chat, thread int64) error {
	_, err := s.completeInboxWithReplies(ctx, id, chat, thread, InboxCancelled, nil, 0, "", false, nil, true)
	return err
}

func (s *Store) completeInboxWithReplies(ctx context.Context, id, chat, thread int64, state InboxState, replies []string, targetID int64, header string, headerEditable bool, actions *FinalActionSet, retireProgress bool) (int64, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	finalTargetID, err := completeInboxWithRepliesTx(ctx, tx, id, chat, thread, state, replies, targetID, header, headerEditable, actions, retireProgress)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return finalTargetID, nil
}

func completeInboxWithRepliesTx(ctx context.Context, tx *sql.Tx, id, chat, thread int64, state InboxState, replies []string, targetID int64, header string, headerEditable bool, actions *FinalActionSet, retireProgress bool) (int64, error) {
	now := time.Now().Unix()
	var replyTo int64
	if err := tx.QueryRowContext(ctx, "SELECT CASE WHEN EXISTS (SELECT 1 FROM outbox WHERE inbox_id=inbox.id AND kind='text') THEN 0 ELSE reply_to END FROM inbox WHERE id=? AND state='submitted'", id).Scan(&replyTo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("input is not submitted")
		}
		return 0, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE inbox SET state=?,updated_at=? WHERE id=? AND state='submitted'", string(state), now, id)
	if err != nil {
		return 0, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if changed != 1 {
		return 0, fmt.Errorf("input is not submitted")
	}
	if retireProgress {
		_, err := tx.ExecContext(ctx, `UPDATE progress_messages SET retired=1,first_outbox_id=0,last_outbox_id=0
WHERE inbox_id=? AND retired=0`, id)
		if err != nil {
			return 0, err
		}
	}
	var replyHeader string
	if targetID == 0 && headerEditable {
		replyHeader = header
	}
	headerEditable = headerEditable && targetID == 0
	finalTargetID := targetID
	for i, reply := range replies {
		body := actions != nil && i < actions.BodyParts
		result, err := tx.ExecContext(ctx, "INSERT INTO outbox(inbox_id,chat,thread,text,header,header_editable,assistant_body,state,reply_to,created_at,updated_at,next_attempt_at,attempt_count) VALUES(?,?,?,?,?,?,?,'pending',?,?,?,?,0)", id, chat, thread, reply, replyHeader, headerEditable, body, replyTo, now, now, now)
		if err != nil {
			return 0, err
		}
		if headerEditable {
			finalTargetID, err = result.LastInsertId()
			if err != nil {
				return 0, err
			}
			replyHeader = ""
			headerEditable = false
		}
		replyTo = 0
	}
	if targetID != 0 {
		result, err := tx.ExecContext(ctx, "UPDATE outbox SET header=?,header_pending=CASE WHEN header<>? THEN 1 ELSE header_pending END,updated_at=? WHERE id=? AND inbox_id=? AND kind='text' AND header_editable=1", header, header, now, targetID, id)
		if err != nil {
			return 0, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		if changed != 1 {
			return 0, sql.ErrNoRows
		}
	}
	if actions != nil && len(actions.Actions) != 0 {
		if state != InboxDone {
			return 0, errors.New("final actions require successful settlement")
		}
		if err := registerFinalActions(ctx, tx, id, chat, thread, actions); err != nil {
			return 0, err
		}
	}
	return finalTargetID, nil
}

func (s *Store) EnqueueAttachment(chat, thread int64, kind, path, name, caption string) error {
	if kind != "photo" && kind != "document" {
		return fmt.Errorf("unsupported attachment kind %q", kind)
	}
	now := time.Now().Unix()
	_, e := s.DB.Exec("INSERT INTO outbox(chat,thread,text,state,kind,path,name,created_at,updated_at,next_attempt_at,attempt_count) VALUES(?,?,?,'pending',?,?,?,?,?,?,0)", chat, thread, caption, kind, path, name, now, now, now)
	return e
}

type rowScanner interface {
	Scan(...any) error
}

func scanOutput(row rowScanner) (Output, error) {
	var o Output
	err := row.Scan(&o.ID, &o.InboxID, &o.Chat, &o.Thread, &o.Text, &o.ReplyTo, &o.Kind, &o.Path, &o.Name, &o.NextAttemptAt, &o.AttemptCount, &o.ServerRetryCount, &o.Header, &o.HeaderEditable, &o.MessageID, &o.AssistantBody, &o.FinalActions)
	return o, err
}

const outputColumns = "id,inbox_id,chat,thread,text,reply_to,kind,path,name,next_attempt_at,attempt_count,server_retry_count,header,header_editable,message_id,assistant_body,final_actions"

func (s *Store) NextOutput() (Output, error) {
	return scanOutput(s.DB.QueryRow("SELECT " + outputColumns + " FROM outbox WHERE state='pending' ORDER BY id LIMIT 1"))
}

// HasPendingOutputs reports whether this conversation still has queued or in-flight delivery.
// Retry-delayed outputs remain queued and must not be overtaken by direct sends.
func (s *Store) HasPendingOutputs(chat, thread int64) (bool, error) {
	var pending bool
	err := s.DB.QueryRow("SELECT EXISTS (SELECT 1 FROM outbox WHERE chat IS ? AND thread IS ? AND state IN ('pending','sending'))", chat, thread).Scan(&pending)
	return pending, err
}

// ClaimNextOutput atomically reserves the oldest ready output whose conversation has no active or older pending work.
func (s *Store) ClaimNextOutput(ctx context.Context, now int64) (Output, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Output{}, err
	}
	defer tx.Rollback()
	query := `SELECT ` + outputColumns + `
FROM outbox AS candidate
WHERE candidate.state='pending' AND candidate.next_attempt_at<=?
  AND NOT EXISTS (
		SELECT 1 FROM outbox AS active
		WHERE active.chat IS candidate.chat AND active.thread IS candidate.thread
		  AND active.state='sending'
	)
  AND NOT EXISTS (
		SELECT 1 FROM outbox AS earlier
		WHERE earlier.chat IS candidate.chat AND earlier.thread IS candidate.thread
		  AND earlier.id<candidate.id AND earlier.state IN ('pending','sending')
	)
ORDER BY candidate.id LIMIT 1`
	o, err := scanOutput(tx.QueryRowContext(ctx, query, now))
	if err != nil {
		return Output{}, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE outbox SET state='sending',attempt_count=attempt_count+1,updated_at=? WHERE id=? AND state='pending'", time.Now().Unix(), o.ID)
	if err != nil {
		return o, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return o, err
	}
	if changed != 1 {
		return o, fmt.Errorf("%w: claim", ErrOutboxStateTransition)
	}
	if err := tx.Commit(); err != nil {
		return o, err
	}
	o.AttemptCount++
	return o, nil
}

// RetryOutput returns a sending output to the durable pending queue with a retry deadline.
func (s *Store) RetryOutput(id, nextAttemptAt int64) error {
	result, err := s.DB.Exec("UPDATE outbox SET state='pending',next_attempt_at=?,updated_at=? WHERE id=? AND state='sending'", nextAttemptAt, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("%w: retry", ErrOutboxStateTransition)
	}
	return nil
}

// RetryServerOutput increments the durable count of definite server rejections and atomically retries or fails the output.
func (s *Store) RetryServerOutput(id, nextAttemptAt, maxAttempts int64) (int64, bool, error) {
	if maxAttempts < 1 {
		return 0, false, errors.New("server retry limit must be positive")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()

	var retryCount int64
	if err = tx.QueryRow("SELECT server_retry_count FROM outbox WHERE id=? AND state='sending'", id).Scan(&retryCount); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, fmt.Errorf("%w: retry", ErrOutboxStateTransition)
		}
		return 0, false, err
	}
	retryCount++
	exhausted := retryCount >= maxAttempts
	state := OutboxPending
	if exhausted {
		state = OutboxFailed
		nextAttemptAt = 0
	}
	result, err := tx.Exec("UPDATE outbox SET state=?,server_retry_count=?,next_attempt_at=?,updated_at=? WHERE id=? AND state='sending'", string(state), retryCount, nextAttemptAt, time.Now().Unix(), id)
	if err != nil {
		return 0, false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if changed != 1 {
		return 0, false, fmt.Errorf("%w: retry", ErrOutboxStateTransition)
	}
	if err = tx.Commit(); err != nil {
		return 0, false, err
	}
	return retryCount, exhausted, nil
}

func (s *Store) MarkOutput(id int64, state OutboxState) error {
	var expected string
	switch state {
	case OutboxSending:
		expected = "'pending'"
	case OutboxDone, OutboxFailed, OutboxUncertain, OutboxCancelled, OutboxSent:
		expected = "'sending'"
	default:
		return fmt.Errorf("%w: %s", ErrOutboxStateTransition, state)
	}
	result, err := s.DB.Exec("UPDATE outbox SET state=?,next_attempt_at=0,updated_at=? WHERE id=? AND state IN ("+expected+")", string(state), time.Now().Unix(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("%w: %s", ErrOutboxStateTransition, state)
	}
	return nil
}

// MarkOutputDelivered preserves header updates racing with the Telegram send snapshot.
func (s *Store) MarkOutputDelivered(id, messageID int64, sentHeader, markup string) error {
	result, err := s.DB.Exec(`UPDATE outbox SET state='done',message_id=?,
header_pending=CASE WHEN header_editable=1 AND header<>? THEN 1 ELSE 0 END,
actions_pending=CASE WHEN final_actions<>? THEN 1 ELSE 0 END,next_attempt_at=0,updated_at=?
WHERE id=? AND state='sending'`, messageID, sentHeader, markup, time.Now().Unix(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("%w: delivered", ErrOutboxStateTransition)
	}
	return nil
}

// NextAssistantHeader reserves a header edit using the shared metadata claim.
func (s *Store) NextAssistantHeader() (Output, error) {
	return scanOutput(s.DB.QueryRow(`UPDATE outbox SET actions_pending=2 WHERE id=(
SELECT id FROM outbox WHERE state='done' AND header_editable=1 AND header_pending=1 AND message_id>0 AND actions_pending<>2 ORDER BY id LIMIT 1)
RETURNING ` + outputColumns))
}

// MarkAssistantHeaderDelivered releases the claim while preserving newer metadata.
func (s *Store) MarkAssistantHeaderDelivered(id int64, header, actions string) error {
	_, err := s.DB.Exec(`UPDATE outbox SET header_pending=CASE WHEN header=? THEN 0 ELSE header_pending END,
actions_pending=CASE WHEN final_actions<>? THEN 1 ELSE 0 END
WHERE id=? AND header_editable=1 AND state='done' AND actions_pending=2`, header, actions, id)
	return err
}

// SetProgressMessage registers a newly created temporary message, never an edit callback.
// Multiple previews for one inbox remain associated until each deletion is acknowledged.
func (s *Store) SetProgressMessage(inboxID, chatID, messageID int64) error {
	if inboxID <= 0 || chatID == 0 || messageID <= 0 {
		return errors.New("invalid progress message identity")
	}
	result, err := s.DB.Exec(`INSERT INTO progress_messages(inbox_id,chat,message_id)
SELECT id,?,? FROM inbox WHERE id=?
ON CONFLICT(inbox_id,message_id) DO UPDATE SET chat=COALESCE(progress_messages.chat,excluded.chat)`, chatID, messageID, inboxID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// RetireProgressMessages freezes a preview's first replacement boundary.
// A zero message ID selects all current previews; zero parts is an explicit UI-only replacement.
func (s *Store) RetireProgressMessages(inboxID, messageID, firstID int64, parts int) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var lastID int64
	if parts > 0 {
		err = tx.QueryRow("SELECT id FROM outbox WHERE inbox_id=? AND id>=? ORDER BY id LIMIT 1 OFFSET ?", inboxID, firstID, parts-1).Scan(&lastID)
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE progress_messages SET retired=1,first_outbox_id=?,last_outbox_id=?
WHERE inbox_id=? AND (?=0 OR message_id=?) AND retired=0`, firstID, lastID, inboxID, messageID, messageID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// IsProgressMessage identifies a reply to a live preview after a restart.
func (s *Store) IsProgressMessage(chat, messageID int64) (bool, error) {
	var found bool
	err := s.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM progress_messages WHERE chat=? AND message_id=?)`, chat, messageID).Scan(&found)
	return found, err
}

// ProgressMessages snapshots known previews of one root before a UI boundary.
func (s *Store) ProgressMessages(inboxID int64) ([]ProgressMessage, error) {
	rows, err := s.DB.Query("SELECT inbox_id,chat,message_id FROM progress_messages WHERE inbox_id=? AND chat IS NOT NULL ORDER BY message_id", inboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []ProgressMessage
	for rows.Next() {
		var message ProgressMessage
		if err := rows.Scan(&message.InboxID, &message.Chat, &message.MessageID); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

// CompletedProgressMessages returns previews whose replacement has been delivered successfully.
// An inboxID of zero selects all roots; unknown legacy chats remain excluded and durable.
func (s *Store) CompletedProgressMessages(inboxID int64) ([]ProgressMessage, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := backfillProgressChats(tx); err != nil {
		return nil, err
	}
	rows, err := tx.Query(`
SELECT p.inbox_id,p.chat,p.message_id
FROM progress_messages p
JOIN inbox i ON i.id=p.inbox_id
WHERE (?=0 OR i.id=?) AND p.chat IS NOT NULL AND (
  (p.retired=1 AND (
    p.first_outbox_id=0 OR (
      EXISTS (SELECT 1 FROM outbox o WHERE o.inbox_id=i.id AND o.id=p.first_outbox_id)
      AND EXISTS (SELECT 1 FROM outbox o WHERE o.inbox_id=i.id AND o.id=p.last_outbox_id)
      AND NOT EXISTS (SELECT 1 FROM outbox o WHERE o.inbox_id=i.id AND o.id BETWEEN p.first_outbox_id AND p.last_outbox_id AND o.state NOT IN ('done','sent'))
    )
  )) OR (
    p.retired=0 AND i.state IN ('done','cancelled','failed','ignored','uncertain')
    AND EXISTS (SELECT 1 FROM outbox o WHERE o.inbox_id=i.id AND o.kind='text')
    AND NOT EXISTS (SELECT 1 FROM outbox o WHERE o.inbox_id=i.id AND o.state NOT IN ('done','sent'))
  )
)
ORDER BY p.inbox_id,p.message_id`, inboxID, inboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []ProgressMessage
	for rows.Next() {
		var message ProgressMessage
		if err := rows.Scan(&message.InboxID, &message.Chat, &message.MessageID); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return messages, tx.Commit()
}

func (s *Store) ClearProgressMessage(inboxID, messageID int64) error {
	_, err := s.DB.Exec("DELETE FROM progress_messages WHERE inbox_id=? AND message_id=?", inboxID, messageID)
	return err
}

func (s *Store) Uncertain() (int, error) {
	var n int
	err := s.DB.QueryRow("SELECT (SELECT COUNT(*) FROM inbox WHERE state='uncertain')+(SELECT COUNT(*) FROM outbox WHERE state='uncertain')").Scan(&n)
	return n, err
}
