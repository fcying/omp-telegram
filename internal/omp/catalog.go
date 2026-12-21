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
	if len(subcommands) != 0 || name == "session" {
		original := hint
		var unfiltered string
		hint, unfiltered = expandSubcommandHint(name, hint, subcommands)
		// OMP may repeat either the placeholder or its full expansion.
		if name == "session" && (original != hint || unfiltered != "") {
			description = stripOriginalSessionUsage(description, original, unfiltered)
		}
	}
	hint, fits := normalizeCommandText(hint, 256, true)
	if !fits || hint == "" {
		return normalizeCommandDescription(description)
	}
	// Before deduplication a matching prefix may contain two extra spaces per
	// pipe. Keep that space and the separator until the final display pass.
	const separator = " - "
	limit := 256 + 2*strings.Count(hint, "|") + len(separator)
	description, _ = normalizeCommandText(description, limit, false)
	prefix, tail, _ := strings.Cut(description, separator)
	if prefix != hint && strings.Contains(prefix, "|") {
		compact, complete := normalizeCommandText(prefix, 256, true)
		if complete {
			prefix = compact
		}
	}
	if prefix == hint {
		description = tail
	}
	if description == "" {
		return hint
	}
	text := normalizeCommandDescription(hint + separator + description)
	if len(text) <= len(hint)+len(separator) {
		return hint
	}
	return text
}

func stripOriginalSessionUsage(description, hint, unfiltered string) string {
	if description == "" {
		return ""
	}
	// Allow a full prefix, optional spaces around pipes and a full body.
	pipes := max(strings.Count(hint, "|"), strings.Count(unfiltered, "|"))
	bounded, _ := normalizeCommandText(description, 256+2*pipes+len(" - ")+256, false)
	prefix, tail, _ := strings.Cut(bounded, " - ")
	candidate, fits := normalizeCommandText(prefix, 256, true)
	if !fits || candidate == "" {
		return description
	}
	for _, usage := range []string{hint, unfiltered} {
		original, complete := normalizeCommandText(usage, 256, true)
		if complete && candidate == original {
			return tail
		}
	}
	return description
}

// Only the standalone verb is blocked, not names such as delete-history.
func hasSessionDeleteOption(hint string) bool {
	for option := range strings.SplitSeq(strings.Trim(hint, "[]<>"), "|") {
		if strings.EqualFold(strings.TrimSpace(option), "delete") {
			return true
		}
	}
	return false
}

const maxMenuSubcommands = 5

// A list of choices alone does not tell us whether a subcommand is required.
func expandSubcommandHint(name, hint string, raw json.RawMessage) (display, unfiltered string) {
	var sessionOptions string
	if name == "session" && hasSessionDeleteOption(hint) {
		original := hint
		switch {
		case strings.HasPrefix(hint, "[") && strings.HasSuffix(hint, "]"):
			hint = "[subcommand]"
		case strings.HasPrefix(hint, "<") && strings.HasSuffix(hint, ">"):
			hint = "<subcommand>"
		default:
			return "", ""
		}
		sessionOptions = original[1 : len(original)-1]
	}
	if hint != "<subcommand>" && hint != "[subcommand]" {
		return hint, ""
	}

	var choices [maxMenuSubcommands]struct {
		Name  string `json:"name"`
		Usage string `json:"usage"`
	}
	count := 0
	if len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		// The enclosing catalog already validated the JSON. Stop at the sixth
		// entry without materializing the rest of a large command list.
		decoder := json.NewDecoder(bytes.NewReader(raw))
		token, err := decoder.Token()
		if err != nil || token != json.Delim('[') {
			return hint, ""
		}
		for decoder.More() {
			if count == len(choices) {
				return hint, ""
			}
			err = decoder.Decode(&choices[count])
			if err != nil {
				return hint, ""
			}
			count++
		}
	}
	// Without structured metadata, filter only a flat list of literal verbs.
	if count == 0 && sessionOptions != "" {
		for option := range strings.SplitSeq(sessionOptions, "|") {
			option = strings.TrimSpace(option)
			if count == len(choices) || option == "" || strings.ContainsAny(option, "[]<>()") || strings.ContainsFunc(option, unicode.IsSpace) {
				return hint, ""
			}
			choices[count].Name = option
			count++
		}
	}
	var options, original [maxMenuSubcommands]string
	used, total := 0, 0
	for _, choice := range choices[:count] {
		verb := strings.TrimSpace(choice.Name)
		if verb == "" {
			continue
		}
		option := verb
		if choice.Usage != "" {
			option += " " + choice.Usage
		}
		if name == "session" {
			original[total] = option
			total++
			if strings.EqualFold(verb, "delete") {
				continue
			}
		}
		options[used] = option
		used++
	}
	// Keep the exact pre-filter enumeration for prefix comparison only.
	if total > used && sessionOptions == "" {
		unfiltered = strings.Replace(hint, "subcommand", strings.Join(original[:total], "|"), 1)
	}
	list, fits := normalizeCommandText(strings.Join(options[:used], "|"), 128, true)
	if !fits || list == "" {
		return hint, unfiltered
	}
	return strings.Replace(hint, "subcommand", list, 1), unfiltered
}

func normalizeCommandDescription(description string) string {
	text, _ := normalizeCommandText(description, 256, false)
	return text
}

// Descriptions may be truncated, but a partial argument hint changes its meaning.
// Count UTF-16 units after collapsing whitespace and compacting hint separators.
func normalizeCommandText(description string, limit int, hint bool) (string, bool) {
	var normalized strings.Builder
	units := 0
	space := false
	afterPipe := false
	for _, char := range description {
		if unicode.IsSpace(char) || unicode.IsControl(char) {
			space = units > 0 && !afterPipe
			continue
		}
		afterPipe = hint && char == '|'
		if afterPipe {
			space = false
		}
		width := 1
		if char > 0xffff {
			width = 2
		}
		if space {
			width++
		}
		if units+width > limit {
			return normalized.String(), false
		}
		if units == 0 {
			normalized.Grow(min(len(description), limit*3))
		}
		if space {
			normalized.WriteByte(' ')
		}
		normalized.WriteRune(char)
		units += width
		space = false
	}
	return normalized.String(), true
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
