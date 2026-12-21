package omp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf16"
)

var fixtureCatalogPending map[string]any
var fixtureCatalogQueryCount int

func fixtureCatalogCommand(command map[string]any) bool {
	mode := os.Getenv("OMP_TEST_CATALOG_MODE")
	if mode == "" {
		return false
	}
	emit := func(value any) {
		data, _ := json.Marshal(value)
		fmt.Println(string(data))
	}
	response := func(data any) map[string]any {
		return map[string]any{"type": "response", "id": command["id"], "command": command["type"], "success": true, "data": data}
	}
	commands := func(name string) []map[string]any {
		return []map[string]any{{"name": name, "aliases": []string{"alias"}, "description": rpcSensitiveCanary, "source": "extension", "input": map[string]any{"hint": rpcSensitiveCanary}}}
	}
	update := func(name string) {
		emit(map[string]any{"type": "available_commands_update", "commands": commands(name)})
	}
	sourceCommands := func(replaced bool) []map[string]any {
		sources := []any{"builtin", "extension", "file", "custom", "skill", "mcp_prompt", "future", nil, true, false, 42, 1.5, map[string]any{"kind": "builtin"}, []string{"builtin"}, "", " builtin", "Builtin"}
		if replaced {
			sources[0], sources[1], sources[2], sources[3] = "extension", "file", "extension", "future"
			sources[6], sources[7], sources[8] = "builtin", "skill", "mcp_prompt"
		}
		entries := make([]map[string]any, 0, len(sources)+1)
		for index, source := range sources {
			entries = append(entries, map[string]any{
				"name":    fmt.Sprintf("source-%d", index),
				"aliases": []string{fmt.Sprintf("alias-%d", index)},
				"source":  source,
			})
		}
		return append(entries, map[string]any{"name": "opaque command", "aliases": []string{"opaque\talias"}})
	}
	switch command["type"] {
	case "negotiate_protocol":
		if mode == "startup" {
			update("startup")
		}
		if mode == "unicode" {
			update("\U0001f469\u200d\U0001f4bb")
		}
		if mode == "spaced" {
			update("code review")
		}
		if mode == "sources" {
			emit(map[string]any{"type": "available_commands_update", "commands": sourceCommands(false)})
		}
		return false
	case "get_state":
		emit(response(map[string]any{"sessionId": "session-one"}))
	case "get_available_commands":
		fixtureCatalogQueryCount++
		data := map[string]any{"commands": commands("queried")}
		reply := response(data)
		switch mode {
		case "empty":
			data["commands"] = []any{}
		case "discovery":
			// Enough paced notifications to overflow an undrained event queue.
			for range 256 {
				emit(map[string]any{"type": "discovery_notice", "private": rpcSensitiveCanary})
				time.Sleep(time.Millisecond)
			}
			data["commands"] = []map[string]any{
				{"name": "shake", "aliases": []string{"reset_context"}, "source": "builtin", "description": "Native context reset"},
				{"name": "custom", "source": "extension", "description": rpcSensitiveCanary},
			}
		case "sources":
			data["commands"] = sourceCommands(fixtureCatalogQueryCount > 1)
		case "unicode":
			data["commands"] = []map[string]any{{
				"name":    "\U0001f469\u200d\U0001f4bb",
				"aliases": []string{"code\u200cname", "word\u2060joiner"},
				"source":  "file",
			}}
		case "spaced":
			data["commands"] = []map[string]any{{
				"name":    "code review",
				"aliases": []string{"code\treview", "code\nreview"},
				"source":  "file",
			}}
		case "unsupported":
			reply["success"] = false
			reply["error"] = "Unknown command: get_available_commands"
		case "rejected":
			reply["success"] = false
			reply["error"] = rpcSensitiveCanary
		case "transport":
			os.Exit(0)
		case "missing":
			delete(data, "commands")
		case "null":
			data["commands"] = nil
		case "invalid_name":
			data["commands"] = []any{map[string]any{"name": "/invalid"}}
		case "invalid_alias":
			data["commands"] = []any{map[string]any{"name": "valid", "aliases": []any{42}}}
		case "null_alias":
			data["commands"] = []any{map[string]any{"name": "valid", "aliases": nil}}
		case "update_first":
			update("updated")
		case "deferred", "deferred_rejected":
			if mode == "deferred_rejected" {
				reply["success"] = false
				reply["error"] = rpcSensitiveCanary
			}
			fixtureCatalogPending = reply
			emit(map[string]any{"type": "catalog_waiting"})
			return true
		}
		emit(reply)
	case "catalog_release":
		if fixtureCatalogPending != nil {
			emit(fixtureCatalogPending)
			fixtureCatalogPending = nil
		}
		emit(response(map[string]any{"queries": fixtureCatalogQueryCount}))
	case "catalog_publish":
		update(command["name"].(string))
		emit(response(nil))
	case "catalog_publish_sources":
		emit(map[string]any{"type": "available_commands_update", "commands": sourceCommands(command["replaced"].(bool))})
		emit(response(nil))
	case "catalog_session":
		emit(map[string]any{"type": "session_info_update", "sessionId": command["sessionId"], "title": rpcSensitiveCanary})
		emit(response(nil))
	case "catalog_malformed_update":
		emit(map[string]any{"type": "available_commands_update", "commands": []any{map[string]any{"name": 42}}})
	default:
		return false
	}
	return true
}

func catalogFixture(t *testing.T, mode string) *Client {
	t.Helper()
	t.Setenv("OMP_TEST_CATALOG_MODE", mode)
	return fixtureClient(t)
}

func catalogCall(t *testing.T, client *Client, command string, fields map[string]any) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := client.Call(ctx, command, fields)
	if err != nil {
		t.Fatalf("catalog fixture control failed: %v", err)
	}
	return data
}

func catalogRefresh(t *testing.T, client *Client) (uint64, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return client.RefreshCommandCatalog(ctx)
}

type catalogRefreshResult struct {
	epoch uint64
	err   error
}

func startCatalogRefresh(t *testing.T, client *Client, ctx context.Context) <-chan catalogRefreshResult {
	t.Helper()
	finished := make(chan catalogRefreshResult, 1)
	go func() {
		epoch, err := client.RefreshCommandCatalog(ctx)
		finished <- catalogRefreshResult{epoch: epoch, err: err}
	}()
	if event := nextSessionEvent(t, client); event["type"] != "catalog_waiting" {
		t.Fatal("catalog query did not reach the subprocess")
	}
	return finished
}

func finishCatalogRefresh(t *testing.T, finished <-chan catalogRefreshResult) (uint64, error) {
	t.Helper()
	select {
	case result := <-finished:
		return result.epoch, result.err
	case <-time.After(5 * time.Second):
		t.Fatal("catalog refresh did not finish")
		return 0, nil
	}
}

func fixtureDiscoveryWrite(name, value string) {
	dir := os.Getenv("OMP_TEST_DISCOVERY_DIR")
	if dir == "" {
		return
	}
	file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		os.Exit(3)
	}
	if _, err := file.WriteString(value + "\n"); err != nil {
		os.Exit(3)
	}
	if err := file.Close(); err != nil {
		os.Exit(3)
	}
}

func fixtureDiscoveryStart() {
	fixtureDiscoveryWrite("starts", strconv.Itoa(os.Getpid()))
	for _, arg := range os.Args[1:] {
		if arg == "--no-session" {
			return
		}
	}
	fixtureDiscoveryWrite("history", "persistent session")
}

func fixtureDiscoveryRecord(command map[string]any) {
	if kind, ok := command["type"].(string); ok {
		fixtureDiscoveryWrite("requests", kind)
	}
}

func fixtureDiscoveryFinish() {
	if os.Getenv("OMP_TEST_DISCOVERY_DIR") != "" && os.Getenv("OMP_TEST_CATALOG_MODE") == "discovery" {
		// Shutdown may replace the live catalog but must not mutate the returned snapshot.
		fmt.Println(`{"type":"available_commands_update","commands":[{"name":"shutdown_only","source":"builtin"}]}`)
	}
	fixtureDiscoveryWrite("closed", "stdin EOF")
}

func discoveryFixture(t *testing.T, mode string) Config {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("OMP_TEST_DISCOVERY_DIR", dir)
	t.Setenv("OMP_TEST_CATALOG_MODE", mode)
	return Config{Binary: binary, CWD: dir}
}

func assertDiscoveryReaped(t *testing.T, cfg Config) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cfg.CWD, "starts"))
	if err != nil {
		t.Fatal("discovery subprocess did not record its start")
	}
	starts := strings.Fields(string(data))
	if len(starts) != 1 {
		t.Fatal("discovery did not own exactly one subprocess")
	}
	pid, err := strconv.Atoi(starts[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Fatalf("discovery returned before reaping its subprocess: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.CWD, "history")); !os.IsNotExist(err) {
		t.Fatal("ephemeral discovery created persistent session history")
	}
	requests, err := os.ReadFile(filepath.Join(cfg.CWD, "requests"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, request := range strings.Fields(string(requests)) {
		if request != "set_ask_dialog" && request != "negotiate_protocol" && request != "get_available_commands" {
			t.Fatal("discovery submitted a task or performed unrelated RPC work")
		}
	}
}

func TestDiscoverCommandsReturnsOwnedReadySnapshot(t *testing.T) {
	for _, mode := range []string{"discovery", "empty"} {
		t.Run(mode, func(t *testing.T) {
			cfg := discoveryFixture(t, mode)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			catalog, err := DiscoverCommands(ctx, cfg, testRPCLogger())
			if err != nil || catalog.State != CatalogReady {
				t.Fatalf("discovery did not return a ready catalog: %v", err)
			}
			assertDiscoveryReaped(t, cfg)
			if _, err := os.Stat(filepath.Join(cfg.CWD, "closed")); err != nil {
				t.Fatal("discovery did not close its owned input before returning")
			}
			if mode == "empty" {
				if len(catalog.commands) != 0 {
					t.Fatal("empty ready catalog gained commands")
				}
				return
			}
			for _, name := range []string{"shake", "reset_context"} {
				if !catalog.HasBuiltinCommand(name) || catalog.CommandDescription(name) == "" {
					t.Fatal("discovery lost builtin names, aliases, or descriptions during shutdown")
				}
			}
			if !catalog.HasExtensionCommand("custom") || catalog.HasCommand("shutdown_only") {
				t.Fatal("owned shutdown mutated the retained discovery snapshot")
			}
		})
	}
}

func TestDiscoverCommandsFailuresReapOwnedProcess(t *testing.T) {
	for _, mode := range []string{"rejected", "unsupported", "missing", "invalid_alias", "transport", "startup_failure"} {
		t.Run(mode, func(t *testing.T) {
			cfg := discoveryFixture(t, mode)
			if mode == "startup_failure" {
				t.Setenv("OMP_TEST_RPC_EOF_BEFORE_READY", "1")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			catalog, err := DiscoverCommands(ctx, cfg, logger)
			if err == nil || catalog.State == CatalogReady || len(catalog.commands) != 0 {
				t.Fatal("failed discovery exposed a usable catalog")
			}
			if strings.Contains(err.Error(), rpcSensitiveCanary) || strings.Contains(logs.String(), rpcSensitiveCanary) {
				t.Fatal("discovery leaked native diagnostics")
			}
			assertDiscoveryReaped(t, cfg)
		})
	}
}

func TestDiscoverCommandsCancellationReapsOwnedProcess(t *testing.T) {
	for _, phase := range []string{"startup", "query"} {
		t.Run(phase, func(t *testing.T) {
			cfg := discoveryFixture(t, "deferred")
			if phase == "startup" {
				t.Setenv("OMP_TEST_DISCOVERY_WAIT_READY", "1")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			finished := make(chan error, 1)
			go func() {
				_, err := DiscoverCommands(ctx, cfg, testRPCLogger())
				finished <- err
			}()
			deadline := time.After(5 * time.Second)
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			waiting := true
			for waiting {
				select {
				case err := <-finished:
					t.Fatalf("discovery returned before cancellation: %v", err)
				case <-deadline:
					t.Fatal("discovery did not reach the cancellation fixture")
				case <-ticker.C:
					if phase == "startup" {
						_, err := os.Stat(filepath.Join(cfg.CWD, "waiting"))
						waiting = err != nil
					} else {
						data, _ := os.ReadFile(filepath.Join(cfg.CWD, "requests"))
						waiting = !strings.Contains(string(data), "get_available_commands\n")
					}
				}
			}
			cancel()
			select {
			case err := <-finished:
				if err == nil || ClassifyError(err) != "cancelled" {
					t.Fatal("cancelled discovery did not report cancellation")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled discovery did not join its owned subprocess")
			}
			assertDiscoveryReaped(t, cfg)
		})
	}
}

func TestEphemeralLifecycleRejectsConflictingSelectionsBeforeStart(t *testing.T) {
	for _, mode := range []string{"resume", "discover_resume", "args"} {
		t.Run(mode, func(t *testing.T) {
			cfg := discoveryFixture(t, "empty")
			cfg.NoSession = true
			if mode == "args" {
				cfg.Args = []string{"--no-session"}
			} else {
				cfg.Resume = "saved-session"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var err error
			if mode == "discover_resume" {
				cfg.NoSession = false
				_, err = DiscoverCommands(ctx, cfg, testRPCLogger())
			} else {
				var client *Client
				client, err = Start(ctx, cfg, testRPCLogger())
				if client != nil {
					_ = client.Close()
				}
			}
			if err == nil {
				t.Fatal("conflicting or user-owned lifecycle selection was accepted")
			}
			if _, err := os.Stat(filepath.Join(cfg.CWD, "starts")); !os.IsNotExist(err) {
				t.Fatal("invalid lifecycle selection launched a subprocess")
			}
		})
	}
}

func TestCommandCatalogDescriptionNormalization(t *testing.T) {
	for _, test := range []struct {
		name        string
		description string
		want        string
	}{
		{"whitespace-and-controls", " \t\r\n\x00 First\u00a0\u2003line\u2028next\x1b\x7fword \n", "First line next word"},
		{"empty", "", ""},
		{"only-separators", "\t\x00\u2029\x7f ", ""},
		{"ascii-limit", strings.Repeat("a", 256), strings.Repeat("a", 256)},
		{"ascii-truncation", strings.Repeat("a", 257), strings.Repeat("a", 256)},
		{"bmp-limit", strings.Repeat("界", 257), strings.Repeat("界", 256)},
		{"supplementary-limit", strings.Repeat("😀", 129), strings.Repeat("😀", 128)},
		{"no-split-surrogate-pair", strings.Repeat("a", 255) + "😀tail", strings.Repeat("a", 255)},
		{"separator-at-limit", strings.Repeat("a", 254) + "\n b", strings.Repeat("a", 254) + " b"},
		{"no-trailing-separator", strings.Repeat("a", 255) + "\n b", strings.Repeat("a", 255)},
		{"large-description", strings.Repeat("a", 1<<20), strings.Repeat("a", 256)},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"commands": []map[string]any{{
				"name": "native", "source": "builtin", "aliases": []string{"alias"}, "description": test.description,
			}}})
			if err != nil {
				t.Fatal(err)
			}
			commands, err := parseCommandCatalog(raw)
			if err != nil {
				t.Fatal(err)
			}
			catalog := CommandCatalog{State: CatalogReady, commands: commands}
			for _, name := range []string{"native", "alias"} {
				got := catalog.CommandDescription(name)
				if got != test.want || len(utf16.Encode([]rune(got))) > 256 || strings.ContainsFunc(got, func(char rune) bool {
					return unicode.IsControl(char) || (unicode.IsSpace(char) && char != ' ')
				}) {
					t.Fatal("catalog description was not normalized within its UTF-16 bound")
				}
			}
		})
	}
}

func TestCommandCatalogMenuUsage(t *testing.T) {
	raw := []byte(`{"commands":[
		{"source":"builtin","name":"reload","aliases":["refresh"],"description":"Reload","input":{"hint":"[tree] [keep]"},"subcommands":[{"name":"tree"},{"name":"keep"}]},
		{"source":"builtin","name":"session","description":"Manage session","input":{"hint":"[info|delete|pin [account]|unpin]"},"subcommands":[{"name":"info"},{"name":"delete"},{"name":"pin","usage":"[account]"},{"name":"unpin"}]},
		{"source":"builtin","name":"mode","input":{"hint":"<subcommand>"},"subcommands":[{"name":"get"},{"name":"set","usage":"<name>"}],"description":"Mode"},
		{"source":"file","name":"format","input":{"hint":"[json  | text]"},"description":"Format | output"},
		{"source":"builtin","name":"many","input":{"hint":"<subcommand>"},"subcommands":[{"name":"a"},{"name":"b"},{"name":"c"},{"name":"d"},{"name":"e"},{"name":"f"}],"description":"Many"},
		{"source":"builtin","name":"only","input":{"hint":"[path]"}},
		{"source":"skill","name":"skill:demo","input":{"hint":"arguments"},"description":"Original skill"},
		{"source":"custom","name":"missing","description":"Original custom"},
		{"source":"builtin","name":"unmarked","subcommands":[{"name":"get"},{"name":"set"}],"description":"Original summary"},
		{"source":"builtin","name":"optional","input":{"hint":"[subcommand]"},"subcommands":[{"name":"get"},{"name":"set"}],"description":"Optional mode"},
		{"source":"mcp_prompt","name":"broken","input":{"hint":42},"subcommands":false,"description":"Still callable"},
		{"source":"extension","name":"denied","input":{"hint":"<hidden>"},"description":"Hidden"}
	]}`)
	commands, err := parseCommandCatalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	catalog := CommandCatalog{State: CatalogReady, commands: commands}
	for name, want := range map[string]string{
		"reload": "[tree] [keep] - Reload", "refresh": "[tree] [keep] - Reload",
		"session":  "[info|pin [account]|unpin] - Manage session",
		"unmarked": "Original summary", "optional": "[get|set] - Optional mode",
		"mode": "<get|set <name>> - Mode", "format": "[json|text] - Format | output",
		"many": "<subcommand> - Many", "only": "[path]",
		"skill:demo": "Original skill", "missing": "Original custom", "broken": "Still callable", "denied": "",
	} {
		got := catalog.CommandDescription(name)
		if got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

func TestCommandCatalogCompactHintDeduplication(t *testing.T) {
	input := json.RawMessage(`{"hint":"[on|off]"}`)
	for description, want := range map[string]string{
		"[on | off]":                "[on|off]",
		"[on | off] - Select A | B": "[on|off] - Select A | B",
		"[on|off] - Select A | B":   "[on|off] - Select A | B",
		"Select A | B":              "[on|off] - Select A | B",
	} {
		got := commandMenuDescription("mode", description, input, nil)
		if got != want {
			t.Errorf("menu for %q = %q, want %q", description, got, want)
		}
	}
}

func TestCommandCatalogFitsDescriptionAfterHintDeduplication(t *testing.T) {
	input := json.RawMessage(`{"hint":"[on|off]"}`)
	body := strings.Repeat("界", 245)
	got := commandMenuDescription("mode", "[on | off] - "+body+"extra", input, nil)
	if got != "[on|off] - "+body {
		t.Fatalf("deduplication lost the end of the description: %q", got)
	}
	for _, size := range []int{252, 253, 254, 255, 256} {
		hint := strings.Repeat("x", size)
		input, err := json.Marshal(map[string]string{"hint": hint})
		if err != nil {
			t.Fatal(err)
		}
		got := commandMenuDescription("mode", "𐐀text", input, nil)
		if got != hint {
			t.Fatalf("%d-unit hint left a separator without a complete character: %q", size, got)
		}
	}
}

func TestCommandCatalogSessionDeleteIsAnExactOption(t *testing.T) {
	choices := json.RawMessage(`[{"name":"delete"},{"name":"undelete"},{"name":"delete-history"}]`)
	for _, hint := range []string{"[subcommand]", "[DELETE|undelete|delete-history]", "[undelete|delete-history]"} {
		input, err := json.Marshal(map[string]string{"hint": hint})
		if err != nil {
			t.Fatal(err)
		}
		metadata := choices
		if hint == "[undelete|delete-history]" {
			metadata = nil
		}
		got := commandMenuDescription("session", "Session", input, metadata)
		if got != "[undelete|delete-history] - Session" {
			t.Errorf("hint %q: %q", hint, got)
		}
	}
}

func TestCommandCatalogSessionDescriptionDoesNotRestoreDelete(t *testing.T) {
	input := json.RawMessage(`{"hint":"[info|delete|pin]"}`)
	for description, want := range map[string]string{
		"[info|delete|pin] - Manage session":       "[info|pin] - Manage session",
		"[info | delete | pin] - Manage A | B":     "[info|pin] - Manage A | B",
		"[info | delete | pin]\t-\nManage session": "[info|pin] - Manage session",
		"[info|delete|pin]":                        "[info|pin]",
		"[info|pin] - Manage session":              "[info|pin] - Manage session",
		"Manage A | B":                             "[info|pin] - Manage A | B",
	} {
		got := commandMenuDescription("session", description, input, nil)
		if got != want {
			t.Errorf("description %q: got %q, want %q", description, got, want)
		}
	}
}

func TestCommandCatalogSessionExpandedDescription(t *testing.T) {
	choices := json.RawMessage(`[{"name":"info"},{"name":"delete"},{"name":"pin"}]`)
	for _, tc := range []struct{ hint, description, want string }{
		{"[subcommand]", "[info|delete|pin] - Manage session", "[info|pin] - Manage session"},
		{"<subcommand>", "<info | delete | pin> - Manage A | B", "<info|pin> - Manage A | B"},
		{"[subcommand]", "[info|delete|pin]", "[info|pin]"},
		{"[subcommand]", "[subcommand] - Manage session", "[info|pin] - Manage session"},
		{"[subcommand]", "[info|pin] - Manage session", "[info|pin] - Manage session"},
		{"[subcommand]", "See [info|delete|pin] in OMP", "[info|pin] - See [info|delete|pin] in OMP"},
	} {
		input, err := json.Marshal(map[string]string{"hint": tc.hint})
		if err != nil {
			t.Fatal(err)
		}
		got := commandMenuDescription("session", tc.description, input, choices)
		if got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.description, got, tc.want)
		}
	}
}

func TestCommandCatalogSessionExpandedUsagePreservesArguments(t *testing.T) {
	choices := json.RawMessage(`[{"name":"info"},{"name":"delete"},{"name":"pin","usage":"[account]"},{"name":"unpin"}]`)
	input := json.RawMessage(`{"hint":"[subcommand]"}`)
	got := commandMenuDescription("session", "[info | delete | pin [account] | unpin] - Manage session", input, choices)
	if got != "[info|pin [account]|unpin] - Manage session" {
		t.Fatalf("structured usage was duplicated or lost arguments: %q", got)
	}
}

func TestCommandCatalogSessionWithoutStructuredOptions(t *testing.T) {
	for _, tc := range []struct{ hint, raw, want string }{
		{"[info|delete|pin|unpin]", "", "[info|pin|unpin]"},
		{"<delete | undelete | delete-history>", "[]", "<undelete|delete-history>"},
		{"[info|DELETE]", "null", "[info]"},
		{"[info|delete|pin [account]|unpin]", "", "[subcommand]"},
		{"[delete]", "", "[subcommand]"},
		{"[delete|a|b|c|d|e]", "", "[subcommand]"},
		{"[info|delete|pin]", `false`, "[subcommand]"},
		{"[info|delete|pin]", `[{"name":"info"},{"name":"delete"}]`, "[info]"},
		{"[info|delete|pin]", `[{"name":"delete"}]`, "[subcommand]"},
	} {
		input, err := json.Marshal(map[string]string{"hint": tc.hint})
		if err != nil {
			t.Fatal(err)
		}
		got := commandMenuDescription("session", "Session", input, json.RawMessage(tc.raw))
		if got != tc.want+" - Session" {
			t.Errorf("%s with %q: got %q, want %q", tc.hint, tc.raw, got, tc.want)
		}
	}
}

func TestCommandCatalogSubcommandLimitCountsFilteredEntries(t *testing.T) {
	input := json.RawMessage(`{"hint":"[subcommand]"}`)
	five := `[{"name":"delete"},{"name":"a"},{"name":"b"},{"name":"c"},{"name":"d"}`
	for _, tc := range []struct{ extra, want string }{
		{"", "[a|b|c|d] - Session"},
		{`,{"name":"e"}`, "[subcommand] - Session"},
		{strings.Repeat(`,{"name":"extra"}`, 4091), "[subcommand] - Session"},
	} {
		raw := json.RawMessage(five + tc.extra + "]")
		got := commandMenuDescription("session", "Session", input, raw)
		if got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestCommandCatalogHintUTF16Limits(t *testing.T) {
	for _, char := range []string{"界", "𐐀"} {
		width := len(utf16.Encode([]rune(char)))
		hint := "[" + strings.Repeat(char, 254/width) + "]"
		for _, suffix := range []string{"", "x"} {
			input, err := json.Marshal(map[string]string{"hint": hint + suffix})
			if err != nil {
				t.Fatal(err)
			}
			want := hint
			if suffix != "" {
				want = "Original"
			}
			got := commandMenuDescription("native", "Original", input, nil)
			if got != want {
				t.Errorf("hint at %d units: got %q, want %q", 256+len(suffix), got, want)
			}
		}
		option := strings.Repeat(char, 128/width)
		input := json.RawMessage(`{"hint":"[subcommand]"}`)
		for _, suffix := range []string{"", "x"} {
			choices, err := json.Marshal([]map[string]string{{"name": option + suffix}})
			if err != nil {
				t.Fatal(err)
			}
			want := "[" + option + "] - Select"
			if suffix != "" {
				want = "[subcommand] - Select"
			}
			got := commandMenuDescription("native", "Select", input, choices)
			if got != want {
				t.Errorf("choices at %d units: got %q, want %q", 128+len(suffix), got, want)
			}
		}
	}
}

func TestCommandCatalogHintRefreshAndLength(t *testing.T) {
	client := &Client{}
	description := strings.Repeat("界", 255) + "𐐀"
	payload := func(hint string) []byte {
		return []byte(fmt.Sprintf(`{"commands":[{"name":"native","source":"builtin","description":%q,"input":{"hint":%q}}]}`, description, hint))
	}
	err := client.receiveCommandCatalogUpdate(payload("[first]"))
	if err != nil {
		t.Fatal(err)
	}
	before := client.CommandCatalog()
	query := &commandCatalogQuery{epoch: before.Epoch, updateRevision: client.catalogUpdateRevision}
	success := true
	err = client.receiveCommandCatalogResponse(query, envelope{Success: &success, Data: payload("<second>")})
	if err != nil {
		t.Fatal(err)
	}
	after := client.CommandCatalog()
	got := after.CommandDescription("native")
	if after.Revision <= before.Revision || !strings.HasPrefix(before.CommandDescription("native"), "[first] - ") || got != "<second> - "+strings.Repeat("界", 245) {
		t.Fatalf("hint-only update lost its prefix or exceeded Telegram's bound: %q", got)
	}
}

func TestCommandCatalogOptionalDescriptionsDoNotRejectCommands(t *testing.T) {
	for _, description := range []string{"", `,"description":null`, `,"description":true`, `,"description":42`, `,"description":[]`, `,"description":{"text":"private"}`} {
		commands, err := parseCommandCatalog([]byte(`{"commands":[{"name":"native","source":"file","aliases":["alias"]` + description + `}]}`))
		if err != nil {
			t.Fatal("optional description rejected a valid catalog")
		}
		catalog := CommandCatalog{State: CatalogReady, commands: commands}
		for _, name := range []string{"native", "alias"} {
			if !catalog.HasExecutableCommand(name) || catalog.CommandDescription(name) != "" {
				t.Fatal("invalid optional description changed command authorization or became visible")
			}
		}
	}
}

func TestCommandCatalogDescriptionsRespectSourceAndState(t *testing.T) {
	for _, source := range []string{"builtin", "file", "custom", "skill", "mcp_prompt", "extension", "future", ""} {
		for _, name := range []string{"native", "autoresearch"} {
			raw, err := json.Marshal(map[string]any{"commands": []map[string]any{{
				"name": name, "source": source, "aliases": []string{"alias"}, "description": " Advertised\nsummary ",
			}}})
			if err != nil {
				t.Fatal(err)
			}
			commands, err := parseCommandCatalog(raw)
			if err != nil {
				t.Fatal(err)
			}
			catalog := CommandCatalog{State: CatalogReady, commands: commands}
			for _, command := range []string{name, "alias", "absent"} {
				want := ""
				if catalog.HasExecutableCommand(command) {
					want = "Advertised summary"
				}
				if catalog.CommandDescription(command) != want || commands[command].description != want {
					t.Fatal("description was omitted for an executable command or retained for a denied command")
				}
				for _, state := range []CommandCatalogState{CatalogUnknown, CatalogUnsupported} {
					unavailable := catalog
					unavailable.State = state
					if unavailable.CommandDescription(command) != "" {
						t.Fatal("unavailable catalog exposed a description")
					}
				}
			}
		}
	}
}

func TestCommandCatalogDescriptionCollisionsFollowSourcePriority(t *testing.T) {
	for _, raw := range []string{
		`{"commands":[{"name":"first","source":"builtin","aliases":["shared"],"description":"allowed"},{"name":"shared","source":"extension","description":"denied"}]}`,
		`{"commands":[{"name":"shared","source":"builtin","description":"allowed"},{"name":"last","source":"extension","aliases":["shared"],"description":"denied"}]}`,
	} {
		commands, err := parseCommandCatalog([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		catalog := CommandCatalog{State: CatalogReady, commands: commands}
		if !catalog.HasExtensionCommand("shared") || catalog.HasExecutableCommand("shared") || catalog.CommandDescription("shared") != "" || commands["shared"].description != "" {
			t.Fatal("a displaced source left behind its authorization or description")
		}
	}
	commands, err := parseCommandCatalog([]byte(`{"commands":[{"name":"shared","source":"extension","description":"denied"},{"name":"last","source":"builtin","aliases":["shared","last"],"description":"allowed"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	catalog := CommandCatalog{State: CatalogReady, commands: commands}
	if !catalog.HasBuiltinCommand("shared") || catalog.CommandDescription("shared") != "allowed" || catalog.CommandDescription("last") != "allowed" {
		t.Fatal("a winning executable alias did not replace the prior source and description")
	}
}

func TestCommandCatalogDescriptionChangesAdvanceRevisionWithoutMutatingSnapshots(t *testing.T) {
	payload := func(description string) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"commands": []map[string]any{{
			"name": "native", "source": "builtin", "aliases": []string{"alias"}, "description": description,
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	client := &Client{}
	if err := client.receiveCommandCatalogUpdate(payload(" First\nsummary ")); err != nil {
		t.Fatal(err)
	}
	initial := client.CommandCatalog()
	query := &commandCatalogQuery{epoch: initial.Epoch, updateRevision: client.catalogUpdateRevision}
	success := true
	if err := client.receiveCommandCatalogResponse(query, envelope{Success: &success, Data: payload("First summary")}); err != nil {
		t.Fatal(err)
	}
	if client.CommandCatalog().Revision != initial.Revision {
		t.Fatal("equivalent normalized description changed the catalog revision")
	}
	if err := client.receiveCommandCatalogResponse(query, envelope{Success: &success, Data: payload("Second summary")}); err != nil {
		t.Fatal(err)
	}
	queried := client.CommandCatalog()
	if queried.Revision <= initial.Revision || queried.Epoch != initial.Epoch {
		t.Fatal("description-only query change did not advance the catalog revision")
	}
	if err := client.receiveCommandCatalogUpdate(payload("Third summary")); err != nil {
		t.Fatal(err)
	}
	updated := client.CommandCatalog()
	if updated.Revision <= queried.Revision {
		t.Fatal("description update did not advance the catalog revision")
	}
	client.InvalidateCommandCatalog()
	for _, name := range []string{"native", "alias"} {
		if initial.CommandDescription(name) != "First summary" || queried.CommandDescription(name) != "Second summary" || updated.CommandDescription(name) != "Third summary" {
			t.Fatal("later catalog changes mutated a retained description snapshot")
		}
		if client.CommandCatalog().CommandDescription(name) != "" {
			t.Fatal("invalidated catalog exposed a retained description")
		}
	}
}

func TestCommandCatalogInitialUpdateAndImmutableSnapshots(t *testing.T) {
	client := catalogFixture(t, "startup")
	initial := client.CommandCatalog()
	if initial.State != CatalogReady || !initial.HasCommand("startup") || !initial.HasCommand("alias") || initial.HasCommand("/startup") || !initial.HasExtensionCommand("startup") || !initial.HasExtensionCommand("alias") || initial.HasBuiltinCommand("startup") {
		t.Fatal("startup catalog was not available before Start returned")
	}
	// get_state establishes the initial identity without erasing the startup update.
	catalogCall(t, client, "get_state", nil)
	if !client.CommandCatalog().HasCommand("startup") {
		t.Fatal("initial session identity erased startup catalog")
	}
	catalogCall(t, client, "catalog_publish", map[string]any{"name": "second"})
	catalogCall(t, client, "catalog_publish", map[string]any{"name": "third"})
	current := client.CommandCatalog()
	if !current.HasCommand("third") || current.HasCommand("second") || !initial.HasCommand("startup") || initial.HasCommand("third") || !current.HasExtensionCommand("third") || !initial.HasExtensionCommand("startup") || initial.HasExtensionCommand("third") {
		t.Fatal("catalog replacement mutated a retained snapshot")
	}
	// These older notifications are deliberately consumed only after both updates.
	for range 3 {
		if event := nextSessionEvent(t, client); event["type"] != "available_commands_update" || !client.CommandCatalog().HasCommand("third") {
			t.Fatal("delayed worker notification regressed the authoritative snapshot")
		}
	}
	if _, err := catalogRefresh(t, client); err != nil || !client.CommandCatalog().HasCommand("queried") {
		t.Fatalf("query did not replace the catalog: %v", err)
	}
	if !initial.HasCommand("startup") || !initial.HasExtensionCommand("alias") || !client.CommandCatalog().HasExtensionCommand("queried") {
		t.Fatal("query mutated a retained snapshot")
	}
}

func TestCommandCatalogSourceRecognitionAndReplacement(t *testing.T) {
	client := catalogFixture(t, "sources")
	initial := client.CommandCatalog()
	assertSources := func(snapshot CommandCatalog, replaced bool) {
		t.Helper()
		if snapshot.State != CatalogReady {
			t.Fatal("source catalog was not ready")
		}
		iterated := make(map[string]bool)
		for name := range snapshot.ExecutableCommands {
			if iterated[name] {
				t.Fatalf("executable iterator repeated command %q", name)
			}
			iterated[name] = true
		}
		expectedCount := 0
		for index := range 17 {
			builtin := (!replaced && index == 0) || (replaced && index == 6)
			extension := (!replaced && index == 1) || (replaced && (index == 0 || index == 2))
			executable := index == 4 || index == 5 || (!replaced && (index == 0 || index == 2 || index == 3)) || (replaced && (index == 1 || index == 6 || index == 7 || index == 8))
			for _, name := range []string{fmt.Sprintf("source-%d", index), fmt.Sprintf("alias-%d", index)} {
				if !snapshot.HasCommand(name) || snapshot.HasBuiltinCommand(name) != builtin || snapshot.HasExtensionCommand(name) != extension || snapshot.HasExecutableCommand(name) != executable {
					t.Fatalf("advertised command %q lost its source classification after replacement=%t", name, replaced)
				}
				wantSkill := name == fmt.Sprintf("source-%d", index) && (index == 4 || replaced && index == 7)
				if snapshot.HasSkillCommand(name) != wantSkill {
					t.Fatalf("wrong canonical skill classification for %q after replacement=%t", name, replaced)
				}
				if iterated[name] != executable {
					t.Fatalf("executable iterator changed source whitelist for %q after replacement=%t", name, replaced)
				}
				if executable {
					expectedCount++
				}
			}
		}
		if len(iterated) != expectedCount {
			t.Fatal("executable iterator included unadvertised or unknown-source commands")
		}
		for _, name := range []string{"opaque command", "opaque\talias"} {
			if !snapshot.HasCommand(name) || snapshot.HasBuiltinCommand(name) || snapshot.HasExtensionCommand(name) || snapshot.HasExecutableCommand(name) {
				t.Fatal("source-less opaque command lost lookup or gained a known source")
			}
		}
		for _, name := range []string{"absent", "/source-0", "/alias-1"} {
			if snapshot.HasCommand(name) || snapshot.HasBuiltinCommand(name) || snapshot.HasExtensionCommand(name) || snapshot.HasExecutableCommand(name) {
				t.Fatal("unadvertised command gained recognition")
			}
		}
	}
	assertSources(initial, false)
	var yielded int
	initial.ExecutableCommands(func(string) bool {
		yielded++
		return false
	})
	if yielded != 1 {
		t.Fatal("executable iterator ignored early termination")
	}
	for _, state := range []CommandCatalogState{CatalogUnknown, CatalogUnsupported} {
		unavailable := initial
		unavailable.State = state
		unavailable.ExecutableCommands(func(string) bool {
			t.Fatal("unavailable catalog yielded executable commands")
			return true
		})
		for index := range 17 {
			for _, name := range []string{fmt.Sprintf("source-%d", index), fmt.Sprintf("alias-%d", index)} {
				if unavailable.HasCommand(name) || unavailable.HasBuiltinCommand(name) || unavailable.HasExtensionCommand(name) || unavailable.HasExecutableCommand(name) {
					t.Fatal("unavailable catalog retained source recognition")
				}
			}
		}
	}
	if _, err := catalogRefresh(t, client); err != nil {
		t.Fatalf("malformed-source discovery query failed: %v", err)
	}
	assertSources(client.CommandCatalog(), false)
	assertSources(initial, false)
	if _, err := catalogRefresh(t, client); err != nil {
		t.Fatalf("source discovery query failed: %v", err)
	}
	current := client.CommandCatalog()
	if current.Revision <= initial.Revision || current.Epoch != initial.Epoch {
		t.Fatal("source replacement did not advance within the same catalog scope")
	}
	assertSources(current, true)
	assertSources(initial, false)
	if event := nextSessionEvent(t, client); event["type"] != "available_commands_update" {
		t.Fatal("source update notification was lost")
	}
	assertSources(client.CommandCatalog(), true)
	catalogCall(t, client, "catalog_publish_sources", map[string]any{"replaced": false})
	updated := client.CommandCatalog()
	if updated.Revision <= current.Revision || updated.Epoch != current.Epoch {
		t.Fatal("source update did not advance within the same catalog scope")
	}
	assertSources(updated, false)
	assertSources(current, true)
	assertSources(initial, false)
	if event := nextSessionEvent(t, client); event["type"] != "available_commands_update" {
		t.Fatal("source replacement update notification was lost")
	}
	assertSources(client.CommandCatalog(), false)
	client.InvalidateCommandCatalog()
	invalidated := client.CommandCatalog()
	invalidated.ExecutableCommands(func(string) bool {
		t.Fatal("invalidated catalog yielded executable commands")
		return true
	})
	for index := range 17 {
		for _, name := range []string{fmt.Sprintf("source-%d", index), fmt.Sprintf("alias-%d", index)} {
			if invalidated.HasCommand(name) || invalidated.HasBuiltinCommand(name) || invalidated.HasExtensionCommand(name) || invalidated.HasExecutableCommand(name) {
				t.Fatal("invalidated catalog retained source recognition")
			}
		}
	}
	assertSources(current, true)
	assertSources(updated, false)
	assertSources(initial, false)
}

func TestCommandCatalogUnicodeNamesAndAliasesRemainAvailable(t *testing.T) {
	client := catalogFixture(t, "unicode")
	name := "\U0001f469\u200d\U0001f4bb"
	if snapshot := client.CommandCatalog(); snapshot.State != CatalogReady || !snapshot.HasCommand(name) {
		t.Fatal("startup update rejected a native Unicode command name")
	}
	if _, err := catalogRefresh(t, client); err != nil {
		t.Fatalf("Unicode command query failed: %v", err)
	}
	snapshot := client.CommandCatalog()
	for _, command := range []string{name, "code\u200cname", "word\u2060joiner"} {
		if !snapshot.HasCommand(command) || snapshot.HasBuiltinCommand(command) {
			t.Fatalf("native Unicode command %q lost exact lookup or enabled builtin syntax", command)
		}
	}
	updated := "updated\u200cname"
	catalogCall(t, client, "catalog_publish", map[string]any{"name": updated})
	if current := client.CommandCatalog(); !current.HasCommand(updated) || current.HasCommand(name) {
		t.Fatal("Unicode update did not replace the available commands")
	}
	catalogCall(t, client, "get_state", nil)
}

func TestCommandCatalogOpaqueNamesDoNotTerminateRuntime(t *testing.T) {
	client := catalogFixture(t, "spaced")
	if initial := client.CommandCatalog(); initial.State != CatalogReady || !initial.HasCommand("code review") {
		t.Fatal("startup catalog rejected a native name containing a space")
	}
	if _, err := catalogRefresh(t, client); err != nil {
		t.Fatalf("native names prevented catalog discovery: %v", err)
	}
	queried := client.CommandCatalog()
	for _, name := range []string{"code review", "code\treview", "code\nreview"} {
		if !queried.HasCommand(name) || queried.HasBuiltinCommand(name) {
			t.Fatalf("opaque native name %q lost lookup or enabled builtin syntax", name)
		}
	}
	updated := " next command "
	catalogCall(t, client, "catalog_publish", map[string]any{"name": updated})
	current := client.CommandCatalog()
	if !current.HasCommand(updated) || current.HasCommand("next command") || current.HasCommand("code review") {
		t.Fatal("catalog update normalized names or failed to replace the snapshot")
	}
	catalogCall(t, client, "get_state", nil)
}

func TestCommandCatalogInvalidNameTypePreservesSnapshotAndFailsClient(t *testing.T) {
	client := catalogFixture(t, "startup")
	retained := client.CommandCatalog()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := client.Call(ctx, "catalog_malformed_update", nil)
	if err == nil || ClassifyError(err) != "protocol" || !retained.HasCommand("startup") || !client.CommandCatalog().HasCommand("startup") {
		t.Fatalf("invalid name type failed to preserve discovery and fail the client: %v", err)
	}
}

func TestCommandCatalogQueryCannotOverwriteWireUpdate(t *testing.T) {
	client := catalogFixture(t, "update_first")
	if _, err := catalogRefresh(t, client); err != nil {
		t.Fatal(err)
	}
	if snapshot := client.CommandCatalog(); snapshot.State != CatalogReady || !snapshot.HasCommand("updated") || snapshot.HasCommand("queried") {
		t.Fatal("query response overwrote the update received first")
	}
	if event := nextSessionEvent(t, client); event["type"] != "available_commands_update" || !client.CommandCatalog().HasCommand("updated") {
		t.Fatal("catalog update notification was lost")
	}
}

func TestCommandCatalogUpdateIsVisibleWhileQueryPending(t *testing.T) {
	client := catalogFixture(t, "deferred")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := startCatalogRefresh(t, client, ctx)
	catalogCall(t, client, "catalog_publish", map[string]any{"name": "live"})
	if !client.CommandCatalog().HasCommand("live") {
		t.Fatal("catalog update waited for query completion")
	}
	select {
	case result := <-finished:
		t.Fatalf("fixture query unexpectedly completed: %v", result.err)
	default:
	}
	catalogCall(t, client, "catalog_release", nil)
	if _, err := finishCatalogRefresh(t, finished); err != nil || !client.CommandCatalog().HasCommand("live") {
		t.Fatalf("late query regressed live catalog: %v", err)
	}
}

func TestCommandCatalogSessionScopeFencesResponses(t *testing.T) {
	for _, scope := range []string{"explicit", "session_event", "session_event_then_update"} {
		t.Run(scope, func(t *testing.T) {
			client := catalogFixture(t, "deferred")
			catalogCall(t, client, "get_state", nil)
			catalogCall(t, client, "catalog_publish", map[string]any{"name": "old"})
			nextSessionEvent(t, client)
			retained := client.CommandCatalog()
			id := client.ID()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			finished := startCatalogRefresh(t, client, ctx)
			if scope == "explicit" {
				client.InvalidateCommandCatalog()
			} else {
				catalogCall(t, client, "catalog_session", map[string]any{"sessionId": "session-two"})
			}
			if snapshot := client.CommandCatalog(); snapshot.State != CatalogUnknown || snapshot.HasCommand("old") || snapshot.Epoch <= retained.Epoch || client.ID() != id {
				t.Fatal("scope change failed to invalidate discovery without replacing client")
			}
			if scope == "session_event_then_update" {
				catalogCall(t, client, "catalog_publish", map[string]any{"name": "new"})
			}
			catalogCall(t, client, "catalog_release", nil)
			if _, err := finishCatalogRefresh(t, finished); err != nil {
				t.Fatal(err)
			}
			snapshot := client.CommandCatalog()
			if snapshot.HasCommand("queried") || !retained.HasCommand("old") {
				t.Fatal("stale query crossed scope or invalidation mutated retained snapshot")
			}
			if scope == "session_event_then_update" {
				if !snapshot.HasCommand("new") {
					t.Fatal("old response erased the new session update")
				}
				// Deliver the old-session change notification after the newer catalog.
				nextSessionEvent(t, client)
				nextSessionEvent(t, client)
				if !client.CommandCatalog().HasCommand("new") {
					t.Fatal("delayed scope notification erased current catalog")
				}
			} else if snapshot.State != CatalogUnknown {
				t.Fatal("stale response populated invalidated catalog")
			}
		})
	}
}

func TestCommandCatalogSameSessionUpdatePreservesDiscovery(t *testing.T) {
	client := catalogFixture(t, "startup")
	catalogCall(t, client, "get_state", nil)
	catalogCall(t, client, "catalog_session", map[string]any{"sessionId": "session-one"})
	if !client.CommandCatalog().HasCommand("startup") {
		t.Fatal("title-only session update erased discovery")
	}
}

// Block entry before query selection so a session transition can win deterministically.
type catalogEntryContext struct {
	context.Context
	entering chan struct{}
	proceed  <-chan struct{}
}

func (ctx catalogEntryContext) Err() error {
	select {
	case ctx.entering <- struct{}{}:
	default:
	}
	select {
	case <-ctx.proceed:
	case <-ctx.Context.Done():
	}
	return ctx.Context.Err()
}

func TestCommandCatalogRejectionCreatedAfterSessionTransition(t *testing.T) {
	client := catalogFixture(t, "deferred_rejected")
	catalogCall(t, client, "get_state", nil)
	callerEpoch := client.CommandCatalog().Epoch
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entering := make(chan struct{}, 1)
	proceed := make(chan struct{})
	finished := make(chan catalogRefreshResult, 1)
	go func() {
		epoch, err := client.RefreshCommandCatalog(catalogEntryContext{Context: ctx, entering: entering, proceed: proceed})
		finished <- catalogRefreshResult{epoch: epoch, err: err}
	}()
	select {
	case <-entering:
	case <-ctx.Done():
		t.Fatal("refresh did not reach the query-entry gate")
	}
	catalogCall(t, client, "catalog_session", map[string]any{"sessionId": "session-two"})
	if event := nextSessionEvent(t, client); event["type"] != "session_info_update" {
		t.Fatal("session transition notification was lost")
	}
	current := client.CommandCatalog()
	if current.Epoch == callerEpoch || current.SessionID != "session-two" {
		t.Fatal("session did not transition before query selection")
	}
	close(proceed)
	if event := nextSessionEvent(t, client); event["type"] != "catalog_waiting" {
		t.Fatal("new-session query did not reach the subprocess")
	}
	catalogCall(t, client, "catalog_release", nil)
	epoch, err := finishCatalogRefresh(t, finished)
	if ClassifyError(err) != "rejected" || epoch != current.Epoch || epoch == callerEpoch {
		t.Fatalf("current-session rejection was assigned an old scope: epoch=%d current=%d caller=%d err=%v", epoch, current.Epoch, callerEpoch, err)
	}
	if snapshot := client.CommandCatalog(); snapshot.Epoch != epoch || snapshot.State != CatalogUnknown || snapshot.SessionID != "session-two" {
		t.Fatal("current-session rejection changed discovery or lost its rejection scope")
	}
}

func TestCommandCatalogRejectionJoinedAfterSessionTransition(t *testing.T) {
	client := catalogFixture(t, "deferred_rejected")
	catalogCall(t, client, "get_state", nil)
	oldEpoch := client.CommandCatalog().Epoch
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := startCatalogRefresh(t, client, ctx)
	catalogCall(t, client, "catalog_session", map[string]any{"sessionId": "session-two"})
	nextSessionEvent(t, client)
	catalogCall(t, client, "catalog_publish", map[string]any{"name": "new"})
	nextSessionEvent(t, client)
	current := client.CommandCatalog()
	if current.Epoch == oldEpoch || current.SessionID != "session-two" || !current.HasCommand("new") {
		t.Fatal("new session discovery was not established while the old query remained pending")
	}
	waiting := make(chan struct{}, 1)
	joined := make(chan catalogRefreshResult, 1)
	go func() {
		epoch, err := client.RefreshCommandCatalog(catalogWaitContext{Context: ctx, waiting: waiting})
		joined <- catalogRefreshResult{epoch: epoch, err: err}
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("new-session caller did not join the pending query")
	}
	data := catalogCall(t, client, "catalog_release", nil)
	for _, waiter := range []<-chan catalogRefreshResult{finished, joined} {
		epoch, err := finishCatalogRefresh(t, waiter)
		if ClassifyError(err) != "rejected" || epoch != oldEpoch || epoch == current.Epoch {
			t.Fatalf("old rejection could retire the newer session: epoch=%d old=%d current=%d err=%v", epoch, oldEpoch, current.Epoch, err)
		}
	}
	var counts struct {
		Queries int `json:"queries"`
	}
	if json.Unmarshal(data, &counts) != nil || counts.Queries != 1 {
		t.Fatal("joining an old-scope rejection issued an overlapping query")
	}
	if snapshot := client.CommandCatalog(); snapshot.Epoch != current.Epoch || snapshot.Revision != current.Revision || !snapshot.HasCommand("new") {
		t.Fatal("old rejection changed the newer session catalog")
	}
}

type catalogWaitContext struct {
	context.Context
	waiting chan struct{}
}

func (ctx catalogWaitContext) Done() <-chan struct{} {
	select {
	case ctx.waiting <- struct{}{}:
	default:
	}
	return ctx.Context.Done()
}

func TestCommandCatalogCancellationDoesNotOverlapDiscovery(t *testing.T) {
	for _, kind := range []string{"cancelled", "deadline"} {
		t.Run(kind, func(t *testing.T) {
			client := catalogFixture(t, "deferred")
			client.InvalidateCommandCatalog()
			queryEpoch := client.CommandCatalog().Epoch
			var ctx context.Context
			var cancel context.CancelFunc
			wantErr := context.Canceled
			if kind == "deadline" {
				ctx, cancel = context.WithTimeout(context.Background(), time.Second)
				wantErr = context.DeadlineExceeded
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			finished := startCatalogRefresh(t, client, ctx)
			if kind == "cancelled" {
				cancel()
			}
			if epoch, err := finishCatalogRefresh(t, finished); !errors.Is(err, wantErr) || epoch != queryEpoch {
				t.Fatalf("refresh lost cancellation or its query scope: epoch=%d want=%d err=%v", epoch, queryEpoch, err)
			}
			// An expired waiter does not abandon the sent request or issue another.
			if epoch, err := client.RefreshCommandCatalog(ctx); !errors.Is(err, wantErr) || epoch != 0 {
				t.Fatalf("expired refresh selected a query: epoch=%d err=%v", epoch, err)
			}
			// A live concurrent waiter must join discovery, not issue a second request.
			waitCtx, stopWait := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopWait()
			waiting := make(chan struct{}, 1)
			joined := make(chan catalogRefreshResult, 1)
			go func() {
				epoch, err := client.RefreshCommandCatalog(catalogWaitContext{Context: waitCtx, waiting: waiting})
				joined <- catalogRefreshResult{epoch: epoch, err: err}
			}()
			select {
			case <-waiting:
			case <-waitCtx.Done():
				t.Fatal("concurrent waiter never entered discovery")
			}
			data := catalogCall(t, client, "catalog_release", nil)
			if epoch, err := finishCatalogRefresh(t, joined); err != nil || epoch != queryEpoch {
				t.Fatalf("concurrent refresh did not join the original discovery scope: epoch=%d want=%d err=%v", epoch, queryEpoch, err)
			}
			var counts struct {
				Queries int `json:"queries"`
			}
			if json.Unmarshal(data, &counts) != nil || counts.Queries != 1 || !client.CommandCatalog().HasCommand("queried") {
				t.Fatal("cancellation overlapped discovery or lost its late response")
			}
		})
	}
}

func TestCommandCatalogEmptyUnsupportedAndFailures(t *testing.T) {
	for _, mode := range []string{"empty", "unsupported", "rejected", "transport", "missing", "null", "invalid_name", "invalid_alias", "null_alias"} {
		t.Run(mode, func(t *testing.T) {
			client := catalogFixture(t, mode)
			if snapshot := client.CommandCatalog(); snapshot.State != CatalogUnknown || snapshot.HasCommand("queried") {
				t.Fatal("discovery was not initially unknown")
			}
			_, err := catalogRefresh(t, client)
			snapshot := client.CommandCatalog()
			switch mode {
			case "empty":
				if err != nil || snapshot.State != CatalogReady || snapshot.HasCommand("queried") || snapshot.HasCommand("alias") {
					t.Fatalf("ready empty catalog was conflated with unavailable: %v", err)
				}
			case "unsupported":
				if err != nil || snapshot.State != CatalogUnsupported {
					t.Fatalf("explicit unsupported rejection not recognized: %v", err)
				}
			case "rejected":
				if err == nil || ClassifyError(err) != "rejected" || strings.Contains(err.Error(), "SECRET") || snapshot.State != CatalogUnknown {
					t.Fatalf("ordinary rejection mistaken for unsupported or leaked diagnostics: %v", err)
				}
			case "transport":
				if err == nil || snapshot.State != CatalogUnknown {
					t.Fatal("transport failure mistaken for unsupported")
				}
			default:
				if err == nil || ClassifyError(err) != "protocol" || snapshot.State != CatalogUnknown {
					t.Fatalf("malformed catalog did not fail as protocol: %v", err)
				}
			}
			if mode == "empty" || mode == "unsupported" || mode == "rejected" {
				catalogCall(t, client, "prompt", map[string]any{"message": "ordinary prompt"})
			}
		})
	}
}

func TestCommandCatalogLogsExcludeRecognitionAndMetadata(t *testing.T) {
	for _, mode := range []string{"startup", "rejected", "invalid_alias"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OMP_TEST_CATALOG_MODE", mode)
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			logger, output := bufferedRPCLogger("json")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client, err := Start(ctx, Config{Binary: binary}, logger)
			if err != nil {
				t.Fatal(err)
			}
			catalogCall(t, client, "catalog_publish", map[string]any{"name": "SECRET_CATALOG_NAME"})
			_, _ = client.RefreshCommandCatalog(ctx)
			_ = client.Close()
			if logs := output.String(); strings.Contains(logs, "SECRET") || strings.Contains(logs, "Authorization") || strings.Contains(logs, "https://api.telegram.org") {
				t.Fatal("catalog recognition, description, or native rejection leaked into logs")
			}
		})
	}
}
