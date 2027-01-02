package omp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type autoresearchEntry struct {
	ID         string  `json:"id"`
	ParentID   *string `json:"parentId"`
	Type       string  `json:"type"`
	CustomType string  `json:"customType"`
	mode       string
}

func (e *autoresearchEntry) UnmarshalJSON(data []byte) error {
	// Ignore model/tool payloads instead of copying native context into metadata.
	type header autoresearchEntry
	var value header
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*e = autoresearchEntry(value)
	if e.Type != "custom" || e.CustomType != "autoresearch-control" {
		return nil
	}
	var control struct {
		Data struct {
			Mode string `json:"mode"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &control); err != nil {
		return err
	}
	e.mode = control.Data.Mode
	return nil
}

// Cache only ancestry of large, byte-identical messages for this RPC client.
// A title rewrite, compaction or branch edit need not be append-only. Neither
// the file's stat fields nor the previous mode are evidence for a new query.
type researchMessageCache struct {
	mu       sync.Mutex
	messages map[[sha256.Size]byte]autoresearchEntry
}

func (cache *researchMessageCache) decode(line []byte, entry *autoresearchEntry) (bool, error) {
	if len(line) < 4096 {
		return false, entry.UnmarshalJSON(line)
	}
	key := sha256.Sum256(line)
	cache.mu.Lock()
	cached, ok := cache.messages[key]
	cache.mu.Unlock()
	if ok {
		*entry = cached
		return true, nil
	}
	err := entry.UnmarshalJSON(line)
	if err != nil || entry.Type != "message" || len(entry.ID) > 128 || entry.ParentID != nil && len(*entry.ParentID) > 128 {
		return false, err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.messages == nil {
		cache.messages = make(map[[sha256.Size]byte]autoresearchEntry)
	}
	if len(cache.messages) < 4096 {
		cache.messages[key] = autoresearchEntry{Type: "message", ID: entry.ID, ParentID: entry.ParentID}
	}
	return false, nil
}

type autoresearchSnapshot struct {
	Entries []autoresearchEntry `json:"entries"`
	LeafID  json.RawMessage     `json:"leafId"`
}

// AutoresearchMode reads control metadata from the native session's current branch.
// Native history supplies ancestry only; RPC supplies the current leaf and updates.
func (c *Client) AutoresearchMode(ctx context.Context) (enabled bool, err error) {
	started := time.Now()
	stage := "get_state"
	var history researchHistoryStats
	var getState, getEntries, decodeEntries, recheckState, ancestry time.Duration
	defer func() {
		elapsed := time.Since(started)
		level, event, message := slog.LevelDebug, "research_mode_checked", "autoresearch mode checked"
		switch {
		case errors.Is(err, context.Canceled):
			return
		case err != nil:
			level, event, message = slog.LevelWarn, "research_mode_failed", "autoresearch mode check failed"
		case elapsed >= time.Second:
			level, event, message = slog.LevelInfo, "research_mode_slow", "slow autoresearch mode check"
		}
		if !c.log.Enabled(ctx, level) {
			return
		}
		var outcome, failure slog.Attr
		if err != nil {
			outcome = slog.String("stage", stage)
			failure = slog.String("error_kind", ClassifyError(err))
		} else {
			outcome = slog.Bool("enabled", enabled)
		}
		c.log.LogAttrs(ctx, level, message,
			slog.String("event", event), outcome, failure, slog.Int64("duration_ms", elapsed.Milliseconds()),
			slog.Int64("get_state_ms", getState.Milliseconds()), slog.Int64("history_ms", history.duration.Milliseconds()),
			slog.Int64("history_bytes", history.bytes), slog.Int("cached_messages", history.hits),
			slog.Int64("get_entries_ms", getEntries.Milliseconds()), slog.Int64("decode_entries_ms", decodeEntries.Milliseconds()),
			slog.Int64("recheck_state_ms", recheckState.Milliseconds()), slog.Int64("ancestry_ms", ancestry.Milliseconds()))
	}()
	state, err := c.autoresearchSession(ctx)
	getState = time.Since(started)
	if err != nil {
		return false, err
	}
	stage = "history"
	historyStart := time.Now()
	entries, cursor, err := c.readAutoresearchHistory(ctx, state.ID, state.File, &history)
	history.duration = time.Since(historyStart)
	if err != nil {
		return false, err
	}
	var args map[string]any
	if cursor != "" {
		args = map[string]any{"since": cursor}
	}
	stage = "get_entries"
	step := time.Now()
	raw, err := c.Call(ctx, "get_entries", args)
	getEntries = time.Since(step)
	if err != nil {
		return false, err
	}
	stage = "decode_entries"
	step = time.Now()
	var snapshot autoresearchSnapshot
	decodeErr := json.Unmarshal(raw, &snapshot)
	decodeEntries = time.Since(step)
	if decodeErr != nil || snapshot.Entries == nil {
		return false, errProtocol
	}
	snapshot.Entries = append(entries, snapshot.Entries...)
	stage = "recheck_state"
	step = time.Now()
	current, err := c.autoresearchSession(ctx)
	recheckState = time.Since(step)
	if err != nil {
		return false, err
	}
	if current != state {
		stage = "session_changed"
		return false, errProtocol
	}
	stage = "ancestry"
	step = time.Now()
	enabled, err = snapshot.mode()
	ancestry = time.Since(step)
	if err != nil {
		return false, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return enabled, nil
}

func (c *Client) autoresearchSession(ctx context.Context) (SessionInfo, error) {
	raw, err := c.Call(ctx, "get_state", nil)
	if err != nil {
		return SessionInfo{}, err
	}
	var state struct {
		ID   string `json:"sessionId"`
		File string `json:"sessionFile"`
	}
	if json.Unmarshal(raw, &state) != nil || state.ID == "" || !filepath.IsAbs(state.File) {
		return SessionInfo{}, errProtocol
	}
	return SessionInfo{ID: state.ID, File: state.File}, nil
}

type researchHistoryStats struct {
	duration time.Duration
	bytes    int64
	hits     int
}

func (c *Client) readAutoresearchHistory(ctx context.Context, sessionID, path string, stats *researchHistoryStats) ([]autoresearchEntry, string, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		// New native sessions need not have a persisted file yet.
		return nil, "", nil
	}
	if err != nil {
		return nil, "", &classifiedError{kind: "history_open", err: errors.New("omp: native research history unavailable")}
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, "", &classifiedError{kind: "history_stat", err: errors.New("omp: native research history is not a regular file")}
	}
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), maxLogical)
	var entries []autoresearchEntry
	header := false
	cursor := ""
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		var entry autoresearchEntry
		line := scanner.Bytes()
		stats.bytes += int64(len(line))
		hit, err := c.researchMessages.decode(line, &entry)
		if hit {
			stats.hits++
		}
		if err != nil {
			var syntaxError *json.SyntaxError
			if errors.As(err, &syntaxError) {
				// Native load can skip crash debris without rewriting the file.
				// Let RPC supply the canonical suffix after the valid prefix.
				break
			}
			return nil, "", errProtocol
		}
		switch entry.Type {
		case "title":
			// Native fixed-width title slots are not ancestry entries.
			continue
		case "session":
			if header || entry.ID != sessionID {
				return nil, "", errProtocol
			}
			header = true
			var native struct {
				Version int `json:"version"`
			}
			if json.Unmarshal(scanner.Bytes(), &native) != nil {
				return nil, "", errProtocol
			}
			if native.Version < 2 {
				// Native migration assigns IDs in memory before rewriting v1 files.
				// No disk cursor or ancestry is valid until that rewrite completes.
				return nil, "", ctx.Err()
			}
		default:
			if !header || entry.ID == "" {
				return nil, "", errProtocol
			}
			entries = append(entries, entry)
			cursor = entry.ID
		}
	}
	if scanner.Err() != nil || !header {
		return nil, "", &classifiedError{kind: "history_incomplete", err: errors.New("omp: native research history incomplete")}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	return entries, cursor, nil
}

func (snapshot autoresearchSnapshot) mode() (bool, error) {
	var leafID *string
	if json.Unmarshal(snapshot.LeafID, &leafID) != nil {
		return false, errProtocol
	}
	if leafID == nil {
		return false, nil
	}
	if *leafID == "" {
		return false, errProtocol
	}
	indices := make(map[string]int, len(snapshot.Entries))
	for i := range snapshot.Entries {
		entry := &snapshot.Entries[i]
		if entry.ID == "" {
			return false, errProtocol
		}
		if _, duplicate := indices[entry.ID]; duplicate {
			return false, errProtocol
		}
		indices[entry.ID] = i
	}
	id := *leafID
	var enabled, foundControl bool
	for range len(snapshot.Entries) {
		index, exists := indices[id]
		if !exists {
			return false, errProtocol
		}
		entry := &snapshot.Entries[index]
		if !foundControl && entry.Type == "custom" && entry.CustomType == "autoresearch-control" {
			foundControl = true
			switch entry.mode {
			case "on":
				enabled = true
			case "off", "clear":
				enabled = false
			default:
				return false, errProtocol
			}
		}
		if entry.ParentID == nil {
			return enabled, nil
		}
		id = *entry.ParentID
	}
	return false, errProtocol
}
