package omp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"unicode"
)

// CommandCatalogState distinguishes undiscovered, available, and explicitly unsupported catalogs.
type CommandCatalogState uint8

const (
	CatalogUnknown CommandCatalogState = iota
	CatalogReady
	CatalogUnsupported
)

type commandSource uint8

const (
	commandSourceUnknown commandSource = iota
	commandSourceBuiltin
	commandSourceExtension
	commandSourceOther
	commandSourceSkill
	commandSourceAutoresearch
)

type commandInfo struct {
	source      commandSource
	description string
}

// CommandCatalog is an immutable snapshot scoped to one logical native session.
// Revision increases on replacement; Epoch increases when the session scope is invalidated.
// Names, aliases, and descriptions may be published in chat-scoped menus, but must not be logged or persisted.
type CommandCatalog struct {
	State     CommandCatalogState
	Revision  uint64
	Epoch     uint64
	SessionID string
	commands  map[string]commandInfo
}

// DiscoverCommands owns a single sessionless RPC process and discards all events.
// The caller supplies the deadline; the process and event drainer are joined before return.
func DiscoverCommands(ctx context.Context, cfg Config, rpcLogger *slog.Logger) (CommandCatalog, error) {
	cfg.NoSession = true
	client, err := Start(ctx, cfg, rpcLogger)
	if err != nil {
		if ctx.Err() != nil {
			return CommandCatalog{}, ctx.Err()
		}
		return CommandCatalog{}, err
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for range client.Events() {
		}
	}()
	defer func() {
		_ = client.Close()
		<-drained
	}()
	if _, err := client.RefreshCommandCatalog(ctx); err != nil {
		return CommandCatalog{}, err
	}
	if err := ctx.Err(); err != nil {
		return CommandCatalog{}, err
	}
	catalog := client.CommandCatalog()
	if catalog.State != CatalogReady {
		return CommandCatalog{}, errors.New("omp: command discovery unavailable")
	}
	return catalog, nil
}

// HasCommand accepts an advertised name or alias without a leading slash.
func (s CommandCatalog) HasCommand(name string) bool {
	_, found := s.commands[name]
	return s.State == CatalogReady && found
}

// HasExecutableCommand permits known sources and the explicitly supported autoresearch extension.
func (s CommandCatalog) HasExecutableCommand(name string) bool {
	source := s.commands[name].source
	return s.State == CatalogReady && executableCommand(source)
}

// CommandDescription returns a bounded, single-line description only for executable commands.
func (s CommandCatalog) CommandDescription(name string) string {
	info := s.commands[name]
	if s.State != CatalogReady || !executableCommand(info.source) {
		return ""
	}
	return info.description
}

// ExecutableCommands yields advertised names and aliases permitted by the bridge.
// Iteration order is unspecified, and unavailable catalogs yield no commands.
func (s CommandCatalog) ExecutableCommands(yield func(string) bool) {
	if s.State != CatalogReady {
		return
	}
	for name, info := range s.commands {
		if executableCommand(info.source) && !yield(name) {
			return
		}
	}
}

func executableCommand(source commandSource) bool {
	return source == commandSourceBuiltin || source == commandSourceOther || source == commandSourceSkill || source == commandSourceAutoresearch
}

// HasSkillCommand identifies canonical skill names, not aliases or other sources.
func (s CommandCatalog) HasSkillCommand(name string) bool {
	return s.State == CatalogReady && s.commands[name].source == commandSourceSkill
}

// HasBuiltinCommand limits colon/whitespace invocation syntax to advertised builtins.
func (s CommandCatalog) HasBuiltinCommand(name string) bool {
	return s.State == CatalogReady && s.commands[name].source == commandSourceBuiltin
}

// HasExtensionCommand identifies advertised extensions that may change native session ownership.
func (s CommandCatalog) HasExtensionCommand(name string) bool {
	source := s.commands[name].source
	return s.State == CatalogReady && (source == commandSourceExtension || source == commandSourceAutoresearch)
}

type commandCatalogQuery struct {
	id             string
	epoch          uint64
	updateRevision uint64
	done           chan struct{}
	err            error
}

// CommandCatalog returns a snapshot safe to retain while later updates arrive.
func (c *Client) CommandCatalog() CommandCatalog {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.commandCatalog
}

// InvalidateCommandCatalog fences pending discovery responses without changing the client ID.
func (c *Client) InvalidateCommandCatalog() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.invalidateCommandCatalogLocked()
}

func (c *Client) invalidateCommandCatalogLocked() {
	c.commandCatalog = CommandCatalog{
		Revision: c.commandCatalog.Revision + 1,
		Epoch:    c.commandCatalog.Epoch + 1,
	}
}

// The first identity establishes the startup scope without discarding its update.
// Later changes are fenced in wire order, before consumers see the notification.
func (c *Client) receiveCommandCatalogSession(data []byte) {
	var session struct {
		ID string `json:"sessionId"`
	}
	if json.Unmarshal(data, &session) != nil || session.ID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.commandCatalog.SessionID != "" && c.commandCatalog.SessionID != session.ID {
		c.invalidateCommandCatalogLocked()
	}
	c.commandCatalog.SessionID = session.ID
}

// RefreshCommandCatalog joins any discovery already in flight. Cancellation only
// stops the caller's wait: a sent request remains in flight until its response or
// transport shutdown, so a subsequent refresh cannot issue an overlapping query.
// The returned epoch belongs to the joined or created query, even if the session
// changes before completion; errors before query selection return epoch zero.
func (c *Client) RefreshCommandCatalog(ctx context.Context) (epoch uint64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	select {
	case <-c.stop:
		return 0, c.failure()
	case <-c.done:
		return 0, c.failure()
	default:
	}
	c.mu.Lock()
	query := c.catalogQuery
	leader := query == nil
	if leader {
		query = &commandCatalogQuery{
			id:             c.ReserveRequestID(),
			epoch:          c.commandCatalog.Epoch,
			updateRevision: c.catalogUpdateRevision,
			done:           make(chan struct{}),
		}
		c.catalogQuery = query
		c.pending[query.id] = request{command: "get_available_commands", catalog: query}
	}
	c.mu.Unlock()
	if leader {
		if err := c.Send(ctx, map[string]any{"type": "get_available_commands", "id": query.id}); err != nil {
			c.finishCommandCatalogQuery(query, err)
		}
	}
	select {
	case <-query.done:
		return query.epoch, query.err
	case <-ctx.Done():
		return query.epoch, ctx.Err()
	case <-c.stop:
		return query.epoch, c.failure()
	case <-c.done:
		return query.epoch, c.failure()
	}
}

func (c *Client) finishCommandCatalogQuery(query *commandCatalogQuery, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.catalogQuery != query {
		return
	}
	delete(c.pending, query.id)
	query.err = err
	c.catalogQuery = nil
	close(query.done)
}

func validCommandName(name string) bool {
	return name != "" && !strings.HasPrefix(name, "/")
}

// Retain only recognition fields, compact source classification, and bounded descriptions
// for executable commands. Raw metadata must not escape into diagnostic errors.
func parseCommandCatalog(data []byte) (map[string]commandInfo, error) {
	var payload struct {
		Commands []struct {
			Name        string          `json:"name"`
			Aliases     json.RawMessage `json:"aliases"`
			Source      json.RawMessage `json:"source"`
			Description json.RawMessage `json:"description"`
			Input       json.RawMessage `json:"input"`
			Subcommands json.RawMessage `json:"subcommands"`
		} `json:"commands"`
	}
	if json.Unmarshal(data, &payload) != nil || payload.Commands == nil {
		return nil, errProtocol
	}
	commands := make(map[string]commandInfo, len(payload.Commands))
	for _, command := range payload.Commands {
		if !validCommandName(command.Name) {
			return nil, errProtocol
		}
		classification := commandSourceUnknown
		var source string
		if len(command.Source) != 0 && json.Unmarshal(command.Source, &source) == nil {
			switch source {
			case "builtin":
				classification = commandSourceBuiltin
			case "extension":
				classification = commandSourceExtension
			case "skill":
				classification = commandSourceSkill
			case "custom", "mcp_prompt", "file":
				classification = commandSourceOther
			}
		}
		info := commandInfo{source: classification}
		if command.Name == "autoresearch" && classification == commandSourceExtension {
			info.source = commandSourceAutoresearch
		}
		if executableCommand(info.source) {
			var description string
			if len(command.Description) != 0 {
				_ = json.Unmarshal(command.Description, &description)
			}
			info.description = commandMenuDescription(command.Name, description, command.Input, command.Subcommands)
		}
		commands[command.Name] = info
		// Skill projection and the autoresearch exception only apply to canonical names.
		if !executableCommand(classification) {
			info.description = ""
		}
		info.source = classification
		if command.Aliases == nil {
			continue
		}
		if info.source == commandSourceSkill {
			info.source = commandSourceOther
		}
		var aliases []string
		if json.Unmarshal(command.Aliases, &aliases) != nil || bytes.Equal(bytes.TrimSpace(command.Aliases), []byte("null")) {
			return nil, errProtocol
		}
		for _, alias := range aliases {
			if !validCommandName(alias) {
				return nil, errProtocol
			}
			if alias != command.Name {
				commands[alias] = info
			}
		}
	}
	return commands, nil
}

// Optional display metadata must never invalidate an executable command.
func commandMenuDescription(name, description string, input, subcommands json.RawMessage) string {
	description = normalizeCommandDescription(description)
	var args struct {
		Hint string `json:"hint"`
	}
	if len(input) != 0 {
		_ = json.Unmarshal(input, &args)
	}
	hint := strings.TrimSpace(args.Hint)
	// OMP supplies this generic placeholder even for skills with no arguments.
	if hint == "arguments" {
		hint = ""
	}
	// Session's native hint also advertises deletion, which the bridge refuses.
	if name == "session" && strings.Contains(strings.ToLower(hint), "delete") {
		switch {
		case strings.HasPrefix(hint, "[") && strings.HasSuffix(hint, "]"):
			hint = "[subcommand]"
		case strings.HasPrefix(hint, "<") && strings.HasSuffix(hint, ">"):
			hint = "<subcommand>"
		default:
			return description
		}
	}
	if len(subcommands) != 0 {
		hint = expandSubcommandHint(name, hint, subcommands)
	}
	if hint == "" || len(hint) > 256 {
		return description
	}
	hint = normalizeCommandDescription(strings.ReplaceAll(hint, "|", " | "))
	if hint == "" || hint == description || strings.HasPrefix(description, hint+" - ") {
		return description
	}
	if description == "" {
		return hint
	}
	return normalizeCommandDescription(hint + " - " + description)
}

// A list of choices alone does not tell us whether a subcommand is required.
func expandSubcommandHint(name, hint string, raw json.RawMessage) string {
	if hint != "<subcommand>" && hint != "[subcommand]" {
		return hint
	}
	var choices []struct {
		Name  string `json:"name"`
		Usage string `json:"usage"`
	}
	err := json.Unmarshal(raw, &choices)
	if err != nil || len(choices) > 5 {
		return hint
	}
	var options []string
	for _, choice := range choices {
		option := strings.TrimSpace(choice.Name)
		if option == "" || name == "session" && strings.EqualFold(option, "delete") {
			continue
		}
		if choice.Usage != "" {
			option += " " + choice.Usage
		}
		options = append(options, option)
	}
	list := strings.Join(options, " | ")
	if list == "" || len(list) > 128 {
		return hint
	}
	return strings.Replace(hint, "subcommand", list, 1)
}

// Normalize in one pass, retaining at most Telegram's 256 UTF-16 code units.
func normalizeCommandDescription(description string) string {
	var normalized strings.Builder
	units := 0
	space := false
	for _, char := range description {
		if unicode.IsSpace(char) || unicode.IsControl(char) {
			space = units > 0
			continue
		}
		width := 1
		if char > 0xffff {
			width = 2
		}
		if space {
			width++
		}
		if units+width > 256 {
			break
		}
		if units == 0 {
			normalized.Grow(min(len(description), 256*3))
		}
		if space {
			normalized.WriteByte(' ')
		}
		normalized.WriteRune(char)
		units += width
		space = false
	}
	return normalized.String()
}

func (c *Client) receiveCommandCatalogUpdate(frame []byte) error {
	commands, err := parseCommandCatalog(frame)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.catalogUpdateRevision++
	c.commandCatalog = CommandCatalog{
		State: CatalogReady, Revision: c.commandCatalog.Revision + 1,
		Epoch: c.commandCatalog.Epoch, SessionID: c.commandCatalog.SessionID, commands: commands,
	}
	return nil
}

// The reader applies the result before notifying the caller. An update received
// since request registration, or a changed session scope, always wins.
func (c *Client) receiveCommandCatalogResponse(query *commandCatalogQuery, env envelope) error {
	state := CatalogReady
	var commands map[string]commandInfo
	if !*env.Success {
		// Only the native unknown-command rejection proves lack of discovery support.
		var rejection string
		if json.Unmarshal(env.Error, &rejection) != nil || rejection != "Unknown command: get_available_commands" {
			return &classifiedError{kind: "rejected", err: errors.New("omp: RPC command rejected")}
		}
		state = CatalogUnsupported
	} else {
		var err error
		commands, err = parseCommandCatalog(env.Data)
		if err != nil {
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.commandCatalog.Epoch == query.epoch && c.catalogUpdateRevision == query.updateRevision {
		// Identical discovery does not invalidate in-flight mode evidence.
		if c.commandCatalog.State == state && maps.Equal(c.commandCatalog.commands, commands) {
			return nil
		}
		c.commandCatalog = CommandCatalog{
			State: state, Revision: c.commandCatalog.Revision + 1,
			Epoch: query.epoch, SessionID: c.commandCatalog.SessionID, commands: commands,
		}
	}
	return nil
}
