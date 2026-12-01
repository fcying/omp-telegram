package bridge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/media"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/telegram"
)

type resumeListResult struct {
	finalAction               *finalActionDispatch
	request                   uint64
	generation, user          int64
	epoch                     uint64
	cwd, action, exportFormat string
	args                      []string
	argsPresetIndex           int
	argsFingerprint           string
	sessions                  []omp.SessionSummary
	err                       error
}

type resumePickerOption struct {
	session int
	action  string
}

type exportResult struct {
	request                          uint64
	generation                       int64
	epoch                            uint64
	format                           string
	sessionID                        string
	workspace                        string
	bindingSession, bindingSessionID string
	file                             media.File
	err                              error
}
type sessionDeleteResult struct {
	request           uint64
	generation        int64
	epoch             uint64
	user              int64
	sessionID         string
	sessionFile       string
	sessionAliases    []string
	unverifiedAliases int
	bindingDelete     *confirmation
	err               error
}

func sameWorkspace(left, right string) bool {
	a, err := filepath.EvalSymlinks(left)
	if err != nil {
		return false
	}
	b, err := filepath.EvalSymlinks(right)
	return err == nil && filepath.Clean(a) == filepath.Clean(b)
}

func (w *worker) initResumePicker() {
	if w.resumeResults == nil {
		w.resumeResults = make(chan resumeListResult, 1)
	}
	if w.exportResults == nil {
		w.exportResults = make(chan exportResult, 1)
	}
	if w.b.resumeSlots == nil {
		w.b.resumeSlots = make(chan struct{}, 2)
	}
}

func (w *worker) cancelExport() {
	w.exportRequest++
	if w.exportCancel != nil {
		w.exportCancel()
	}
}

func (w *worker) cancelResumeList() {
	w.releaseFinalAction(w.resumeFinalAction)
	w.resumeFinalAction = nil
	w.resumeRequest++
	if w.resumeCancel != nil {
		w.resumeCancel()
		w.resumeCancel = nil
	}
	w.cancelExport()
	for token, c := range w.confirms {
		if c.action == "resume" || c.action == "export" || c.action == "session_delete" {
			w.dropConfirmation(token, c)
		}
	}
}

func (w *worker) persistedBindingGenerationMatches(generation int64) bool {
	binding, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	return err == nil && binding.Generation == generation
}

func (w *worker) persistedExportBindingMatches(result exportResult) bool {
	binding, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	return err == nil && binding.Generation == result.generation && binding.Workspace == result.workspace && binding.Session == result.bindingSession && binding.SessionID == result.bindingSessionID
}

func (w *worker) resumeBusy() bool {
	return w.migrationLocked() || w.taskOrSessionBusy() || w.compacting || len(w.queue) != 0 || w.exportCancel != nil || w.deleteCancel != nil
}

func (w *worker) requestResumeList(user int64) {
	w.requestSessionList(user, "resume", "")
}

func (w *worker) requestExportList(user int64, format string) {
	w.requestSessionList(user, "export", format)
}

func (w *worker) requestDirectExport(user int64, format, sessionID string) {
	if w.migrationLocked() {
		w.say(w.tr(i18n.Msg.SessionMigrationUnresolvedExportUnavailableUseMigrateRecoverFirst))
		return
	}
	if !validSessionID(sessionID) {
		w.say(w.tr(i18n.Msg.UsageExportHtmlSessionId))
		return
	}
	w.initResumePicker()
	if w.resumeCancel != nil || w.exportCancel != nil {
		w.say(w.tr(i18n.Msg.OmpSessionOperationStillLoading))
		return
	}
	epoch := w.b.bindingsEpoch.Load()
	binding, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	if errors.Is(err, sql.ErrNoRows) || err == nil && binding.Workspace == "" {
		w.say(w.tr(i18n.Msg.NoWorkingDirectorySelectedUseNewNamePathResume))
		return
	}
	if err != nil {
		w.say(w.tr(i18n.Msg.FailedReadSession))
		return
	}
	w.binding = binding
	cwd, err := exportWorkspace(binding.Workspace)
	if err != nil {
		w.say(w.tr(i18n.Msg.WorkingDirectoryUnavailableNoSessionsLoaded))
		return
	}
	args := w.b.selectedArgsSnapshot(w.key)
	w.cancelResumeList()
	w.beginExportWithArgs(sessionID, format, cwd, binding.Generation, epoch, args, false)
}

func parseExportArgs(arg string) (format, sessionID string, ok bool) {
	fields := strings.Fields(arg)
	switch len(fields) {
	case 0:
		return "session", "", true
	case 1:
		if fields[0] == "html" {
			return "html", "", true
		}
		if fields[0] == "raw" {
			return "", "", false
		}
		return "session", fields[0], true
	case 2:
		if fields[0] != "html" {
			return "", "", false
		}
		return "html", fields[1], true
	default:
		return "", "", false
	}
}

func exportWorkspace(workspace string) (string, error) {
	if !filepath.IsAbs(workspace) {
		return "", newMessageError(i18n.Msg.WorkingDirectoryUnavailableNoSessionsLoaded)
	}
	cwd, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", newMessageError(i18n.Msg.WorkingDirectoryUnavailableNoSessionsLoaded)
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		return "", newMessageError(i18n.Msg.WorkingDirectoryUnavailableNoSessionsLoaded)
	}
	return cwd, nil
}
func (w *worker) requestSessionList(user int64, action, format string) {
	if w.migrationLocked() {
		w.say(w.tr(i18n.Msg.SessionMigrationUnresolvedSessionSelectionExportUnavailableUseMigrate))
		return
	}
	if w.deleteCancel != nil || action != "export" && action != "delete_refresh" && w.resumeBusy() {
		w.say(w.tr(i18n.Msg.WaitCurrentTaskQueueFinishBeforeSelectingSession))
		return
	}
	w.initResumePicker()
	if w.resumeCancel != nil || w.exportCancel != nil {
		w.say(w.tr(i18n.Msg.OmpSessionOperationStillLoading))
		return
	}
	binding, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	if errors.Is(err, sql.ErrNoRows) || err == nil && binding.Workspace == "" {
		w.say(w.tr(i18n.Msg.NoWorkingDirectorySelectedUseNewNamePathResume))
		return
	}
	if err != nil {
		w.say(w.tr(i18n.Msg.FailedReadSession))
		return
	}
	w.binding = binding
	cwd, err := exportWorkspace(binding.Workspace)
	if err != nil {
		w.say(w.tr(i18n.Msg.WorkingDirectoryUnavailableNoSessionsLoaded))
		return
	}
	w.cancelResumeList()
	ctx, cancel := context.WithTimeout(w.ctx, 30*time.Second)
	w.resumeCancel = cancel
	request, generation := w.resumeRequest, binding.Generation
	epoch := w.b.bindingsEpoch.Load()
	argsPresetIndex, argsFingerprint, args := w.b.selectedArgsPresetSnapshot(w.key)
	cfg := omp.Config{Binary: w.b.cfg.OMP, CWD: cwd, Args: args, Environment: w.b.cfg.OMPEnvironment}
	actionReceipt := w.finalAction
	w.resumeFinalAction = actionReceipt
	w.holdFinalAction()
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		var sessions []omp.SessionSummary
		var err error
		select {
		case w.b.resumeSlots <- struct{}{}:
			sessions, err = omp.ListSessions(ctx, cfg)
			<-w.b.resumeSlots
		case <-ctx.Done():
			err = ctx.Err()
		}
		result := resumeListResult{finalAction: actionReceipt, request: request, generation: generation, epoch: epoch, user: user, cwd: cwd, action: action, exportFormat: format, args: args, argsPresetIndex: argsPresetIndex, argsFingerprint: argsFingerprint, sessions: sessions, err: err}
		select {
		case w.resumeResults <- result:
		case <-w.ctx.Done():
		}
	}()
}

func (w *worker) acceptSessionList(result resumeListResult) bool {
	if w.migrationLocked() {
		w.cancelResumeList()
		return false
	}
	if result.request != w.resumeRequest || w.resumeCancel == nil {
		return false
	}
	w.resumeCancel()
	w.resumeCancel = nil
	if result.epoch != w.b.bindingsEpoch.Load() {
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseResumeAgain))
		return false
	}
	if result.generation != w.binding.Generation {
		return false
	}
	if !w.persistedBindingGenerationMatches(result.generation) {
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseResumeAgain))
		return false
	}
	if result.err != nil {
		if !errors.Is(result.err, context.Canceled) {
			w.say(w.tr(i18n.Msg.NativeOmpSessionListingFailed, result.err.Error()))
		}
		return false
	}
	if result.action != "export" && result.action != "delete_refresh" && w.resumeBusy() {
		w.say(w.tr(i18n.Msg.ConversationBecameBusyUseResumeAgainWhenIdle))
		return false
	}
	return true
}
func pinnedSessionKey(sessionID string) string {
	return strings.ToLower(sessionID)
}

func sortPinnedSessions(sessions []omp.SessionSummary, pinned map[string]struct{}) {
	sort.SliceStable(sessions, func(i, j int) bool {
		_, leftPinned := pinned[pinnedSessionKey(sessions[i].ID)]
		_, rightPinned := pinned[pinnedSessionKey(sessions[j].ID)]
		return leftPinned && !rightPinned
	})
}

func sessionIsPinned(session omp.SessionSummary, pinned map[string]struct{}) bool {
	_, ok := pinned[pinnedSessionKey(session.ID)]
	return ok
}

func (w *worker) resumeListed(result resumeListResult) {
	defer w.beginConsumerPhase("result", "resume_listed").end()
	defer w.withFinalAction(result.finalAction)()
	if w.resumeFinalAction == result.finalAction {
		w.resumeFinalAction = nil
	}
	if !w.acceptSessionList(result) {
		return
	}
	if result.action == "export" {
		w.exportListed(result)
		return
	}
	if len(result.sessions) == 0 {
		w.say(w.tr(i18n.Msg.OmpNoSavedSessionsWorkingDirectory))
		return
	}
	pinned, err := w.b.db.PinnedSessions(w.b.bot.ID, w.key.chat, w.key.thread, result.cwd)
	if err != nil {
		w.say(w.tr(i18n.Msg.FailedReadPinnedSessions))
		return
	}
	nativeSessions := append([]omp.SessionSummary(nil), result.sessions...)
	sessions := append([]omp.SessionSummary(nil), nativeSessions...)
	sortPinnedSessions(sessions, pinned)
	w.showResumePage(confirmation{action: "resume", method: "select", workspace: result.cwd, user: result.user, generation: result.generation, epoch: result.epoch, sessions: sessions, nativeSessions: nativeSessions, pinnedSessions: pinned, ompArgs: result.args, argsPresetIndex: result.argsPresetIndex, argsFingerprint: result.argsFingerprint}, 0, 0)
}

func (w *worker) exportListed(result resumeListResult) {
	if len(result.sessions) == 0 {
		w.say(w.tr(i18n.Msg.OmpNoSavedSessionsWorkingDirectory))
		return
	}
	w.showResumePage(confirmation{action: "export", method: "select", workspace: result.cwd, exportFormat: result.exportFormat, user: result.user, generation: result.generation, epoch: result.epoch, sessions: result.sessions, ompArgs: result.args}, 0, 0)
}

// menuText normalizes whitespace and controls; a zero limit disables truncation.
func menuText(text string, limit int) string {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if limit == 0 {
		return text
	}
	units := 0
	for i, r := range text {
		n := utf16.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if units+n > limit {
			return text[:i] + "..."
		}
		units += n
	}
	return text
}

func sessionIDMatches(actual, requested string) bool {
	return strings.EqualFold(actual, requested) || strings.HasPrefix(strings.ToLower(actual), strings.ToLower(requested))
}

func (w *worker) bindingSessionSelected(sessionID string) bool {
	return sessionIDMatches(w.binding.SessionID, sessionID)
}

func (w *worker) exportCurrentBusy(sessionID string) bool {
	return w.bindingSessionSelected(sessionID) && (w.taskActive() || w.taskOrSessionBusy() || w.compacting || w.finishing || len(w.queue) != 0 || w.hasRuntimeConfirmation())
}

// sameExportFile accepts aliases to the same regular file, but not a final symlink.
func sameExportFile(source *omp.SessionSource, bound string) bool {
	if !filepath.IsAbs(bound) {
		return false
	}
	b, err := os.Lstat(bound)
	return err == nil && b.Mode().IsRegular() && os.SameFile(source.Info, b)
}

func (w *worker) beginExport(session omp.SessionSummary, format, workspace string, generation int64) {
	w.beginExportWithArgs(session.ID, format, workspace, generation, w.b.bindingsEpoch.Load(), w.b.selectedArgsSnapshot(w.key), false)
}

func (w *worker) beginExportWithArgs(sessionID, format, workspace string, generation int64, epoch uint64, args []string, fromPicker bool) {
	if w.migrationLocked() {
		w.say(w.tr(i18n.Msg.SessionMigrationUnresolvedExportUnavailableUseMigrateRecoverFirst))
		return
	}
	if format != "session" && format != "html" {
		w.say(w.tr(i18n.Msg.UsageExportHtmlSessionId))
		return
	}
	w.initResumePicker()
	if w.exportCancel != nil || w.exportingSession != "" || w.deleteCancel != nil {
		w.say(w.tr(i18n.Msg.OmpSessionOperationStillLoading))
		return
	}
	committed, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	if err != nil || committed.Generation != generation || epoch != w.b.bindingsEpoch.Load() {
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseExportAgain))
		return
	}
	currentCandidate := sessionIDMatches(committed.SessionID, sessionID)
	currentExact := strings.EqualFold(committed.SessionID, sessionID)
	// Only an explicit full bound ID selects the committed file without native resolution.
	useBoundPath := currentExact && !fromPicker
	if currentCandidate && w.exportCurrentBusy(sessionID) {
		w.say(w.tr(i18n.Msg.WaitCurrentTaskQueueFinishBeforeExporting))
		return
	}
	if !useBoundPath && omp.HasCustomSessionDir(args, w.b.cfg.OMPEnvironment) {
		if fromPicker {
			message := w.tr(i18n.Msg.CannotVerifyPickerExportInCustomSessionDir)
			if validSessionID(committed.SessionID) && filepath.IsAbs(committed.Session) {
				command := "/export "
				if format == "html" {
					command += "html "
				}
				message += "\n" + w.tr(i18n.Msg.ExportCommittedBindingOnly, command+committed.SessionID)
			}
			w.say(message)
			return
		}
		w.say(w.tr(i18n.Msg.CannotExportInactiveSessionWhenOmpUsesCustomSession))
		return
	}
	if w.b.sessionInUseByOther(w, sessionID) {
		w.say(w.tr(i18n.Msg.SessionCurrentlyActiveAnotherConversationCloseInstanceBeforeExporting))
		return
	}
	if !w.b.reserveExport(w, sessionID) {
		w.say(w.tr(i18n.Msg.SessionCurrentlyExportedTryAgainAfterExportFinishes))
		return
	}
	if !w.consumeFinalAction() {
		w.b.releaseExport(w)
		return
	}
	if currentCandidate {
		w.clearRuntimeConfirmations()
	}
	ctx, cancel := context.WithTimeout(w.ctx, 2*time.Minute)
	w.exportCancel = cancel
	w.exportRequest++
	request := w.exportRequest
	if currentCandidate {
		w.exportingSession = sessionID
	}
	bindingSession := committed.Session
	bindingSessionID := committed.SessionID
	cfg := omp.Config{Binary: w.b.cfg.OMP, CWD: workspace, Args: args, Environment: w.b.cfg.OMPEnvironment}
	spool := filepath.Join(w.b.cfg.DataDir, "attachments", "outbox")
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		var file media.File
		var err error
		export := func() {
			var source *omp.SessionSource
			if useBoundPath {
				source, err = omp.OpenSessionSource(ctx, bindingSession)
			} else {
				source, err = omp.OpenRenderedSession(ctx, cfg, sessionID, fromPicker)
			}
			if err != nil {
				return
			}
			defer source.File.Close()
			// The ACP list has no paths. A matching ID in a different file
			// does not identify the bound session or authorize exporting it.
			if !useBoundPath && currentExact && !sameExportFile(source, bindingSession) {
				err = errors.New("selected session does not identify the bound file")
				return
			}
			// Keep the verified descriptor open across the media-slot wait.
			snapshotCtx := ctx
			if format == "html" {
				var cancel context.CancelFunc
				snapshotCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
				defer cancel()
				defer func() {
					if errors.Is(snapshotCtx.Err(), context.DeadlineExceeded) {
						err = errSessionHTMLTimeout
					}
				}()
			}
			if slots := w.b.mediaSlots; slots != nil {
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				case <-snapshotCtx.Done():
					err = snapshotCtx.Err()
					return
				}
			}
			if format == "html" {
				file, err = snapshotHTML(snapshotCtx, cfg.Binary, source, spool, "omp-session-"+shortSessionID(sessionID)+".html", media.MaxDocumentBytes, cfg.Environment)
			} else {
				file, err = snapshotSession(snapshotCtx, spool, source)
			}
		}
		select {
		case w.b.resumeSlots <- struct{}{}:
			export()
			<-w.b.resumeSlots
		case <-ctx.Done():
			err = ctx.Err()
		}
		result := exportResult{request: request, generation: generation, epoch: epoch, format: exportFormatName(format), sessionID: sessionID, workspace: committed.Workspace, bindingSession: bindingSession, bindingSessionID: bindingSessionID, file: file, err: err}
		select {
		case w.exportResults <- result:
		case <-w.ctx.Done():
			w.cleanupExportResult(result)
			w.b.releaseExport(w)
		}
	}()
}

func (w *worker) cleanupExportResult(result exportResult) {
	if result.file.Path != "" {
		removeMediaSnapshot(result.file.Path, w.log)
	}
}

func (w *worker) exportFinished(result exportResult) {
	defer w.beginConsumerPhase("result", "export_finished").end()
	defer w.b.releaseExport(w)
	if result.request != w.exportRequest || result.generation != w.binding.Generation || result.epoch != w.b.bindingsEpoch.Load() || w.exportCancel == nil {
		w.cleanupExportResult(result)
		if w.exportCancel != nil {
			w.exportCancel()
			w.exportCancel = nil
			w.exportingSession = ""
		}
		return
	}
	w.exportingSession = ""
	w.exportCancel()
	w.exportCancel = nil
	if result.err != nil {
		w.cleanupExportResult(result)
		w.log.Warn("session export failed", "event", "session_export", "format", result.format, "session_id", result.sessionID, "result", "failed", "reason", sessionExportReason(result.err))
		if !errors.Is(result.err, context.Canceled) {
			w.say(sessionExportMessage(w.b.language(), result))
		}
		return
	}
	if !w.persistedExportBindingMatches(result) {
		w.cleanupExportResult(result)
		w.log.Warn("session export discarded", "event", "session_export", "format", result.format, "session_id", result.sessionID, "result", "stale_binding")
		return
	}
	if err := w.b.db.EnqueueAttachment(w.key.chat, w.key.thread, "document", result.file.Path, result.file.Name, ""); err != nil {
		w.cleanupExportResult(result)
		w.b.storeLog.Error("session export persistence failed", "event", "session_export", "format", result.format, "session_id", result.sessionID, "result", "failed", "reason", "persistence")
		w.b.fail(err)
		return
	}
	w.log.Info("session export queued", "event", "session_export", "format", result.format, "session_id", result.sessionID, "result", "done")
}

func (w *worker) resumeSessionPages(c confirmation) []selectionPage {
	options := make([]askOption, len(c.sessions))
	for i, session := range c.sessions {
		title := session.Title
		if strings.TrimSpace(title) == "" {
			title = w.tr(i18n.Msg.Untitled)
		}
		var detail strings.Builder
		if w.bindingSessionSelected(session.ID) {
			detail.WriteString("* ")
		}
		detail.WriteString(title)
		if c.action == "resume" {
			if sessionIsPinned(session, c.pinnedSessions) {
				detail.WriteString(w.tr(i18n.Msg.Pinned))
			}
			if _, inUseElsewhere := w.b.sessionDeleteStatus(w, session.ID); inUseElsewhere {
				detail.WriteString(w.tr(i18n.Msg.UseElsewhere))
			}
		}
		if updated, err := time.Parse(time.RFC3339Nano, session.UpdatedAt); err == nil {
			fmt.Fprintf(&detail, " | %s", updated.UTC().Format("2006-01-02 15:04 UTC"))
		}
		detail.WriteString(w.tr(i18n.Msg.ID, session.ID))
		fmt.Fprintf(&detail, "%s: %s", w.tr(i18n.Msg.Workspace), c.workspace)
		options[i] = askOption{Label: detail.String()}
	}
	return selectionPages(options)
}

func (w *worker) showResumePage(c confirmation, page int, messageID int64) {
	if c.finalAction == nil {
		c.finalAction = w.finalAction
	}
	if c.action != "export" {
		c.action = "resume"
	}
	if c.uiPages == nil {
		c.uiPages = w.resumeSessionPages(c)
	}
	pages := len(c.uiPages)
	if page < 0 || page >= pages {
		return
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		w.say(w.tr(i18n.Msg.CannotCreateSessionSelectionMenu))
		return
	}
	token := hex.EncodeToString(random[:])
	current := c.uiPages[page]
	c.method, c.page = "select", page
	c.expires = time.Now().Add(2 * time.Minute)
	c.options = nil
	c.pickerOptions = nil
	start, end := current.start, current.end
	var text strings.Builder
	heading := w.tr(i18n.Msg.SavedOmpSessions)
	if c.action == "export" {
		heading = w.tr(i18n.Msg.ExportOmpSession)
	}
	text.WriteString(heading + w.tr(i18n.Msg.Page, page+1, pages) + "\n\n")
	if c.action == "export" {
		text.WriteString(w.tr(i18n.Msg.FormatLine, strings.ToUpper(c.exportFormat)))
	}
	text.WriteString(askLiteral(current.text, 3*len(current.text)+16))
	keyboard := &telegram.Keyboard{}
	add := func(label string, option resumePickerOption) telegram.Button {
		index := len(c.options)
		c.options = append(c.options, label)
		c.pickerOptions = append(c.pickerOptions, option)
		return telegram.Button{Text: label, CallbackData: fmt.Sprintf("%s:%d", token, index)}
	}
	for sessionIndex := start; sessionIndex < end; sessionIndex++ {
		session := c.sessions[sessionIndex]
		selectLabel := fmt.Sprint(sessionIndex + 1)
		if c.action == "export" {
			selectLabel = fmt.Sprintf("%s %d", w.tr(i18n.Msg.Export), sessionIndex+1)
		}
		row := []telegram.Button{add(selectLabel, resumePickerOption{session: sessionIndex, action: "select"})}
		if c.action == "resume" {
			pinLabel := w.tr(i18n.Msg.Pin)
			if sessionIsPinned(session, c.pinnedSessions) {
				pinLabel = w.tr(i18n.Msg.Unpin)
			}
			row = append(row, add(fmt.Sprintf("%s %d", pinLabel, sessionIndex+1), resumePickerOption{session: sessionIndex, action: "toggle_pin"}))
			deleteButton := add(fmt.Sprintf("%s %d", w.tr(i18n.Msg.Delete), sessionIndex+1), resumePickerOption{session: sessionIndex, action: "delete"})
			deleteButton.Style = "danger"
			row = append(row, deleteButton)
		}
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, row)
	}
	var navigation []telegram.Button
	if page > 0 {
		navigation = append(navigation, add(w.tr(i18n.Msg.Previous), resumePickerOption{action: "previous"}))
	}
	if page+1 < pages {
		navigation = append(navigation, add(w.tr(i18n.Msg.Next), resumePickerOption{action: "next"}))
	}
	navigation = append(navigation, add(w.tr(i18n.Msg.Cancel), resumePickerOption{action: "cancel"}))
	keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, navigation)
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()
	var err error
	if messageID != 0 {
		err = w.b.tg.Edit(ctx, w.key.chat, messageID, text.String(), keyboard)
	} else {
		var message telegram.Message
		message, err = w.b.tg.Send(ctx, w.key.chat, w.key.thread, text.String(), telegram.SendOptions{Keyboard: keyboard})
		messageID = message.MessageID
	}
	if err != nil {
		command := "/resume"
		if c.action == "export" {
			command = "/export"
		}
		w.say(w.tr(i18n.Msg.FailedDisplaySessionSelectionMenuUseTryAgain, command))
		return
	}
	c.messageID = messageID
	w.confirms[token] = c
	if !w.consumeFinalAction() {
		return
	}
	w.holdFinalAction()
}

func (w *worker) selectResume(c confirmation, index int, messageID int64) {
	w.selectSession(c, index, messageID)
}

func (w *worker) selectSession(c confirmation, index int, messageID int64) {
	command := "/resume"
	if c.action == "export" {
		command = "/export"
	}
	if index < 0 || index >= len(c.pickerOptions) {
		w.clearKeyboard(messageID)
		return
	}
	option := c.pickerOptions[index]
	if c.epoch != w.b.bindingsEpoch.Load() {
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseAgain, command))
		return
	}
	switch option.action {
	case "previous":
		w.showResumePage(c, c.page-1, messageID)
		return
	case "next":
		w.showResumePage(c, c.page+1, messageID)
		return
	case "cancel":
		text := w.tr(i18n.Msg.CancelledWithDetail, command)
		if c.action == "export" {
			text += " " + strings.ToUpper(c.exportFormat)
		}
		w.finishMenu(messageID, text)
		return
	case "toggle_pin":
		w.togglePinnedSession(c, option.session, messageID)
		return
	case "delete":
		w.confirmSessionDelete(c, option.session, messageID)
		return
	case "select":
	default:
		w.clearKeyboard(messageID)
		return
	}
	if c.action != "export" && w.resumeBusy() {
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.ConversationBusyUseAgainAfterTaskQueueFinish, command))
		return
	}
	if !w.persistedBindingGenerationMatches(c.generation) {
		w.clearKeyboard(messageID)
		return
	}
	selected := c.sessions[option.session]
	if !sameWorkspace(selected.CWD, c.workspace) {
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.SelectedSessionNotWorkingDirectory))
		return
	}
	if !validSessionID(selected.ID) {
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.OmpReturnedUnsupportedSessionID))
		return
	}
	title := menuText(selected.Title, 40)
	if title == "" {
		title = w.tr(i18n.Msg.Untitled)
	}
	receipt := w.tr(i18n.Msg.SelectedID, title, selected.ID)
	if c.action == "export" {
		receipt += w.tr(i18n.Msg.AppendFormat, strings.ToUpper(c.exportFormat))
	}
	var launchArgs argsLaunch
	if c.action == "resume" {
		var current bool
		launchArgs, current = w.b.argsPresetSnapshotIfCurrent(w.key, c.argsPresetIndex, c.argsFingerprint)
		if !current {
			w.finishMenu(messageID, w.tr(i18n.Msg.OMPArgumentPresetChangedUseResumeAgain))
			return
		}
	}
	w.finishMenu(messageID, receipt)
	if c.action == "export" {
		w.beginExportWithArgs(selected.ID, c.exportFormat, c.workspace, c.generation, c.epoch, c.ompArgs, true)
		return
	}
	if strings.EqualFold(selected.ID, w.sessionID) {
		if w.client != nil {
			w.say(w.tr(i18n.Msg.OmpSessionAlreadyActiveConversation))
		} else {
			w.say(w.tr(i18n.Msg.OmpSessionAlreadySelectedRuntimeReleased))
		}
		return
	}
	if w.b.sessionInUse(selected.ID) {
		w.say(w.tr(i18n.Msg.SessionActiveAnotherConversationCloseInstanceFirst))
		return
	}
	w.startFencedWithArgs(true, selected.ID, c.workspace, true, c.generation, c.epoch, launchArgs)
}

func (w *worker) togglePinnedSession(c confirmation, sessionIndex int, messageID int64) {
	if sessionIndex < 0 || sessionIndex >= len(c.sessions) {
		w.clearKeyboard(messageID)
		return
	}
	selected := c.sessions[sessionIndex]
	if !sameWorkspace(selected.CWD, c.workspace) {
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.SelectedSessionNotWorkingDirectory))
		return
	}
	if !validSessionID(selected.ID) {
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.OmpReturnedUnsupportedSessionID))
		return
	}
	w.b.sessionMu.Lock()
	if c.epoch != w.b.bindingsEpoch.Load() || !w.persistedBindingGenerationMatches(c.generation) {
		w.b.sessionMu.Unlock()
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseResumeAgain))
		return
	}
	pinned := sessionIsPinned(selected, c.pinnedSessions)
	changed, err := w.b.db.SetPinnedSessionIfGeneration(w.b.bot.ID, w.key.chat, w.key.thread, c.generation, c.workspace, selected.ID, !pinned)
	w.b.sessionMu.Unlock()
	if err != nil {
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.FailedUpdatePinnedSessions))
		return
	}
	if !changed {
		w.clearKeyboard(messageID)
		w.say(w.tr(i18n.Msg.SavedBindingChangedUseResumeAgain))
		return
	}
	if c.pinnedSessions == nil {
		c.pinnedSessions = make(map[string]struct{})
	}
	if pinned {
		delete(c.pinnedSessions, pinnedSessionKey(selected.ID))
	} else {
		c.pinnedSessions[pinnedSessionKey(selected.ID)] = struct{}{}
	}
	base := c.nativeSessions
	if len(base) == 0 {
		base = c.sessions
	}
	c.sessions = append([]omp.SessionSummary(nil), base...)
	sortPinnedSessions(c.sessions, c.pinnedSessions)
	c.uiPages = nil
	w.showResumePage(c, 0, messageID)
}

func (w *worker) drainExportResults() {
	for {
		select {
		case result := <-w.exportResults:
			w.cleanupExportResult(result)
			w.b.releaseExport(w)
		default:
			return
		}
	}
}
