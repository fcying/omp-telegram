package store

import (
	"database/sql"
	"fmt"
	"time"
)

// Only a generation is needed to warn about a lost runtime-only mode. Do not
// store the plan, its path or the command text. One slot per conversation.
const planKeyFormat = "plan:%d:%d:%d"

func planKey(b Binding) string {
	return fmt.Sprintf(planKeyFormat, b.Bot, b.Chat, b.Thread)
}

// A recreated binding can reuse generation 1. Clear the whole slot, but only
// for rows actually deleted, including multi-conversation session cleanup.
const deleteBindingPlanTrigger = `CREATE TRIGGER IF NOT EXISTS delete_binding_plan AFTER DELETE ON bindings
BEGIN
 DELETE FROM meta WHERE key=printf('` + planKeyFormat + `',OLD.bot,OLD.chat,OLD.thread);
END;`

// Staying on the same native conversation keeps both a tracked Plan and a
// reset already announced to this topic across generation changes.
func carryPlan(tx *sql.Tx, previousGeneration int64, next Binding) error {
	_, err := tx.Exec(`UPDATE meta SET value=CASE value WHEN ? THEN ? ELSE ? END
		WHERE key=? AND value IN (?,?)`, previousGeneration, next.Generation, ^next.Generation,
		planKey(next), previousGeneration, ^previousGeneration)
	return err
}

func (s *Store) TrackPlan(b Binding, enabled bool) error {
	if !enabled {
		_, err := s.DB.Exec("DELETE FROM meta WHERE key=? AND value IN (?,?)", planKey(b), b.Generation, ^b.Generation)
		return err
	}
	result, err := s.DB.Exec(`INSERT INTO meta(key,value)
		SELECT ?,generation FROM bindings WHERE bot=? AND chat=? AND thread=? AND generation=? AND running=1
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, planKey(b), b.Bot, b.Chat, b.Thread, b.Generation)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrStaleBinding
	}
	return nil
}

// NotifyPlanReset reports whether a choice is pending, even on later restarts.
func (s *Store) NotifyPlanReset(b Binding, text string) (bool, error) {
	pending, _, err := s.EnsurePlanReset(b, text)
	return pending, err
}

// EnsurePlanReset changes a tracked generation into its negative complement
// atomically with the notice. Only the call that queues it reports enqueued.
func (s *Store) EnsurePlanReset(b Binding, text string) (pending, enqueued bool, err error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback()
	key := planKey(b)
	result, err := tx.Exec(`UPDATE meta SET value=? WHERE key=? AND value=? AND EXISTS
		(SELECT 1 FROM bindings WHERE bot=? AND chat=? AND thread=? AND generation=? AND running=1)`,
		^b.Generation, key, b.Generation, b.Bot, b.Chat, b.Thread, b.Generation)
	if err != nil {
		return false, false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, false, err
	}
	if n == 0 {
		err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM meta WHERE key=? AND value=?)", key, ^b.Generation).Scan(&pending)
		return pending, false, err
	}
	now := time.Now().Unix()
	_, err = tx.Exec(`INSERT INTO outbox(chat,thread,text,state,created_at,updated_at,next_attempt_at,attempt_count) VALUES(?,?,?,'pending',?,?,?,0)`, b.Chat, b.Thread, text, now, now, now)
	if err != nil {
		return false, false, err
	}
	if err = tx.Commit(); err != nil {
		return false, false, err
	}
	return true, true, nil
}
