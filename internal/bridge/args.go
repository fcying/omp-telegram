package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/store"
)

func cloneArgv(args []string) []string {
	return append([]string(nil), args...)
}

func cloneArgPresets(presets [][]string) [][]string {
	if len(presets) == 0 {
		return [][]string{{}}
	}
	out := make([][]string, len(presets))
	for i := range presets {
		out[i] = cloneArgv(presets[i])
	}
	return out
}

func validArgsLabels(labels []string, presetCount int) bool {
	if len(labels) != presetCount || presetCount == 0 {
		return false
	}
	for _, label := range labels {
		if strings.TrimSpace(label) == "" {
			return false
		}
	}
	return true
}

// initializeArgsSelection snapshots configured presets and reconciles durable
// selections before workers can be restored.
func (b *Bridge) initializeArgsSelection() error {
	b.argsMu.Lock()
	defer b.argsMu.Unlock()
	b.argsPresets = cloneArgPresets(b.cfg.OMPArgs)
	b.argsFingerprint = b.cfg.OMPArgsFingerprint
	index, selections, err := b.db.LoadArgsSelections(b.bot.ID, b.argsFingerprint, len(b.argsPresets), b.cfg.OMPArgsPerTopic)
	if err != nil {
		return err
	}
	b.argsIndex = index
	if b.cfg.OMPArgsPerTopic {
		b.topicArgsIndices = make(map[target]int, len(selections))
		for _, selection := range selections {
			b.topicArgsIndices[target{chat: selection.Chat, thread: selection.Thread}] = selection.Index
		}
	}
	if !validArgsLabels(b.cfg.OMPArgsLabels, len(b.argsPresets)) && b.log != nil {
		b.log.Warn("OMP argument labels are unset, empty, or mismatched; using preset numbers", "event", "omp_args_labels_fallback", "preset_count", len(b.argsPresets), "label_count", len(b.cfg.OMPArgsLabels))
	}
	return nil
}

func (b *Bridge) ensureArgsPresetsLocked() {
	if len(b.argsPresets) == 0 {
		b.argsPresets = cloneArgPresets(b.cfg.OMPArgs)
		b.argsFingerprint = b.cfg.OMPArgsFingerprint
		b.argsIndex = 1
	}
}

func (b *Bridge) argsIndexLocked(key target) int {
	index := b.argsIndex
	if b.cfg.OMPArgsPerTopic && b.topicArgsIndices[key] != 0 {
		index = b.topicArgsIndices[key]
	}
	if index < 1 || index > len(b.argsPresets) {
		return 1
	}
	return index
}

func (b *Bridge) selectedArgsSnapshot(key target) []string {
	_, _, args := b.selectedArgsPresetSnapshot(key)
	return args
}

func (b *Bridge) selectedArgsPresetSnapshot(key target) (int, string, []string) {
	b.argsMu.Lock()
	defer b.argsMu.Unlock()
	b.ensureArgsPresetsLocked()
	index := b.argsIndexLocked(key)
	return index, b.argsFingerprint, cloneArgv(b.argsPresets[index-1])
}

type argsLaunch struct {
	index int
	argv  []string
}

func (b *Bridge) argsPresetSnapshotIfCurrent(key target, index int, fingerprint string) (argsLaunch, bool) {
	b.argsMu.Lock()
	defer b.argsMu.Unlock()
	b.ensureArgsPresetsLocked()
	if b.argsIndexLocked(key) != index || b.argsFingerprint != fingerprint {
		return argsLaunch{}, false
	}
	return argsLaunch{index: index, argv: cloneArgv(b.argsPresets[index-1])}, true
}

func (b *Bridge) argsPresetsSnapshot() [][]string {
	b.argsMu.Lock()
	defer b.argsMu.Unlock()
	b.ensureArgsPresetsLocked()
	return cloneArgPresets(b.argsPresets)
}

func (b *Bridge) argsMenuSnapshot(key target) (int, int, []string) {
	b.argsMu.Lock()
	defer b.argsMu.Unlock()
	b.ensureArgsPresetsLocked()
	var labels []string
	if validArgsLabels(b.cfg.OMPArgsLabels, len(b.argsPresets)) {
		labels = cloneArgv(b.cfg.OMPArgsLabels)
	}
	return b.argsIndexLocked(key), len(b.argsPresets), labels
}

func (w *worker) statusArgsPreset() string {
	index, _, labels := w.b.argsMenuSnapshot(w.key)
	value := strconv.Itoa(index)
	if len(labels) > 0 {
		value += " (" + menuText(labels[index-1], 120) + ")"
	}
	return w.tr(i18n.Msg.StatusArgsPreset, value)
}

func (b *Bridge) argsPresetSelection(key target) (int, int) {
	b.argsMu.Lock()
	defer b.argsMu.Unlock()
	b.ensureArgsPresetsLocked()
	return b.argsIndexLocked(key), len(b.argsPresets)
}

func (b *Bridge) selectArgsPreset(key target, index int) error {
	b.argsMu.Lock()
	defer b.argsMu.Unlock()
	b.ensureArgsPresetsLocked()
	if index < 1 || index > len(b.argsPresets) {
		return fmt.Errorf("OMP argument preset index must be between 1 and %d", len(b.argsPresets))
	}
	if b.db == nil {
		return errors.New("OMP argument preset persistence is unavailable")
	}
	if b.cfg.OMPArgsPerTopic {
		if err := b.db.SetTopicAndGlobalArgsSelection(b.bot.ID, key.chat, key.thread, index, b.argsFingerprint); err != nil {
			return err
		}
		b.topicArgsIndices[key] = index
	} else if err := b.db.SetOMPArgsSelection(index, b.argsFingerprint, len(b.argsPresets)); err != nil {
		return err
	}
	b.argsIndex = index
	return nil
}

func (b *Bridge) commitStartWithArgs(key target, binding store.Binding, index int, old store.Binding) error {
	// The requested ID may be a prefix, but carrying Plan requires the full
	// saved identity and file, not a fork or a copy from another preset.
	check, err := b.db.CheckStartPlan(binding, func(previous store.Binding) bool {
		return previous.Generation == old.Generation && previous.Session == old.Session && previous.SessionID == old.SessionID &&
			validSessionID(old.SessionID) && validSessionID(binding.SessionID) &&
			sessionFileHeaderMatches(binding.Session, binding.SessionID) && sessionFileContinuesFrom(binding.Session, old.Session, old.SessionID)
	})
	if err != nil {
		return err
	}
	b.sessionMu.Lock()
	defer b.sessionMu.Unlock()
	if !b.cfg.OMPArgsPerTopic {
		return b.db.CommitCheckedStart(check, 0, "")
	}
	b.argsMu.Lock()
	defer b.argsMu.Unlock()
	if b.topicArgsIndices[key] != 0 {
		return b.db.CommitCheckedStart(check, 0, "")
	}
	if err := b.db.CommitCheckedStart(check, index, b.argsFingerprint); err != nil {
		return err
	}
	b.topicArgsIndices[key] = index
	return nil
}

func (w *worker) argsPresetSelectionMessage(index int) string {
	_, count, labels := w.b.argsMenuSnapshot(w.key)
	if index > 0 && index <= count && len(labels) > 0 {
		return w.tr(i18n.Msg.NamedArgumentPresetSelected, index, menuText(labels[index-1], 120))
	}
	return w.tr(i18n.Msg.ArgumentPresetSelected, index)
}

type argsApplyRequest struct {
	finalAction *finalActionDispatch
	clientID    uint64
	generation  int64
	session     string
	index       int
	menuID      int64
	args        []string
	cancel      context.CancelFunc
}

func (w *worker) argsSelectionIdle() bool {
	return !w.sessionControlBusy() && !w.taskActive() && !w.awaitingContinuation &&
		!w.previewBusy && !w.steerFence.active && !w.restoring && !w.runtimeResuming &&
		w.runtime != runtimeStarting && len(w.queue) == 0 && len(w.input) == 0 &&
		len(w.albums) == 0 && len(w.hostRequests) == 0 && !w.hasRuntimeConfirmation() &&
		w.resumeCancel == nil && w.exportCancel == nil && w.deleteCancel == nil &&
		!w.forgetPending && len(w.forgetRequests) == 0 && w.rpcExitPendingClientID == 0 &&
		w.startIntent == nil && !w.rpcOperationActive && len(w.rpcOperations) == 0
}

func (w *worker) endArgsApply() *argsApplyRequest {
	request := w.argsApply
	if request == nil {
		return nil
	}
	request.cancel()
	w.argsApply = nil
	if w.controlOp == controlArgs {
		w.endControlOperation()
	}
	return request
}

func (w *worker) cancelArgsApply(notify bool) {
	request := w.endArgsApply()
	if request == nil {
		return
	}
	w.releaseFinalAction(request.finalAction)
	if notify {
		w.finishMenuOrSay(request.menuID, w.tr(i18n.Msg.ConversationBusyUseAgainAfterTaskQueueFinish, "/args"))
	}
}

func (w *worker) applyArgsPreset(index int, menuID int64) {
	if !w.argsSelectionIdle() {
		w.finishMenuOrSay(menuID, w.tr(i18n.Msg.ConversationBusyUseAgainAfterTaskQueueFinish, "/args"))
		return
	}
	if !w.binding.Running && w.client == nil {
		if !w.consumeFinalAction() {
			return
		}
		if err := w.b.selectArgsPreset(w.key, index); err != nil {
			w.finishMenuOrSay(menuID, w.tr(i18n.Msg.FailedSaveOMPArgumentPresetSelection))
			return
		}
		message := w.argsPresetSelectionMessage(index)
		w.finishMenuOrSay(menuID, message)
		return
	}
	if !w.binding.Running || !w.sessionDurable() || !savedSessionAvailable(w.binding.Session, w.binding.Workspace) {
		w.finishMenuOrSay(menuID, w.tr(i18n.Msg.ArgumentPresetSessionNotDurable))
		return
	}
	// Capture the chosen argv before any asynchronous work or another conversation's selection.
	w.b.argsMu.Lock()
	w.b.ensureArgsPresetsLocked()
	if index < 1 || index > len(w.b.argsPresets) {
		w.b.argsMu.Unlock()
		return
	}
	args := cloneArgv(w.b.argsPresets[index-1])
	w.b.argsMu.Unlock()
	if menuID == 0 {
		w.say(w.tr(i18n.Msg.Applying))
	} else {
		w.finishMenu(menuID, w.tr(i18n.Msg.Applying))
	}
	if client, connected := w.runtimeClient(); connected {
		ctx, cancel := context.WithCancel(w.ctx)
		request := &argsApplyRequest{finalAction: w.finalAction, clientID: client.ID(), generation: w.binding.Generation,
			session: w.binding.Session, index: index, menuID: menuID, args: args, cancel: cancel}
		w.argsApply = request
		w.beginControlOperation(controlArgs)
		w.startOperation("args_state", client, func(context.Context) (json.RawMessage, error) {
			probeCtx, done := context.WithTimeout(ctx, idleProbeTimeout)
			defer done()
			return client.Call(probeCtx, "get_state", nil)
		}, 0, "", request)
		return
	}
	w.commitArgsPreset(index, args, menuID)
}

func (w *worker) argsStateFinished(result operationResult) {
	request, ok := result.meta.(*argsApplyRequest)
	if !ok || request != w.argsApply {
		return
	}
	w.endArgsApply()
	client, connected := w.runtimeClient()
	if !connected || client.ID() != request.clientID || result.clientID != request.clientID ||
		w.binding.Generation != request.generation || result.generation != request.generation ||
		w.binding.Session != request.session || result.turn != w.turn || !w.binding.Running {
		return
	}
	var state struct {
		Streaming  *bool `json:"isStreaming"`
		Compacting *bool `json:"isCompacting"`
		Settled    *bool `json:"isSettled"`
		Async      *bool `json:"hasPendingAsyncWork"`
		Queued     *int  `json:"queuedMessageCount"`
	}
	if result.err != nil || result.cancelled || json.Unmarshal(result.data, &state) != nil ||
		state.Streaming == nil || state.Compacting == nil || state.Settled == nil ||
		state.Async == nil || state.Queued == nil || *state.Queued < 0 {
		w.finishMenuOrSay(request.menuID, w.tr(i18n.Msg.ArgumentPresetIdleCheckFailed))
		return
	}
	if !w.argsSelectionIdle() || client.Stopping() || len(client.Events()) != 0 ||
		*state.Streaming || *state.Compacting || !*state.Settled || *state.Async || *state.Queued != 0 {
		w.finishMenuOrSay(request.menuID, w.tr(i18n.Msg.ConversationBusyUseAgainAfterTaskQueueFinish, "/args"))
		return
	}
	if !w.sessionDurable() || !savedSessionAvailable(w.binding.Session, w.binding.Workspace) {
		w.finishMenuOrSay(request.menuID, w.tr(i18n.Msg.ArgumentPresetSessionNotDurable))
		return
	}
	w.commitArgsPreset(request.index, request.args, request.menuID)
}

func (w *worker) commitArgsPreset(index int, args []string, menuID int64) {
	if !w.consumeFinalAction() {
		return
	}
	if err := w.b.selectArgsPreset(w.key, index); err != nil {
		w.finishMenuOrSay(menuID, w.tr(i18n.Msg.FailedSaveOMPArgumentPresetSelection))
		return
	}
	if _, connected := w.runtimeClient(); connected && slices.Equal(w.launchArgs, args) {
		w.finishMenuOrSay(menuID, w.tr(i18n.Msg.ArgumentPresetApplied, index))
		return
	}
	w.releaseRuntimeWithReason(true, "args")
	w.beginRuntimeResume()
	w.argsResuming = true
	failure := w.startInternalWithArgs(true, w.binding.Session, w.binding.Workspace, false, 0, false, 0, &argsLaunch{index: index, argv: args})
	w.argsResuming = false
	w.endRuntimeResume()
	if failure != "" {
		w.finishMenuOrSay(menuID, w.tr(i18n.Msg.ArgumentPresetApplyFailed, index)+"\n"+failure)
		return
	}
	w.finishMenuOrSay(menuID, w.tr(i18n.Msg.ArgumentPresetApplied, index))
}

func (w *worker) handleArgsCommand(arg string, user int64) {
	if !w.argsSelectionIdle() {
		w.say(w.tr(i18n.Msg.ConversationBusyUseAgainAfterTaskQueueFinish, "/args"))
		return
	}
	if arg == "" {
		w.showArgsMenuPage(confirmation{action: "args", user: user}, 0)
		return
	}
	validNumber := true
	for i := range arg {
		if arg[i] < '0' || arg[i] > '9' {
			validNumber = false
			break
		}
	}
	index, err := strconv.Atoi(arg)
	_, count := w.b.argsPresetSelection(w.key)
	if !validNumber || err != nil || index < 1 || index > count {
		w.say(w.commandUsage("args"))
		return
	}
	w.applyArgsPreset(index, 0)
}

func (w *worker) showArgsMenuPage(c confirmation, page int) {
	current, count, labels := w.b.argsMenuSnapshot(w.key)
	entries := make([]askOption, count)
	for i := range entries {
		label := w.tr(i18n.Msg.Preset, i+1)
		if len(labels) > 0 {
			label = labels[i]
		}
		if i+1 == current {
			label = "* " + label
		}
		entries[i].Label = label
	}
	c.uiPages = selectionPages(entries)
	pages := len(c.uiPages)
	if page < 0 || page >= pages {
		return
	}
	currentPage := c.uiPages[page]
	choices := currentPage.end - currentPage.start
	c.action, c.method = "args", "select"
	c.argsPage, c.argsChoiceCount = page, choices
	c.options = make([]string, 0, choices+2)
	options := make([]string, 0, choices+3)
	for index := currentPage.start; index < currentPage.end; index++ {
		label := strconv.Itoa(index + 1)
		if index+1 == current {
			label = "* " + label
		}
		c.options = append(c.options, entries[index].Label)
		options = append(options, label)
	}
	if page > 0 {
		c.options = append(c.options, "Previous")
		options = append(options, w.tr(i18n.Msg.Previous))
	}
	if page+1 < pages {
		c.options = append(c.options, "Next")
		options = append(options, w.tr(i18n.Msg.Next))
	}
	options = append(options, w.tr(i18n.Msg.Cancel))
	title := w.tr(i18n.Msg.CurrentOMPArgumentPresetAsteriskMarksCurrentPresetChoose, current)
	if pages > 1 {
		title += w.tr(i18n.Msg.Page, page+1, pages)
	}
	title += "\n\n" + askLiteral(currentPage.text, 3*len(currentPage.text)+16)
	w.confirm(c, title, options)
}

func (w *worker) selectArgsFromMenu(c confirmation, index int) {
	if index == len(c.options) {
		w.finishConfirmation(c, index)
		return
	}
	if index < 0 || index >= len(c.options) {
		return
	}
	if index >= c.argsChoiceCount {
		nextPage := c.argsPage
		switch c.options[index] {
		case "Previous":
			nextPage--
		case "Next":
			nextPage++
		default:
			return
		}
		w.finishMenu(c.messageID, w.tr(i18n.Msg.PageChanged))
		w.showArgsMenuPage(c, nextPage)
		return
	}
	preset := c.uiPages[c.argsPage].start + index + 1
	w.applyArgsPreset(preset, c.messageID)
}
