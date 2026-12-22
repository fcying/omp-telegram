package bridge

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/telegram"
)

// Match OMP's JavaScript whitespace: BOM is whitespace, but NEL is not.
func slashCommandWhitespace(r rune) bool {
	return r == '\uFEFF' || r != '\u0085' && unicode.IsSpace(r)
}

// Keep the raw separator and arguments so unknown input can remain untouched.
func parseSlashInvocation(text, botUsername string) (command, tail string, foreign bool) {
	end := strings.IndexFunc(text, func(r rune) bool { return r == ':' || slashCommandWhitespace(r) })
	if end < 0 {
		end = len(text)
	}
	command, foreign = parseSlashCommandToken(text[:end], botUsername)
	return command, text[end:], foreign
}

func slashCommandArguments(tail string) string {
	if tail == "" {
		return ""
	}
	if tail[0] == ':' {
		tail = tail[1:]
	}
	return strings.TrimFunc(tail, slashCommandWhitespace)
}

func parseSlashCommandToken(token, botUsername string) (string, bool) {
	name, target, addressed := strings.Cut(token, "@")
	if !addressed || len(name) < 2 || name[0] != '/' || !telegramCommandIdentifier(name[1:]) || len(target) < 5 || !telegramCommandIdentifier(target) {
		return token, false
	}
	return name, !strings.EqualFold(target, botUsername)
}

func telegramCommandIdentifier(name string) bool {
	if len(name) == 0 || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func knownBridgeCommand(command string) bool {
	if command == "/start" || command == "/guided-goal" {
		return true
	}
	if !strings.HasPrefix(command, "/") {
		return false
	}
	return lookupBridgeCommand(command[1:]) != nil
}

func lookupBridgeCommand(name string) *bridgeCommand {
	for i := range botCommands {
		if botCommands[i].Command == name {
			return &botCommands[i]
		}
	}
	return nil
}

func (c bridgeCommand) syntax() string {
	if c.Usage == "" {
		return "/" + c.Command
	}
	return "/" + c.Command + " " + c.Usage
}

func (w *worker) commandUsage(name string) string {
	command := lookupBridgeCommand(name)
	language := w.b.language()
	text := i18n.Text(language, i18n.Msg.CommandUsage, command.syntax())
	switch name {
	case "args":
		return text + ". " + i18n.Text(language, i18n.Msg.InvalidPresetNumber)
	case "move", "migrate", "resume":
		return text + "\n" + i18n.Text(language, command.Detail)
	}
	return text
}

func (w *worker) showCommandHelp(cmd, arg string) {
	language := w.b.language()
	// Telegram /start payloads are not help queries.
	if cmd == "/start" || arg == "" {
		w.say(commandHelp(w.b.version, language))
		return
	}
	name := strings.TrimPrefix(arg, "/")
	if name == "guided-goal" {
		name = "guided_goal"
	}
	command := lookupBridgeCommand(name)
	if command == nil {
		reply := w.nativeCommandHelp(name)
		if reply.text == "" {
			w.say(i18n.Text(language, i18n.Msg.HelpUnknown))
			return
		}
		w.sendNativeHelp(reply)
		return
	}
	text := "`" + command.syntax() + "` - " + i18n.Text(language, command.Description)
	detail := i18n.Text(language, command.Detail)
	if detail != "" {
		text += "\n\n" + detail
	}
	w.say(text)
}

// Only one direct send per topic. Catalog text never enters the durable outbox.
// The actor owns the slot until the sender exits, even after cancellation.
type nativeHelpDelivery struct {
	done     <-chan bool
	cancel   context.CancelFunc
	clientID uint64
	revision uint64
}

func (sent nativeHelpDelivery) current(clientID uint64, catalog omp.CommandCatalog, sessionID string) bool {
	return sent.clientID == clientID && sent.revision == catalog.Revision && catalog.SessionID == sessionID
}

// Keep the slot until the sender exits. A cancelled result may arrive after unlock.
func (w *worker) cancelNativeHelp() {
	if w.nativeHelp.cancel != nil {
		w.nativeHelp.cancel()
		w.nativeHelp.cancel = nil
	}
}

// Help may already use a newer reader snapshot than the actor's notification.
func (w *worker) cancelStaleNativeHelp(catalog omp.CommandCatalog) {
	if w.nativeHelp.cancel != nil && !w.nativeHelp.current(w.client.ID(), catalog, w.sessionID) {
		w.cancelNativeHelp()
	}
}

func (w *worker) sendNativeHelp(reply nativeHelpReply) {
	if w.nativeHelp.done != nil {
		select {
		case failed := <-w.nativeHelp.done:
			w.nativeHelpFinished(failed)
		default:
			w.say(w.tr(i18n.Msg.HelpPending))
			return
		}
	}
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
	done := make(chan bool, 1)
	w.nativeHelp = nativeHelpDelivery{done: done, cancel: cancel, clientID: w.client.ID(), revision: reply.revision}
	tg, key := w.b.tg, w.key
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		_, err := tg.Send(ctx, key.chat, key.thread, reply.text, telegram.SendOptions{})
		done <- err != nil
	}()
}

func (w *worker) nativeHelpFinished(failed bool) {
	sent := w.nativeHelp
	w.nativeHelp = nativeHelpDelivery{}
	if !failed || sent.cancel == nil || w.ctx.Err() != nil || w.migrationLocked() {
		return
	}
	client, ok := w.runtimeClient()
	if !ok {
		return
	}
	select {
	case <-client.Done():
		return
	default:
	}
	if sent.current(client.ID(), client.CommandCatalog(), w.sessionID) {
		w.say(w.tr(i18n.Msg.HelpDeliveryFailed))
	}
}

func (c bridgeCommand) menuDescription(language i18n.Language) string {
	description := i18n.Text(language, c.Description)
	if c.Usage == "" {
		return description
	}
	return c.Usage + " - " + description
}

func commandHelp(version string, language i18n.Language) string {
	var help strings.Builder
	help.WriteString("omp-telegram ")
	help.WriteString(version)
	help.WriteString("\n\n")
	for i, command := range botCommands {
		if i > 0 {
			help.WriteByte('\n')
		}
		help.WriteByte('/')
		help.WriteString(command.Command)
		if command.Usage == "" {
			help.WriteString(" -")
		}
		help.WriteByte(' ')
		help.WriteString(command.menuDescription(language))
	}
	return help.String()
}

// Command menus begin with typed Bridge descriptions, followed by opaque native descriptions.
func localizedCommands(native []telegram.BotCommand, language i18n.Language) []telegram.BotCommand {
	commands := make([]telegram.BotCommand, 0, min(100, len(botCommands)+len(native)))
	for _, command := range botCommands {
		if len(commands) == 100 {
			break
		}
		commands = append(commands, telegram.BotCommand{Command: command.Command, Description: command.menuDescription(language)})
	}
	for _, command := range native {
		if len(commands) == 100 {
			break
		}
		if command.Description == "" {
			command.Description = i18n.Text(language, i18n.Msg.OMPNativeCommand)
		}
		commands = append(commands, command)
	}
	return commands
}

func logTelegramFailure(logger *slog.Logger, level slog.Level, event, message string, err error, extra ...slog.Attr) {
	info := telegram.ClassifyError(err)
	attrs := []slog.Attr{
		slog.String("event", event),
		slog.String("reason", info.Reason),
		slog.Bool("uncertain", info.Uncertain),
	}
	if info.Code != 0 {
		attrs = append(attrs, slog.Int("api_code", info.Code))
	}
	if info.RetryAfter > 0 {
		attrs = append(attrs, slog.Int("retry_after_s", info.RetryAfter))
	}
	attrs = append(attrs, extra...)
	logger.LogAttrs(context.Background(), level, message, attrs...)
}
