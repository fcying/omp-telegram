package bridge

import (
	"context"
	"slices"
	"strings"

	"omp-telegram/internal/store"
)

type sessionClaim struct {
	owner     *worker
	id        string
	migration bool
	savedPath string // Set on the additional native path of an aliased claim.
}

func validSessionID(id string) bool {
	if len(id) < 8 || len(id) > 64 || strings.HasPrefix(id, "-") || strings.HasSuffix(id, "-") {
		return false
	}
	for _, r := range id {
		if r != '-' && !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'f') && !(r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}

func (b *Bridge) sessionInUse(id string) bool {
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	return b.sessionMatchesLocked(nil, id) || b.exportMatchesLocked(nil, id) || b.deleteMatchesLocked(id)
}

func (b *Bridge) sessionInUseByOther(owner *worker, id string) bool {
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	return b.sessionMatchesLocked(owner, id) || b.exportMatchesLocked(owner, id) || b.deleteMatchesLocked(id)
}

func sessionIDsMatch(left, right string) bool {
	left, right = strings.ToLower(left), strings.ToLower(right)
	return left == right || strings.HasPrefix(left, right) || strings.HasPrefix(right, left)
}

func (b *Bridge) sessionMatchesLocked(except *worker, id string) bool {
	for _, claim := range b.sessionClaims {
		if claim.owner != except && sessionIDsMatch(claim.id, id) {
			return true
		}
	}
	busy, _ := b.migrationSessionStatusLocked(except, id)
	return busy
}

func (b *Bridge) exportMatchesLocked(except *worker, id string) bool {
	for owner, claimedID := range b.exportClaims {
		if owner != except && sessionIDsMatch(claimedID, id) {
			return true
		}
	}
	return false
}
func (b *Bridge) deleteMatchesLocked(id string) bool {
	for _, claimedID := range b.deleteClaims {
		if sessionIDsMatch(claimedID, id) {
			return true
		}
	}
	return false
}

// Released logical claims permit deletion, but durable migration claims never do.
func (b *Bridge) sessionDeleteStatus(owner *worker, id string) (busy, elsewhere bool) {
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	return b.sessionDeleteStatusLocked(owner, id)
}

func (b *Bridge) sessionDeleteStatusLocked(owner *worker, id string) (busy, elsewhere bool) {
	busy, elsewhere = b.migrationSessionStatusLocked(owner, id)
	for _, claim := range b.sessionClaims {
		if claim.owner == nil || !sessionIDsMatch(claim.id, id) {
			continue
		}
		if !claim.owner.sessionRuntimeActive.Load() && !claim.owner.sessionRuntimeStarting.Load() {
			continue
		}
		busy = true
		if claim.owner != owner {
			elsewhere = true
		}
	}
	for claimOwner, claimedID := range b.exportClaims {
		if sessionIDsMatch(claimedID, id) {
			busy = true
			if claimOwner != owner {
				elsewhere = true
			}
		}
	}
	for claimOwner, claimedID := range b.deleteClaims {
		if sessionIDsMatch(claimedID, id) {
			busy = true
			if claimOwner != owner {
				elsewhere = true
			}
		}
	}
	return busy, elsewhere
}
func (b *Bridge) reserveDelete(owner *worker, id string) bool {
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	if busy, _ := b.sessionDeleteStatusLocked(nil, id); busy {
		return false
	}
	if b.deleteClaims == nil {
		b.deleteClaims = make(map[*worker]string)
	}
	if _, exists := b.deleteClaims[owner]; exists {
		return false
	}
	b.deleteClaims[owner] = id
	return true
}

func (b *Bridge) releaseDelete(owner *worker) {
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	delete(b.deleteClaims, owner)
}

func (b *Bridge) reserveExport(owner *worker, id string) bool {
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	if b.sessionMatchesLocked(owner, id) || b.exportMatchesLocked(owner, id) || b.deleteMatchesLocked(id) {
		return false
	}
	if b.exportClaims == nil {
		b.exportClaims = make(map[*worker]string)
	}
	if _, exists := b.exportClaims[owner]; exists {
		return false
	}
	b.exportClaims[owner] = id
	return true
}

func (b *Bridge) releaseExport(owner *worker) {
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	delete(b.exportClaims, owner)
}

func (w *worker) claimPersistedSession() bool {
	if w.binding.Session == "" || !validSessionID(w.binding.SessionID) {
		return false
	}
	return w.claimSession(w.binding.Session, w.binding.SessionID)
}

func (w *worker) beginSessionRestore(id string) bool {
	if !validSessionID(id) {
		return false
	}
	b := w.b
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	if b.deleteMatchesLocked(id) || b.sessionMatchesLocked(w, id) || b.exportMatchesLocked(w, id) {
		return false
	}
	current, err := b.db.Binding(b.bot.ID, w.key.chat, w.key.thread)
	if err != nil || current.Generation != w.binding.Generation || current.Workspace != w.binding.Workspace ||
		current.Session != w.binding.Session || current.Running != w.binding.Running || !strings.EqualFold(current.SessionID, id) {
		return false
	}
	if b.sessionClaims == nil {
		b.sessionClaims = make(map[string]sessionClaim)
	}
	claimPath := w.binding.Session
	if claimPath == "" {
		return false
	}
	for _, claim := range b.sessionClaims {
		if claim.owner == w && !strings.EqualFold(claim.id, id) {
			return false
		}
	}
	claim, exists := b.sessionClaims[claimPath]
	if exists && claim.owner != w {
		return false
	}
	if !exists {
		b.sessionClaims[claimPath] = sessionClaim{owner: w, id: id}
	}
	w.claimedSession = claimPath
	w.sessionID = id
	w.sessionRuntimeStarting.Store(true)
	return true
}

func (w *worker) claimSession(file, id string) bool {
	return w.claimSessionAt(file, file, id)
}

// claimSessionAt reserves both paths of a verified restore until the claim is released.
func (w *worker) claimSessionAt(file, nativeFile, id string) bool {
	w.b.sessionMu.Lock()
	defer w.b.sessionMu.Unlock()
	if !w.canClaimSessionLocked(file, nativeFile, id) {
		return false
	}
	w.replaceSessionClaimLocked(file, nativeFile, id)
	return true
}

// beginSessionRestore already holds the original path and ID. Reserve the
// successor as well, without publishing it as the worker's current session.
func (w *worker) reserveContinuation(file, id string) bool {
	w.b.sessionMu.Lock()
	defer w.b.sessionMu.Unlock()
	if !w.canClaimSessionLocked(file, file, id) {
		return false
	}
	w.b.sessionClaims[file] = sessionClaim{owner: w, id: id}
	return true
}

// Publish the reserved successor only once its binding is durable.
func (w *worker) commitContinuation(binding store.Binding) error {
	w.b.sessionMu.Lock()
	defer w.b.sessionMu.Unlock()
	if err := w.b.db.Save(binding); err != nil {
		return err
	}
	w.replaceSessionClaimLocked(binding.Session, binding.Session, binding.SessionID)
	return nil
}

// A failed restore can retain the saved claim, including any native alias.
func (w *worker) releaseUncommittedContinuation() {
	w.b.sessionMu.Lock()
	defer w.b.sessionMu.Unlock()
	for path, claim := range w.b.sessionClaims {
		if claim.owner == w && !claim.migration && !strings.EqualFold(claim.id, w.sessionID) {
			delete(w.b.sessionClaims, path)
		}
	}
}

func (w *worker) canClaimSessionLocked(file, nativeFile, id string) bool {
	if w.b.sessionMatchesLocked(w, id) || w.b.exportMatchesLocked(w, id) || w.b.deleteMatchesLocked(id) {
		return false
	}
	if claim, exists := w.b.sessionClaims[file]; exists && claim.owner != w {
		return false
	}
	if claim, exists := w.b.sessionClaims[nativeFile]; exists && claim.owner != w {
		return false
	}
	for _, claim := range w.b.sessionClaims {
		if claim.owner == w && claim.migration {
			return false
		}
	}
	return true
}

func (w *worker) replaceSessionClaimLocked(file, nativeFile, id string) {
	if w.b.sessionClaims == nil {
		w.b.sessionClaims = make(map[string]sessionClaim)
	}
	for path, claim := range w.b.sessionClaims {
		if claim.owner == w {
			delete(w.b.sessionClaims, path)
		}
	}
	w.b.sessionClaims[file] = sessionClaim{owner: w, id: id}
	if nativeFile != file {
		w.b.sessionClaims[nativeFile] = sessionClaim{owner: w, id: id, savedPath: file}
	}
	w.claimedSession = file
	w.sessionID = id
}

func (claim sessionClaim) canSettleDeletion(id string) bool {
	return !claim.migration && strings.EqualFold(claim.id, id) &&
		(claim.owner == nil || !claim.owner.sessionRuntimeStarting.Load() && !claim.owner.sessionRuntimeActive.Load())
}

// snapshotSessionDeleteAuxClaims finds runtime-only paths linked to a path
// eligible for reference cleanup. Reference aliases use their own exact-path
// probes. This is optional: never wait on sessionMu to take the snapshot.
func (b *Bridge) snapshotSessionDeleteAuxClaims(ctx context.Context, id string, paths, aliases []string) map[string]sessionClaim {
	if ctx.Err() != nil || !b.sessionMu.TryLock() {
		return nil
	}
	defer b.sessionMu.Unlock()
	var candidates map[string]sessionClaim
	for path, claim := range b.sessionClaims {
		if ctx.Err() != nil {
			return nil
		}
		if claim.savedPath == "" || !claim.canSettleDeletion(id) || !slices.Contains(paths, claim.savedPath) ||
			slices.Contains(paths, path) || slices.Contains(aliases, path) {
			continue
		}
		if candidates == nil {
			candidates = make(map[string]sessionClaim)
		}
		candidates[path] = claim
	}
	return candidates
}

// releaseDeletedSessionClaimsLocked drops inactive claims only for confirmed
// absent paths. A retained auxiliary path no longer follows a settled path.
func (b *Bridge) releaseDeletedSessionClaimsLocked(id string, paths []string) {
	for path, claim := range b.sessionClaims {
		if !claim.canSettleDeletion(id) {
			continue
		}
		if slices.Contains(paths, path) {
			delete(b.sessionClaims, path)
			continue
		}
		if claim.savedPath != "" && slices.Contains(paths, claim.savedPath) {
			claim.savedPath = ""
			b.sessionClaims[path] = claim
		}
	}
}

// tryReleaseSessionDeleteAuxClaim consumes an absence proof without waiting on
// sessionMu. The saved-path link was detached after successful reference cleanup.
func (b *Bridge) tryReleaseSessionDeleteAuxClaim(id, path string, snapshot sessionClaim) {
	if !b.sessionMu.TryLock() {
		return
	}
	defer b.sessionMu.Unlock()
	snapshot.savedPath = ""
	if claim, ok := b.sessionClaims[path]; ok && snapshot == claim && claim.canSettleDeletion(id) {
		delete(b.sessionClaims, path)
	}
}

func (w *worker) releaseSession() {
	w.b.sessionMu.Lock()
	defer w.b.sessionMu.Unlock()
	for path, claim := range w.b.sessionClaims {
		if claim.owner == w && !claim.migration {
			delete(w.b.sessionClaims, path)
		}
	}
	w.claimedSession = ""
	w.sessionID = ""
	w.sessionRuntimeStarting.Store(false)
	w.sessionRuntimeActive.Store(false)
}
