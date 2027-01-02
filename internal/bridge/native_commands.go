package bridge

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

type queuedInputKind uint8

const (
	queuedPrompt queuedInputKind = iota
	queuedSlashPending
	queuedNativeCommand
)

type commandCatalogResult struct {
	client  *omp.Client
	request uint64
	epoch   uint64
	err     error
}

type nativeCommandCatalog struct {
	results        chan commandCatalogResult
	cancel         context.CancelFunc
	request        uint64
	waitEpoch      uint64
	pausedClientID uint64
	pausedEpoch    uint64
	menuClientID   uint64
	menuRevision   uint64
	aliases        map[string]string
}

// The client owns authoritative reader-ordered snapshots; events only wake classification.
func (w *worker) refreshCommandCatalog(client *omp.Client) {
	if w.nativeCatalog.cancel != nil {
		return
	}
	epoch := client.CommandCatalog().Epoch
	if w.nativeCatalog.pausedClientID == client.ID() && w.nativeCatalog.pausedEpoch == epoch {
		return
	}
	if w.nativeCatalog.results == nil {
		w.nativeCatalog.results = make(chan commandCatalogResult, 1)
	}
	w.nativeCatalog.request++
	request := w.nativeCatalog.request
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	w.nativeCatalog.cancel = cancel
	w.nativeCatalog.waitEpoch = epoch
	w.background.Add(1)
	results := w.nativeCatalog.results
	go func() {
		defer w.background.Done()
		epoch, err := client.RefreshCommandCatalog(ctx)
		select {
		case results <- commandCatalogResult{client: client, request: request, epoch: epoch, err: err}:
		case <-w.ctx.Done():
		}
	}()
}

func (w *worker) clearCommandCatalog() {
	w.cancelNativeHelp()
	w.nativeCatalog.aliases = nil
	if w.nativeCatalog.cancel != nil {
		w.nativeCatalog.cancel()
		w.nativeCatalog.cancel = nil
	}
	w.nativeCatalog.request++
	w.nativeCatalog.pausedClientID = 0
	w.nativeCatalog.pausedEpoch = 0
}

func (w *worker) commandCatalogFinished(result commandCatalogResult) {
	defer w.beginConsumerPhase("result", "command_catalog_finished").end()
	if result.request != w.nativeCatalog.request || w.client != result.client {
		return
	}
	if w.nativeCatalog.cancel != nil {
		w.nativeCatalog.cancel()
		w.nativeCatalog.cancel = nil
	}
	catalog := result.client.CommandCatalog()
	select {
	case <-result.client.Done():
		w.failed()
		return
	default:
	}
	if result.err != nil {
		waitInterrupted := errors.Is(result.err, context.DeadlineExceeded) || errors.Is(result.err, context.Canceled)
		rejected := omp.ClassifyError(result.err) == "rejected"
		if !waitInterrupted && !rejected {
			if w.ctx.Err() == nil {
				w.logRuntimeEvent(slog.LevelWarn, "command_catalog_failed", omp.ClassifyError(result.err), "native command discovery failed", w.sessionID)
				w.failed()
			}
			return
		}
		// Reader-published snapshots remain authoritative even after a waiter expires or is rejected.
		if catalog.State != omp.CatalogUnknown {
			w.resolveSlashInputs()
			return
		}
		if result.epoch != catalog.Epoch && (rejected || w.nativeCatalog.waitEpoch != catalog.Epoch) {
			// A new scope may refresh once; a timed-out waiter still joins the old in-flight query.
			w.refreshCommandCatalog(result.client)
			return
		}
		// Pause discovery for this scope instead of repeatedly rejoining an unanswered query.
		// Scope invalidation or a reader-published update restores command classification.
		w.nativeCatalog.pausedClientID = result.client.ID()
		w.nativeCatalog.pausedEpoch = catalog.Epoch
		for i := 0; i < len(w.queue); {
			q := w.queue[i]
			if q.kind == queuedSlashPending && (q.finalAction != nil || planReviewInvocation(q.text, w.b.bot.Username)) {
				w.rejectQueuedCommand(q.id)
				continue
			}
			i++
		}
		if w.ctx.Err() == nil {
			w.logRuntimeEvent(slog.LevelWarn, "command_catalog_unavailable", omp.ClassifyError(result.err), "native command discovery unavailable", w.sessionID)
			w.say(w.tr(i18n.Msg.NativeCommandDiscoveryUnavailableWaitingSlashCommandsNotSubmitted))
		}
		return
	}
	if catalog.State == omp.CatalogUnknown {
		w.refreshCommandCatalog(result.client)
	} else {
		w.resolveSlashInputs()
	}
}

func (w *worker) commandCatalogUpdated() {
	if c := w.nativeControl; c != nil && c.phase == "catalog" && c.client.CommandCatalog().State != omp.CatalogUnknown {
		// A reader-published update is authoritative even if discovery is still pending.
		c.lookupCancel()
	}
	if c := w.workspaceMove; c != nil && c.phase == "catalog" && c.client.CommandCatalog().State != omp.CatalogUnknown {
		c.lookupCancel()
	}
	w.resolveSlashInputs()
	if client, ok := w.runtimeClient(); ok && client.CommandCatalog().State != omp.CatalogUnknown {
		w.nativeCatalog.pausedClientID = 0
		w.nativeCatalog.pausedEpoch = 0
	}
}

func telegramMenuCommandName(name string) bool {
	if len(name) == 0 || len(name) > 32 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if c != '_' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

const skillAliasPrefix = "skill_"

// Build the full topic-local index before the chat menu is capped. An empty
// target records an ambiguous alias regardless of catalog iteration order.
func telegramCommandAliases(catalog omp.CommandCatalog) map[string]string {
	var aliases map[string]string
	for name := range catalog.ExecutableCommands {
		if len(name) > 32 {
			continue
		}
		alias := name
		skill, hasPrefix := strings.CutPrefix(name, "skill:")
		if hasPrefix {
			if skill == "" || !catalog.HasSkillCommand(name) {
				continue
			}
			alias = skillAliasPrefix + skill
		} else if !strings.Contains(name, "-") {
			continue
		}
		alias = strings.ReplaceAll(alias, "-", "_")
		if alias == "plan_review" && !catalog.HasBuiltinCommand("plan-review") {
			continue
		}
		if !telegramNativeCommandName(alias) || catalog.HasCommand(alias) {
			continue
		}
		if aliases == nil {
			aliases = make(map[string]string)
		}
		_, collision := aliases[alias]
		if collision {
			aliases[alias] = ""
		} else {
			aliases[alias] = name
		}
	}
	return aliases
}

// A reader update can reach command routing before its menu notification.
func (w *worker) commandAliases(client *omp.Client, catalog omp.CommandCatalog) map[string]string {
	if w.nativeCatalog.menuClientID == client.ID() && w.nativeCatalog.menuRevision == catalog.Revision {
		return w.nativeCatalog.aliases
	}
	return telegramCommandAliases(catalog)
}

type nativeHelpReply struct {
	text     string
	revision uint64
}

// Help reads only this topic's current snapshot, never the chat menu or bootstrap.
func (w *worker) nativeCommandHelp(name string) nativeHelpReply {
	client, connected := w.runtimeClient()
	if !connected || w.migrationLocked() || name == "start" || strings.IndexFunc(name, slashCommandWhitespace) >= 0 {
		return nativeHelpReply{}
	}
	select {
	case <-client.Done():
		return nativeHelpReply{}
	default:
	}
	catalog := client.CommandCatalog()
	if catalog.State != omp.CatalogReady || catalog.SessionID != w.sessionID {
		return nativeHelpReply{}
	}
	target := name
	if !catalog.HasCommand(name) && strings.Contains(name, "_") && telegramMenuCommandName(name) {
		target = w.commandAliases(client, catalog)[name]
	}
	if !catalog.HasExecutableCommand(target) || unsupportedNativeCommand("/"+target, w.b.bot.Username) != "" {
		return nativeHelpReply{}
	}
	if target == "plan_review" || target == "plan-review" && !catalog.HasBuiltinCommand(target) {
		return nativeHelpReply{}
	}
	if target == "autoresearch" && !catalogSupportsResearch(catalog) {
		return nativeHelpReply{}
	}
	label := askLiteral("/"+name, 1024)
	if target != name {
		label += " -> " + askLiteral("/"+target, 1024)
	}
	description := catalog.CommandDescription(target)
	if description == "" {
		label += " - " + w.tr(i18n.Msg.OMPNativeCommand)
	} else {
		label += "\n" + askLiteral(description, 1536)
	}
	return nativeHelpReply{text: label, revision: catalog.Revision}
}

func (w *worker) syncCommandMenu() {
	client, ok := w.runtimeClient()
	if !ok {
		return
	}
	catalog := client.CommandCatalog()
	w.cancelStaleNativeHelp(catalog)
	if w.nativeCatalog.menuClientID == client.ID() && w.nativeCatalog.menuRevision == catalog.Revision {
		return
	}
	w.nativeCatalog.aliases = telegramCommandAliases(catalog)
	if catalog.State == omp.CatalogUnknown {
		w.b.invalidateCommandMenu(w)
		w.nativeCatalog.menuClientID = client.ID()
		w.nativeCatalog.menuRevision = catalog.Revision
		return
	}
	commands := nativeMenuCommands(catalog, w.nativeCatalog.aliases, false)
	w.b.updateCommandMenu(w, commands)
	w.nativeCatalog.menuClientID = client.ID()
	w.nativeCatalog.menuRevision = catalog.Revision
}

// Normalize only an advertised command, never unknown slash-prefixed user text.
func advertisedCommand(catalog omp.CommandCatalog, text, botUsername string) (string, string, bool) {
	// Extension/custom/file names can contain colons and split only at a literal space.
	end := strings.IndexByte(text, ' ')
	if end < 0 {
		end = len(text)
	}
	token := text[:end]
	command, foreign := parseSlashCommandToken(token, botUsername)
	if foreign {
		return "", "", false
	}
	name := strings.TrimPrefix(command, "/")
	if catalog.HasCommand(name) {
		if command == token {
			return name, text, true
		}
		return name, command + text[end:], true
	}
	// Builtins support these separators; refused advertised sources must not fall back to prompts.
	command, tail, foreign := parseSlashInvocation(text, botUsername)
	if foreign {
		return "", "", false
	}
	name = strings.TrimPrefix(command, "/")
	if catalog.HasBuiltinCommand(name) || catalog.HasCommand(name) && !catalog.HasExecutableCommand(name) {
		if len(command)+len(tail) == len(text) {
			return name, text, true
		}
		return name, command + tail, true
	}
	return "", "", false
}

// Resolve only a leading Telegram command, never occurrences inside arguments.
func aliasInvocation(text, botUsername string) (string, string) {
	if !strings.HasPrefix(text, "/") {
		return "", ""
	}
	command, tail, foreign := parseSlashInvocation(text, botUsername)
	alias := command[1:]
	if foreign || !strings.Contains(alias, "_") || !telegramMenuCommandName(alias) {
		return "", ""
	}
	return alias, tail
}

func isSkillAlias(alias string) bool {
	return strings.HasPrefix(alias, skillAliasPrefix) && len(alias) > len(skillAliasPrefix)
}

// Only skill_ reserves a namespace. Unknown slash text outside it must stay
// literal, not be guessed by replacing underscores with hyphens.
func (w *worker) expandCommandAlias(client *omp.Client, catalog omp.CommandCatalog, text string) (string, string) {
	alias, tail := aliasInvocation(text, w.b.bot.Username)
	if alias == "" || catalog.HasCommand(alias) {
		return "", text
	}
	name, mapped := w.commandAliases(client, catalog)[alias]
	if !mapped && !isSkillAlias(alias) {
		return "", text
	}
	if tail != "" && tail[0] != ' ' {
		// Full names (including refused sources) outrank prefix matches.
		_, _, native := advertisedCommand(catalog, text, w.b.bot.Username)
		if native {
			return "", text
		}
		if name != "" && !catalog.HasSkillCommand(name) && !catalog.HasBuiltinCommand(name) {
			return "", text
		}
		// Use a literal separator so an argument cannot change the target
		// into a different, namespaced command after expansion.
		tail = " " + slashCommandArguments(tail)
	}
	if name == "" {
		return alias, ""
	}
	return alias, "/" + name + tail
}

func (w *worker) aliasUnavailable(alias string) {
	if isSkillAlias(alias) {
		w.say(w.tr(i18n.Msg.SkillAliasUnavailable))
		return
	}
	w.say(w.tr(i18n.Msg.CommandAliasAmbiguous))
}

// Reserve lifecycle commands even when discovery is unavailable. Falling back
// to a raw prompt would still let OMP execute these builtins.
func unsupportedNativeCommand(text, botUsername string) string {
	command, tail, foreign := parseSlashInvocation(text, botUsername)
	if foreign {
		return ""
	}
	switch command {
	case "/move", "/wt", "/worktree":
		return command
	case "/session":
		if strings.EqualFold(slashCommandArguments(tail), "delete") {
			return "/session delete"
		}
	}
	return ""
}

func (w *worker) unsupportedNativeCommandNotice(command string) {
	if command == "/move" {
		w.say(w.tr(i18n.Msg.WorkspaceMoveRequiresIdleTopic))
		return
	}
	if command == "/session delete" {
		w.say(w.tr(i18n.Msg.SessionDeleteNotSupportedBridgeBecauseDeletesActiveSession))
		return
	}
	w.say(w.tr(i18n.Msg.NotSupportedBridgeBecauseCanMoveSessionWorkspaceUse, command))
}

func (w *worker) unsupportedCommandSourceNotice(catalog omp.CommandCatalog, name string) {
	if catalog.HasExtensionCommand(name) {
		w.say(w.tr(i18n.Msg.ExtensionCommandsNotSupportedBridgeBecauseTheyCanChange))
		return
	}
	w.say(w.tr(i18n.Msg.CommandsUnknownUnsupportedSourceNotSupportedBridgeNoCommand))
}

// Unsupported discovery cannot prove that slash text is safe model input.
func (w *worker) rejectUnsupportedSlash(catalog omp.CommandCatalog, text string, inbox int64) bool {
	if catalog.State != omp.CatalogUnsupported || !strings.HasPrefix(text, "/") {
		return false
	}
	if !w.rejectQueuedCommand(inbox) && !w.mark(inbox, store.InboxCancelled) {
		return true
	}
	w.say(w.tr(i18n.Msg.OMPDoesNotSupportNativeCommandDiscoverySlashInput))
	return true
}

func (w *worker) routeSlashInput(in incoming, text string, strict bool) {
	if target, addressed := strings.CutPrefix(text, "/plan-review@"); addressed {
		// A hyphenated name is not a Telegram identifier. Validate the
		// address on its Telegram spelling rather than sending raw text.
		command, tail, foreign := parseSlashInvocation("/plan_review@"+target, w.b.bot.Username)
		if foreign || command != "/plan_review" {
			w.mark(in.id, store.InboxCancelled)
			return
		}
		text = "/plan-review" + tail
	}
	if planReviewInvocation(text, w.b.bot.Username) {
		_, tail, _ := parseSlashInvocation(text, w.b.bot.Username)
		if tail != "" {
			w.mark(in.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.CommandUsage, "/plan_review"))
			return
		}
		if w.sessionControlBusy() || w.pendingNativeUI() || w.taskActive() || len(w.queue) != 0 {
			w.mark(in.id, store.InboxCancelled)
			w.say(w.tr(i18n.PlanReview.Busy))
			return
		}
	}
	if command := unsupportedNativeCommand(text, w.b.bot.Username); command != "" {
		if w.mark(in.id, store.InboxCancelled) {
			w.unsupportedNativeCommandNotice(command)
		}
		return
	}
	if w.routeResearchOff(in, text) {
		return
	}
	client, err := w.ensureRuntime()
	if err != nil {
		if w.ctx.Err() != nil {
			return
		}
		w.say(w.errorText(err))
		w.mark(in.id, store.InboxDone)
		return
	}
	if w.plan.reset {
		if strict || !w.planCommand(queued{text: text}) {
			w.rejectPlanInput(in.id)
			return
		}
		w.handlePlanChoice(in, text)
		return
	}
	catalog := client.CommandCatalog()
	if w.rejectUnsupportedSlash(catalog, text, in.id) {
		return
	}
	if catalog.State != omp.CatalogUnknown {
		if w.rejectUnavailableReview(catalog, text, in.id) {
			return
		}
		if _, research := autoresearchArguments(text, w.b.bot.Username); research {
			if !w.researchAvailable(client) {
				w.mark(in.id, store.InboxCancelled)
				w.say(w.tr(i18n.Msg.AutoresearchNotAvailableCurrentNativeExtensionCatalogNoCommand))
				return
			}
			_, normalized, _ := advertisedCommand(catalog, text, w.b.bot.Username)
			w.routeResearchInput(in, normalized, client, -1)
			return
		}
		alias, expanded := w.expandCommandAlias(client, catalog, text)
		if expanded == "" {
			w.mark(in.id, store.InboxCancelled)
			w.aliasUnavailable(alias)
			return
		}
		name, normalized, native := advertisedCommand(catalog, expanded, w.b.bot.Username)
		if native {
			if !catalog.HasExecutableCommand(name) {
				if w.mark(in.id, store.InboxCancelled) {
					w.unsupportedCommandSourceNotice(catalog, name)
				}
				return
			}
			entry := w.enqueueNativeCommand(in, normalized, name, catalog.SessionID)
			if entry != nil && alias != "" {
				entry.commandAlias = alias
				entry.displayText = text
			}
		} else if strict {
			w.mark(in.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.ActionUnavailable))
		} else if planChoice(text, w.b.bot.Username) != "" {
			// Even a host without the builtin can verify /plan off. Never
			// turn a choice into steering or decorate it with reply context.
			w.enqueuePreparedPrompt(in, text, text)
		} else {
			w.routePrompt(in, text)
		}
		return
	}
	if planReviewInvocation(text, w.b.bot.Username) && w.nativeCatalog.pausedClientID == client.ID() && w.nativeCatalog.pausedEpoch == catalog.Epoch {
		w.rejectUnavailableReview(catalog, text, in.id)
		return
	}
	w.enqueueSlashInput(in, text, client, strict)
}

func (w *worker) enqueueSlashInput(in incoming, text string, client *omp.Client, strict bool) {
	if w.pendingInputFull() {
		w.say(w.tr(i18n.Msg.Queue.Full))
		w.mark(in.id, store.InboxCancelled)
		return
	}
	w.queue = append(w.queue, queued{id: in.id, user: in.msg.From.ID, replyTo: in.msg.MessageID, text: text, displayText: text, reply: in.msg, kind: queuedSlashPending, strictCommand: strict, finalAction: w.finalAction})
	w.holdFinalAction()
	w.refreshCommandCatalog(client)
}

func (w *worker) enqueueNativeCommand(in incoming, text, name, sessionID string) *queued {
	if w.pendingInputFull() {
		w.say(w.tr(i18n.Msg.Queue.Full))
		w.mark(in.id, store.InboxCancelled)
		return nil
	}
	_, args, _ := parseSlashInvocation(text, w.b.bot.Username)
	waitForConfirmation := name == "autoresearch" && autoresearchClear(slashCommandArguments(args))
	if waitForConfirmation {
		w.holdFinalAction()
	} else if !w.consumeFinalAction() {
		return nil
	}
	w.queue = append(w.queue, queued{id: in.id, user: in.msg.From.ID, replyTo: in.msg.MessageID, text: text, displayText: text, kind: queuedNativeCommand, nativeName: name, nativeSession: sessionID, finalAction: w.finalAction})
	return &w.queue[len(w.queue)-1]
}

func (w *worker) resolveSlashInputs() {
	w.syncCommandMenu()
	if w.research.control != nil {
		return
	}
	for i := 0; i < len(w.queue); {
		q := &w.queue[i]
		if q.kind != queuedSlashPending {
			i++
			continue
		}
		client, ok := w.runtimeClient()
		if !ok {
			return
		}
		// Reload the reader snapshot before each classification, including after asynchronous research lookup.
		catalog := client.CommandCatalog()
		if catalog.State == omp.CatalogUnknown {
			return
		}
		if w.rejectUnsupportedSlash(catalog, q.text, q.id) || w.rejectUnavailableReview(catalog, q.text, q.id) {
			continue
		}
		if _, research := autoresearchArguments(q.text, w.b.bot.Username); research {
			in := incoming{id: q.id, msg: q.reply}
			if !w.researchAvailable(client) {
				w.rejectQueuedCommand(q.id)
				w.say(w.tr(i18n.Msg.AutoresearchNotAvailableCurrentNativeExtensionCatalogNoCommand))
			} else {
				_, normalized, _ := advertisedCommand(catalog, q.text, w.b.bot.Username)
				converted := func() bool {
					defer w.withFinalAction(q.finalAction)()
					return w.routeResearchInput(in, normalized, client, i)
				}()
				if converted {
					i++
				}
			}
			if client != w.client || w.research.control != nil {
				return
			}
			continue
		}
		alias, expanded := w.expandCommandAlias(client, catalog, q.text)
		if expanded == "" {
			w.rejectQueuedCommand(q.id)
			w.aliasUnavailable(alias)
			continue
		}
		name, normalized, native := advertisedCommand(catalog, expanded, w.b.bot.Username)
		if native {
			if !catalog.HasExecutableCommand(name) {
				if w.rejectQueuedCommand(q.id) {
					w.unsupportedCommandSourceNotice(catalog, name)
				}
				continue
			}
			accepted := func() bool {
				defer w.withFinalAction(q.finalAction)()
				return w.consumeFinalAction()
			}()
			if !accepted {
				w.rejectQueuedCommand(q.id)
				return
			}
			q.kind, q.nativeName, q.text, q.reply = queuedNativeCommand, name, normalized, nil
			q.nativeSession = catalog.SessionID
			q.commandAlias = alias
			i++
			continue
		}
		if q.strictCommand {
			w.rejectQueuedCommand(q.id)
			w.say(w.tr(i18n.Msg.ActionUnavailable))
			continue
		}
		if planChoice(q.text, w.b.bot.Username) != "" {
			q.kind, q.reply = queuedPrompt, nil
			i++
			continue
		}
		if w.canSteer() {
			in := incoming{id: q.id, msg: q.reply}
			text := q.text
			w.queue = append(w.queue[:i], w.queue[i+1:]...)
			w.steer(in, text)
			continue
		}
		q.kind = queuedPrompt
		q.text = preparePromptText(q.reply, q.text)
		q.reply = nil
		i++
	}
	w.routeDeferredResearchToggle()
}

func (w *worker) nativeCommandDispatchReady(client *omp.Client) bool {
	select {
	case <-client.Done():
		w.failed()
		return false
	default:
	}
	w.resolveSlashInputs()
	return w.queuedCommandDispatchReady(client)
}

// Revalidate without classifying pending inputs or issuing a blocking query.
func (w *worker) queuedCommandDispatchReady(client *omp.Client) bool {
	if client != w.client || len(w.queue) == 0 || w.queue[0].preparing {
		return false
	}
	q := w.queue[0]
	if planReviewInvocation(q.text, w.b.bot.Username) || q.kind == queuedPrompt && planReviewInvocation(q.displayText, w.b.bot.Username) {
		// Never let a followup or attachment bypass direct idle admission.
		if q.kind == queuedPrompt || w.research.enabled {
			w.rejectQueuedCommand(q.id)
			if w.research.enabled {
				w.say(w.tr(i18n.Msg.PlanConflict))
			} else {
				w.say(w.tr(i18n.Msg.CommandUsage, "/plan_review"))
			}
			return false
		}
		if q.kind == queuedNativeCommand && w.rejectUnavailableReview(client.CommandCatalog(), q.text, q.id) {
			return false
		}
	}
	if managedCommand(q.text, w.b.bot.Username) {
		w.rejectQueuedCommand(q.id)
		w.say(w.tr(i18n.Msg.ManagedDirect))
		return false
	}
	if _, research := autoresearchArguments(q.text, w.b.bot.Username); research {
		if q.kind == queuedSlashPending || q.kind == queuedNativeCommand && client.CommandCatalog().State == omp.CatalogUnknown {
			w.refreshCommandCatalog(client)
			return false
		}
		if q.kind != queuedNativeCommand || q.nativeName != "autoresearch" || !w.researchAvailable(client) {
			if w.rejectQueuedCommand(q.id) {
				w.say(w.tr(i18n.Msg.SendAutoresearchDirectlyUsingCurrentNativeExtensionCommandNot))
			}
			return false
		}
		args, _ := autoresearchArguments(q.text, w.b.bot.Username)
		if autoresearchClear(args) || args == "off" {
			w.rejectQueuedCommand(q.id)
			w.say(w.tr(i18n.Msg.AutoresearchControlsMustSentDirectlyClearAlsoRequiresConfirmation))
			return false
		}
	}
	if command := unsupportedNativeCommand(q.text, w.b.bot.Username); command != "" {
		if w.rejectQueuedCommand(q.id) {
			w.unsupportedNativeCommandNotice(command)
		}
		return false
	}
	// Prompt-only paths, including followups and attachments, can still execute raw slash commands.
	if q.kind == queuedPrompt && !strings.HasPrefix(q.text, "/") {
		return true
	}
	catalog := client.CommandCatalog()
	if catalog.State == omp.CatalogUnknown {
		w.refreshCommandCatalog(client)
		return false
	}
	if q.kind == queuedPrompt && !q.bridgeReview && w.rejectUnsupportedSlash(catalog, q.text, q.id) {
		return false
	}
	if q.kind == queuedPrompt {
		// Explicit followups bypass initial slash classification. Captions
		// can only invoke skills, even when a different alias starts with skill_.
		alias, expanded := w.expandCommandAlias(client, catalog, q.text)
		if expanded == "" {
			w.rejectQueuedCommand(q.id)
			w.aliasUnavailable(alias)
			return false
		}
		skillCaption := q.directory != "" && strings.HasPrefix(q.text, "/"+skillAliasPrefix)
		if skillCaption && (alias == "" || !strings.HasPrefix(expanded, "/skill:")) {
			w.rejectQueuedCommand(q.id)
			w.say(w.tr(i18n.Msg.SkillAliasUnavailable))
			return false
		}
		if alias != "" {
			q.text, q.commandAlias = expanded, alias
			q.nativeName, _, _ = strings.Cut(expanded[1:], " ")
			q.kind, q.nativeSession = queuedNativeCommand, catalog.SessionID
			w.queue[0] = q
		}
	}
	if q.commandAlias != "" && w.commandAliases(client, catalog)[q.commandAlias] != q.nativeName {
		w.rejectQueuedCommand(q.id)
		w.say(w.tr(i18n.Msg.QueuedNativeCommandNoLongerAvailableCanceledNotSent))
		return false
	}
	name, _, native := advertisedCommand(catalog, q.text, w.b.bot.Username)
	if native && !catalog.HasExecutableCommand(name) {
		if w.rejectQueuedCommand(q.id) {
			w.unsupportedCommandSourceNotice(catalog, name)
		}
		return false
	}
	if q.kind == queuedPrompt {
		return true
	}
	if q.kind == queuedNativeCommand && (q.nativeSession != catalog.SessionID || !native || name != q.nativeName) {
		w.rejectQueuedCommand(q.id)
		w.say(w.tr(i18n.Msg.QueuedNativeCommandNoLongerAvailableCanceledNotSent))
		return false
	}
	return q.kind == queuedNativeCommand
}

// Local acknowledgment settles submission, not any later background output.
func (w *worker) finishLocalCommandSubmission() {
	w.stream.Reset()
	w.finishResult(true)
}

// Native output has no request ID, so publish it outside task replies.
func (w *worker) nativeCommandOutput(text string) {
	if _, connected := w.runtimeClient(); !connected || strings.TrimSpace(text) == "" {
		return
	}
	for _, part := range taskReplies(w.b.language(), text, "", false) {
		w.say(part)
	}
}
