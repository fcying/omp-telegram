package bridge

import (
	"context"
	"log/slog"
	"strings"
	"unicode"

	"omp-telegram/internal/i18n"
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
	if command == "/start" {
		return true
	}
	if !strings.HasPrefix(command, "/") {
		return false
	}
	for _, known := range botCommands {
		if command[1:] == known.Command {
			return true
		}
	}
	return false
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
