package bridge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/pathprobe"
	"omp-telegram/internal/store"
)

var (
	errSessionAbsenceUnconfirmed = errors.New("session path absence unconfirmed")
	errSessionDeleteContended    = errors.New("session lock contended during deletion settlement")
)

func (w *worker) sessionDeleteAvailable(sessionID, workspace string) (bool, error) {
	migrations, err := w.b.db.PendingMigrations(w.b.bot.ID)
	if err != nil {
		return false, err
	}
	for _, migration := range migrations {
		if sessionIDsMatch(migration.Source.SessionID, sessionID) ||
			migration.CandidateID != "" && sessionIDsMatch(migration.CandidateID, sessionID) {
			return false, nil
		}
	}
	bindings, err := w.b.db.RunningBindings(w.b.bot.ID)
	if err != nil {
		return false, err
	}
	for _, binding := range bindings {
		if binding.SessionID == "" {
			if binding.Workspace == workspace || sameWorkspace(binding.Workspace, workspace) {
				return false, nil
			}
		}
	}
	intents, err := w.b.db.PendingStarts(w.b.bot.ID)
	if err != nil {
		return false, err
	}
	for _, intent := range intents {
		if intent.Kind == "resume" && (sessionIDsMatch(intent.Session, sessionID) || !validSessionID(intent.Session) && (intent.Workspace == workspace || sameWorkspace(intent.Workspace, workspace))) {
			return false, nil
		}
	}
	return true, nil
}

func (w *worker) confirmSessionDelete(c confirmation, sessionIndex int, messageID int64) {
	w.clearKeyboard(messageID)
	if c.epoch != w.b.bindingsEpoch.Load() || !w.persistedBindingGenerationMatches(c.generation) {
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseResumeAgain))
		return
	}
	if w.resumeBusy() {
		w.say(w.tr(i18n.Msg.WaitCurrentTaskQueueFinishBeforeDeletingSession))
		return
	}
	if sessionIndex < 0 || sessionIndex >= len(c.sessions) {
		return
	}
	selected := c.sessions[sessionIndex]
	if !sameWorkspace(selected.CWD, c.workspace) {
		w.say(w.tr(i18n.Msg.SelectedSessionNotWorkingDirectory))
		return
	}
	if !validSessionID(selected.ID) {
		w.say(w.tr(i18n.Msg.OmpReturnedUnsupportedSessionID))
		return
	}
	busy, elsewhere := w.b.sessionDeleteStatus(w, selected.ID)
	if busy {
		if elsewhere {
			w.say(w.tr(i18n.Msg.SessionCurrentlyActiveProcessedAnotherConversationNoDeletionStarted))
		} else {
			w.say(w.tr(i18n.Msg.SessionCurrentlyActiveProcessedConversationNoDeletionStartedStop))
		}
		return
	}
	available, err := w.sessionDeleteAvailable(selected.ID, c.workspace)
	if err != nil {
		w.say(w.tr(i18n.Msg.FailedCheckSessionStateNoSessionDeleted))
		return
	}
	if !available {
		w.say(w.tr(i18n.Msg.OMPSessionStillStartingRestoredWorkspaceWaitOperationFinish))
		return
	}
	title := w.tr(i18n.Msg.DeleteOmpSessionTitleIDDeletesSavedOMPSession, menuText(selected.Title, 80), selected.ID)
	w.confirm(confirmation{action: "session_delete", workspace: c.workspace, epoch: c.epoch, user: c.user, sessions: []omp.SessionSummary{selected}, ompArgs: c.ompArgs}, title, []string{w.tr(i18n.Msg.Delete), w.tr(i18n.Msg.Cancel)})
}

func (w *worker) beginSessionDelete(c confirmation) {
	if c.epoch != w.b.bindingsEpoch.Load() || !w.persistedBindingGenerationMatches(c.generation) {
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseResumeAgain))
		return
	}
	if w.resumeBusy() || len(c.sessions) != 1 {
		w.say(w.tr(i18n.Msg.WaitCurrentTaskQueueFinishBeforeDeletingSession))
		return
	}
	selected := c.sessions[0]
	if !validSessionID(selected.ID) || !sameWorkspace(selected.CWD, c.workspace) {
		w.say(w.tr(i18n.Msg.SelectedSessionNotWorkingDirectory))
		return
	}
	if !w.b.reserveDelete(w, selected.ID) {
		w.say(w.tr(i18n.Msg.SessionCurrentlyActiveProcessedAnotherConversationOperationNoDeletion))
		return
	}
	available, err := w.sessionDeleteAvailable(selected.ID, c.workspace)
	if err != nil || !available {
		w.b.releaseDelete(w)
		if err != nil {
			w.say(w.tr(i18n.Msg.FailedCheckSessionStateNoSessionDeleted))
		} else {
			w.say(w.tr(i18n.Msg.SessionActiveIdentityStillRestoredWaitWorkFinishBefore))
		}
		return
	}
	if w.deleteResults == nil {
		w.deleteResults = make(chan sessionDeleteResult, 1)
	}
	ctx, cancel := context.WithTimeout(w.ctx, 30*time.Second)
	w.deleteCancel = cancel
	w.deleteContext = ctx
	w.deleteRequest++
	request := w.deleteRequest
	cfg := omp.Config{Binary: w.b.cfg.OMP, CWD: c.workspace, Args: c.ompArgs, Environment: w.b.cfg.OMPEnvironment}
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		file, aliases, unverified, err := omp.DeleteSession(ctx, cfg, selected.ID, func(verifiedFile string) ([]string, error) {
			return w.b.db.SessionReferencePaths(ctx, w.b.bot.ID, selected.ID, verifiedFile)
		}, w.b.rpcLog)
		result := sessionDeleteResult{request: request, generation: c.generation, epoch: c.epoch, user: c.user, sessionID: selected.ID, sessionFile: file, sessionAliases: aliases, unverifiedAliases: unverified, err: err}
		w.deleteResults <- result
	}()
}

func (w *worker) bindingSessionDeleteProblem(binding store.Binding) i18n.Message {
	if !validSessionID(binding.SessionID) || !filepath.IsAbs(binding.Session) || !filepath.IsAbs(binding.Workspace) {
		return i18n.Msg.BindingSessionIdentityUnavailable
	}
	err := w.b.db.CheckSessionReferencePath(w.ctx, binding.Bot, binding.SessionID, binding.Session)
	if errors.Is(err, store.ErrSessionPathConflict) {
		return i18n.Msg.BindingSessionDeletePathConflict
	}
	if err != nil {
		return i18n.Msg.FailedCheckSessionStateNoSessionDeleted
	}
	return i18n.Message{}
}

func (w *worker) beginBindingSessionDelete(c confirmation, binding store.Binding) {
	if w.forgetPending || w.deleteCancel != nil {
		w.say(w.tr(i18n.Msg.AnotherBindingDeletionPendingTryAgainLater))
		return
	}
	if !validSessionID(binding.SessionID) || !filepath.IsAbs(binding.Session) || !filepath.IsAbs(binding.Workspace) {
		w.say(w.tr(i18n.Msg.BindingSessionIdentityUnavailable))
		return
	}
	if !w.b.reserveDelete(w, binding.SessionID) {
		w.say(w.tr(i18n.Msg.SessionCurrentlyActiveProcessedAnotherConversationOperationNoDeletion))
		return
	}
	current, err := w.b.db.Binding(binding.Bot, binding.Chat, binding.Thread)
	if err != nil || current.Generation != binding.Generation || current.Running || current.Session != binding.Session || current.SessionID != binding.SessionID || current.Workspace != binding.Workspace {
		w.b.releaseDelete(w)
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseBindingsRefresh))
		return
	}
	problem := w.bindingSessionDeleteProblem(current)
	if problem != (i18n.Message{}) {
		w.b.releaseDelete(w)
		w.say(w.tr(problem))
		return
	}
	available, err := w.sessionDeleteAvailable(binding.SessionID, binding.Workspace)
	if err != nil || !available {
		w.b.releaseDelete(w)
		w.say(w.tr(i18n.Msg.FailedCheckSessionStateNoSessionDeleted))
		return
	}
	if w.deleteResults == nil {
		w.deleteResults = make(chan sessionDeleteResult, 1)
	}
	ctx, cancel := context.WithTimeout(w.ctx, 30*time.Second)
	w.deleteCancel = cancel
	w.deleteContext = ctx
	w.deleteRequest++
	result := sessionDeleteResult{request: w.deleteRequest, generation: c.generation, epoch: w.b.bindingsEpoch.Load(), user: c.user, sessionID: binding.SessionID, sessionFile: binding.Session, bindingDelete: &c}
	cfg := omp.Config{Binary: w.b.cfg.OMP, CWD: binding.Workspace, Args: c.ompArgs, Environment: w.b.cfg.OMPEnvironment}
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		result.err = omp.DeleteBoundSession(ctx, cfg, binding.SessionID, binding.Session, w.b.rpcLog)
		w.deleteResults <- result
	}()
}

func (w *worker) sessionDeleteFinished(result sessionDeleteResult) {
	w.sessionDeleteFinishedWithProbe(result, context.WithTimeout, statSessionDeletePath)
}

func (w *worker) sessionDeleteFinishedWithProbe(result sessionDeleteResult, settlementBudget func(context.Context, time.Duration) (context.Context, context.CancelFunc), stat func(string, bool) error) {
	defer w.beginConsumerPhase("result", "session_delete_finished").end()
	if result.request != w.deleteRequest || w.deleteCancel == nil {
		return
	}
	defer w.b.releaseDelete(w)
	defer w.deleteCancel()
	w.deleteCancel = nil
	deleteContext := w.deleteContext
	w.deleteContext = nil
	missing := result.bindingDelete != nil && errors.Is(result.err, omp.ErrBoundSessionMissing)
	if result.err != nil && !missing {
		reported := errors.Is(result.err, omp.ErrNativeDeletionReported)
		if reported || errors.Is(result.err, omp.ErrSessionFileGone) {
			w.b.sessionMu.Lock()
			w.b.bindingsEpoch.Add(1)
			w.b.sessionMu.Unlock()
		}
		w.log.Warn("native session deletion failed", "event", "session_delete", "session_id", result.sessionID, "result", "failed", "reason", omp.ClassifyError(result.err))
		if w.ctx.Err() != nil {
			return
		}
		if reported {
			w.say(w.tr(i18n.Msg.SessionDeletionReportedButNotVerified))
		} else if result.bindingDelete != nil {
			w.say(w.tr(i18n.Msg.BindingSessionDeleteFailed))
		} else {
			w.say(w.tr(i18n.Msg.FailedDeleteOmpSessionUseResumeCheckStatusBefore))
		}
		return
	}
	probeParent := deleteContext
	if !missing {
		// Confirmed native deletion can settle after worker or RPC cancellation.
		probeParent = context.WithoutCancel(deleteContext)
	}
	// Keep the deletion reservation, not sessionMu, during filesystem probes.
	// Give optional probes only part of the budget so a blocked alias can't
	// prevent a fresh primary check, or leave an early primary proof stale.
	settlementContext, cancelSettlement := settlementBudget(probeParent, pathprobe.SettlementTimeout)
	defer cancelSettlement()
	aliasContext, cancelAliases := settlementBudget(settlementContext, pathprobe.SettlementTimeout/2)
	candidates, skipped := probeSessionDeleteAliases(aliasContext, result.sessionFile, result.sessionAliases, stat)
	var candidateClaims map[string]sessionClaim
	if result.unverifiedAliases == 0 {
		// If native verification skipped references, we cannot reliably
		// separate runtime-only paths from those unverified references.
		candidateClaims = w.b.snapshotSessionDeleteAuxClaims(aliasContext, result.sessionID, candidates, result.sessionAliases)
	}
	cancelAliases()

	// The optional final probes share one sub-budget, starting only after a
	// fresh primary proof. It is not reset by transaction retries.
	var optionalContext context.Context
	var cancelOptional context.CancelFunc
	optionalBudget := func() context.Context {
		if optionalContext == nil {
			optionalContext, cancelOptional = settlementBudget(settlementContext, pathprobe.SettlementTimeout/4)
		}
		return optionalContext
	}
	defer func() {
		if cancelOptional != nil {
			cancelOptional()
		}
	}()
	deletedBindings, paths, locked, cleanupErr := w.settleSessionDeleteReferences(settlementContext, result, candidates, optionalBudget, stat)
	unverifiedAliases := result.unverifiedAliases + skipped
	if cleanupErr == nil {
		unverifiedAliases += len(candidates) - len(paths)
	}
	if missing && cleanupErr != nil && deleteContext.Err() != nil {
		if locked {
			w.b.sessionMu.Unlock()
		}
		w.log.Info("missing session reference cleanup cancelled", "event", "session_delete", "session_id", result.sessionID, "result", "cancelled", "reason", omp.ClassifyError(deleteContext.Err()))
		return
	}
	primaryUnconfirmed := errors.Is(cleanupErr, errSessionAbsenceUnconfirmed)
	if !locked {
		w.b.sessionMu.Lock() // The transaction is closed; no proof survives this wait.
	}
	if cleanupErr == nil {
		w.b.releaseDeletedSessionClaimsLocked(result.sessionID, paths)
	}
	// Even a failed cleanup after native deletion can make old pickers stale.
	// Invalidate only after commit or rollback, never between path removals.
	refresh := result.epoch == w.b.bindingsEpoch.Load()
	epoch := w.b.bindingsEpoch.Add(1)
	w.b.sessionMu.Unlock()
	if cleanupErr == nil && len(candidateClaims) != 0 {
		ctx := optionalBudget()
		for path, claim := range candidateClaims {
			if ctx.Err() != nil {
				break
			}
			// Runtime-only paths may be final symlinks. Follow the target,
			// but never use this proof to remove a saved reference.
			if slices.Contains(paths, claim.savedPath) &&
				errors.Is(probeSessionDeletePath(ctx, path, true, stat), os.ErrNotExist) {
				w.b.tryReleaseSessionDeleteAuxClaim(result.sessionID, path, claim)
			}
		}
	}
	switch {
	case primaryUnconfirmed:
		w.log.Warn("session reference cleanup skipped", "event", "session_delete", "session_id", result.sessionID, "result", "incomplete", "reason", "primary_absence_unverified")
	case cleanupErr != nil:
		if !(missing && errors.Is(cleanupErr, store.ErrSessionPathConflict)) {
			w.b.storeLog.Error("session reference cleanup failed", "event", "session_delete", "session_id", result.sessionID, "error_kind", "persistence", "reason", "reference_cleanup_failed", "unverified_aliases", unverifiedAliases)
		}
	case missing:
		w.log.Info("missing session references cleared", "event", "session_delete", "session_id", result.sessionID, "bindings_removed", deletedBindings, "result", "missing", "reason", "file_missing")
	case unverifiedAliases > 0:
		w.log.Warn("native session deleted with incomplete reference cleanup", "event", "session_delete", "session_id", result.sessionID, "bindings_removed", deletedBindings, "result", "incomplete", "reason", "alias_absence_unverified", "unverified_aliases", unverifiedAliases)
	default:
		w.log.Info("native session deleted", "event", "session_delete", "session_id", result.sessionID, "bindings_removed", deletedBindings, "result", "done")
	}
	if w.ctx.Err() != nil {
		return
	}
	switch {
	case missing && primaryUnconfirmed:
		w.say(w.tr(i18n.Msg.BindingSessionMissingUnconfirmed))
	case missing && errors.Is(cleanupErr, store.ErrSessionPathConflict):
		w.say(w.tr(i18n.Msg.BindingSessionMissingPathConflict))
	case missing && cleanupErr != nil:
		w.say(w.tr(i18n.Msg.BindingSessionMissingCleanupFailed))
	case primaryUnconfirmed || cleanupErr != nil:
		w.say(w.tr(i18n.Msg.SessionDeletedButFailedClearReferences))
	case missing:
		w.say(w.tr(i18n.Msg.BindingSessionMissingReferencesCleared))
	case unverifiedAliases > 0:
		w.say(w.tr(i18n.Msg.SessionDeletedButAliasReferencesUnverified, unverifiedAliases))
	case result.bindingDelete != nil:
		w.say(w.tr(i18n.Msg.SavedBindingAndSessionDeleted))
	default:
		w.say(w.tr(i18n.Msg.SessionDeleted))
	}
	if c := result.bindingDelete; c != nil {
		if result.generation == w.conversationGeneration() {
			w.showBindings(c.user, c.bindingsOld, c.page)
		}
		return
	}
	if refresh && epoch == w.b.bindingsEpoch.Load() && result.generation == w.binding.Generation && w.persistedBindingGenerationMatches(result.generation) {
		w.requestSessionList(result.user, "delete_refresh", "")
	}
}

func (w *worker) settleSessionDeleteReferences(ctx context.Context, result sessionDeleteResult, files []string, optionalBudget func() context.Context, stat func(string, bool) error) (int64, []string, bool, error) {
	for {
		locked := false
		count, settled, err := w.b.db.SettleSessionReferences(ctx, w.b.bot.ID, result.sessionID, files, result.bindingDelete != nil, func(path string, primary bool) (bool, error) {
			if !primary {
				return errors.Is(probeSessionDeletePath(optionalBudget(), path, false, stat), os.ErrNotExist), nil
			}
			if !errors.Is(probeSessionDeletePath(ctx, path, false, stat), os.ErrNotExist) {
				return false, errSessionAbsenceUnconfirmed
			}
			// Do not start optional probes if a worker already needs this
			// connection under sessionMu. At commit, check contention again.
			if !w.b.sessionMu.TryLock() {
				return false, errSessionDeleteContended
			}
			w.b.sessionMu.Unlock()
			return true, nil
		}, func() error {
			locked = w.b.sessionMu.TryLock()
			if !locked {
				return errSessionDeleteContended
			}
			return nil
		})
		if !errors.Is(err, errSessionDeleteContended) {
			return count, settled, locked, err
		}
		// The transaction and its connection have been released. Let the
		// holder proceed before acquiring a new write reservation and proving
		// each path again, still under the original settlement deadline.
		if !w.b.waitSessionDeleteRetry(ctx) {
			return 0, nil, false, errSessionAbsenceUnconfirmed
		}
	}
}

func (b *Bridge) waitSessionDeleteRetry(ctx context.Context) bool {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if b.sessionMu.TryLock() {
				b.sessionMu.Unlock()
				return ctx.Err() == nil
			}
		}
	}
}

func statSessionDeletePath(path string, follow bool) error {
	if follow {
		_, err := os.Stat(path)
		return err
	}
	_, err := os.Lstat(path)
	return err
}

func probeSessionDeletePath(ctx context.Context, path string, follow bool, stat func(string, bool) error) error {
	// A late syscall only publishes to pathprobe's private result channel.
	statErr, waitErr := pathprobe.Run(ctx, func() error { return stat(path, follow) })
	if waitErr != nil {
		return waitErr
	}
	return statErr
}

func probeSessionDeleteAliases(ctx context.Context, primary string, aliases []string, stat func(string, bool) error) (paths []string, unverified int) {
	paths = []string{primary} // Eligible for cleanup only after the final primary probe.
	for i, alias := range aliases {
		if ctx.Err() != nil {
			unverified += len(aliases) - i
			break
		}
		err := probeSessionDeletePath(ctx, alias, false, stat)
		if errors.Is(err, os.ErrNotExist) {
			paths = append(paths, alias)
		} else if err != nil {
			unverified++
		}
	}
	return paths, unverified
}

func (w *worker) drainDeleteResults() {
	// One pending deletion owns the buffered result slot; run joins producers first.
	for {
		select {
		case result := <-w.deleteResults:
			w.sessionDeleteFinished(result)
		default:
			return
		}
	}
}
