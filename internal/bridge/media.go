package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/media"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

var telegramSendTools = []map[string]any{{
	"name": "telegram_send", "label": "Send Telegram attachment", "loadMode": "essential",
	"description": "Queue an image or file from the current workspace for delivery to the current Telegram conversation when the user asks for it. Use kind photo for inline JPEG/PNG images, or document for original files. Only regular files inside this workspace are allowed. Success means queued, not confirmed delivery.",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{
		"path":    map[string]any{"type": "string", "description": "Path to an existing file inside the current workspace."},
		"kind":    map[string]any{"type": "string", "enum": []string{"photo", "document"}, "description": "Defaults to document; photo requires JPEG/PNG within Telegram photo limits."},
		"caption": map[string]any{"type": "string", "description": "Optional caption, at most 1024 UTF-16 code units."},
	}, "required": []string{"path"}, "additionalProperties": false},
}}

const (
	albumQuietPeriod = 500 * time.Millisecond
	albumMaxWait     = 2 * time.Second
	maxAlbumItems    = 10
)

type mediaResult struct {
	id, generation int64
	attempt        uint64
	input          media.Input
	skillCaption   string
	err            error
	logger         *slog.Logger
	album          bool
	count          int
}
type sendResult struct {
	id         string
	generation int64
	file       media.File
	err        error
	client     *omp.Client
	logger     *slog.Logger
}

func (w *worker) mediaTaskLogger(taskID int64) *slog.Logger {
	logger := w.b.mediaLog.With("chat_id", w.key.chat, "thread_id", w.key.thread, "generation", w.binding.Generation)
	if taskID != 0 {
		logger = logger.With("inbox_id", taskID)
		if taskID == w.active {
			logger = logger.With("turn", w.turn)
		}
	}
	if w.client != nil {
		logger = logger.With("client_id", w.client.ID())
	}
	return logger
}

func mediaCancellation(err error) bool {
	return errors.Is(err, context.Canceled)
}

func albumPreparationResult(err error) string {
	if err == nil {
		return "done"
	}
	if mediaCancellation(err) {
		return "cancelled"
	}
	return "failed"
}

func mediaErrorKind(err error) string {
	if telegram.ClassifyError(err).Reason == "timeout" {
		return "timeout"
	}
	return "unknown"
}
func (w *worker) initAlbums() {
	if w.albums == nil {
		w.albums = make(map[albumKey]*pendingAlbum)
	}
	if w.albumSuppressed == nil {
		w.albumSuppressed = make(map[albumKey]time.Time)
	}
	if w.albumEvents == nil {
		w.albumEvents = make(chan albumEvent, w.b.cfg.QueueCapacity+1)
	}
}

func (w *worker) initMedia() {
	if w.mediaResults == nil {
		w.mediaResults = make(chan mediaResult, w.b.cfg.QueueCapacity+1)
	}
	if w.sendResults == nil {
		w.sendResults = make(chan sendResult, 16)
	}
	if w.hostRequests == nil {
		w.hostRequests = make(map[string]context.CancelFunc)
	}
	w.initAlbums()
	if w.b.mediaSlots == nil {
		w.b.mediaSlots = make(chan struct{}, 2)
	}
}

func (w *worker) cancelPendingHostRequests() {
	for id, cancel := range w.hostRequests {
		cancel()
		delete(w.hostRequests, id)
	}
	w.hostDeferred = nil
}

func (w *worker) cancelHostRequests() {
	w.cancelPendingHostRequests()
	w.hostBatch = nil
}
func (w *worker) queueMedia(in incoming) {
	w.initMedia()
	message := *in.msg
	displayText := strings.TrimSpace(message.Caption)
	user := int64(0)
	if message.From != nil {
		user = message.From.ID
	}
	w.queue = append(w.queue, queued{id: in.id, user: user, replyTo: message.MessageID, displayText: displayText, reply: &message, preparing: true, mediaGeneration: w.binding.Generation})
	w.startMediaPreparation(in.id, []telegram.Message{message}, false)
}

func (w *worker) rejectResearchRestoreInput(id int64, key albumKey) {
	if key.group != "" {
		// Never submit a partial album if the restore bisected collection.
		if album := w.albums[key]; album != nil {
			w.cancelQueuedTask(album.ownerID)
		} else {
			w.suppressAlbum(key)
		}
	}
	w.mark(id, store.InboxCancelled)
	w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
}

func (w *worker) collectAlbum(in incoming) {
	w.initAlbums()
	message := *in.msg
	user := int64(0)
	if message.From != nil {
		user = message.From.ID
	}
	key := albumKey{group: message.MediaGroupID, user: user}
	if w.albumIsSuppressed(key) {
		w.mark(in.id, "cancelled")
		return
	}
	if w.researchRestorePending() {
		w.rejectResearchRestoreInput(in.id, key)
		return
	}
	if album, ok := w.albums[key]; ok {
		for _, existing := range album.messages {
			if existing.MessageID == message.MessageID {
				w.mark(in.id, "done")
				return
			}
		}
		if len(album.messages) >= maxAlbumItems {
			w.rejectAlbum(album)
			w.mark(in.id, "cancelled")
			return
		}
		if !w.mark(in.id, "done") {
			return
		}
		album.messages = append(album.messages, message)
		caption := albumCaption(album.messages)
		if strings.TrimSpace(caption) != "" {
			album.caption = caption
			for i := range w.queue {
				if w.queue[i].id == album.ownerID && w.queue[i].album {
					w.queue[i].displayText = caption
					break
				}
			}
		}
		w.log.Info("album member collected", "event", "album_collect", "inbox_id", album.ownerID, "count", len(album.messages))
		w.scheduleAlbum(album)
		return
	}
	if _, err := w.ensureRuntime(); err != nil {
		if w.ctx.Err() != nil {
			return
		}
		w.suppressAlbum(key)
		w.say(w.errorText(err))
		w.mark(in.id, "done")
		return
	}
	if w.plan.reset {
		w.suppressAlbum(key)
		w.rejectPlanInput(in.id)
		return
	}
	if w.pendingInputFull() {
		w.suppressAlbum(key)
		w.say(w.tr(i18n.Msg.Queue.AlbumFull))
		if w.mark(in.id, "cancelled") {
			w.log.Warn("task queue rejected", "event", "queue_rejected", "inbox_id", in.id, "reason", "worker_queue_full")
		}
		return
	}
	displayText := strings.TrimSpace(message.Caption)
	album := &pendingAlbum{
		key:       key,
		ownerID:   in.id,
		startedAt: time.Now(),
		messages:  []telegram.Message{message},
		caption:   message.Caption,
	}
	w.albums[key] = album
	w.queue = append(w.queue, queued{id: in.id, user: user, replyTo: message.MessageID, displayText: displayText, albumKey: key, album: true, preparing: true, mediaGeneration: w.binding.Generation})
	w.log.Info("album member collected", "event", "album_collect", "inbox_id", in.id, "count", 1)
	w.scheduleAlbum(album)
}

func (w *worker) suppressAlbum(key albumKey) {
	w.initAlbums()
	now := time.Now()
	w.expireAlbums(now)
	w.albumSuppressed[key] = now.Add(albumMaxWait + time.Second)
}

func (w *worker) expireAlbums(now time.Time) {
	for key, until := range w.albumSuppressed {
		if !now.Before(until) {
			delete(w.albumSuppressed, key)
		}
	}
}

func (w *worker) albumIsSuppressed(key albumKey) bool {
	if album := w.albums[key]; album != nil && album.timer == nil {
		return true // Already sealed, waiting for restore before downloading.
	}
	until, ok := w.albumSuppressed[key]
	if !ok {
		return false
	}
	if !time.Now().Before(until) {
		delete(w.albumSuppressed, key)
		return false
	}
	return true
}

func (w *worker) rejectAlbum(album *pendingAlbum) {
	if album.timer != nil {
		album.timer.Stop()
		album.timer = nil
	}
	delete(w.albums, album.key)
	w.suppressAlbum(album.key)
	for i, q := range w.queue {
		if q.id != album.ownerID || !q.album {
			continue
		}
		if q.cancel != nil {
			q.cancel()
		}
		w.b.discardIncoming(q.directory, w.mediaTaskLogger(q.id))
		w.queue = append(w.queue[:i], w.queue[i+1:]...)
		break
	}
	w.mark(album.ownerID, "failed")
	w.say(w.tr(i18n.Msg.AlbumContainsTooManyItems))
	w.log.Warn("album rejected", "event", "album_rejected", "inbox_id", album.ownerID, "count", len(album.messages)+1, "reason", "too_many_items")
}

func (w *worker) scheduleAlbum(album *pendingAlbum) {
	if album.timer != nil {
		album.timer.Stop()
	}
	w.albumVersion++
	album.version = w.albumVersion
	version := album.version
	key := album.key
	ready := w.albumEvents
	ctx := w.ctx
	deadline := time.Now().Add(albumQuietPeriod)
	if maxDeadline := album.startedAt.Add(albumMaxWait); maxDeadline.Before(deadline) {
		deadline = maxDeadline
	}
	delay := time.Until(deadline)
	if delay < 0 {
		delay = 0
	}
	album.timer = time.AfterFunc(delay, func() {
		select {
		case ready <- albumEvent{key: key, version: version}:
		case <-ctx.Done():
		}
	})
}

func albumCaption(messages []telegram.Message) string {
	selected := -1
	for i := range messages {
		if strings.TrimSpace(messages[i].Caption) == "" {
			continue
		}
		if selected < 0 || messages[i].MessageID < messages[selected].MessageID {
			selected = i
		}
	}
	if selected < 0 {
		return ""
	}
	return messages[selected].Caption
}

func albumReply(messages []telegram.Message) *telegram.Message {
	for i := range messages {
		if formatReplyContext(extractReplyContext(&messages[i])) != "" {
			return &messages[i]
		}
	}
	return nil
}

func (w *worker) resumeSealedAlbums() {
	for key, album := range w.albums {
		if album.timer == nil {
			w.sealAlbum(albumEvent{key: key, version: album.version})
		}
	}
}

func (w *worker) sealAlbum(result albumEvent) {
	defer w.beginConsumerPhase("result", "seal_album").end()
	album, ok := w.albums[result.key]
	if !ok || album.version != result.version {
		return
	}
	if album.timer != nil {
		album.timer.Stop()
		album.timer = nil
	}
	// The owner was admitted before off. Keep its FIFO slot and original
	// collection deadline; a restored Plan reset cancels it via clearQueue.
	if w.researchRestorePending() {
		return
	}
	delete(w.albums, result.key)
	w.suppressAlbum(result.key)
	messages := append([]telegram.Message(nil), album.messages...)
	sort.SliceStable(messages, func(i, j int) bool {
		return messages[i].MessageID < messages[j].MessageID
	})
	if len(messages) == 0 {
		w.suppressAlbum(result.key)
		w.mark(album.ownerID, "cancelled")
		return
	}
	caption := albumCaption(messages)
	reply := albumReply(messages)
	index := -1
	for i, queued := range w.queue {
		if queued.id == album.ownerID && queued.album && queued.preparing {
			index = i
			break
		}
	}
	if index < 0 {
		w.suppressAlbum(result.key)
		w.mark(album.ownerID, "cancelled")
		return
	}
	album.messages = messages
	album.caption = caption
	album.reply = reply
	q := &w.queue[index]
	q.replyTo = messages[0].MessageID
	q.reply = reply
	q.displayText = strings.TrimSpace(caption)
	w.startMediaPreparation(album.ownerID, messages, true)
}

func (w *worker) cancelAlbum(ownerID int64) {
	for key, album := range w.albums {
		if album.ownerID != ownerID {
			continue
		}
		if album.timer != nil {
			album.timer.Stop()
		}
		delete(w.albums, key)
		return
	}
}

func (w *worker) clearAlbums() {
	for key, album := range w.albums {
		w.suppressAlbum(key)
		if album.timer != nil {
			album.timer.Stop()
		}
		delete(w.albums, key)
	}
}

// Only the first nonempty caption in message order can invoke a skill. Remove
// it from the download copy so the arguments appear once, before the envelope.
func takeSkillCaption(messages []telegram.Message, botUsername string) string {
	caption := strings.TrimSpace(albumCaption(messages))
	alias, _ := aliasInvocation(caption, botUsername)
	if !isSkillAlias(alias) {
		return ""
	}
	// Do not promote a later album member's caption in its place.
	for i := range messages {
		messages[i].Caption = ""
	}
	return caption
}

func (w *worker) startMediaPreparation(id int64, messages []telegram.Message, album bool) {
	w.initMedia()
	ctx, cancel := context.WithCancel(w.ctx)
	w.mediaPreparationSeq++
	attempt := w.mediaPreparationSeq
	generation := w.binding.Generation
	for i := range w.queue {
		if w.queue[i].id == id {
			w.queue[i].cancel = cancel
			w.queue[i].mediaAttempt = attempt
			generation = w.queue[i].mediaGeneration
			break
		}
	}
	members := append([]telegram.Message(nil), messages...)
	skillCaption := takeSkillCaption(members, w.b.bot.Username)
	dataDir := w.b.cfg.DataDir
	owner := media.IncomingOwner{SessionID: w.sessionID, Workspace: w.binding.Workspace}
	mediaLogger := w.mediaTaskLogger(id)
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		var prepared media.Input
		var err error
		select {
		case w.b.mediaSlots <- struct{}{}:
			if album {
				prepared, err = media.PrepareAlbum(ctx, w.b.tg, dataDir, members)
			} else {
				prepared, err = media.Prepare(ctx, w.b.tg, dataDir, members[0])
			}
			<-w.b.mediaSlots
		case <-ctx.Done():
			err = ctx.Err()
		}
		if err == nil && prepared.Directory != "" {
			if ownerErr := media.WriteIncomingOwner(dataDir, prepared.Directory, owner); ownerErr != nil {
				w.b.discardIncoming(prepared.Directory, mediaLogger)
				prepared = media.Input{}
				err = media.ErrCannotSaveIncomingAttachmentSessionOwner
			}
		}
		result := mediaResult{id: id, generation: generation, attempt: attempt, input: prepared, skillCaption: skillCaption, err: err, logger: mediaLogger, album: album, count: len(members)}
		select {
		case w.mediaResults <- result:
		case <-w.ctx.Done():
			w.b.discardIncoming(prepared.Directory, mediaLogger)
		}
	}()
}

type incomingSessionActivity struct {
	updatedAt map[string]string
	available bool
}

func (b *Bridge) cleanupIncomingAttachments(ctx context.Context, cutoff time.Time) (int, error) {
	pendingStarts, err := b.db.PendingStarts(b.bot.ID)
	if err != nil {
		if ctx.Err() == nil {
			b.storeLog.Warn("incoming retention state read failed", "event", "cleanup_failed", "error_kind", "persistence")
		}
		return 0, nil
	}
	pendingSessions := make([]string, 0, len(pendingStarts))
	for _, intent := range pendingStarts {
		if intent.Kind == "resume" && intent.Session != "" {
			pendingSessions = append(pendingSessions, intent.Session)
		}
	}

	byWorkspace := make(map[string]incomingSessionActivity)
	presets := b.argsPresetsSnapshot()
	loggedListFailure := false
	canRemove := func(owner media.IncomingOwner) bool {
		if b.sessionInUse(owner.SessionID) {
			return false
		}
		for _, sessionID := range pendingSessions {
			if sessionIDsMatch(owner.SessionID, sessionID) {
				return false
			}
		}
		activity, listed := byWorkspace[owner.Workspace]
		if !listed {
			activity = incomingSessionActivity{available: true, updatedAt: make(map[string]string)}
			listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			for _, args := range presets {
				var sessions []omp.SessionSummary
				var listErr error
				if b.resumeSlots == nil {
					sessions, listErr = omp.ListSessions(listCtx, omp.Config{Binary: b.cfg.OMP, CWD: owner.Workspace, Args: args, Environment: b.cfg.OMPEnvironment})
				} else {
					select {
					case b.resumeSlots <- struct{}{}:
						sessions, listErr = omp.ListSessions(listCtx, omp.Config{Binary: b.cfg.OMP, CWD: owner.Workspace, Args: args, Environment: b.cfg.OMPEnvironment})
						<-b.resumeSlots
					case <-listCtx.Done():
						listErr = listCtx.Err()
					}
				}
				if listErr != nil {
					activity.available = false
					if ctx.Err() == nil && !loggedListFailure {
						b.mediaLog.Warn("incoming attachment cleanup deferred", "event", "cleanup_failed", "error_kind", "session_list")
						loggedListFailure = true
					}
					break
				}
				for _, session := range sessions {
					key := strings.ToLower(session.ID)
					previous, exists := activity.updatedAt[key]
					if !exists {
						activity.updatedAt[key] = session.UpdatedAt
						continue
					}
					previousAt, previousErr := time.Parse(time.RFC3339Nano, previous)
					currentAt, currentErr := time.Parse(time.RFC3339Nano, session.UpdatedAt)
					if previousErr != nil || currentErr != nil {
						activity.updatedAt[key] = ""
					} else if currentAt.After(previousAt) {
						activity.updatedAt[key] = session.UpdatedAt
					}
				}
			}
			cancel()
			byWorkspace[owner.Workspace] = activity
		}
		if !activity.available {
			return false
		}
		updatedAt, exists := activity.updatedAt[strings.ToLower(owner.SessionID)]
		if !exists {
			return true
		}
		lastActivity, err := time.Parse(time.RFC3339Nano, updatedAt)
		return err == nil && !lastActivity.IsZero() && lastActivity.Before(cutoff)
	}
	removeEligible := func(owner media.IncomingOwner, remove func() error) (bool, error) {
		if !canRemove(owner) {
			return false, nil
		}
		b.sessionMu.Lock()
		defer b.sessionMu.Unlock()
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if b.sessionMatchesLocked(nil, owner.SessionID) || b.exportMatchesLocked(nil, owner.SessionID) || b.deleteMatchesLocked(owner.SessionID) {
			return false, nil
		}
		currentStarts, err := b.db.PendingStarts(b.bot.ID)
		if err != nil {
			b.storeLog.Warn("incoming retention state read failed", "event", "cleanup_failed", "error_kind", "persistence")
			return false, nil
		}
		for _, intent := range currentStarts {
			if intent.Kind == "resume" && intent.Session != "" && sessionIDsMatch(owner.SessionID, intent.Session) {
				return false, nil
			}
		}
		if err := remove(); err != nil {
			return false, err
		}
		return true, nil
	}
	return media.CleanupIncoming(ctx, b.cfg.DataDir, cutoff, b.incomingInUseSnapshot(), removeEligible)
}

func (b *Bridge) retainIncoming(directory string) {
	if directory == "" {
		return
	}
	b.incomingMu.Lock()
	if b.incomingInUse == nil {
		b.incomingInUse = make(map[string]struct{})
	}
	b.incomingInUse[directory] = struct{}{}
	b.incomingMu.Unlock()
}

func (b *Bridge) incomingInUseSnapshot() map[string]struct{} {
	b.incomingMu.Lock()
	defer b.incomingMu.Unlock()
	paths := make(map[string]struct{}, len(b.incomingInUse))
	for path := range b.incomingInUse {
		paths[path] = struct{}{}
	}
	return paths
}

func (b *Bridge) discardIncoming(directory string, logger *slog.Logger) {
	if directory == "" {
		return
	}
	b.incomingMu.Lock()
	delete(b.incomingInUse, directory)
	b.incomingMu.Unlock()
	if err := media.RemoveIncoming(b.cfg.DataDir, directory); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("attachment cleanup failed", "event", "cleanup_failed", "error_kind", "filesystem")
	}
}

func (b *Bridge) finishIncoming(directory string, logger *slog.Logger) {
	if directory == "" {
		return
	}
	err := media.TouchIncoming(b.cfg.DataDir, directory, time.Now())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("attachment retention timestamp update failed", "event", "cleanup_failed", "error_kind", "filesystem")
		return
	}
	b.incomingMu.Lock()
	delete(b.incomingInUse, directory)
	b.incomingMu.Unlock()
}

func (w *worker) finishActiveIncoming() {
	if w.activeAttachmentDir == "" {
		return
	}
	directory := w.activeAttachmentDir
	w.activeAttachmentDir = ""
	w.b.finishIncoming(directory, w.mediaTaskLogger(w.active))
}

func removeMediaSnapshot(path string, logger *slog.Logger) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("attachment cleanup failed", "event", "cleanup_failed", "error_kind", "filesystem")
	}
}

func mediaPreparationError(language i18n.Language, err error) string {
	switch {
	case errors.Is(err, media.ErrAlbumNoAttachments):
		return i18n.Text(language, i18n.Msg.AlbumNoAttachments)
	case errors.Is(err, media.ErrUnsupportedAlbumMember):
		return i18n.Text(language, i18n.Msg.UnsupportedAlbumMember)
	case errors.Is(err, media.ErrCannotOpenIncomingAttachmentDirectory):
		return i18n.Text(language, i18n.Msg.CannotOpenIncomingAttachmentDirectory)
	case errors.Is(err, media.ErrCannotCreateAttachmentDirectory):
		return i18n.Text(language, i18n.Msg.CannotCreateAttachmentDirectory)
	case errors.Is(err, media.ErrCannotOpenAttachmentDirectory):
		return i18n.Text(language, i18n.Msg.CannotOpenAttachmentDirectory)
	case errors.Is(err, media.ErrCannotMarkAttachmentDirectory):
		return i18n.Text(language, i18n.Msg.CannotMarkAttachmentDirectory)
	case errors.Is(err, media.ErrCannotPersistAttachmentPreparationMarker):
		return i18n.Text(language, i18n.Msg.CannotPersistAttachmentPreparationMarker)
	case errors.Is(err, telegram.ErrDownloadTooLarge):
		return i18n.Text(language, i18n.Msg.AttachmentTooLarge)
	case errors.Is(err, media.ErrAttachmentMissingFileIDExceedsMBDownloadLimit):
		return i18n.Text(language, i18n.Msg.AttachmentMissingFileIDExceedsMBDownloadLimit)
	case errors.Is(err, media.ErrCannotReadDownloadedAttachment):
		return i18n.Text(language, i18n.Msg.CannotReadDownloadedAttachment)
	case errors.Is(err, media.ErrCannotSaveIncomingAttachmentSessionOwner):
		return i18n.Text(language, i18n.Msg.CannotSaveIncomingAttachmentSessionOwner)
	default:
		return err.Error()
	}
}

func (w *worker) preparedMedia(result mediaResult) {
	defer w.beginConsumerPhase("result", "prepared_media").end()
	// Find the placeholder before fencing stale results so generation changes can clean the queue.
	index := -1
	for i, q := range w.queue {
		if q.id == result.id && q.mediaGeneration == result.generation && q.mediaAttempt == result.attempt {
			index = i
			break
		}
	}
	if index < 0 {
		if result.album {
			result.logger.Info("album preparation finished", "event", "album_prepare", "inbox_id", result.id, "count", result.count, "result", albumPreparationResult(result.err))
		}
		w.b.discardIncoming(result.input.Directory, result.logger)
		return
	}
	if result.generation != w.binding.Generation {
		if result.album {
			result.logger.Info("album preparation finished", "event", "album_prepare", "inbox_id", result.id, "count", result.count, "result", "stale_generation")
		}
		queuedDirectory := w.queue[index].directory
		w.cancelQueuedTask(result.id)
		if result.input.Directory != queuedDirectory {
			w.b.discardIncoming(result.input.Directory, result.logger)
		}
		return
	}

	if !w.queue[index].preparing {
		if result.album {
			result.logger.Info("album preparation finished", "event", "album_prepare", "inbox_id", result.id, "count", result.count, "result", albumPreparationResult(result.err))
		}
		w.b.discardIncoming(result.input.Directory, result.logger)
		return
	}

	if result.err != nil {
		q := w.queue[index]
		if q.album {
			w.suppressAlbum(q.albumKey)
		}
		if result.album {
			result.logger.Info("album preparation finished", "event", "album_prepare", "inbox_id", result.id, "count", result.count, "result", albumPreparationResult(result.err))
		}
		w.b.discardIncoming(result.input.Directory, result.logger)
		w.queue = append(w.queue[:index], w.queue[index+1:]...)
		w.mark(result.id, "failed")
		if !mediaCancellation(result.err) {
			result.logger.Warn("attachment preparation failed", "event", "prepare_failed", "error_kind", mediaErrorKind(result.err))
			detail := mediaPreparationError(w.b.language(), result.err)
			message := w.tr(i18n.Msg.AttachmentCouldNotPrepared, detail)
			if q.album {
				message = w.tr(i18n.Msg.AlbumCouldNotPrepared, detail)
			}
			w.say(message)
		}
		return
	}
	q := &w.queue[index]
	w.b.retainIncoming(result.input.Directory)
	q.preparing = false
	q.text = preparePromptText(q.reply, result.input.Text)
	if result.skillCaption != "" {
		q.text = result.skillCaption + "\n\n" + q.text
	}
	q.reply = nil
	q.images = result.input.Images
	q.directory = result.input.Directory
	q.cancel = nil
	if result.album {
		result.logger.Info("album preparation finished", "event", "album_prepare", "inbox_id", result.id, "count", result.count, "result", "done")
	}
}

func (w *worker) hostResult(client *omp.Client, id, text string, failed bool) error {
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	defer cancel()
	return client.Send(ctx, map[string]any{"type": "host_tool_result", "id": id, "isError": failed, "result": map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}})
}

func (w *worker) sendHostResult(client *omp.Client, id, text string, failed bool) {
	if err := w.hostResult(client, id, text, failed); err != nil {
		w.hostResultFailed(client, err)
	}
}

func (w *worker) hostResultFailed(client *omp.Client, err error) {
	if client != w.client {
		return
	}
	attrs := []slog.Attr{
		slog.String("event", "host_tool_result_failed"),
		slog.String("error_kind", omp.ClassifyError(err)),
		slog.Uint64("client_id", client.ID()),
		slog.Int64("generation", w.binding.Generation),
	}
	if w.taskActive() {
		attrs = append(attrs, slog.Int64("inbox_id", w.active))
	}
	w.log.LogAttrs(context.Background(), slog.LevelWarn, "host tool result delivery failed", attrs...)
	w.cancelHostRequests()
	if w.steerFence.active {
		w.clearFailedHostOperation()
		w.retireTaskRuntime(w.tr(i18n.Msg.HostToolResultCouldNotDeliveredOmpTaskOutcome))
		return
	}
	if w.taskActive() {
		w.finishUncertain(w.tr(i18n.Msg.HostResultDeliveryFailedRuntimeClosedTaskUncertain))
	} else {
		w.say(w.tr(i18n.Msg.HostResultDeliveryFailedRuntimeClosed))
	}
	w.clearFailedHostOperation()
	w.releaseRuntimeWithReason(true, "failure")
}

// The assistant message defines order; execution start order does not.
type hostToolBatch struct {
	calls   []hostBatchCall
	index   map[string]int
	invalid bool
}

type hostBatchCall struct {
	name  string
	state uint8 // 0 pending, 1 succeeded, 2 failed or malformed
}

func (w *worker) recordHostBatch(m message) {
	if m.Role != "assistant" {
		return
	}
	if len(w.hostDeferred) != 0 && w.hostBatch != nil {
		w.hostBatch.invalid = true
		w.finishBatchTool(rpcEvent{}, nil)
	}
	var blocks []struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	batch := &hostToolBatch{index: make(map[string]int)}
	if json.Unmarshal(m.Content, &blocks) != nil {
		if m.StopReason == "toolUse" {
			batch.invalid = true
			w.hostBatch = batch
		}
		return
	}
	for _, block := range blocks {
		if block.Type != "toolCall" {
			continue
		}
		if block.ID == "" || block.Name == "" {
			batch.invalid = true
			continue
		}
		if _, exists := batch.index[block.ID]; exists {
			batch.invalid = true
			continue
		}
		batch.index[block.ID] = len(batch.calls)
		batch.calls = append(batch.calls, hostBatchCall{name: block.Name})
	}
	if len(batch.calls) != 0 || batch.invalid || m.StopReason == "toolUse" {
		if len(batch.calls) == 0 {
			batch.invalid = true
		}
		w.hostBatch = batch
	}
}

func (w *worker) batchHostReady(e rpcEvent) (ready, failed bool) {
	batch := w.hostBatch
	if batch == nil {
		return true, false
	}
	index, ok := batch.index[e.ToolCallID]
	if batch.invalid || !ok || e.ToolCallID == "" || batch.calls[index].name != e.ToolName || batch.calls[index].state != 0 {
		return false, true
	}
	pending := false
	for _, call := range batch.calls[:index] {
		if call.state == 2 {
			return false, true
		}
		if call.state == 0 {
			pending = true
		}
	}
	return !pending, false
}

func (w *worker) finishBatchTool(e rpcEvent, raw []byte) {
	batch := w.hostBatch
	if batch == nil {
		return
	}
	index, ok := batch.index[e.ToolCallID]
	if !ok {
		batch.invalid = true
	} else {
		var fields struct {
			IsError *bool `json:"isError"`
		}
		if json.Unmarshal(raw, &fields) != nil || fields.IsError == nil || e.ToolName != batch.calls[index].name || *fields.IsError || batch.calls[index].state != 0 {
			batch.calls[index].state = 2
		} else {
			batch.calls[index].state = 1
		}
	}
	for id, pending := range w.hostDeferred {
		ready, failed := w.batchHostReady(pending)
		if !ready && !failed {
			continue
		}
		delete(w.hostDeferred, id)
		if cancel, ok := w.hostRequests[id]; ok {
			cancel()
			delete(w.hostRequests, id)
			if failed {
				w.sendHostResult(w.client, id, "An earlier tool in this assistant message failed or was cancelled.", true)
			} else {
				w.hostSend(pending)
			}
		}
	}
}

func (w *worker) hostSend(event rpcEvent) {
	client, connected := w.runtimeClient()
	if !connected {
		return
	}
	if event.ToolName != "telegram_send" {
		w.sendHostResult(client, event.ID, "Unsupported host tool.", true)
		return
	}
	if !w.taskRunning() {
		w.sendHostResult(client, event.ID, "Attachments can only be sent during an active Telegram request.", true)
		return
	}
	if w.controlOp == controlAbort {
		w.sendHostResult(client, event.ID, "The current request is being cancelled.", true)
		return
	}
	w.initMedia()
	if _, exists := w.hostRequests[event.ID]; exists {
		return
	}
	if len(w.hostRequests) >= 16 {
		w.sendHostResult(client, event.ID, "Too many pending attachment requests.", true)
		return
	}
	ready, failed := w.batchHostReady(event)
	if failed {
		w.sendHostResult(client, event.ID, "An earlier tool in this assistant message failed or was cancelled.", true)
		return
	}
	if !ready {
		_, cancel := context.WithCancel(w.ctx)
		w.hostRequests[event.ID] = cancel
		if w.hostDeferred == nil {
			w.hostDeferred = make(map[string]rpcEvent)
		}
		w.hostDeferred[event.ID] = event
		return
	}
	var request struct {
		Path    string
		Kind    string
		Caption string
	}
	decoder := json.NewDecoder(strings.NewReader(string(event.Arguments)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || request.Path == "" {
		w.sendHostResult(client, event.ID, "Invalid attachment request.", true)
		return
	}
	if request.Kind == "" {
		request.Kind = "document"
	}
	if request.Kind != "document" && request.Kind != "photo" {
		w.sendHostResult(client, event.ID, "Attachment kind must be photo or document.", true)
		return
	}
	ctx, cancel := context.WithCancel(w.ctx)
	w.hostRequests[event.ID] = cancel
	workspace, generation := w.binding.Workspace, w.binding.Generation
	spool := filepath.Join(w.b.cfg.DataDir, "attachments", "outbox")
	mediaLogger := w.mediaTaskLogger(w.active)
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		var file media.File
		var err error
		select {
		case w.b.mediaSlots <- struct{}{}:
			file, err = media.Snapshot(ctx, workspace, spool, request.Path, request.Kind, request.Caption)
			<-w.b.mediaSlots
		case <-ctx.Done():
			err = ctx.Err()
		}
		result := sendResult{id: event.ID, generation: generation, client: client, file: file, err: err, logger: mediaLogger}
		select {
		case w.sendResults <- result:
		case <-w.ctx.Done():
			removeMediaSnapshot(file.Path, mediaLogger)
		}
	}()
}

func (w *worker) preparedSend(result sendResult) {
	defer w.beginConsumerPhase("result", "prepared_send").end()
	cancel, pending := w.hostRequests[result.id]
	if !pending || w.client != result.client || result.generation != w.binding.Generation {
		removeMediaSnapshot(result.file.Path, result.logger)
		return
	}
	cancel()
	delete(w.hostRequests, result.id)
	if result.err != nil {
		if !mediaCancellation(result.err) {
			result.logger.Warn("attachment snapshot failed", "event", "snapshot_failed", "error_kind", mediaErrorKind(result.err))
		}
		w.sendHostResult(result.client, result.id, result.err.Error(), true)
		return
	}
	file := result.file
	if err := w.b.db.EnqueueAttachment(w.key.chat, w.key.thread, file.Kind, file.Path, file.Name, file.Caption); err != nil {
		result.logger.Error("attachment persistence failed", "event", "attachment_persist_failed", "error_kind", "persistence")
		removeMediaSnapshot(file.Path, result.logger)
		w.sendHostResult(result.client, result.id, "Cannot persist attachment delivery.", true)
		w.b.fail(err)
		return
	}
	w.sendHostResult(result.client, result.id, "Attachment queued for this Telegram conversation. Delivery is not yet confirmed.", false)
}

func (w *worker) drainMediaResults() {
	for {
		select {
		case result := <-w.mediaResults:
			w.b.discardIncoming(result.input.Directory, result.logger)
		default:
			goto outgoing
		}
	}
outgoing:
	for {
		select {
		case result := <-w.sendResults:
			removeMediaSnapshot(result.file.Path, result.logger)
		default:
			return
		}
	}
}
