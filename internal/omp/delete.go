package omp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"omp-telegram/internal/pathprobe"
)

// Optional alias verification must leave time for the native path recheck and command.
const deletionAliasProbeTimeout = time.Second

// ErrSessionFileGone marks a failed or partial deletion whose verified session
// file is absent after the native child has stopped.
var ErrSessionFileGone = errors.New("omp: session file missing after failed deletion")

// ErrNativeDeletionReported marks an error after native OMP acknowledged a local
// command and reported deleting the verified session file.
// It does not imply that the file was verified absent after shutdown.
var ErrNativeDeletionReported = errors.New("omp: native OMP reported session deletion")

// ErrBoundSessionMissing means the bound file was absent before native deletion started.
var ErrBoundSessionMissing = errors.New("omp: bound session file does not exist")

// DeleteSession asks a separate native RPC process to delete its resumed session.
// After verifying the native file and before deleting it, it can look up saved
// paths and prove which ones address the same directory entry. On success it
// returns the native path, verified aliases, and the number of candidate paths
// it could not verify. The caller must retain unverified references, recheck
// each returned path's absence before clearing references, ensure no active
// worker uses the session, and supply a deadline.
func DeleteSession(ctx context.Context, cfg Config, sessionID string, savedPaths func(string) ([]string, error), rpcLogger *slog.Logger) (string, []string, int, error) {
	return deleteSession(ctx, cfg, sessionID, "", savedPaths, nativeDeletionChecks, rpcLogger)
}

// DeleteBoundSession verifies the persisted native file before deleting through
// OMP. It temporarily recreates a missing original workspace, then removes only
// unchanged empty directories it created, after the native child has stopped.
// A cleanup failure is an error even after native success; ErrSessionFileGone
// indicates verified absence and ErrNativeDeletionReported indicates a native claim.
func DeleteBoundSession(ctx context.Context, cfg Config, sessionID, sessionFile string, rpcLogger *slog.Logger) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(sessionFile) || filepath.Clean(sessionFile) != sessionFile || strings.ContainsAny(sessionFile, "\r\n\x00") || filepath.Clean(cfg.CWD) != cfg.CWD || strings.ContainsAny(cfg.CWD, "\r\n\x00") {
		return &classifiedError{kind: "invalid_request", err: errors.New("omp: invalid bound session deletion request")}
	}
	_, _, _, err := deleteSession(ctx, cfg, sessionID, sessionFile, nil, nativeDeletionChecks, rpcLogger)
	return err
}

type deletionChecks struct {
	open      func(*deletionEntry, string) error
	matches   func(deletionIdentity, string) deletionMatch
	terminate func(*Client) error
	absent    func(deletionEntry, string) bool
}

var nativeDeletionChecks = deletionChecks{
	open:      (*deletionEntry).open,
	matches:   deletionIdentity.matches,
	terminate: (*Client).TerminateNow,
	absent:    deletionEntry.absent,
}

func deleteSession(ctx context.Context, cfg Config, sessionID, expectedFile string, savedPaths func(string) ([]string, error), checks deletionChecks, rpcLogger *slog.Logger) (deletedFile string, aliases []string, unverified int, resultErr error) {
	nativeEntry := deletionEntry{parentFD: -1}
	// Keep the inodes pinned through command authorization and shutdown. The
	// final absence probe takes ownership if it can start.
	defer nativeEntry.close()
	var err error
	if expectedFile != "" {
		// Pin the bound entry before preparing the workspace or starting OMP.
		if nativeEntry, err = checks.pin(ctx, expectedFile, true); err != nil {
			if ctx.Err() != nil {
				return "", nil, 0, ctx.Err()
			}
			if errors.Is(err, ErrBoundSessionMissing) {
				return "", nil, 0, ErrBoundSessionMissing
			}
			return "", nil, 0, &classifiedError{kind: "file_unavailable", err: errors.New("omp: bound session file unavailable")}
		}
	}

	reason := "invalid_request"
	defer func() {
		if resultErr != nil {
			deletedFile = ""
			aliases = nil
			unverified = 0
			resultErr = &classifiedError{kind: reason, err: resultErr}
		}
	}()
	if err := ctx.Err(); err != nil {
		return "", nil, 0, err
	}
	if cfg.Resume != "" || sessionID == "" || strings.ContainsAny(sessionID, "\r\n\x00") || !filepath.IsAbs(cfg.CWD) {
		return "", nil, 0, errors.New("omp: invalid session deletion request")
	}
	var workspace *deletionWorkspace
	var client *Client
	destructive := false
	reported := false
	sessionFile := ""
	defer func() {
		var stopErr error
		if client != nil {
			if destructive {
				stopErr = checks.terminate(client)
			} else {
				_ = client.Close()
			}
		}
		if reported && stopErr != nil {
			reason = "cleanup_failed"
			resultErr = errors.New("omp: cannot stop deletion process")
		}
		if workspace != nil {
			cleanupErr := workspace.close()
			if cleanupErr != nil && resultErr == nil {
				reason = "cleanup_failed"
			}
			resultErr = errors.Join(resultErr, cleanupErr)
		}
		if destructive && stopErr == nil {
			probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pathprobe.SettlementTimeout)
			defer cancel()
			absent, err := nativeEntry.probeAbsence(probeCtx, sessionFile, checks.absent)
			switch {
			case resultErr != nil:
				if absent {
					resultErr = errors.Join(resultErr, ErrSessionFileGone)
				}
			case err != nil:
				resultErr = err
			case !absent:
				resultErr = errors.New("omp: native session file remains")
			}
		}
		if reported && resultErr != nil {
			resultErr = errors.Join(resultErr, ErrNativeDeletionReported)
		}
	}()
	if expectedFile != "" {
		reason = "workspace_unavailable"
		workspace, err = prepareDeletionWorkspace(ctx, cfg.CWD)
		if err != nil {
			return "", nil, 0, err
		}
	}
	cfg.Resume = sessionID
	reason = "startup_failed"
	client, err = Start(ctx, cfg, rpcLogger)
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, 0, ctx.Err()
		}
		return "", nil, 0, errors.New("omp: cannot start session deletion")
	}

	reason = "identity_unconfirmed"
	info, err := client.SessionInfo(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, 0, ctx.Err()
		}
		return "", nil, 0, errors.New("omp: cannot verify session identity")
	}
	reason = "identity_mismatch"
	if info.ID != sessionID || !filepath.IsAbs(info.File) || filepath.Clean(info.File) != info.File || strings.ContainsAny(info.File, "\r\n\x00") {
		return "", nil, 0, errors.New("omp: session identity mismatch")
	}
	if expectedFile != "" && info.File != expectedFile {
		return "", nil, 0, errors.New("omp: bound session file mismatch")
	}
	requestedCWD, requestErr := filepath.EvalSymlinks(cfg.CWD)
	resumedCWD, sessionErr := filepath.EvalSymlinks(info.CWD)
	if requestErr != nil || sessionErr != nil || requestedCWD != resumedCWD {
		return "", nil, 0, errors.New("omp: session working directory mismatch")
	}
	reason = "file_unavailable"
	if expectedFile == "" {
		if nativeEntry, err = checks.pin(ctx, info.File, false); err != nil {
			if ctx.Err() != nil {
				return "", nil, 0, ctx.Err()
			}
			return "", nil, 0, errors.New("omp: session file unavailable")
		}
	}
	sessionFile = info.File
	if err := ctx.Err(); err != nil {
		return "", nil, 0, err
	}
	identity := nativeEntry.deletionIdentity
	if savedPaths != nil {
		reason = "references_unavailable"
		paths, err := savedPaths(sessionFile)
		if ctx.Err() != nil {
			return "", nil, 0, ctx.Err()
		}
		if err != nil {
			return "", nil, 0, errors.New("omp: cannot look up saved session paths")
		}
		aliasCtx, cancelAliases := context.WithTimeout(ctx, deletionAliasProbeTimeout)
		defer cancelAliases()
		for _, path := range paths {
			if err := ctx.Err(); err != nil {
				return "", nil, 0, err
			}
			if path == sessionFile || !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\r\n\x00") {
				continue
			}
			if aliasCtx.Err() != nil {
				unverified++
				continue
			}
			match, err := pathprobe.Run(aliasCtx, func() deletionMatch { return checks.matches(identity, path) })
			switch {
			case err != nil || match == deletionUnverified:
				// No proof for this candidate. A caller cancellation still aborts below.
				unverified++
			case match == deletionSameEntry:
				aliases = append(aliases, path)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return "", nil, 0, err
	}
	reason = "file_unavailable"
	match, err := pathprobe.Run(ctx, func() deletionMatch { return checks.matches(identity, sessionFile) })
	if err != nil {
		return "", nil, 0, err
	}
	if match != deletionSameEntry {
		return "", nil, 0, errors.New("omp: session directory entry changed")
	}
	// Recheck the workspace after waiting for the final, potentially blocking file probe.
	reason = "workspace_unavailable"
	if workspace != nil && !workspace.unchanged() {
		return "", nil, 0, errors.New("omp: session working directory changed")
	}
	if err := ctx.Err(); err != nil {
		return "", nil, 0, err
	}

	// From this point a prompt write may execute the deletion even if its reply
	// is lost; the supervisor must never offer OMP a graceful stdin EOF.
	reason = "native_unconfirmed"
	if err := client.armDestructiveShutdown(); err != nil {
		return "", nil, 0, errors.New("omp: cannot start native session deletion")
	}
	destructive = true

	// A fresh process has no competing prompts. Native command_output precedes the
	// prompt acknowledgment, but event forwarding is independent of RPC responses.
	raw, err := client.Call(ctx, "prompt", map[string]any{"message": "/session delete"})
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, 0, ctx.Err()
		}
		return "", nil, 0, errors.New("omp: native session deletion failed")
	}
	var ack struct {
		AgentInvoked *bool `json:"agentInvoked"`
	}
	if json.Unmarshal(raw, &ack) != nil || ack.AgentInvoked == nil || *ack.AgentInvoked {
		return "", nil, 0, errors.New("omp: native deletion was not a local command")
	}

	// Consume a bounded number of events rather than waiting for a prompt_result:
	// local commands do not emit one. Only native deletion output for this exact
	// file is evidence; unrelated or forged-looking command output is not.
	const maxDeleteEvents = 128
events:
	for range maxDeleteEvents {
		select {
		case <-ctx.Done():
			return "", nil, 0, ctx.Err()
		case <-client.Done():
			return "", nil, 0, errors.New("omp: deletion process exited without confirmation")
		case frame, ok := <-client.Events():
			if !ok {
				return "", nil, 0, errors.New("omp: deletion output unavailable")
			}
			var event struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(frame, &event) != nil || event.Type != "command_output" {
				continue
			}
			if strings.HasPrefix(event.Text, "Failed to delete session: ") {
				reason = "native_failed"
				return "", nil, 0, errors.New("omp: native session deletion failed")
			}
			if strings.HasPrefix(event.Text, "Session deleted: ") {
				if !strings.HasPrefix(event.Text, "Session deleted: "+info.File+". Use ACP ") || strings.ContainsAny(event.Text, "\r\x00") {
					return "", nil, 0, errors.New("omp: native deletion not confirmed")
				}
				reported = true
			}
			if reported {
				break events
			}
		}
	}
	if !reported {
		return "", nil, 0, errors.New("omp: native deletion not confirmed")
	}
	return sessionFile, aliases, unverified, nil
}

type deletionEntry struct {
	parentFD, leafFD int
	deletionIdentity
}

// A candidate probe uses this snapshot, never the native entry's descriptors.
type deletionIdentity struct {
	base         string
	parent, file unix.Stat_t
}

func (checks deletionChecks) pin(ctx context.Context, path string, bound bool) (deletionEntry, error) {
	type pinResult struct {
		entry deletionEntry
		err   error
	}
	result, err := pathprobe.RunOwned(ctx, func() pinResult {
		entry := deletionEntry{parentFD: -1}
		err := checks.open(&entry, path)
		if bound && errors.Is(err, unix.ENOENT) && ctx.Err() == nil {
			// An ENOENT relative to a pinned parent need not describe the
			// reported path. Check that path without following its leaf.
			var stat unix.Stat_t
			if errors.Is(unix.Lstat(path, &stat), unix.ENOENT) {
				err = ErrBoundSessionMissing
			}
		}
		return pinResult{entry: entry, err: err}
	}, func(result pinResult) { result.entry.close() })
	if err != nil {
		return deletionEntry{parentFD: -1}, err
	}
	return result.entry, result.err
}

func (e *deletionEntry) open(path string) error {
	parentFD, err := openDeletionParent(path)
	if err != nil {
		return err
	}
	if err := unix.Fstat(parentFD, &e.parent); err != nil {
		_ = unix.Close(parentFD)
		return err
	}
	base := filepath.Base(path)
	leafFD, err := openDeletionLeaf(parentFD, base)
	if err != nil {
		_ = unix.Close(parentFD)
		return err
	}
	// Holding the leaf open prevents its inode from being recycled after unlink.
	err = unix.Fstat(leafFD, &e.file)
	if err == nil && e.file.Mode&unix.S_IFMT != unix.S_IFREG {
		err = unix.EINVAL
	}
	if err != nil {
		_ = unix.Close(leafFD)
		_ = unix.Close(parentFD)
		return err
	}
	e.parentFD, e.leafFD, e.base = parentFD, leafFD, base
	return nil
}

func (e *deletionEntry) close() {
	if e.parentFD >= 0 {
		_ = unix.Close(e.leafFD)
		_ = unix.Close(e.parentFD)
	}
}

func openDeletionParent(path string) (int, error) {
	// Follow parent symlinks, but look up the leaf through the resulting directory.
	return unix.Open(filepath.Dir(path), deletionDirectoryOpenFlags&^unix.O_NOFOLLOW, 0)
}

type deletionMatch uint8

const (
	deletionUnverified deletionMatch = iota
	deletionNonmatch
	deletionSameEntry
)

// matches classifies the entry at a syntactically validated native path or alias.
func (e deletionIdentity) matches(path string) deletionMatch {
	parentFD, err := openDeletionParent(path)
	if err != nil {
		// Even ENOENT is no proof that a saved spelling names another entry.
		return deletionUnverified
	}
	defer unix.Close(parentFD)
	// Bind mounts can expose the same parent inode under different pathnames.
	var current unix.Stat_t
	if err := unix.Fstat(parentFD, &current); err != nil {
		return deletionUnverified
	}
	if current.Dev != e.parent.Dev || current.Ino != e.parent.Ino {
		return deletionNonmatch
	}
	base := filepath.Base(path)
	if err := unix.Fstatat(parentFD, base, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return deletionUnverified
	}
	if current.Mode&unix.S_IFMT != unix.S_IFREG || current.Dev != e.file.Dev || current.Ino != e.file.Ino {
		return deletionNonmatch
	}
	if base != e.base {
		// Stat cannot distinguish a hard link from an alternate spelling of
		// the same name on a case-insensitive filesystem.
		return deletionUnverified
	}
	return deletionSameEntry
}

// probeAbsence transfers exclusive ownership to the probe only once it starts.
// Cancellation can stop the wait but cannot close descriptors the probe uses.
func (e *deletionEntry) probeAbsence(ctx context.Context, path string, absent func(deletionEntry, string) bool) (bool, error) {
	entry := *e
	result, err := pathprobe.Start(ctx, func() bool {
		defer entry.close()
		return absent(entry, path)
	})
	if err != nil {
		return false, err
	}
	e.parentFD = -1
	return pathprobe.Await(ctx, result)
}

func (e deletionEntry) absent(path string) bool {
	// A retargeted path can look absent while the original entry still exists.
	// Also require the reported native path not to have been reoccupied.
	var stat unix.Stat_t
	return errors.Is(unix.Fstatat(e.parentFD, e.base, &stat, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) &&
		errors.Is(unix.Fstatat(unix.AT_FDCWD, path, &stat, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT)
}

type deletionDirectory struct {
	parent, fd int
	name       string
	identity   unix.Stat_t
	owned      bool
}

type deletionWorkspace struct {
	root int
	dirs []deletionDirectory
}

func prepareDeletionWorkspace(ctx context.Context, path string) (*deletionWorkspace, error) {
	root, err := unix.Open(string(filepath.Separator), deletionDirectoryOpenFlags, 0)
	if err != nil {
		return nil, errors.New("omp: session working directory unavailable")
	}
	w := &deletionWorkspace{root: root}
	parent := root
	for _, name := range strings.Split(strings.TrimPrefix(path, string(filepath.Separator)), string(filepath.Separator)) {
		if name == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return w, err
		}
		owned := false
		fd, err := unix.Openat(parent, name, deletionDirectoryOpenFlags, 0)
		if errors.Is(err, unix.ENOENT) {
			if err = unix.Mkdirat(parent, name, 0700); err == nil {
				owned = true
			} else if !errors.Is(err, unix.EEXIST) {
				return w, errors.New("omp: cannot prepare session working directory")
			}
			fd, err = unix.Openat(parent, name, deletionDirectoryOpenFlags, 0)
		}
		if err != nil {
			return w, errors.New("omp: session working directory unavailable")
		}
		dir := deletionDirectory{parent: parent, fd: fd, name: name, owned: owned}
		if unix.Fstat(fd, &dir.identity) != nil {
			_ = unix.Close(fd)
			return w, errors.New("omp: cannot verify session working directory")
		}
		w.dirs = append(w.dirs, dir)
		parent = fd
	}
	if !w.unchanged() {
		return w, errors.New("omp: session working directory changed")
	}
	return w, nil
}

func (w *deletionWorkspace) unchanged() bool {
	for _, dir := range w.dirs {
		var current unix.Stat_t
		if unix.Fstatat(dir.parent, dir.name, &current, unix.AT_SYMLINK_NOFOLLOW) != nil || current.Mode&unix.S_IFMT != unix.S_IFDIR || current.Dev != dir.identity.Dev || current.Ino != dir.identity.Ino {
			return false
		}
	}
	return true
}

func (w *deletionWorkspace) close() error {
	// Pinned parent descriptors prevent a replaced ancestor or symlink from
	// redirecting cleanup. Never remove a replacement or recursively remove data.
	unchanged := w.unchanged()
	var cleanupErr error
	for i := len(w.dirs) - 1; i >= 0; i-- {
		dir := w.dirs[i]
		if dir.owned {
			var current unix.Stat_t
			err := unix.Fstatat(dir.parent, dir.name, &current, unix.AT_SYMLINK_NOFOLLOW)
			switch {
			case errors.Is(err, unix.ENOENT):
				// Already absent; nothing belongs to us at this location.
			case !unchanged || err != nil || current.Mode&unix.S_IFMT != unix.S_IFDIR || current.Dev != dir.identity.Dev || current.Ino != dir.identity.Ino:
				cleanupErr = errors.New("omp: cannot safely clean temporary session working directory")
			default:
				if err := unix.Unlinkat(dir.parent, dir.name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
					cleanupErr = errors.New("omp: cannot clean temporary session working directory")
				}
			}
		}
		_ = unix.Close(dir.fd)
	}
	_ = unix.Close(w.root)
	return cleanupErr
}
