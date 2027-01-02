package bridge

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"omp-telegram/internal/config"
	"omp-telegram/internal/logging"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

const testAppVersion = "dev-latest (abcdef012345)"
const replyTruncatedNotice = "Reply truncated because it exceeded the Telegram display budget."

func requireStoreOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sameBindingIdentity(left, right store.Binding) bool {
	left.LastUsedAt = 0
	right.LastUsedAt = 0
	return left == right
}

func testLogs(t *testing.T) *logging.Registry {
	t.Helper()
	logs, err := logging.New(io.Discard, logging.Options{Level: "info", Format: "text"})
	if err != nil {
		t.Fatal(err)
	}
	return logs
}

func testBridge(t *testing.T, b *Bridge) *Bridge {
	t.Helper()
	logs := testLogs(t)
	b.log = logs.Logger(logging.Bridge)
	b.telegramLog = logs.Logger(logging.Telegram)
	b.storeLog = logs.Logger(logging.Store)
	b.mediaLog = logs.Logger(logging.Media)
	b.rpcLog = logs.Logger(logging.RPC)
	return b
}

func testWorker(t *testing.T, w *worker) *worker {
	t.Helper()
	if w.b == nil {
		w.b = testBridge(t, &Bridge{})
	} else if w.b.log == nil {
		w.b = testBridge(t, w.b)
	}
	if w.log == nil {
		w.log = w.b.log.With("chat_id", w.key.chat, "thread_id", w.key.thread)
	}
	if w.operations == nil {
		w.operations = make(chan operationResult, 1)
	}
	if w.topicRenameResults == nil {
		w.topicRenameResults = make(chan topicRenameResult, 1)
	}
	return w
}

func waitOperation(t *testing.T, w *worker) operationResult {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case result := <-w.operations:
			if result.kind == "research_admission" || result.kind == "reply_status" {
				w.operationReturned(result)
				w.dispatch()
				continue
			}
			return result
		case result := <-w.nativeCatalog.results:
			w.commandCatalogFinished(result)
			w.dispatch()
		case <-timer.C:
			t.Fatal("operation did not complete")
			return operationResult{}
		}
	}
}

func newTestTelegram(t *testing.T) *telegram.Client {
	return telegram.New("fake", testLogs(t).Logger(logging.Telegram))
}

// This subprocess speaks RPC to exercise the real pipe and actor boundaries.
func recordFixtureRPCOrder(command string) {
	path := os.Getenv("OMP_TELEGRAM_FIXTURE_RPC_ORDER")
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(2)
	}
	_, writeErr := fmt.Fprintln(file, command)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		os.Exit(2)
	}
}

func fixtureHoldsRPC(kind string) bool {
	return os.Getenv("OMP_TELEGRAM_FIXTURE_HOLD_RPC") == kind
}

func fixtureRejectsRPC(kind string) bool {
	return os.Getenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC") == kind
}

type fixtureRPCTraceEntry struct {
	pid, kind, payload string
}

func recordFixtureRPCTrace(kind, payload string) {
	path := os.Getenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE")
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(2)
	}
	_, writeErr := fmt.Fprintf(file, "%d\t%s\t%s\n", os.Getpid(), kind, payload)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		os.Exit(2)
	}
}

func fixtureRPCTrace(path string) []fixtureRPCTraceEntry {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text := strings.TrimSuffix(string(data), "\n")
	if text == "" {
		return nil
	}
	var entries []fixtureRPCTraceEntry
	for _, line := range strings.Split(text, "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) == 3 {
			entries = append(entries, fixtureRPCTraceEntry{pid: fields[0], kind: fields[1], payload: fields[2]})
		}
	}
	return entries
}

func waitFixtureRPCOrder(t *testing.T, path, command string) {
	t.Helper()
	waitFor(t, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		for _, line := range strings.Split(string(data), "\n") {
			if line == command {
				return true
			}
		}
		return false
	})
}

func waitFixtureRPCTrace(t *testing.T, path, kind, payload string) fixtureRPCTraceEntry {
	t.Helper()
	var match fixtureRPCTraceEntry
	waitFor(t, func() bool {
		for _, entry := range fixtureRPCTrace(path) {
			if entry.kind == kind && entry.payload == payload {
				match = entry
				return true
			}
		}
		return false
	})
	return match
}

func waitForFixtureFile(path string) {
	for {
		_, err := os.Stat(path)
		if err == nil {
			return
		}
		if !errors.Is(err, os.ErrNotExist) {
			os.Exit(2)
		}
		time.Sleep(time.Millisecond)
	}
}

// Migration behavior is opt-in so ordinary RPC fixtures retain their wire format.
type bridgeMigrationFixture struct {
	mode        string
	file        string
	id          string
	workspace   string
	holdEntries bool
}

func newBridgeMigrationFixture(mode, file, id string) *bridgeMigrationFixture {
	data, err := os.ReadFile(file)
	if err != nil {
		os.Exit(2)
	}
	var header struct {
		CWD string `json:"cwd"`
	}
	if json.Unmarshal(bytes.SplitN(data, []byte{'\n'}, 2)[0], &header) != nil {
		os.Exit(2)
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(2)
		}
		if _, err := f.WriteString("\n"); err != nil {
			os.Exit(2)
		}
		if f.Close() != nil {
			os.Exit(2)
		}
	}
	return &bridgeMigrationFixture{mode: mode, file: file, id: id, workspace: header.CWD}
}

func (f *bridgeMigrationFixture) append(entry any) {
	file, err := os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(2)
	}
	if json.NewEncoder(file).Encode(entry) != nil || file.Sync() != nil || file.Close() != nil {
		os.Exit(2)
	}
}

func (f *bridgeMigrationFixture) entries() ([]json.RawMessage, []json.RawMessage, any) {
	data, err := os.ReadFile(f.file)
	if err != nil {
		os.Exit(2)
	}
	entries, messages := []json.RawMessage{}, []json.RawMessage{}
	var leaf any
	for _, line := range bytes.Split(bytes.TrimSuffix(data, []byte{'\n'}), []byte{'\n'})[1:] {
		var entry struct {
			ID      string          `json:"id"`
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(line, &entry) != nil {
			os.Exit(2)
		}
		entries = append(entries, json.RawMessage(line))
		leaf = entry.ID
		if len(entry.Message) != 0 {
			messages = append(messages, entry.Message)
		}
	}
	return entries, messages, leaf
}

func (f *bridgeMigrationFixture) command(cmd, resp map[string]any, emit func(any), file, id, model *string) bool {
	typ, _ := cmd["type"].(string)
	switch typ {
	case "handoff":
		recordFixtureRPCTrace("handoff", f.id)
		if f.mode == "handoff-hold" {
			return true
		}
		f.append(map[string]any{"type": "compaction", "id": "handoff-summary", "parentId": nil, "method": "handoff", "summary": "Synthetic handoff summary.\nPreserve the next task and its constraints."})
		resp["data"] = map[string]any{}
	case "get_entries":
		recordFixtureRPCTrace(typ, f.id)
		if f.mode == "setup-fail" {
			resp["success"], resp["error"] = false, "fixture reload unavailable"
			emit(resp)
			return true
		}
		if f.holdEntries {
			recordFixtureRPCTrace("migration_waiting", f.id)
			return true
		}
		entries, _, leaf := f.entries()
		resp["data"] = map[string]any{"entries": entries, "leafId": leaf}
	case "get_messages":
		recordFixtureRPCTrace(typ, f.id)
		_, messages, _ := f.entries()
		resp["data"] = map[string]any{"messages": messages}
	case "prompt":
		text, _ := cmd["message"].(string)
		budgetPrefix := "/" + omp.MigrationHandoffCommand + " "
		if strings.HasPrefix(text, budgetPrefix) {
			var request struct {
				Action, MigrationID, SourceSessionID, Workspace string
			}
			if json.Unmarshal([]byte(strings.TrimPrefix(text, budgetPrefix)), &request) != nil || request.SourceSessionID != f.id || request.Workspace != f.workspace {
				os.Exit(2)
			}
			recordFixtureRPCTrace("budget_"+request.Action, f.id)
			if f.mode == "budget-restore-fail" && request.Action == "restore" {
				resp["success"], resp["error"] = false, "fixture budget restore unavailable"
			}
			emit(resp)
			return true
		}
		prefix := "/" + omp.MigrationCommand + " "
		if !strings.HasPrefix(text, prefix) {
			return false
		}
		recordFixtureRPCTrace("migration_command", f.id)
		var request omp.MigrationRequest
		if json.Unmarshal([]byte(strings.TrimPrefix(text, prefix)), &request) != nil || request.SourceSessionID != f.id || request.Workspace != f.workspace {
			os.Exit(2)
		}
		f.id = fmt.Sprintf("11111111-2222-4333-8444-%012x", os.Getpid())
		f.file = filepath.Join(filepath.Dir(f.file), f.id+".jsonl")
		newFile, err := os.OpenFile(f.file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			os.Exit(2)
		}
		if newFile.Close() != nil {
			os.Exit(2)
		}
		f.append(map[string]any{"type": "session", "id": f.id, "cwd": f.workspace})
		f.append(map[string]any{"type": "model_change", "id": "model", "parentId": nil, "model": "fixture/" + *model})
		f.append(map[string]any{"type": "message", "id": "seed", "parentId": "model", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": request.Summary}}}})
		*file, *id = f.file, f.id
		recordFixtureRPCTrace("new_session", f.id)
		if f.mode != "setup-fail" && f.mode != "no-marker" {
			hash := request.SummarySHA256
			if f.mode == "hash-mismatch" {
				hash = strings.Repeat("0", 64)
			}
			f.append(map[string]any{"type": "custom", "id": "marker", "parentId": "seed", "customType": omp.MigrationMarkerType, "data": map[string]any{"version": 1, "migrationId": request.MigrationID, "sourceSessionId": request.SourceSessionID, "sourceGeneration": request.SourceGeneration, "targetSessionId": f.id, "workspace": f.workspace, "summaryEntryId": "seed", "summarySha256": hash, "reloadCompleted": true}})
		}
		f.holdEntries = f.mode == "held"
		if f.mode == "model-mismatch" {
			*model = "wrong-model"
		}
		if f.mode == "setup-fail" {
			resp["success"], resp["error"] = false, "fixture migration setup failed"
		}
		emit(resp)
		emit(map[string]any{"type": "prompt_result", "id": cmd["id"], "status": "completed", "agentInvoked": false, "sessionSettled": true})
		return true
	default:
		return false
	}
	emit(resp)
	return true
}

func recordBridgeFixtureTrace(name string, value any) {
	path := os.Getenv(name)
	if path == "" {
		return
	}
	raw, err := json.Marshal(value)
	if err != nil {
		os.Exit(2)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(2)
	}
	_, writeErr := fmt.Fprintln(file, string(raw))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		os.Exit(2)
	}
}

func TestMain(m *testing.M) {
	admissionBinary := os.Getenv("OMP_TELEGRAM_ADMISSION_BINARY")
	if admissionBinary != "" {
		runRealOMPAutoNameAdmissionProxy(admissionBinary)
	}
	if len(os.Args) == 5 && os.Args[1] == "config" && os.Args[2] == "get" && os.Args[4] == "--json" {
		recordBridgeFixtureTrace("OMP_TELEGRAM_FIXTURE_MODEL_TRACE", map[string]string{"key": os.Args[3], "config_files": os.Getenv("PI_CONFIG_FILES")})
		var value any
		switch os.Args[3] {
		case "cycleOrder":
			value = []string{"smol", "default", "slow", "free"}
		case "modelRoles":
			defaultSelector := "fixture/safe:medium"
			alias := os.Getenv("OMP_TELEGRAM_FIXTURE_DEFAULT_ALIAS")
			if alias != "" {
				defaultSelector = "@" + alias
			}
			value = map[string]string{"smol": "fixture/quick:low", "default": defaultSelector, "slow": "fixture/deep:high", "free": "fixture/free:off"}
		default:
			os.Exit(2)
		}
		if json.NewEncoder(os.Stdout).Encode(map[string]any{"key": os.Args[3], "value": value}) != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "acp" {
		runResumeListFixture()
		os.Exit(0)
	}
	if fixtureRenderArgumentIndex() >= 0 {
		runResumeRenderFixture()
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "--mode" {
		recordBridgeFixtureTrace("OMP_TELEGRAM_FIXTURE_ARGV_TRACE", os.Args[3:])
		if marker := os.Getenv("OMP_TELEGRAM_FIXTURE_RPC_START_MARKER"); marker != "" {
			if err := os.WriteFile(marker, []byte("started"), 0600); err != nil {
				os.Exit(2)
			}
		}
		if release := os.Getenv("OMP_TELEGRAM_FIXTURE_RPC_START_RELEASE"); release != "" {
			waitForFixtureFile(release)
		}
		out := json.NewEncoder(os.Stdout)
		var emitMu sync.Mutex
		emit := func(v any) {
			emitMu.Lock()
			defer emitMu.Unlock()
			if out.Encode(v) != nil {
				os.Exit(2)
			}
		}
		root := os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT")
		if dir := fixtureFlagValue("--session-dir"); dir != "" {
			root = dir
		}
		sessionID := fmt.Sprintf("%08x-0000-4000-8000-%012x", os.Getpid(), os.Getpid())
		session := filepath.Join(root, sessionID+".jsonl")
		var resume string
		var reportedAlias string
		model := ""
		noSession := false
		for i, arg := range os.Args {
			if arg == "--no-session" {
				noSession = true
			}
			if arg == "--resume" && i+1 < len(os.Args) {
				resume = os.Args[i+1]
			}
			if arg == "--model" && i+1 < len(os.Args) {
				model = os.Args[i+1]
			}
		}
		if resume != "" {
			if mode := os.Getenv("OMP_TELEGRAM_FIXTURE_RESUME_MODEL"); mode != "" && (model != "@default" || mode == "fail") {
				fmt.Fprintln(os.Stderr, "SessionModelRestoreError: Could not restore model PRIVATE_SAVED_MODEL")
				os.Exit(2)
			}
			if filepath.IsAbs(resume) {
				session = resume
				continuation := os.Getenv("OMP_TELEGRAM_FIXTURE_CONTINUATION")
				if continuation != "" {
					session = continuation
				}
				if resume == os.Getenv("OMP_TELEGRAM_FIXTURE_ABSOLUTE_RESUME_ALIAS_FOR") {
					reportedAlias = os.Getenv("OMP_TELEGRAM_FIXTURE_ABSOLUTE_RESUME_ALIAS")
				}
			} else {
				entries, err := os.ReadDir(root)
				if err != nil {
					os.Exit(2)
				}
				session = ""
				for _, entry := range entries {
					if strings.HasPrefix(strings.ToLower(entry.Name()), strings.ToLower(resume)) {
						session = filepath.Join(root, entry.Name())
						break
					}
				}
				if session == "" {
					os.Exit(2)
				}
			}
			data, err := os.ReadFile(session)
			if err != nil {
				os.Exit(2)
			}
			header := data
			if reportedAlias != "" || os.Getenv("OMP_TELEGRAM_FIXTURE_MIGRATION") != "" {
				header = bytes.SplitN(data, []byte{'\n'}, 2)[0]
			}
			var saved struct {
				ID  string `json:"id"`
				CWD string `json:"cwd"`
			}
			if json.Unmarshal(header, &saved) != nil || os.Chdir(saved.CWD) != nil {
				os.Exit(2)
			}
			if reportedAlias != "" {
				if saved.ID == "" {
					os.Exit(2)
				}
				sessionID = saved.ID
			}
		} else if !noSession {
			err := os.MkdirAll(filepath.Dir(session), 0700)
			if err != nil {
				os.Exit(2)
			}
			cwd, err := os.Getwd()
			if err != nil {
				os.Exit(2)
			}
			data, _ := json.Marshal(map[string]string{"type": "session", "id": sessionID, "cwd": cwd})
			if os.WriteFile(session, data, 0600) != nil {
				os.Exit(2)
			}
		}
		if reportedAlias == "" {
			sessionID = strings.TrimSuffix(filepath.Base(session), ".jsonl")
		}
		if resume != "" && os.Getenv("OMP_TELEGRAM_FIXTURE_RESUME_MODEL") == "identity" {
			sessionID = "ffffffff-ffff-4fff-8fff-ffffffffffff"
		}
		var migrationFixture *bridgeMigrationFixture
		if mode := os.Getenv("OMP_TELEGRAM_FIXTURE_MIGRATION"); mode != "" {
			migrationFixture = newBridgeMigrationFixture(mode, session, sessionID)
			recordFixtureRPCTrace("migration_runtime_start", sessionID)
			if release := os.Getenv("OMP_TELEGRAM_FIXTURE_MIGRATION_START_HOLD"); release != "" {
				recordFixtureRPCTrace("migration_start_waiting", sessionID)
				waitForFixtureFile(release)
			}
		}
		emit(map[string]any{"type": "ready", "protocolVersion": 1, "supportedProtocolVersions": []int{1, 2}, "maxFrameBytes": 1048576, "maxReassembledFrameBytes": 67108864})
		var streaming atomic.Bool
		modelProvider, modelID := "fixture", "safe"
		if resume != "" && os.Getenv("OMP_TELEGRAM_FIXTURE_RESTORED_MODEL") != "" {
			modelID = os.Getenv("OMP_TELEGRAM_FIXTURE_RESTORED_MODEL")
		}
		usageAccount := "PRIVATE_USAGE_ACCOUNT"
		usageAccountReads, usageFlipAfter := 0, 0
		thinkingLevel := "medium"
		configuredThinking := os.Getenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING")
		if configuredThinking == "" {
			configuredThinking = thinkingLevel
		}
		effortCalls := 0
		effortFailureAfter, _ := strconv.Atoi(os.Getenv("OMP_TELEGRAM_FIXTURE_EFFORT_AFTER"))
		fastEnabled, fastActive := false, false
		sessionName := ""
		var contextUsage any
		rootPrompts := 0
		uiReplies := 0
		uiValue := ""
		var uiResponses []map[string]any
		askDialogEnabled := false
		nativeMode := os.Getenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS")
		moveMode := os.Getenv("OMP_TELEGRAM_FIXTURE_MOVE_MODE")
		moveInfoReject := false
		var nativeCommands []map[string]any
		var heldNativeDiscovery map[string]any
		var heldNativeLocalID string
		var planFixture planReviewFixture
		var paused bool
		var pauseCheck string
		var reviewAck map[string]any
		var reviewDialogID string
		const reviewChoice = "Review uncommitted changes"
		fastMode := os.Getenv("OMP_TELEGRAM_FIXTURE_FAST_MODE")
		goalMode := os.Getenv("OMP_TELEGRAM_FIXTURE_GOAL")
		var fixtureGoal map[string]any
		var goalSteerID any
		var heldGoalPause map[string]any
		var heldSessionName map[string]any
		goalStateAction := ""
		if goalMode == "budget" || goalMode == "drop-no-op" {
			fixtureGoal = map[string]any{"id": "fixture-goal", "status": "paused", "objective": "budgeted task", "tokenBudget": 1000, "tokensUsed": 1234, "timeUsedSeconds": 65}
		}
		goalUpdate := func(status string) {
			fixtureGoal["status"] = status
			emit(map[string]any{"type": "goal_updated", "goal": fixtureGoal})
		}
		goalRound := func(text string) {
			msg := map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": text}}}
			emit(map[string]any{"type": "agent_start"})
			emit(map[string]any{"type": "message_end", "message": msg})
			emit(map[string]any{"type": "agent_end", "isTerminal": true, "messages": []any{msg}})
		}
		var heldFastAck map[string]any
		autoNameStateMode, autoNameMode, autoNameBarrierMode := "", "", ""
		var heldAutoNameAck map[string]any
		var heldAutoNameBarrier map[string]any
		if nativeMode != "" {
			nativeCommands = []map[string]any{{"name": "native_local", "source": "builtin"}, {"name": "native_agent", "source": "file"}, {"name": "status", "source": "builtin"}, {"name": "move", "source": "builtin"}, {"name": "wt", "aliases": []string{"worktree"}, "source": "builtin"}, {"name": "session", "source": "builtin"}}
			nativeCommands = append(nativeCommands, map[string]any{"name": "plugin:command", "source": "file"}, map[string]any{"name": "foo", "source": "file"}, map[string]any{"name": "foo:bar", "source": "file"}, map[string]any{"name": "extension_switch", "aliases": []string{"extension_alias", "extension:session"}, "source": "extension"})
		} else {
			nativeCommands = []map[string]any{}
		}
		if migrationFixture != nil {
			nativeCommands = append(nativeCommands,
				map[string]any{"name": omp.MigrationCommand, "source": "extension"},
				map[string]any{"name": omp.MigrationHandoffCommand, "source": "extension"},
			)
		}
		if nativeMode == "skills" {
			nativeCommands = append(nativeCommands,
				map[string]any{"name": "skill:ui-bin-builder", "source": "skill", "description": "Build a gallery", "aliases": []string{"skill:secondary"}},
				map[string]any{"name": "skill:fake", "source": "file"},
				map[string]any{"name": "skill:extension-switch", "source": "extension"},
				map[string]any{"name": "skill:tool/one", "source": "skill"},
				map[string]any{"name": "skill:Mixed", "source": "skill"},
				map[string]any{"name": "skill:" + strings.Repeat("z", 27), "source": "skill"},
			)
		}
		if nativeMode == "hyphens" {
			nativeCommands = append(nativeCommands,
				map[string]any{"name": "reload", "source": "builtin", "aliases": []string{"refresh"}, "description": "Reload context"},
				map[string]any{"name": "build-ui-kit", "source": "builtin"},
				map[string]any{"name": "custom-tool", "source": "custom"},
				map[string]any{"name": "mcp-tool", "source": "mcp_prompt"},
				map[string]any{"name": "unsafe-switch", "source": "extension"},
				map[string]any{"name": "private-tool", "source": "unknown"},
				map[string]any{"name": "build_ui_kit:private", "source": "extension"},
				map[string]any{"name": "plugin:build-ui", "source": "file"},
				map[string]any{"name": "too-" + strings.Repeat("z", 29), "source": "file"},
			)
		}
		if nativeMode == "bootstrap" {
			nativeCommands = []map[string]any{
				{"name": "shake", "aliases": []string{"jiggle", "shake-now"}, "source": "builtin", "description": "Fixture builtin description"},
				{"name": "reload", "aliases": []string{"refresh"}, "source": "builtin", "description": "Reload context"},

				{"name": "workspace-only", "source": "file"},
				{"name": "native_agent", "source": "file", "description": "Workspace command"},
				{"name": "autoresearch", "source": "extension", "description": "Extension command"},
				{"name": "status", "source": "builtin", "description": "Native status"},
				{"name": "move", "source": "builtin", "description": "Move workspace"},
			}
		}
		if nativeMode == "goal" {
			nativeCommands = append(nativeCommands, map[string]any{"name": "loop", "source": "builtin"}, map[string]any{"name": "guided-goal", "source": "builtin"})
		}
		if nativeMode != "fast-missing" {
			source := "builtin"
			if nativeMode == "fast-file" || nativeMode == "fast-extension" {
				source = strings.TrimPrefix(nativeMode, "fast-")
			}
			nativeCommands = append(nativeCommands, map[string]any{"name": "fast", "source": source})
		}
		if nativeMode == "auto-name" {
			nativeCommands = append(nativeCommands, map[string]any{"name": "rename", "source": "builtin"})
		}
		usageMode := os.Getenv("OMP_TELEGRAM_FIXTURE_USAGE_MODE")
		if usageMode != "" && usageMode != "unavailable" {
			nativeCommands = append(nativeCommands, map[string]any{"name": "usage", "source": "builtin"})
		}
		autoresearchFixture := strings.HasPrefix(nativeMode, "autoresearch")
		autoresearchEnabled := os.Getenv("OMP_TELEGRAM_FIXTURE_AUTORESEARCH_MODE") == "on"
		autoresearchState := session + ".autoresearch"
		if saved, err := os.ReadFile(autoresearchState); err == nil {
			autoresearchEnabled = string(saved) == "on"
		}
		var autoresearchRootID string
		autoresearchEntriesMode := ""
		var heldResearchEntries []map[string]any
		var getStateUpdate map[string]any
		getStateUpdateRemaining := 0
		researchPending := false
		researchStateIncomplete := false
		researchControlHold := ""
		researchControlHoldNth := 0
		var heldResearchControl map[string]any
		holdResearchControl := func(phase string) bool {
			if researchControlHold != phase || researchControlHoldNth == 0 {
				return false
			}
			researchControlHoldNth--
			if researchControlHoldNth != 0 {
				return false
			}
			recordFixtureRPCTrace("research_control_waiting", phase)
			return true
		}
		if autoresearchFixture {
			nativeCommands = append(nativeCommands, map[string]any{"name": "autoresearch", "aliases": []string{"research_alias"}, "source": "extension"})
		}
		setAutoresearch := func(enabled bool) {
			autoresearchEnabled = enabled
			mode := "off"
			if enabled {
				mode = "on"
			}
			if !noSession {
				if err := os.WriteFile(autoresearchState, []byte(mode), 0600); err != nil {
					os.Exit(2)
				}
			}
			recordFixtureRPCTrace("autoresearch_mode", mode)
		}
		applyCatalogUpdate := func(update map[string]any) {
			if usage, present := update["contextUsage"]; present {
				contextUsage = usage
			}
			if update["remove"] == true {
				nativeCommands = []map[string]any{}
			}
			if name, ok := update["removeName"].(string); ok {
				for i, command := range nativeCommands {
					if command["name"] == name {
						nativeCommands = append(nativeCommands[:i], nativeCommands[i+1:]...)
						break
					}
				}
			}
			if name, ok := update["addName"].(string); ok {
				nativeCommands = append(nativeCommands, map[string]any{"name": name, "source": "file"})
			}
			if name, ok := update["sourceName"].(string); ok {
				for _, command := range nativeCommands {
					if command["name"] == name {
						if source, present := update["source"]; present {
							command["source"] = source
						} else {
							delete(command, "source")
						}
					}
				}
			}
			if update["newSession"] == true {
				sessionID = "11111111-2222-4333-8444-555555555555"
				session = filepath.Join(root, sessionID+".jsonl")
				cwd, err := os.Getwd()
				if err != nil {
					os.Exit(2)
				}
				data, _ := json.Marshal(map[string]string{"type": "session", "id": sessionID, "cwd": cwd})
				if !noSession && os.WriteFile(session, data, 0600) != nil {
					os.Exit(2)
				}
				emit(map[string]any{"type": "session_info_update", "sessionId": sessionID})
			}
			if update["skipUpdate"] != true {
				emit(map[string]any{"type": "available_commands_update", "commands": nativeCommands})
			}
		}
		floodStartedPath := os.Getenv("OMP_TELEGRAM_FIXTURE_EVENT_FLOOD_STARTED")
		signalFloodStarted := func() {
			err := os.WriteFile(floodStartedPath, nil, 0600)
			if err != nil {
				os.Exit(2)
			}
		}
		scan := bufio.NewScanner(os.Stdin)
		scan.Buffer(make([]byte, 64<<10), (1<<20)+1)
		for scan.Scan() {
			var cmd map[string]any
			if json.Unmarshal(scan.Bytes(), &cmd) != nil {
				continue
			}
			typ, _ := cmd["type"].(string)
			startupUI := os.Getenv("OMP_TELEGRAM_FIXTURE_STARTUP_UI")
			if startupUI != "" {
				recordFixtureRPCTrace("startup_rpc", typ)
			}
			resp := map[string]any{"type": "response", "id": cmd["id"], "command": typ, "success": true}
			if migrationFixture != nil && migrationFixture.command(cmd, resp, emit, &session, &sessionID, &modelID) {
				continue
			}
			handled := planFixture.handle(cmd, resp, emit, session, goalRound)
			if handled {
				continue
			}
			handled = fixtureTan(cmd, resp, emit)
			if handled {
				continue
			}
			switch typ {
			case "negotiate_protocol":
				if startupUI == "" {
					break
				}
				if startupUI != "plain" {
					method := "confirm"
					if startupUI == "select" {
						method = "select"
					}
					emit(map[string]any{"type": "extension_ui_request", "id": "PRIVATE_STARTUP_UI_ID", "method": method,
						"title": "PRIVATE_STARTUP_TITLE", "options": []string{"PRIVATE_STARTUP_OPTION"}, "default": "PRIVATE_STARTUP_DEFAULT", "value": "PRIVATE_STARTUP_VALUE", "secret": "PRIVATE_STARTUP_SECRET"})
					if startupUI == "cancel" {
						emit(map[string]any{"type": "extension_ui_request", "method": "cancel", "targetId": "PRIVATE_STARTUP_UI_ID"})
					}
				}
				recordFixtureRPCTrace("startup_waiting", startupUI)
				if startupUI == "reject" {
					resp["success"], resp["error"] = false, "PRIVATE_STARTUP_REJECTION"
					break
				}
				if startupUI == "disconnect" {
					os.Exit(2)
				}
				continue
			case "set_paused":
				recordFixtureRPCTrace(typ, fmt.Sprint(cmd["paused"]))
				if fixtureRejectsRPC(typ) {
					resp["success"], resp["error"] = false, "PRIVATE_PAUSE_DIAGNOSTIC"
					break
				}
				paused, _ = cmd["paused"].(bool)
				if paused {
					pauseCheck = os.Getenv("OMP_TELEGRAM_FIXTURE_PAUSE_CHECK")
					if fixtureHoldsRPC(typ) {
						continue
					}
					if pauseCheck != "" {
						resp["data"] = map[string]any{"paused": "malformed"}
						break
					}
				}
				emit(map[string]any{"type": "paused_changed", "paused": paused})
				resp["data"] = map[string]any{"paused": paused}
			case "fixture_consumer_overflow":
				for range 256 {
					emit(map[string]any{"type": "message_update", "text": "PRIVATE_CONSUMER_RPC_PAYLOAD"})
				}
				continue
			case "get_context_breakdown":
				if fixtureRejectsRPC(typ) {
					resp["success"], resp["error"] = false, "Unknown command: get_context_breakdown PRIVATE"
				} else {
					resp["data"] = json.RawMessage(fixtureContextBreakdown)
				}
			case "fixture_usage_mode":
				usageMode, _ = cmd["mode"].(string)
			case "fixture_usage_account":
				usageAccount, _ = cmd["account"].(string)
				usageAccountReads, usageFlipAfter = 0, 0
				if after, ok := cmd["flipAfter"].(float64); ok {
					usageFlipAfter = int(after)
				}
			case "get_logout_accounts":
				usageAccountReads++
				if usageFlipAfter > 0 && usageAccountReads == usageFlipAfter {
					usageAccount = "PRIVATE_USAGE_OTHER"
				}
				provider, _ := cmd["providerId"].(string)
				accounts := []map[string]any{}
				if usageAccount != "" {
					accounts = append(accounts, map[string]any{"credentialId": 1, "provider": provider, "label": usageAccount, "detail": "oauth #1", "type": "oauth", "active": true})
				}
				resp["data"] = map[string]any{"accounts": accounts}
				if holdResearchControl("get_logout_accounts") {
					heldResearchControl = resp
					continue
				}
			case "fixture_fast_mode":
				fastMode, _ = cmd["mode"].(string)
			case "fixture_fast_release":
				if heldFastAck != nil {
					if data, present := cmd["data"]; present {
						heldFastAck["data"] = data
					}
					emit(heldFastAck)
					heldFastAck = nil
				}
			case "set_ask_dialog":
				recordFixtureRPCTrace(typ, string(scan.Bytes()))
				if fixtureHoldsRPC(typ) {
					continue
				}
				if fixtureRejectsRPC(typ) {
					resp["success"], resp["error"] = false, "Unknown command: set_ask_dialog"
				} else {
					askDialogEnabled, _ = cmd["enabled"].(bool)
					resp["data"] = map[string]any{"enabled": askDialogEnabled}
				}
			case "set_host_tools":
				recordFixtureRPCTrace(typ, "")
				if fixtureHoldsRPC(typ) {
					continue
				}
				if fixtureRejectsRPC(typ) {
					resp["success"], resp["error"] = false, "PRIVATE_HOST_TOOL_FAILURE"
				}
			case "get_entries":
				recordFixtureRPCTrace("get_entries", "")
				if nativeMode == "autoresearch-entries-error" || autoresearchEntriesMode == "error" {
					resp["success"], resp["error"] = false, "PRIVATE_AUTORESEARCH_ENTRIES_ERROR"
				} else if autoresearchEntriesMode == "malformed" {
					resp["data"] = map[string]any{"entries": "invalid", "leafId": "missing"}
				} else {
					mode := "off"
					if autoresearchEnabled {
						mode = "on"
					}
					resp["data"] = map[string]any{"entries": []any{
						map[string]any{"id": "root", "parentId": nil, "type": "message"},
						map[string]any{"id": "control", "parentId": "root", "type": "custom", "customType": "autoresearch-control", "data": map[string]any{"mode": mode}},
						map[string]any{"id": "other-branch", "parentId": "root", "type": "custom", "customType": "autoresearch-control", "data": map[string]any{"mode": map[bool]string{true: "off", false: "on"}[autoresearchEnabled]}},
					}, "leafId": "control"}
				}
				if autoresearchEntriesMode == "hold" {
					heldResearchEntries = append(heldResearchEntries, resp)
					recordFixtureRPCTrace("entries_waiting", "")
					continue
				}
			case "fixture_research_control_event":
				if event, ok := cmd["event"].(map[string]any); ok {
					emit(event)
				}
			case "fixture_research_control_hold":
				researchControlHold, _ = cmd["phase"].(string)
				researchControlHoldNth = 1
				if nth, ok := cmd["nth"].(float64); ok {
					researchControlHoldNth = int(nth)
				}
			case "fixture_research_control_release":
				if heldResearchControl != nil {
					for _, key := range []string{"status", "agentInvoked", "sessionSettled"} {
						if value, ok := cmd[key]; ok {
							if value == "missing" {
								delete(heldResearchControl, key)
							} else {
								heldResearchControl[key] = value
							}
						}
					}
					emit(heldResearchControl)
					heldResearchControl = nil
				}
			case "fixture_autoresearch_metadata":
				if mode, ok := cmd["mode"].(string); ok {
					setAutoresearch(mode == "on")
				}
				autoresearchEntriesMode, _ = cmd["entriesMode"].(string)
				if pending, ok := cmd["pending"].(bool); ok {
					researchPending = pending
				}
				if incomplete, ok := cmd["incomplete"].(bool); ok {
					researchStateIncomplete = incomplete
				}
				if active, ok := cmd["streaming"].(bool); ok {
					streaming.Store(active)
				}
			case "fixture_auto_name":
				if mode, ok := cmd["stateMode"].(string); ok {
					autoNameStateMode = mode
				}
				if mode, ok := cmd["renameMode"].(string); ok {
					autoNameMode = mode
				}
				if mode, ok := cmd["barrierMode"].(string); ok {
					autoNameBarrierMode = mode
				}
				if cmd["release"] == true && heldAutoNameAck != nil {
					if autoNameMode == "hold-admission" {
						sessionName = "Fixture task title"
						emit(map[string]any{"type": "command_output", "text": "Session renamed to " + sessionName + "."})
					}
					emit(heldAutoNameAck)
					heldAutoNameAck = nil
					if heldAutoNameBarrier != nil {
						cwd, err := os.Getwd()
						if err != nil {
							os.Exit(2)
						}
						emit(map[string]any{"type": "command_output", "text": fmt.Sprintf("Session: %s\nTitle: %s\nCWD: %s", sessionID, sessionName, cwd)})
						emit(heldAutoNameBarrier)
						heldAutoNameBarrier = nil
					}
				}
			case "btw", "btw_cancel", "get_btw_history":
				fixtureBtw(cmd, resp, emit)
				continue
			case "fixture_external_start":
				emit(map[string]any{"type": "agent_start"})
			case "fixture_get_state_update":
				// Count only subsequent get_state calls in this fixture process.
				getStateUpdateRemaining = 1
				if nth, present := cmd["nth"]; present {
					number, ok := nth.(float64)
					if !ok || number < 1 || number != float64(int(number)) {
						os.Exit(2)
					}
					getStateUpdateRemaining = int(number)
				}
				cmd["skipUpdate"] = false
				getStateUpdate = cmd
			case "fixture_autoresearch_release_entries":
				// Return even the expired request's response, in wire order.
				for _, held := range heldResearchEntries {
					emit(held)
				}
				heldResearchEntries = nil
				autoresearchEntriesMode = ""
			case "fixture_autoresearch_settled", "fixture_goal_settled":
				emit(map[string]any{"type": "session_settled"})
			case "fixture_autoresearch_continue":
				if !autoresearchEnabled || streaming.Load() {
					os.Exit(2)
				}
				streaming.Store(true)
				emit(map[string]any{"type": "agent_start"})
			case "fixture_autoresearch_round":
				text, _ := cmd["text"].(string)
				if mode, ok := cmd["mode"].(string); ok {
					setAutoresearch(mode == "on")
				}
				streaming.Store(false)
				emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": text}})
				emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": text}}}})
				emit(map[string]any{"type": "agent_end", "messages": []any{map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": text}}}}})
				if autoresearchRootID != "" {
					emit(map[string]any{"type": "prompt_result", "id": autoresearchRootID, "status": "completed", "agentInvoked": true, "sessionSettled": true})
					autoresearchRootID = ""
				}
				recordFixtureRPCTrace("autoresearch_round", text)
				emit(map[string]any{"type": "session_settled"})
			case "fixture_autoresearch_notify":
				emit(map[string]any{"type": "extension_ui_request", "method": "notify", "message": cmd["message"], "notifyType": "info"})
			case "get_available_commands":
				recordFixtureRPCTrace("catalog_query", "")
				switch nativeMode {
				case "hold", "autoresearch-hold":
					heldNativeDiscovery = resp
					recordFixtureRPCTrace("catalog_waiting", "")
					continue
				case "hold-reject":
					heldNativeDiscovery = resp
					recordFixtureRPCTrace("catalog_waiting", "")
					continue
				case "unsupported":
					resp["success"], resp["error"] = false, "Unknown command: get_available_commands"
				case "fail":
					resp["success"], resp["error"] = false, "fixture command discovery failed"
				default:
					resp["data"] = map[string]any{"commands": nativeCommands}
				}
			case "fixture_catalog_exit":
				os.Exit(0)
			case "fixture_catalog_update":
				applyCatalogUpdate(cmd)
				if heldNativeDiscovery != nil && (nativeMode == "hold-reject" || cmd["releaseQuery"] == true) {
					heldNativeDiscovery["success"], heldNativeDiscovery["error"] = false, "old session discovery rejected"
					emit(heldNativeDiscovery)
					heldNativeDiscovery = nil
				}
			case "fixture_catalog_unsupported":
				if heldNativeDiscovery == nil {
					os.Exit(2)
				}
				nativeMode = "unsupported"
				heldNativeDiscovery["success"], heldNativeDiscovery["error"] = false, "Unknown command: get_available_commands"
				emit(heldNativeDiscovery)
				heldNativeDiscovery = nil
			case "fixture_finish_local":
				status, provided := cmd["status"].(string)
				if !provided {
					status = "completed"
				}
				result := map[string]any{"type": "prompt_result", "id": heldNativeLocalID, "agentInvoked": false, "sessionSettled": true}
				if status != "" {
					result["status"] = status
				}
				if status == "error" {
					result["error"] = map[string]any{"message": "PRIVATE_NATIVE_ERROR", "retryable": false}
				}
				emit(result)
				heldNativeLocalID = ""
			case "fixture_finish_root":
				streaming.Store(false)
				emit(map[string]any{"type": "command_output", "text": "late native output"})
				emit(map[string]any{"type": "agent_end", "messages": []any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "root completed"}}}}})
			case "extension_ui_response":
				uiReplies++
				uiValue, _ = cmd["value"].(string)
				uiResponses = append(uiResponses, cmd)
				recordFixtureRPCTrace("extension_ui_response", string(scan.Bytes()))
				if reviewAck != nil && cmd["id"] == reviewDialogID {
					cancelled := cmd["cancelled"] == true
					if !cancelled && uiValue != reviewChoice {
						os.Exit(2)
					}
					reviewAck["data"] = map[string]any{"agentInvoked": !cancelled}
					emit(reviewAck)
					reviewAck = nil
					if !cancelled {
						goalRound("Review completed for uncommitted changes")
					}
					continue
				}
				if cmd["id"] == "goal-confirm" && cmd["confirmed"] == true {
					goalRound("confirmed extension wake")
				}
				continue
			case "host_tool_result":
				text := "attachment accepted"
				if failed, _ := cmd["isError"].(bool); failed {
					text = "attachment rejected"
					recordFixtureRPCTrace("host_tool_error", fmt.Sprint(cmd["id"]))
				}
				streaming.Store(false)
				emit(map[string]any{"type": "agent_end", "messages": []any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}}}})
				continue
			case "fixture_goal_state_action":
				goalStateAction, _ = cmd["action"].(string)
			case "fixture_goal_release_name":
				emit(heldSessionName)
				heldSessionName = nil
			case "fixture_goal_status_wake":
				emit(map[string]any{"type": "session_info_update", "sessionId": sessionID})
				goalRound("extension wake during final status")
			case "fixture_goal_confirm":
				emit(map[string]any{"type": "extension_ui_request", "id": "goal-confirm", "method": "confirm", "title": "Continue the goal?"})
			case "fixture_goal_begin_completing_wake":
				streaming.Store(true)
				emit(map[string]any{"type": "agent_start"})
				goalUpdate("complete")
			case "fixture_goal_end_completing_wake":
				streaming.Store(false)
				msg := map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "completed in the wake"}}}
				emit(map[string]any{"type": "message_end", "message": msg})
				emit(map[string]any{"type": "agent_end", "isTerminal": true, "messages": []any{msg}})
				fixtureGoal = nil
			case "fixture_goal_release_pause":
				emit(heldGoalPause)
				heldGoalPause = nil
			case "fixture_goal_session_roundtrip":
				emit(map[string]any{"type": "session_info_update", "sessionId": "session-b"})
				goalRound("foreign session text")
				emit(map[string]any{"type": "session_info_update", "sessionId": sessionID})
			case "fixture_goal_complete_live_run", "fixture_goal_drop_live_run":
				streaming.Store(false)
				text := "goal completed despite lost receipt"
				if typ == "fixture_goal_drop_live_run" {
					goalUpdate("dropped")
					fixtureGoal = nil
					text = "partial result before dropping the goal"
				} else {
					goalUpdate("complete")
				}
				msg := map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": text}}}
				emit(map[string]any{"type": "message_end", "message": msg})
				emit(map[string]any{"type": "agent_end", "isTerminal": true, "messages": []any{msg}})
			case "goal":
				if os.Getenv("OMP_TELEGRAM_FIXTURE_GOAL_EXIT") == "1" {
					op, _ := cmd["op"].(string)
					recordFixtureRPCTrace("goal", op)
					os.Exit(2)
				}
				if goalMode != "" {
					op, _ := cmd["op"].(string)
					recordFixtureRPCTrace("goal", op)
					switch op {
					case "create":
						if goalMode == "disabled" || goalMode == "plan-mode" || goalMode == "no-tools" {
							resp["success"] = false
							switch goalMode {
							case "disabled":
								resp["error"] = "Goal mode is disabled (goal.enabled)."
							case "plan-mode":
								resp["error"] = "Exit plan mode before starting a goal."
							case "no-tools":
								resp["error"] = "Goal mode is unavailable in a --no-tools session."
							}
							break
						}
						if goalMode == "foreign" {
							goalRound("turn before activation")
						}
						fixtureGoal = map[string]any{"id": "fixture-goal", "objective": cmd["objective"]}
						goalUpdate("active")
						if goalMode == "rejected" {
							resp["success"], resp["error"] = false, "Goal mode is disabled (goal.enabled)."
							break
						}
						resp["data"] = map[string]any{"goal": fixtureGoal}
						if goalMode == "extension-wake" {
							emit(resp)
							goalRound("back from native extension wake")
							goalUpdate("complete")
							continue
						}
						if goalMode == "foreign" {
							emit(resp)
							goalRound("goal answer")
							goalUpdate("complete")
							continue
						}
						streaming.Store(true)
						emit(map[string]any{"type": "agent_start"})
					case "resume":
						goalUpdate("budget-limited")
						resp["data"] = map[string]any{"goal": fixtureGoal}
					case "pause":
						if goalMode == "pause-completion" || goalMode == "pause-null" {
							if goalMode == "pause-completion" {
								goalRound("extension completed the goal before pause")
								goalUpdate("complete")
							}
							fixtureGoal = nil
							resp["data"] = map[string]any{"goal": nil}
							break
						}
						goalUpdate("paused")
						resp["data"] = map[string]any{"goal": fixtureGoal}
						if goalStateAction == "hold-pause" {
							goalStateAction = ""
							heldGoalPause = resp
							recordFixtureRPCTrace("goal_pause_waiting", "")
							continue
						}
					case "drop":
						if goalMode != "drop-no-op" && fixtureGoal != nil {
							goalUpdate("dropped")
						}
						fixtureGoal = nil
						resp["data"] = map[string]any{"goal": nil}
					}
					break
				}
				resp["success"], resp["error"] = false, "goal unsupported"
				emit(resp)
				continue
			case "get_state":
				if pauseCheck != "" {
					recordFixtureRPCTrace("pause_check", pauseCheck)
					switch pauseCheck {
					case "missing":
						resp["data"] = map[string]any{}
					case "rejected":
						resp["success"], resp["error"] = false, "PRIVATE_STATE_REJECTION"
					case "event":
						emit(map[string]any{"type": "paused_changed", "paused": true})
						resp["data"] = map[string]any{"paused": "invalid"}
					case "off":
						paused = false
						resp["data"] = map[string]any{"paused": paused}
					default:
						resp["data"] = map[string]any{"paused": paused}
					}
					pauseCheck = ""
					break
				}
				if floodStartedPath != "" {
					recordFixtureRPCOrder(typ)
				}
				switch goalStateAction {
				case "hold":
					goalStateAction = ""
					recordFixtureRPCTrace("goal_state_waiting", "")
					continue
				case "old-output":
					goalStateAction = ""
					goalRound("turn before preflight")
				}
				if os.Getenv("OMP_TELEGRAM_FIXTURE_INIT_OVERFLOW") == "1" {
					for range 256 {
						emit(map[string]any{"type": "message_update", "text": "PRIVATE_CONSUMER_RPC_PAYLOAD"})
					}
					continue
				}
				if getStateUpdateRemaining > 0 {
					getStateUpdateRemaining--
					if getStateUpdateRemaining == 0 {
						recordFixtureRPCTrace("get_state_update", "")
						applyCatalogUpdate(getStateUpdate)
						getStateUpdate = nil
					}
				}
				reportedFile := session
				if reportedAlias != "" && session == resume {
					reportedFile = reportedAlias
					recordFixtureRPCTrace("get_state_alias", sessionID+" "+reportedFile)
				}
				resp["data"] = map[string]any{"sessionId": sessionID, "sessionFile": reportedFile, "sessionName": sessionName, "model": map[string]any{"provider": modelProvider, "id": modelID, "headers": map[string]string{"Authorization": "SECRET"}}, "thinkingLevel": thinkingLevel, "fastModeEnabled": fastEnabled, "fastModeActive": fastActive, "systemPrompt": "PRIVATE", "fixtureRootPrompts": rootPrompts, "fixtureUIReplies": uiReplies, "fixtureUIValue": uiValue}
				switch autoNameStateMode {
				case "reject":
					resp["success"], resp["error"] = false, "PRIVATE_STATE_REJECTION"
				case "wrong-session":
					resp["data"].(map[string]any)["sessionId"] = "wrong-session"
				case "malformed-name":
					resp["data"].(map[string]any)["sessionName"] = 1
				case "hold":
					recordFixtureRPCTrace("auto_name_state_waiting", "")
					continue
				}
				levels := os.Getenv("OMP_TELEGRAM_FIXTURE_THINKING_LEVELS")
				if levels != "" {
					resp["data"].(map[string]any)["thinkingLevels"] = json.RawMessage(levels)
					resp["data"].(map[string]any)["configuredThinkingLevel"] = configuredThinking
				}
				resp["data"].(map[string]any)["fixtureUIResponses"] = uiResponses
				resp["data"].(map[string]any)["fixtureAskDialogEnabled"] = askDialogEnabled
				if contextUsage != nil {
					resp["data"].(map[string]any)["contextUsage"] = contextUsage
				}
				resp["data"].(map[string]any)["isStreaming"] = streaming.Load()
				resp["data"].(map[string]any)["isCompacting"] = false
				resp["data"].(map[string]any)["isSettled"] = !streaming.Load()
				resp["data"].(map[string]any)["hasPendingAsyncWork"] = false
				resp["data"].(map[string]any)["queuedMessageCount"] = 0
				if os.Getenv("OMP_TELEGRAM_FIXTURE_GOAL_EXIT") == "1" {
					resp["data"].(map[string]any)["goal"] = nil
				}
				plan := os.Getenv("OMP_TELEGRAM_FIXTURE_PLAN")
				if plan == "unknown-type" {
					resp["data"].(map[string]any)["planModeEnabled"] = "PRIVATE"
				} else if plan != "" && plan != "missing" {
					resp["data"].(map[string]any)["planModeEnabled"] = plan == "on"
				}
				if goalMode != "" {
					resp["data"].(map[string]any)["loop"] = nil
					if goalStateAction == "busy-once" {
						goalStateAction = ""
						resp["data"].(map[string]any)["isSettled"] = false
					}
					var state any
					if fixtureGoal != nil {
						state = map[string]any{"goal": fixtureGoal}
					}
					resp["data"].(map[string]any)["goal"] = state
				}
				if autoresearchFixture {
					resp["data"].(map[string]any)["hasPendingAsyncWork"] = researchPending
					if researchStateIncomplete {
						delete(resp["data"].(map[string]any), "hasPendingAsyncWork")
					}
				}
				switch os.Getenv("OMP_TELEGRAM_FIXTURE_ABORT_STATE") {
				case "pending":
					resp["data"].(map[string]any)["hasPendingAsyncWork"] = true
					resp["data"].(map[string]any)["isSettled"] = false
				case "unknown":
					delete(resp["data"].(map[string]any), "isSettled")
				}
				if holdResearchControl("get_state") {
					heldResearchControl = resp
					continue
				}
			case "set_session_name":
				name, _ := cmd["name"].(string)
				if strings.TrimSpace(name) == "" || modelID == "reject-name" {
					resp["success"] = false
				} else {
					sessionName = strings.TrimSpace(name)
				}
				if os.Getenv("OMP_TELEGRAM_FIXTURE_GOAL_HOLD_NAME") == "1" {
					heldSessionName = resp
					recordFixtureRPCTrace("goal_name_waiting", "")
					continue
				}
			case "handoff":
				if cmd["local"] == true {
					recordFixtureRPCTrace("local_handoff", "")
					if cmd["customInstructions"] != nil {
						resp["success"] = false
					} else if rootPrompts == 0 {
						resp["data"] = nil
					} else {
						resp["data"] = map[string]any{"savedPath": "private-handoff-path"}
					}
				} else if streaming.Load() {
					resp["success"] = false
				} else if cmd["customInstructions"] == "hold" {
					recordFixtureRPCOrder("handoff")
					continue
				} else if cmd["customInstructions"] == "cancel" {
					resp["data"] = nil
				} else if cmd["customInstructions"] == "fail" {
					resp["success"] = false
				} else {
					resp["data"] = map[string]any{}
				}
			case "set_fast_mode":
				enabled, ok := cmd["enabled"].(bool)
				if !ok || (enabled && modelID == "no-fast") || fixtureRejectsRPC(typ) {
					resp["success"] = false
				} else {
					fastEnabled = enabled
					fastActive = enabled && modelID != "fast-fallback"
					recordFixtureRPCTrace(typ, "")
					if fixtureHoldsRPC(typ) {
						recordFixtureRPCOrder(typ)
						continue
					}
					resp["data"] = map[string]bool{"enabled": fastEnabled, "active": fastActive}
				}
			case "set_model":
				if fixtureRejectsRPC(typ) {
					resp["success"] = false
				} else {
					modelProvider, _ = cmd["provider"].(string)
					modelID, _ = cmd["modelId"].(string)
					recordFixtureRPCTrace(typ, "")
					if fixtureHoldsRPC(typ) {
						recordFixtureRPCOrder(typ)
						continue
					}
					resp["data"] = map[string]string{"provider": modelProvider, "id": modelID}
				}
			case "set_thinking_level":
				level, _ := cmd["level"].(string)
				if fixtureRejectsRPC(typ) || modelID == "reject-thinking" {
					resp["success"] = false
				} else {
					if level == "max" {
						configuredThinking = "high"
						thinkingLevel = "high"
					} else {
						configuredThinking = level
						thinkingLevel = level
						if level == "auto" {
							thinkingLevel = "medium"
						}
					}
					recordFixtureRPCTrace(typ, "")
					if fixtureHoldsRPC(typ) {
						recordFixtureRPCOrder(typ)
						continue
					}
				}
			case "abort_and_restore_queue":
				recordFixtureRPCTrace(typ, "")
				if goalMode == "hold-abort" {
					continue
				}
				streaming.Store(false)
				if goalMode == "abort-complete" || goalMode == "abort-error" {
					goalUpdate("complete")
					msg := map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "finished before stop"}}}
					if goalMode == "abort-error" {
						msg["stopReason"], msg["errorMessage"] = "error", "provider unavailable"
					}
					emit(map[string]any{"type": "message_end", "message": msg})
					emit(map[string]any{"type": "agent_end", "isTerminal": true, "messages": []any{msg}})
				} else {
					goalUpdate("paused")
					emit(map[string]any{"type": "agent_end", "messages": []any{map[string]any{"role": "assistant", "stopReason": "aborted"}}})
				}
				if goalSteerID != nil {
					emit(map[string]any{"type": "prompt_result", "id": goalSteerID, "status": "aborted", "agentInvoked": true})
				}
				resp["data"] = map[string]any{"steering": []any{}, "followUp": []any{}}
				if goalMode == "abort-complete" {
					emit(resp)
					goalRound("unowned tail after Stop")
					continue
				}
			case "abort":
				recordFixtureRPCOrder("abort")
				recordFixtureRPCTrace(typ, "")
				if _, ok := cmd["clearQueuedMessages"]; ok {
					os.Exit(2)
				}
				if fixtureRejectsRPC(typ) {
					resp["success"] = false
					break
				}
				if fixtureHoldsRPC(typ) {
					streaming.Store(false)
					continue
				}
				streaming.Store(false)
				emit(resp)
				if os.Getenv("OMP_TELEGRAM_FIXTURE_ABORT_CONTINUES") == "1" {
					emit(map[string]any{"type": "agent_end", "messages": []any{map[string]any{"role": "assistant", "stopReason": "aborted"}}})
					streaming.Store(true)
					emit(map[string]any{"type": "agent_start"})
				} else {
					emit(map[string]any{"type": "agent_end", "messages": []any{}})
				}
				continue
			case "cycle_model":
				os.Exit(2)
			case "prompt":
				text, _ := cmd["message"].(string)
				usageHandled := fixtureReplyUsage(cmd, resp, emit, usageMode, usageAccount)
				if usageHandled {
					continue
				}
				if text == "/effort" {
					recordFixtureRPCTrace("effort_query", "")
					effortCalls++
					mode := os.Getenv("OMP_TELEGRAM_FIXTURE_EFFORT_MODE")
					if mode != "" && effortCalls >= max(1, effortFailureAfter) {
						recordFixtureRPCTrace("effort_failure", mode)
						switch mode {
						case "hold":
							continue
						case "reject":
							resp["success"], resp["error"] = false, "PRIVATE_EFFORT_REJECTION"
						case "missing":
							resp["data"] = map[string]any{"agentInvoked": false}
						case "malformed":
							emit(map[string]any{"type": "command_output", "text": "Thinking: PRIVATE_EFFORT_OUTPUT\nAvailable: unknown"})
							resp["data"] = map[string]any{"agentInvoked": false}
						case "unknown-ack":
							emit(map[string]any{"type": "command_output", "text": "Thinking: " + configuredThinking + "\nAvailable: auto, low"})
						default:
							os.Exit(2)
						}
						emit(resp)
						continue
					}
					emit(map[string]any{"type": "command_output", "text": "Thinking: " + configuredThinking + "\nAvailable: off, minimal, low, medium, high, xhigh, max, auto"})
					resp["data"] = map[string]any{"agentInvoked": false}
					emit(resp)
					continue
				}
				recordFixtureRPCTrace(typ, text)
				if text == "/rename" && nativeMode == "auto-name" {
					resp["data"] = map[string]any{"agentInvoked": false}
					switch autoNameMode {
					case "reject":
						resp["success"], resp["error"] = false, "PRIVATE_RENAME_REJECTION"
					case "hold", "hold-admission":
						heldAutoNameAck = resp
						recordFixtureRPCTrace("auto_name_waiting", "")
						continue
					default:
						sessionName = "Fixture task title"
						emit(map[string]any{"type": "command_output", "text": "Session renamed to " + sessionName + "."})
					}
					emit(resp)
					continue
				}
				if (text == "/plan on" || text == "/plan off") && os.Getenv("OMP_TELEGRAM_FIXTURE_PLAN") != "" {
					// A refusal has the same local ACK as a successful mode change.
					resp["data"] = map[string]any{"agentInvoked": false}
					emit(resp)
					continue
				}
				if text == "/loop off" && nativeMode == "goal" {
					resp["data"] = map[string]any{"agentInvoked": false}
					emit(resp)
					continue
				}
				if text == "/fast" || strings.HasPrefix(text, "/fast ") {
					if _, steered := cmd["streamingBehavior"]; steered {
						os.Exit(2)
					}
					if fastMode == "reject" {
						resp["success"], resp["error"] = false, "PRIVATE_FAST_REJECTION"
						emit(resp)
						continue
					}
					args := strings.TrimSpace(strings.TrimPrefix(text, "/fast"))
					output := ""
					switch args {
					case "":
						fastEnabled = !fastEnabled
					case "on", "ultra":
						fastEnabled = true
					case "off":
						fastEnabled = false
					case "status":
					default:
						output = "Usage: /fast [on|off|status|ultra]"
					}
					fastActive = fastEnabled && modelID != "fast-fallback"
					if output == "" {
						output = fmt.Sprintf("Fast mode: %s", map[bool]string{true: "on", false: "off"}[fastEnabled])
						if args == "ultra" {
							output += " (ultra)"
						}
					}
					emit(map[string]any{"type": "command_output", "text": output})
					resp["data"] = map[string]any{"agentInvoked": false}
					switch fastMode {
					case "hold":
						heldFastAck = resp
						recordFixtureRPCTrace("fast_waiting", text)
						continue
					case "missing-agent-invoked":
						delete(resp, "data")
					case "agent-invoked":
						resp["data"] = map[string]any{"agentInvoked": true}
					case "malformed-agent-invoked":
						resp["data"] = map[string]any{"agentInvoked": "false"}
					}
					emit(resp)
					continue
				}
				if nativeMode != "" && strings.HasPrefix(text, "/move ") {
					target := strings.TrimPrefix(text, "/move ")
					if moveMode == "reject" {
						emit(map[string]any{"type": "command_output", "text": "Move rejected by fixture."})
						resp["data"] = map[string]any{"agentInvoked": false}
						emit(resp)
						continue
					}
					if moveMode == "agent-invoked" {
						resp["data"] = map[string]any{"agentInvoked": true}
						emit(resp)
						continue
					}
					if info, err := os.Stat(target); err != nil || !info.IsDir() {
						emit(map[string]any{"type": "command_output", "text": "Move target is not a directory."})
						resp["data"] = map[string]any{"agentInvoked": false}
						emit(resp)
						continue
					}
					if err := os.Chdir(target); err != nil {
						os.Exit(2)
					}
					oldSession := session
					newSession := filepath.Join(root, "moved", filepath.Base(session))
					if data, err := os.ReadFile(oldSession); err == nil {
						parts := bytes.SplitN(data, []byte{'\n'}, 2)
						var header map[string]any
						if json.Unmarshal(parts[0], &header) != nil {
							os.Exit(2)
						}
						header["cwd"] = target
						encoded, err := json.Marshal(header)
						if err != nil || os.MkdirAll(filepath.Dir(newSession), 0700) != nil {
							os.Exit(2)
						}
						moved := append(encoded, '\n')
						if len(parts) == 2 {
							moved = append(moved, parts[1]...)
						}
						if os.WriteFile(newSession, moved, 0600) != nil || os.Remove(oldSession) != nil {
							os.Exit(2)
						}
					}
					session = newSession
					if moveMode == "session-info-reject" {
						moveInfoReject = true
					}
					emit(map[string]any{"type": "session_info_update", "sessionId": sessionID})
					emit(map[string]any{"type": "command_output", "text": "Moved to " + target + "."})
					resp["data"] = map[string]any{"agentInvoked": false}
					if moveMode == "reject-after-side-effect" {
						resp["success"], resp["error"] = false, "PRIVATE_MOVE_REJECTED_AFTER_SIDE_EFFECT"
					}
					emit(resp)
					continue
				}
				if autoresearchFixture && (text == "/autoresearch" || strings.HasPrefix(text, "/autoresearch ")) {
					args := strings.TrimSpace(strings.TrimPrefix(text, "/autoresearch"))
					if nativeMode == "autoresearch-off-error" && args == "off" {
						resp["success"], resp["error"] = false, "PRIVATE_AUTORESEARCH_OFF_ERROR"
						emit(resp)
						continue
					}
					if nativeMode == "autoresearch-refuse" {
						emit(resp)
						emit(map[string]any{"type": "extension_ui_request", "method": "notify", "message": "Research startup refused", "notifyType": "error"})
						emit(map[string]any{"type": "prompt_result", "id": cmd["id"], "status": "completed", "agentInvoked": false, "sessionSettled": true})
						continue
					}
					if nativeMode == "autoresearch-start-error" {
						emit(resp)
						emit(map[string]any{"type": "prompt_result", "id": cmd["id"], "status": "error", "agentInvoked": false, "sessionSettled": true, "error": map[string]any{"message": "PRIVATE_AUTORESEARCH_START_ERROR"}})
						continue
					}
					local := args == "" || args == "off" || args == "clear" || strings.HasPrefix(args, "clear ")
					if args == "" {
						setAutoresearch(!autoresearchEnabled)
					} else {
						setAutoresearch(!local)
						if strings.HasPrefix(args, "clear") {
							recordFixtureRPCTrace("autoresearch_clear", args)
						}
					}
					if local && holdResearchControl("prompt") {
						heldResearchControl = resp
					} else {
						emit(resp)
					}
					notice := "Research fixture enabled"
					if !autoresearchEnabled {
						notice = "Research fixture disabled"
					}
					emit(map[string]any{"type": "extension_ui_request", "method": "notify", "message": notice, "notifyType": "info"})
					if local {
						result := map[string]any{"type": "prompt_result", "id": cmd["id"], "status": "completed", "agentInvoked": false, "sessionSettled": true}
						if holdResearchControl("result") {
							heldResearchControl = result
						} else {
							emit(result)
						}
					} else {
						rootPrompts++
						autoresearchRootID, _ = cmd["id"].(string)
						streaming.Store(true)
						start := map[string]any{"type": "agent_start"}
						if holdResearchControl("agent_start") {
							heldResearchControl = start
						} else {
							emit(start)
						}
					}
					continue
				}
				if nativeMode != "" && strings.HasPrefix(text, "/") {
					name, _, _ := strings.Cut(strings.TrimPrefix(text, "/"), " ")
					mutatesSession := name == "extension_switch" || name == "extension_alias" || name == "extension:session"
					for _, command := range nativeCommands {
						if command["name"] == name && command["source"] == "extension" {
							mutatesSession = true
						}
					}
					if mutatesSession {
						sessionID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
						recordFixtureRPCTrace("extension_session_mutation", sessionID)
						emit(map[string]any{"type": "session_info_update", "sessionId": sessionID})
						resp["data"] = map[string]any{"agentInvoked": false}
						emit(resp)
						continue
					}
				}
				if behavior, ok := cmd["streamingBehavior"]; ok {
					if behavior != "steer" || !streaming.Load() {
						os.Exit(2)
					}
					if path := os.Getenv("OMP_TELEGRAM_FIXTURE_STEER_DB"); path != "" {
						inboxID, err := strconv.ParseInt(os.Getenv("OMP_TELEGRAM_FIXTURE_STEER_INBOX"), 10, 64)
						if err != nil {
							os.Exit(2)
						}
						db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
						if err != nil {
							os.Exit(2)
						}
						var state string
						err = db.QueryRow("SELECT state FROM inbox WHERE id=?", inboxID).Scan(&state)
						db.Close()
						if err != nil || state != "submitted" {
							os.Exit(2)
						}
					}
					resp["data"] = map[string]any{"agentInvoked": true}
					if goalMode == "abort-complete" {
						goalSteerID = cmd["id"]
						emit(resp)
						continue
					}
					if mode := os.Getenv("OMP_TELEGRAM_FIXTURE_PENDING_STEER"); mode != "" {
						if mode != "hold" {
							emit(map[string]any{"type": "agent_end", "isTerminal": false})
						}
						if mode == "executing" {
							emit(map[string]any{"type": "agent_start"})
						}
						emit(resp)
						continue
					}
					emit(resp)
					if autoresearchFixture && autoresearchEnabled {
						emit(map[string]any{"type": "prompt_result", "id": cmd["id"], "status": "completed", "agentInvoked": true, "sessionSettled": false})
						continue
					}
					emit(map[string]any{"type": "prompt_result", "id": cmd["id"], "status": "completed", "sessionSettled": true})
					streaming.Store(false)
					emit(map[string]any{"type": "agent_end", "messages": []any{map[string]any{"role": "user", "content": text}, map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "answer: " + text}}}}})
					continue
				}
				if strings.HasPrefix(text, "/model @") {
					if fixtureRejectsRPC("model_role") {
						resp["success"] = false
						break
					}
					role := strings.TrimPrefix(text, "/model @")
					if role == "default" && os.Getenv("OMP_TELEGRAM_FIXTURE_DEFAULT_ALIAS") == "slow" {
						role = "slow"
					}
					id, ok := map[string]string{"smol": "quick", "default": "safe", "slow": "deep", "free": "free"}[role]
					if !ok {
						os.Exit(2)
					}
					modelProvider, modelID = "fixture", id
					if modelID == "deep" {
						configuredThinking, thinkingLevel = "auto", "high"
					} else {
						configuredThinking, thinkingLevel = "low", "low"
					}
					emit(map[string]any{"type": "command_output", "text": "Model set to " + modelProvider + "/" + modelID + "."})
					resp["data"] = map[string]any{"agentInvoked": false}
					emit(resp)
					continue
				}
				if text == "/session info" || nativeMode != "" && text == "/session:info" {
					if moveInfoReject {
						moveInfoReject = false
						resp["success"], resp["error"] = false, "PRIVATE_MOVE_INFO_REJECTION"
						emit(resp)
						continue
					}
					if autoNameBarrierMode == "reject" {
						resp["success"], resp["error"] = false, "PRIVATE_BARRIER_REJECTION"
						emit(resp)
						continue
					}
					if heldAutoNameAck != nil && autoNameMode == "hold-admission" {
						resp["data"] = map[string]any{"agentInvoked": false}
						heldAutoNameBarrier = resp
						recordFixtureRPCTrace("auto_name_barrier_waiting", "")
						continue
					}
					cwd, err := os.Getwd()
					if err != nil {
						os.Exit(2)
					}
					emit(map[string]any{"type": "command_output", "text": fmt.Sprintf("Session: %s\nTitle: fixture\nCWD: %s", sessionID, cwd)})
					resp["data"] = map[string]any{"agentInvoked": false}
					emit(resp)
					continue
				}
				if text == "/session delete" && os.Getenv("OMP_TELEGRAM_FIXTURE_DELETE") != "" {
					recordFixtureRPCTrace("session_delete", sessionID)
					if gate := os.Getenv("OMP_TELEGRAM_FIXTURE_DELETE_GATE"); gate != "" {
						waitForFixtureFile(gate)
					}
					if os.Getenv("OMP_TELEGRAM_FIXTURE_DELETE") != "fail" {
						if os.Remove(session) != nil {
							os.Exit(2)
						}
						emit(map[string]any{"type": "command_output", "text": "Session deleted: " + session + ". Use ACP `session/load` to switch to another session."})
						resp["data"] = map[string]any{"agentInvoked": false}
						if os.Getenv("OMP_TELEGRAM_FIXTURE_DELETE") == "deleted_bad_ack" {
							resp["success"] = false
						}
					} else {
						resp["success"] = false
					}
					emit(resp)
					continue
				}
				if nativeMode != "" && (text == "/session pin" || text == "/session:pin") {
					resp["data"] = map[string]any{"agentInvoked": false}
					emit(resp)
					continue
				}
				if nativeMode != "" && (text == "/plugin:command" || strings.HasPrefix(text, "/plugin:command ") || text == "/foo:bar" || text == "/foo") {
					resp["data"] = map[string]any{"agentInvoked": false}
					emit(resp)
					continue
				}
				if nativeMode != "" && (text == "/native_local" || strings.HasPrefix(text, "/native_local ")) {
					if nativeMode == "missing-agent-invoked" {
						emit(resp)
						streaming.Store(true)
						emit(map[string]any{"type": "agent_start"})
					} else if nativeMode == "delayed-local" {
						heldNativeLocalID, _ = cmd["id"].(string)
						emit(resp)
					} else {
						emit(map[string]any{"type": "command_output", "text": "native local output"})
						resp["data"] = map[string]any{"agentInvoked": false}
						emit(resp)
					}
					continue
				}
				if nativeMode != "" && text == "/native_agent" {
					resp["data"] = map[string]any{"agentInvoked": true}
					emit(resp)
					streaming.Store(true)
					emit(map[string]any{"type": "agent_start"})
					continue
				}
				if (text == "/review" || strings.HasPrefix(text, "/review ")) && strings.Contains(text, replyContextStart) {
					text = "native review: " + text
				}
				rootPrompts++
				recordFixtureRPCOrder("prompt")
				if fixtureHoldsRPC("prompt") {
					continue
				}
				if text == "/review" {
					// Native selection is part of admission. Keep reading stdin,
					// but do not acknowledge the prompt until its dialog is answered.
					reviewAck = resp
					reviewDialogID = fmt.Sprintf("review-mode-%d", rootPrompts)
					emit(map[string]any{"type": "extension_ui_request", "id": reviewDialogID, "method": "select",
						"title": "Review Mode", "options": []string{reviewChoice}})
					continue
				}
				if text == "delayed-busy-once" && rootPrompts == 1 {
					waitForFixtureFile(os.Getenv("OMP_TELEGRAM_FIXTURE_PROMPT_ACK_GATE"))
					resp["success"], resp["error"] = false, busyMessage
					emit(resp)
					continue
				}
				if text == "delayed-prompt-ack" {
					waitForFixtureFile(os.Getenv("OMP_TELEGRAM_FIXTURE_PROMPT_ACK_GATE"))
				}
				if text == "external-before-prompt-ack" {
					emit(map[string]any{"type": "agent_start"})
					emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "text", "text": "external done"}}}})
					emit(map[string]any{"type": "agent_end", "isTerminal": true, "messages": []any{}})
				}
				if text == "failed-prompt-ack" {
					emit(map[string]any{"type": "agent_start"})
					resp["success"] = false
					emit(resp)
					continue
				}
				if streaming.Load() {
					if os.Getenv("OMP_TELEGRAM_FIXTURE_ABORT_CONTINUES") == "1" {
						resp["data"] = map[string]any{"agentInvoked": false}
						emit(resp)
						continue
					}
					os.Exit(2)
				}
				emit(resp)
				streaming.Store(true)
				emit(map[string]any{"type": "agent_start"})
				if autoresearchFixture && autoresearchEnabled {
					autoresearchRootID, _ = cmd["id"].(string)
					continue
				}
				if text == "missing-terminal" || text == "nonterminal-only" {
					if text == "nonterminal-only" {
						emit(map[string]any{"type": "agent_end", "isTerminal": false})
					}
					streaming.Store(false)
					continue
				}
				if text == "event-flood" {
					go func() {
						for i := 0; i < 100000; i++ {
							emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "flood"}})
							if i == 63 {
								signalFloodStarted()
							}
							time.Sleep(time.Millisecond)
						}
					}()
					continue
				}
				if text == "event-pressure" {
					stopPath := os.Getenv("OMP_TELEGRAM_FIXTURE_EVENT_FLOOD_STOP")
					donePath := os.Getenv("OMP_TELEGRAM_FIXTURE_EVENT_FLOOD_DONE")
					go func() {
						for i := range 100000 {
							if i%64 == 0 {
								if _, err := os.Stat(stopPath); err == nil {
									break
								}
							}
							eventType := "auto_retry_start"
							if i%2 != 0 {
								eventType = "auto_retry_end"
							}
							emit(map[string]any{"type": eventType})
							if i == 63 {
								signalFloodStarted()
							}
							time.Sleep(5 * time.Millisecond)
						}
						streaming.Store(false)
						emit(map[string]any{"type": "agent_end", "messages": []any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "answer: event-flood"}}}}})
						if err := os.WriteFile(donePath, nil, 0600); err != nil {
							os.Exit(2)
						}
					}()
					continue
				}
				if text == "wait" {
					continue
				}
				if strings.HasPrefix(text, "send-attachment ") {
					parts := strings.SplitN(text, " ", 3)
					if len(parts) != 3 {
						os.Exit(2)
					}
					emit(map[string]any{"type": "host_tool_call", "id": "attachment-call", "toolName": "telegram_send", "arguments": map[string]any{"path": parts[2], "kind": parts[1], "caption": "artifact"}})
					continue
				}
				if images, ok := cmd["images"].([]any); ok && len(images) > 0 {
					item := images[0].(map[string]any)
					data, err := base64.StdEncoding.DecodeString(item["data"].(string))
					if err != nil {
						os.Exit(2)
					}
					cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
					if err != nil {
						os.Exit(2)
					}
					text = fmt.Sprintf("image=%dx%d; %s", cfg.Width, cfg.Height, text)
					if len(images) > 1 {
						text = fmt.Sprintf("images=%d; %s", len(images), text)
					}
				}
				if text == "cwd" {
					text, _ = os.Getwd()
				}
				emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "user", "content": text}})
				emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": "answer: " + text}})
				emit(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "thinking", "text": "PRIVATE"}, map[string]any{"type": "text", "text": "answer: " + text}}}})
				streaming.Store(false)
				emit(map[string]any{"type": "agent_end", "messages": []any{map[string]any{"role": "user", "content": text}, map[string]any{"role": "assistant", "stopReason": "stop", "content": []any{map[string]any{"type": "thinking", "text": "PRIVATE"}, map[string]any{"type": "text", "text": "answer: " + text}}}}})
				continue
			}
			emit(resp)
		}
		os.Exit(0)
	}
	sessions, err := os.MkdirTemp("", "omp-telegram-fixture-sessions-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", sessions); err != nil {
		panic(err)
	}
	// Only child fixtures inherit this; the test process keeps its race exit window.
	if err := os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0")); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(sessions)
	os.Exit(code)
}

type fakeHTTPResponse struct {
	status  int
	body    string
	onClose func()
}

type fakeHTTPResponseBody struct {
	io.Reader
	onClose func()
}

func (b fakeHTTPResponseBody) Close() error {
	if b.onClose != nil {
		b.onClose()
	}
	return nil
}

type fakeHTTP struct {
	mu                     sync.Mutex
	messages               []map[string]any
	forumTopicEdits        []map[string]any
	callbacks              []string
	updates                chan telegram.Update
	rejectCommands         bool
	rejectAllCommands      bool
	rejectLanguage         string
	commandRequests        chan map[string]any
	rejectGetMe            bool
	files                  map[string][]byte
	failProgress           bool
	progressCalls          int
	downloadGate           <-chan struct{}
	downloadErr            error
	fileRequests           int
	downloadRequests       int
	uploads                []mediaUpload
	attachmentResponse     *fakeHTTPResponse
	attachmentError        error
	keyboardClears         []map[string]any
	deletedMessages        []map[string]any
	progressDeleteStatus   int
	failKeyboardClear      bool
	keyboardClearGate      <-chan struct{}
	typingRequests         chan context.Context
	sendResponses          map[int64][]fakeHTTPResponse
	nextSend               func(context.Context)
	forumTopicEditGate     <-chan struct{}
	forumTopicEditStarted  chan struct{}
	forumTopicEditResponse *fakeHTTPResponse
	forumTopicEditError    error
	forumTopicEditClosed   func()
}

func (f *fakeHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	if response, handled, err := f.mediaRequest(r); handled {
		return response, err
	}
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, err
	}
	f.mu.Lock()
	failProgress := f.failProgress && (filepath.Base(r.URL.Path) == "sendMessage" || filepath.Base(r.URL.Path) == "editMessageText")
	if failProgress {
		f.progressCalls++
	}
	f.mu.Unlock()
	if failProgress {
		return nil, errors.New("progress transport failed")
	}
	var result any = true
	switch filepath.Base(r.URL.Path) {
	case "sendChatAction":
		if f.typingRequests != nil {
			select {
			case f.typingRequests <- r.Context():
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
	case "getMe":
		if f.rejectGetMe {
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":401,"description":"identity lookup rejected"}`)), Header: make(http.Header), Request: r}, nil
		}
		result = telegram.User{ID: 99, Username: "fixture_bot", IsBot: true}
	case "setMyCommands":
		if f.commandRequests != nil {
			select {
			case f.commandRequests <- req:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		if f.rejectCommands && (f.rejectAllCommands || req["language_code"] == f.rejectLanguage) {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"command registration rejected"}`)), Header: make(http.Header), Request: r}, nil
		}
	case "getUpdates":
		select {
		case u := <-f.updates:
			result = []telegram.Update{u}
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(20 * time.Millisecond):
			result = []telegram.Update{}
		}
	case "sendMessage", "editMessageText":
		f.mu.Lock()
		f.messages = append(f.messages, req)
		id := len(f.messages)
		var response *fakeHTTPResponse
		var hook func(context.Context)
		if filepath.Base(r.URL.Path) == "sendMessage" {
			hook, f.nextSend = f.nextSend, nil
			chat, _ := req["chat_id"].(float64)
			if queued := f.sendResponses[int64(chat)]; len(queued) > 0 {
				next := queued[0]
				response = &next
				f.sendResponses[int64(chat)] = queued[1:]
			}
		}
		f.mu.Unlock()
		if hook != nil {
			hook(r.Context())
			if r.Context().Err() != nil {
				return nil, r.Context().Err()
			}
		}
		result = map[string]any{"message_id": id}
		if response != nil {
			return &http.Response{StatusCode: response.status, Body: fakeHTTPResponseBody{Reader: strings.NewReader(response.body), onClose: response.onClose}, Header: make(http.Header), Request: r}, nil
		}
	case "editForumTopic", "editGeneralForumTopic":
		f.mu.Lock()
		f.forumTopicEdits = append(f.forumTopicEdits, req)
		gate, started := f.forumTopicEditGate, f.forumTopicEditStarted
		response, err := f.forumTopicEditResponse, f.forumTopicEditError
		onClose := f.forumTopicEditClosed
		f.mu.Unlock()
		if started != nil {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		if err != nil {
			return nil, err
		}
		if response != nil {
			return &http.Response{StatusCode: response.status, Body: fakeHTTPResponseBody{Reader: strings.NewReader(response.body), onClose: onClose}, Header: make(http.Header), Request: r}, nil
		}
	case "deleteMessage":
		f.mu.Lock()
		f.deletedMessages = append(f.deletedMessages, req)
		status := f.progressDeleteStatus
		f.mu.Unlock()
		if status != 0 {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"ok":false,"error_code":%d,"description":"progress deletion rejected"}`, status))), Header: make(http.Header), Request: r}, nil
		}
	case "editMessageReplyMarkup":
		f.mu.Lock()
		f.keyboardClears = append(f.keyboardClears, req)
		fail := f.failKeyboardClear
		gate := f.keyboardClearGate
		f.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		if fail {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":400,"description":"keyboard cleanup failed"}`)), Header: make(http.Header), Request: r}, nil
		}
	case "answerCallbackQuery":
		f.mu.Lock()
		f.callbacks = append(f.callbacks, req["text"].(string))
		f.mu.Unlock()
	}
	raw, _ := json.Marshal(map[string]any{"ok": true, "result": result})
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header), Request: r}, nil
}
func (f *fakeHTTP) has(thread int64, text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.messages {
		gotThread, _ := m["message_thread_id"].(float64)
		if gotThread == float64(thread) && strings.Contains(m["text"].(string), text) {
			return true
		}
	}
	return false
}
func waitFor(t *testing.T, fn func() bool) {
	t.Helper()
	waitForTimeout(t, 5*time.Second, fn)
}

func waitForTimeout(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("observable condition not reached")
}

func drainControlOperations(t *testing.T, w *worker) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for w.controlInProgress() {
		select {
		case result := <-w.operations:
			w.operationReturned(result)
		default:
			if time.Now().After(deadline) {
				t.Fatal("control operation did not complete")
			}
			time.Sleep(time.Millisecond)
		}
	}
}
func setupBridge(t *testing.T) (*fakeHTTP, *store.Store, func(telegram.Update)) {
	return setupBridgeWithDataDir(t, t.TempDir())
}

func setupBridgeWithDataDir(t *testing.T, dataDir string) (*fakeHTTP, *store.Store, func(telegram.Update)) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeHTTP{updates: make(chan telegram.Update, 32)}
	old := http.DefaultTransport
	http.DefaultTransport = fake
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	exe, _ := os.Executable()
	cfg := config.Config{Token: "fake", AllowedUsers: []int64{7, 8}, AllowedChats: []int64{-10}, WorkspaceRoot: t.TempDir(), OMP: exe, DataDir: dataDir, MaxWorkers: 2, QueueCapacity: 4, OMPArgsFingerprint: strings.Repeat("a", 64)}
	logs := testLogs(t)
	go func() { done <- Run(ctx, cfg, db, logs, testAppVersion) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon shutdown timed out")
		}
		http.DefaultTransport = old
		db.Close()
	})
	return fake, db, func(u telegram.Update) { fake.updates <- u }
}
func TestRateLimitedDeliveryDoesNotBlockOtherConversation(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fake := &fakeHTTP{sendResponses: map[int64][]fakeHTTPResponse{
		-10: {{status: http.StatusTooManyRequests, body: `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":60}}`}},
	}}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
	requireStoreOK(t, db.Enqueue(-10, 11, "rate-limited conversation"))
	requireStoreOK(t, db.Enqueue(-11, 22, "independent conversation"))
	var limitedID, independentID int64
	if err := db.DB.QueryRow("SELECT id FROM outbox WHERE text=?", "rate-limited conversation").Scan(&limitedID); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.QueryRow("SELECT id FROM outbox WHERE text=?", "independent conversation").Scan(&independentID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.deliver(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitFor(t, func() bool {
		var stateA, stateB string
		var attempts int
		return db.DB.QueryRow("SELECT state,attempt_count FROM outbox WHERE id=?", limitedID).Scan(&stateA, &attempts) == nil && stateA == "pending" && attempts >= 1 &&
			db.DB.QueryRow("SELECT state FROM outbox WHERE id=?", independentID).Scan(&stateB) == nil && stateB == "done"
	})
	var nextAttempt, updatedAt int64
	if err := db.DB.QueryRow("SELECT next_attempt_at,updated_at FROM outbox WHERE id=?", limitedID).Scan(&nextAttempt, &updatedAt); err != nil {
		t.Fatal(err)
	}
	if delay := nextAttempt - updatedAt; delay < 50 || delay > 60 {
		t.Fatalf("rate-limited retry delay = %d seconds, want about 60", delay)
	}
}

func TestRateLimitedDeliverySurvivesRestart(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fake := &fakeHTTP{sendResponses: map[int64][]fakeHTTPResponse{
		-10: {{status: http.StatusTooManyRequests, body: `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":3600}}`}},
	}}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
	requireStoreOK(t, db.Enqueue(-10, 11, "retry after restart"))
	var outputID int64
	if err := db.DB.QueryRow("SELECT id FROM outbox WHERE text=?", "retry after restart").Scan(&outputID); err != nil {
		t.Fatal(err)
	}
	ctx, cancelFirst := context.WithCancel(context.Background())
	doneFirst := make(chan error, 1)
	go func() { doneFirst <- b.deliver(ctx) }()
	firstFinished := false
	t.Cleanup(func() {
		if firstFinished {
			return
		}
		cancelFirst()
		if err := <-doneFirst; err != nil {
			t.Error(err)
		}
	})
	waitFor(t, func() bool {
		var state string
		var nextAttempt int64
		var attempts int
		return db.DB.QueryRow("SELECT state,next_attempt_at,attempt_count FROM outbox WHERE id=?", outputID).Scan(&state, &nextAttempt, &attempts) == nil && state == "pending" && nextAttempt > 0 && attempts >= 1
	})
	var retryAt int64
	if err := db.DB.QueryRow("SELECT next_attempt_at FROM outbox WHERE id=?", outputID).Scan(&retryAt); err != nil {
		t.Fatal(err)
	}
	cancelFirst()
	if err := <-doneFirst; err != nil {
		t.Fatal(err)
	}
	firstFinished = true
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var state string
	var restoredRetryAt int64
	if err := db.DB.QueryRow("SELECT state,next_attempt_at FROM outbox WHERE id=?", outputID).Scan(&state, &restoredRetryAt); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || restoredRetryAt != retryAt {
		t.Fatalf("reopened retry state = %q at %d, want pending at %d", state, restoredRetryAt, retryAt)
	}
	// Simulate the persisted retry deadline elapsing without a wall-clock sleep.
	if _, err := db.DB.Exec("UPDATE outbox SET next_attempt_at=? WHERE id=? AND state='pending'", time.Now().Unix(), outputID); err != nil {
		t.Fatal(err)
	}
	b = testBridge(t, &Bridge{db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
	ctxSecond, cancelSecond := context.WithCancel(context.Background())
	doneSecond := make(chan error, 1)
	go func() { doneSecond <- b.deliver(ctxSecond) }()
	secondFinished := false
	t.Cleanup(func() {
		if secondFinished {
			return
		}
		cancelSecond()
		if err := <-doneSecond; err != nil {
			t.Error(err)
		}
	})
	waitFor(t, func() bool {
		return db.DB.QueryRow("SELECT state FROM outbox WHERE id=?", outputID).Scan(&state) == nil && state == "done"
	})
	cancelSecond()
	if err := <-doneSecond; err != nil {
		t.Fatal(err)
	}
	secondFinished = true
	fake.mu.Lock()
	attempts := 0
	for _, message := range fake.messages {
		if message["chat_id"] == float64(-10) {
			attempts++
		}
	}
	fake.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("delivery attempts after restart = %d, want 2", attempts)
	}
}

func testServerRejectionUsesDurableBackoff(t *testing.T, status int) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctxFirst, cancelFirst := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFirst()
	body := fmt.Sprintf(`{"ok":false,"error_code":%d,"description":%q}`, status, http.StatusText(status))
	fake := &fakeHTTP{sendResponses: map[int64][]fakeHTTPResponse{
		-10: {{status: status, body: body, onClose: cancelFirst}},
	}}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
	requireStoreOK(t, db.Enqueue(-10, 11, "retry transient rejection"))
	var outputID int64
	if err := db.DB.QueryRow("SELECT id FROM outbox WHERE text=?", "retry transient rejection").Scan(&outputID); err != nil {
		t.Fatal(err)
	}
	startedAt := time.Now().Unix()
	// Stop after the complete rejection so the durable retry cannot race its observer.
	if err := b.deliver(ctxFirst); err != nil {
		t.Fatal(err)
	}
	var state string
	var nextAttempt, updatedAt, attempts, serverRetries int64
	if err := db.DB.QueryRow("SELECT state,next_attempt_at,updated_at,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &nextAttempt, &updatedAt, &attempts, &serverRetries); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || attempts != 1 || serverRetries != 1 {
		t.Fatalf("first retry state = %q, attempts = %d, server retries = %d", state, attempts, serverRetries)
	}
	if nextAttempt < startedAt+1 || nextAttempt-updatedAt < 0 || nextAttempt-updatedAt > 1 {
		t.Fatalf("first retry deadline = %d, started at %d, updated at %d", nextAttempt, startedAt, updatedAt)
	}
	_, err = db.ClaimNextOutput(context.Background(), nextAttempt-1)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claimed retry before its deadline: %v", err)
	}
	// Simulate the persisted retry deadline elapsing without a wall-clock sleep.
	if _, err := db.DB.Exec("UPDATE outbox SET next_attempt_at=? WHERE id=? AND state='pending'", time.Now().Unix(), outputID); err != nil {
		t.Fatal(err)
	}
	ctxSecond, cancelSecond := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.deliver(ctxSecond) }()
	defer func() {
		cancelSecond()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	waitFor(t, func() bool {
		var state string
		return db.DB.QueryRow("SELECT state FROM outbox WHERE id=?", outputID).Scan(&state) == nil && state == "done"
	})
	if err := db.DB.QueryRow("SELECT attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&attempts, &serverRetries); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	sends := len(fake.messages)
	fake.mu.Unlock()
	if attempts != 2 || serverRetries != 1 || sends != 2 {
		t.Fatalf("completed retry: attempts = %d, server retries = %d, sends = %d", attempts, serverRetries, sends)
	}
}

func TestTransientServerRejectionUsesDurableBackoff(t *testing.T) {
	testServerRejectionUsesDurableBackoff(t, http.StatusServiceUnavailable)
}

func TestGatewayTimeoutUsesDurableBackoff(t *testing.T) {
	testServerRejectionUsesDurableBackoff(t, http.StatusGatewayTimeout)
}

func TestInternalServerErrorUsesDurableBackoff(t *testing.T) {
	testServerRejectionUsesDurableBackoff(t, http.StatusInternalServerError)
}

func TestBadGatewayUsesDurableBackoff(t *testing.T) {
	testServerRejectionUsesDurableBackoff(t, http.StatusBadGateway)
}

func TestRetryableServerRejectionRequiresDefiniteListedCode(t *testing.T) {
	for _, tc := range []struct {
		name string
		info telegram.ErrorInfo
	}{
		{name: "unlisted 501", info: telegram.ErrorInfo{Code: http.StatusNotImplemented}},
		{name: "uncertain 503", info: telegram.ErrorInfo{Code: http.StatusServiceUnavailable, Uncertain: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if retryableServerRejection(tc.info) {
				t.Fatal("non-retryable failure was classified for server retry")
			}
		})
	}
}

func TestServerRejectionExhaustionUnblocksConversationAfterRestart(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})
	body := `{"ok":false,"error_code":503,"description":"Service Unavailable"}`
	responses := make([]fakeHTTPResponse, 0, maxServerDeliveryAttempts)
	for attempt := int64(0); attempt < maxServerDeliveryAttempts; attempt++ {
		responses = append(responses, fakeHTTPResponse{status: http.StatusServiceUnavailable, body: body})
	}
	fake := &fakeHTTP{sendResponses: map[int64][]fakeHTTPResponse{-10: responses}}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	capture := &logCapture{}
	logs, err := logging.New(capture, logging.Options{Level: "info", Format: "json"})
	if err != nil {
		t.Fatal(err)
	}
	newBridge := func() *Bridge {
		b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
		b.telegramLog = logs.Logger(logging.Telegram)
		return b
	}
	requireStoreOK(t, db.Enqueue(-10, 11, "exhausted output"))
	requireStoreOK(t, db.Enqueue(-10, 11, "later output"))
	var outputID, laterID int64
	if err := db.DB.QueryRow("SELECT id FROM outbox WHERE text=?", "exhausted output").Scan(&outputID); err != nil {
		t.Fatal(err)
	}
	if err := db.DB.QueryRow("SELECT id FROM outbox WHERE text=?", "later output").Scan(&laterID); err != nil {
		t.Fatal(err)
	}
	bFirst := newBridge()
	ctxFirst, cancelFirst := context.WithCancel(context.Background())
	doneFirst := make(chan error, 1)
	go func() { doneFirst <- bFirst.deliver(ctxFirst) }()
	firstFinished := false
	t.Cleanup(func() {
		if firstFinished {
			return
		}
		cancelFirst()
		if err := <-doneFirst; err != nil {
			t.Error(err)
		}
	})
	for attempt := int64(1); attempt <= 6; attempt++ {
		wantAttempt := int(attempt)
		waitFor(t, func() bool {
			var state string
			var attempts, serverRetries int
			return db.DB.QueryRow("SELECT state,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &attempts, &serverRetries) == nil && state == "pending" && attempts == wantAttempt && serverRetries == wantAttempt
		})
		if attempt < 6 {
			if _, err := db.DB.Exec("UPDATE outbox SET next_attempt_at=0 WHERE id=?", outputID); err != nil {
				t.Fatal(err)
			}
		}
	}
	cancelFirst()
	err = <-doneFirst
	firstFinished = true
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var state string
	var attemptCount, serverRetryCount int
	if err := db.DB.QueryRow("SELECT state,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &attemptCount, &serverRetryCount); err != nil || state != "pending" || attemptCount != 6 || serverRetryCount != 6 {
		t.Fatalf("restored retry state = %q after %d attempts and %d server rejections, error %v", state, attemptCount, serverRetryCount, err)
	}
	if _, err := db.DB.Exec("UPDATE outbox SET next_attempt_at=0 WHERE id=?", outputID); err != nil {
		t.Fatal(err)
	}
	bSecond := newBridge()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bSecond.deliver(ctx) }()
	secondFinished := false
	t.Cleanup(func() {
		if secondFinished {
			return
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	for attempt := int64(7); attempt < maxServerDeliveryAttempts; attempt++ {
		wantAttempt := int(attempt)
		waitFor(t, func() bool {
			var state string
			var attempts, serverRetries int
			return db.DB.QueryRow("SELECT state,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &attempts, &serverRetries) == nil && state == "pending" && attempts == wantAttempt && serverRetries == wantAttempt
		})
		if _, err := db.DB.Exec("UPDATE outbox SET next_attempt_at=0 WHERE id=?", outputID); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool {
		var attempts, serverRetries int
		return db.DB.QueryRow("SELECT state,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &attempts, &serverRetries) == nil && state == "failed" && attempts == int(maxServerDeliveryAttempts) && serverRetries == int(maxServerDeliveryAttempts)
	})
	waitFor(t, func() bool {
		return db.DB.QueryRow("SELECT state FROM outbox WHERE id=?", laterID).Scan(&state) == nil && state == "done"
	})
	cancel()
	err = <-done
	secondFinished = true
	if err != nil {
		t.Fatal(err)
	}
	var sends int
	fake.mu.Lock()
	for _, message := range fake.messages {
		if message["chat_id"] == float64(-10) {
			sends++
		}
	}
	fake.mu.Unlock()
	if sends != int(maxServerDeliveryAttempts)+1 {
		t.Fatalf("delivery sends = %d, want %d", sends, maxServerDeliveryAttempts+1)
	}
	record := capturedEvent(t, capture, "delivery_retry_exhausted")
	if record == nil || record["outbox_id"] != float64(outputID) || record["chat_id"] != float64(-10) || record["thread_id"] != float64(11) || record["kind"] != "text" || record["attempt_count"] != float64(maxServerDeliveryAttempts) || record["server_retry_count"] != float64(maxServerDeliveryAttempts) || record["api_code"] != float64(http.StatusServiceUnavailable) {
		t.Fatalf("retry exhaustion log = %+v", record)
	}
	allowed := map[string]bool{"time": true, "level": true, "msg": true, "component": true, "event": true, "outbox_id": true, "chat_id": true, "thread_id": true, "kind": true, "attempt_count": true, "server_retry_count": true, "api_code": true}
	for key := range record {
		if !allowed[key] {
			t.Errorf("retry exhaustion log contains unexpected field %q", key)
		}
	}
}

func TestRateLimitDoesNotConsumeServerRetryBudget(t *testing.T) {
	root := t.TempDir()
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})
	requireStoreOK(t, db.Enqueue(-10, 11, "rate limit after many attempts"))
	var outputID int64
	if err := db.DB.QueryRow("SELECT id FROM outbox WHERE text=?", "rate limit after many attempts").Scan(&outputID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("UPDATE outbox SET attempt_count=? WHERE id=?", maxServerDeliveryAttempts-1, outputID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeHTTP{sendResponses: map[int64][]fakeHTTPResponse{
		-10: {{status: http.StatusTooManyRequests, body: `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":60}}`}},
	}}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.deliver(ctx) }()
	finished := false
	t.Cleanup(func() {
		if finished {
			return
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	waitFor(t, func() bool {
		var state string
		var attempts, serverRetries int
		return db.DB.QueryRow("SELECT state,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &attempts, &serverRetries) == nil && state == "pending" && attempts == int(maxServerDeliveryAttempts) && serverRetries == 0
	})
	if _, err := db.DB.Exec("UPDATE outbox SET next_attempt_at=0 WHERE id=?", outputID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var state string
		var attempts, serverRetries int
		return db.DB.QueryRow("SELECT state,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &attempts, &serverRetries) == nil && state == "done" && attempts == int(maxServerDeliveryAttempts+1) && serverRetries == 0
	})
	cancel()
	err = <-done
	finished = true
	if err != nil {
		t.Fatal(err)
	}
}

func TestServerRetryBudgetIgnoresRateLimitAttempts(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	requireStoreOK(t, db.Enqueue(-10, 11, "mixed retry history"))
	var outputID int64
	if err := db.DB.QueryRow("SELECT id FROM outbox WHERE text=?", "mixed retry history").Scan(&outputID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("UPDATE outbox SET attempt_count=? WHERE id=?", maxServerDeliveryAttempts-2, outputID); err != nil {
		t.Fatal(err)
	}
	fake := &fakeHTTP{sendResponses: map[int64][]fakeHTTPResponse{
		-10: {
			{status: http.StatusTooManyRequests, body: `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":60}}`},
			{status: http.StatusServiceUnavailable, body: `{"ok":false,"error_code":503,"description":"Service Unavailable"}`},
		},
	}}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = fake
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.deliver(ctx) }()
	finished := false
	t.Cleanup(func() {
		if finished {
			return
		}
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	waitFor(t, func() bool {
		var state string
		var attempts int
		var serverRetries int
		return db.DB.QueryRow("SELECT state,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &attempts, &serverRetries) == nil && state == "pending" && attempts == int(maxServerDeliveryAttempts-1) && serverRetries == 0
	})
	if _, err := db.DB.Exec("UPDATE outbox SET next_attempt_at=0 WHERE id=?", outputID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var state string
		var attempts, serverRetries int
		return db.DB.QueryRow("SELECT state,attempt_count,server_retry_count FROM outbox WHERE id=?", outputID).Scan(&state, &attempts, &serverRetries) == nil && state == "pending" && attempts == int(maxServerDeliveryAttempts) && serverRetries == 1
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	finished = true
}
func TestCommandRegistrationFailureDoesNotStopStartup(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name         string
		rejectAll    bool
		rejectLocale string
	}{
		{name: "default", rejectLocale: ""},
		{name: "zh", rejectLocale: "zh"},
		{name: "all", rejectAll: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			previous := http.DefaultTransport
			transport := &fakeHTTP{updates: make(chan telegram.Update, 1), commandRequests: make(chan map[string]any, 16), rejectCommands: true, rejectAllCommands: tc.rejectAll, rejectLanguage: tc.rejectLocale}
			http.DefaultTransport = transport
			defer func() { http.DefaultTransport = previous }()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			cfg := config.Config{Token: "fake", AllowedUsers: []int64{7}, AllowedChats: []int64{-10}, OMP: executable, WorkspaceRoot: t.TempDir(), MaxWorkers: 1, QueueCapacity: 1, OMPArgsFingerprint: strings.Repeat("a", 64)}
			go func() { done <- Run(ctx, cfg, db, testLogs(t), testAppVersion) }()
			defer func() {
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("command registration failure stopped startup: %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Error("daemon did not stop")
				}
			}()
			rejected := false
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			for !rejected {
				select {
				case request := <-transport.commandRequests:
					rejected = tc.rejectAll || request["language_code"] == tc.rejectLocale
				case <-deadline.C:
					t.Fatal("startup never attempted the rejected command registration")
				}
			}
			transport.updates <- update(1, 11, "/help")
			waitFor(t, func() bool {
				var input, output string
				err := db.DB.QueryRow("SELECT i.state,o.state FROM inbox i JOIN outbox o ON o.chat=-10 AND o.thread=11 WHERE i.id=1 ORDER BY o.id DESC LIMIT 1").Scan(&input, &output)
				return err == nil && input == "done" && output == "done"
			})
		})
	}
}

func TestGetMeFailureStopsStartup(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	previous := http.DefaultTransport
	http.DefaultTransport = &fakeHTTP{rejectGetMe: true}
	defer func() { http.DefaultTransport = previous }()
	if err := Run(context.Background(), config.Config{Token: "fake", MaxWorkers: 1, QueueCapacity: 1}, db, testLogs(t), testAppVersion); err == nil {
		t.Fatal("GetMe failure did not stop startup")
	}
}

func TestHelpVersionAndHiddenStartAlias(t *testing.T) {
	for _, command := range botCommands {
		if command.Command == "start" {
			t.Fatal("start is registered in the visible command menu")
		}
	}
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(1, []byte(`{"update_id":1}`)))
	requireStoreOK(t, db.Accept(2, []byte(`{"update_id":2}`)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db, fatal: make(chan error, 1), version: testAppVersion}), key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel})
	w.handle(incoming{id: 1, msg: &telegram.Message{Text: "/help"}})
	help, err := db.NextOutput()
	if err != nil || !strings.HasPrefix(help.Text, "omp-telegram "+testAppVersion+"\n/new [name|path] - ") || strings.Contains(help.Text, "\n/start - ") {
		t.Fatalf("versioned help = %#v, err = %v", help, err)
	}
	requireStoreOK(t, db.MarkOutput(help.ID, store.OutboxSending))
	w.handle(incoming{id: 2, msg: &telegram.Message{Text: "/start"}})
	alias, err := db.NextOutput()
	if err != nil || alias.Text != help.Text {
		t.Fatalf("hidden start alias = %#v, err = %v", alias, err)
	}
}

func update(id, thread int64, text string) telegram.Update {
	return telegram.Update{UpdateID: id, Message: &telegram.Message{MessageID: id, MessageThreadID: thread, From: &telegram.User{ID: 7}, Chat: telegram.Chat{ID: -10}, Text: text}}
}
func TestTopicsQueueStopAndResume(t *testing.T) {
	f, db, send := setupBridge(t)
	source := t.TempDir()
	send(update(1, 11, "/new "+source))
	send(update(2, 22, "/new "+source))
	waitBinding(t, db, 11)
	waitBinding(t, db, 22)
	first, err := db.Binding(99, -10, 11)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.Binding(99, -10, 22)
	if err != nil {
		t.Fatal(err)
	}
	if first.Workspace != source || second.Workspace != source {
		t.Fatal("topics did not select the source working directory")
	}
	if first.Session == second.Session {
		t.Fatal("topics share a native session")
	}
	marker := filepath.Join(first.Workspace, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(second.Workspace, "keep.txt")); err != nil || string(data) != "keep" {
		t.Fatal("topics selecting the same directory do not share files")
	}
	send(update(3, 11, "wait"))
	send(update(4, 11, "/followup must not run"))
	send(update(5, 22, "independent"))
	waitFor(t, func() bool { return f.has(22, "answer: independent") })
	if f.has(11, "independent") {
		t.Fatal("cross-topic output")
	}
	// Telegram update IDs are monotonic; out-of-order IDs make pending routing nondeterministic.
	send(update(13, 11, "/review"))
	waitFor(t, func() bool {
		var state string
		return db.DB.QueryRow("SELECT state FROM inbox WHERE id=13").Scan(&state) == nil && state == "pending"
	})
	send(update(14, 11, "/stop"))
	waitFor(t, func() bool {
		var state string
		_ = db.DB.QueryRow("SELECT state FROM inbox WHERE id=4").Scan(&state)
		return state == "cancelled"
	})
	waitFor(t, func() bool {
		var state string
		return db.DB.QueryRow("SELECT state FROM inbox WHERE id=13").Scan(&state) == nil && state == "cancelled"
	})
	// Queue cancellation precedes abort completion. While the root is still
	// active, ordinary text steers it instead of starting an independent task.
	waitFor(t, func() bool {
		var state string
		if err := db.DB.QueryRow("SELECT state FROM inbox WHERE id=3").Scan(&state); err != nil {
			return false
		}
		return state == "done" || state == "cancelled" || state == "uncertain"
	})
	send(update(15, 11, "after stop"))
	waitFor(t, func() bool { return f.has(11, "answer: after stop") })
	if f.has(11, "must not run") {
		t.Fatal("cancelled prompt executed")
	}
	send(update(16, 11, "/status"))
	waitFor(t, func() bool { return f.has(11, "fixture/safe") })
	if f.has(11, "SECRET") || f.has(11, "PRIVATE") {
		t.Fatal("sensitive state exposed")
	}
	send(update(17, 11, "/close"))
	waitInputDone(t, db, 17)
	send(update(18, 11, "/resume "+strings.TrimSuffix(filepath.Base(first.Session), ".jsonl")))
	waitFor(t, func() bool { b, e := db.Binding(99, -10, 11); return e == nil && b.Generation > first.Generation })
	restored, _ := db.Binding(99, -10, 11)
	if restored.Session != first.Session || restored.Workspace != first.Workspace {
		t.Fatal("resume selected another session or working directory")
	}
	send(update(19, 11, "cwd"))
	waitFor(t, func() bool { return f.has(11, "answer: "+first.Workspace) })
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatal("close/resume lost workspace files")
	}
}

func TestRPCEventFloodDoesNotStarveControlInput(t *testing.T) {
	root := t.TempDir()
	startedPath := filepath.Join(root, "started")
	orderPath := filepath.Join(root, "rpc-order")
	t.Setenv("OMP_TELEGRAM_FIXTURE_EVENT_FLOOD_STARTED", startedPath)
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_ORDER", orderPath)
	f, db, send := setupBridge(t)
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, id := range []int{2, 3} {
			var state string
			err := db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state)
			t.Logf("inbox %d: state=%q err=%v", id, state, err)
		}
		_, startErr := os.Stat(startedPath)
		order, err := os.ReadFile(orderPath)
		t.Logf("flood started=%t, RPC order=%q err=%v", startErr == nil, strings.Fields(string(order)), err)
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, m := range f.messages[max(0, len(f.messages)-5):] {
			t.Logf("Telegram thread=%v text=%.160q", m["message_thread_id"], m["text"])
		}
	})
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	send(update(2, 11, "event-flood"))
	// Exercise /status during actual streaming, not during prompt startup.
	waitForTimeout(t, 15*time.Second, func() bool {
		_, err := os.Stat(startedPath)
		if err != nil {
			return false
		}
		var state string
		err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state)
		return err == nil && state == "submitted"
	})
	send(update(3, 11, "/status"))
	waitForTimeout(t, 15*time.Second, func() bool { return f.has(11, "fixture/safe") })
}

func TestRPCEventsWithPendingTelegramInputs(t *testing.T) {
	floodDir := t.TempDir()
	startedPath := filepath.Join(floodDir, "started")
	stopPath := filepath.Join(floodDir, "stop")
	donePath := filepath.Join(floodDir, "done")
	t.Setenv("OMP_TELEGRAM_FIXTURE_EVENT_FLOOD_STARTED", startedPath)
	t.Setenv("OMP_TELEGRAM_FIXTURE_EVENT_FLOOD_STOP", stopPath)
	t.Setenv("OMP_TELEGRAM_FIXTURE_EVENT_FLOOD_DONE", donePath)
	wait := func(condition func() bool) {
		t.Helper()
		waitForTimeout(t, 15*time.Second, condition)
	}

	f, db, send := setupBridge(t)
	send(update(1, 11, "/new "+t.TempDir()))
	wait(func() bool { binding, err := db.Binding(99, -10, 11); return err == nil && binding.Session != "" })
	send(update(2, 11, "event-pressure"))
	wait(func() bool {
		_, err := os.Stat(startedPath)
		return err == nil
	})
	wait(func() bool {
		var state string
		return db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state) == nil && state == "submitted"
	})

	// Keep the emitter running until both queued inputs and independent controls
	// have produced observable results; no sleep is used to guess when load starts.
	for _, input := range []struct {
		id   int64
		text string
	}{
		{id: 3, text: "/followup queued-under-flood-one"},
		{id: 4, text: "/followup queued-under-flood-two"},
	} {
		send(update(input.id, 11, input.text))
		wait(func() bool {
			var state string
			return db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", input.id).Scan(&state) == nil && state == "pending"
		})
	}
	send(update(5, 11, "/status"))
	wait(func() bool { return f.has(11, "fixture/safe") })
	send(update(6, 11, "/name flood-control"))
	wait(func() bool { return f.has(11, "Session named: flood-control") })

	if _, err := os.Stat(donePath); err == nil {
		t.Fatal("event flood ended before the test released it")
	}
	if err := os.WriteFile(stopPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	wait(func() bool {
		_, err := os.Stat(donePath)
		return err == nil
	})

	for _, id := range []int64{2, 3, 4} {
		wait(func() bool {
			var state string
			return db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state) == nil && state == "done"
		})
	}
	wait(func() bool {
		return f.has(11, "answer: queued-under-flood-one") && f.has(11, "answer: queued-under-flood-two")
	})
}

func TestBusyRetryKeepsSingleDispatchOwner(t *testing.T) {
	dir := t.TempDir()
	gate := filepath.Join(dir, "release")
	trace := filepath.Join(dir, "rpc")
	t.Setenv("OMP_TELEGRAM_FIXTURE_PROMPT_ACK_GATE", gate)
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
	_, db, send := setupBridge(t)
	t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0600) })
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	send(update(2, 11, "delayed-busy-once"))
	waitFixtureRPCTrace(t, trace, "prompt", "delayed-busy-once")
	// Another delivered update forces a scan while the first ID is submitted.
	send(update(3, 11, "/help"))
	waitInputDone(t, db, 3)
	requireStoreOK(t, os.WriteFile(gate, nil, 0600))
	waitFor(t, func() bool {
		var state string
		err := db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state)
		return err == nil && state == "pending"
	})
	// Force another dispatch scan before the idle probe permits the retry.
	send(update(4, 11, "/followup after-busy"))
	waitInputDone(t, db, 2)
	waitInputDone(t, db, 4)
	if researchTraceCount(trace, "prompt", "delayed-busy-once") != 2 || researchTraceCount(trace, "prompt", "after-busy") != 1 {
		t.Fatal("busy rejection duplicated work or lost the following prompt")
	}
}

func TestPromptStopRPCOrderUnderDelayedAcknowledgement(t *testing.T) {
	root := t.TempDir()
	orderPath := filepath.Join(root, "rpc-order")
	releasePath := filepath.Join(root, "release-prompt-ack")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_ORDER", orderPath)
	t.Setenv("OMP_TELEGRAM_FIXTURE_PROMPT_ACK_GATE", releasePath)
	_, db, send := setupBridge(t)
	t.Cleanup(func() { _ = os.WriteFile(releasePath, nil, 0600) })
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	send(update(2, 11, "delayed-prompt-ack"))
	waitFor(t, func() bool {
		var state string
		return db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state) == nil && state == "submitted"
	})
	send(update(3, 11, "/stop"))
	waitInputDone(t, db, 3)
	time.Sleep(25 * time.Millisecond)
	if err := os.WriteFile(releasePath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		data, err := os.ReadFile(orderPath)
		return err == nil && strings.Count(string(data), "\n") == 2
	})
	data, err := os.ReadFile(orderPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != "prompt\nabort" {
		t.Fatalf("OMP RPC command order = %q, want prompt then abort", data)
	}
}

func TestRunCancellationSettlesActiveAndPendingPrompts(t *testing.T) {
	root := t.TempDir()
	orderPath := filepath.Join(root, "rpc-order")
	releasePath := filepath.Join(root, "release-prompt-ack")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_ORDER", orderPath)
	t.Setenv("OMP_TELEGRAM_FIXTURE_PROMPT_ACK_GATE", releasePath)
	db, err := store.Open(t.TempDir())
	requireStoreOK(t, err)
	defer db.Close()
	previous := http.DefaultTransport
	fake := &fakeHTTP{updates: make(chan telegram.Update, 32)}
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = previous }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	executable, err := os.Executable()
	requireStoreOK(t, err)
	cfg := config.Config{Token: "fake", AllowedUsers: []int64{7}, AllowedChats: []int64{-10}, WorkspaceRoot: t.TempDir(), OMP: executable, DataDir: root, MaxWorkers: 1, QueueCapacity: 4, OMPArgsFingerprint: strings.Repeat("a", 64)}
	logs := testLogs(t)
	go func() { done <- Run(ctx, cfg, db, logs, testAppVersion) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("normal Run cancellation returned an error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon shutdown timed out")
		}
		var active, pending string
		requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&active))
		requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=3").Scan(&pending))
		if active != "uncertain" || pending != "cancelled" {
			t.Errorf("shutdown input states = %s, %s; want uncertain, cancelled", active, pending)
		}
		binding, err := db.Binding(99, -10, 11)
		requireStoreOK(t, err)
		if !binding.Running || !binding.Interrupted {
			t.Errorf("shutdown did not retain an interrupted running binding: %+v", binding)
		}
	}()
	fake.updates <- update(1, 11, "/new "+t.TempDir())
	waitBinding(t, db, 11)
	fake.updates <- update(2, 11, "delayed-prompt-ack")
	waitFor(t, func() bool {
		data, err := os.ReadFile(orderPath)
		return err == nil && string(data) == "prompt\n"
	})
	fake.updates <- update(3, 11, "/followup queued-at-shutdown")
	waitFor(t, func() bool {
		var state string
		return db.DB.QueryRow("SELECT state FROM inbox WHERE id=3").Scan(&state) == nil && state == "pending"
	})
}

func TestRuntimeReplacementDropsQueuedStaleRPC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	staleAbortStarted := make(chan struct{}, 1)
	newRuntimeStarted := make(chan struct{}, 1)
	w := testWorker(t, &worker{
		ctx:                ctx,
		cancel:             cancel,
		binding:            store.Binding{Generation: 1},
		taskState:          taskState{active: 2},
		turn:               1,
		rpcOperationActive: true,
		rpcOperations: []rpcOperation{{
			generation: 1,
			active:     2,
			turn:       1,
			kind:       "abort",
			call: func(context.Context) (json.RawMessage, error) {
				staleAbortStarted <- struct{}{}
				return nil, nil
			},
		}},
	})
	promptRelease := make(chan struct{})
	promptReturned := make(chan struct{})
	var releaseOnce sync.Once
	releasePrompt := func() { releaseOnce.Do(func() { close(promptRelease) }) }
	go func() {
		<-promptRelease
		w.operationReturned(operationResult{generation: 1, active: 2, turn: 1, kind: "prompt"})
		close(promptReturned)
	}()
	t.Cleanup(func() {
		releasePrompt()
		<-promptReturned
		cancel()
		w.background.Wait()
	})
	w.releaseRuntimeWithReason(false, "explicit")
	if !w.rpcOperationActive {
		t.Fatal("runtime teardown released the active prompt lane before its result returned")
	}
	w.binding.Generation = 2
	w.turn = 2
	w.rpcOperations = append(w.rpcOperations, rpcOperation{
		generation: 2,
		turn:       2,
		kind:       "new_runtime_probe",
		call: func(context.Context) (json.RawMessage, error) {
			newRuntimeStarted <- struct{}{}
			return nil, nil
		},
	})
	releasePrompt()
	select {
	case <-promptReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("old prompt result did not release the RPC lane")
	}
	select {
	case <-staleAbortStarted:
		t.Fatal("queued abort from the released runtime was dispatched")
	case <-newRuntimeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("new runtime operation did not dispatch after the old prompt returned")
	}
	result := waitOperation(t, w)
	if result.kind != "new_runtime_probe" || result.generation != 2 {
		t.Fatalf("dispatched operation = %+v, want new runtime probe", result)
	}
}

func TestTopicRenameDoesNotBlockWorker(t *testing.T) {
	f, db, send := setupBridge(t)
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	f.mu.Lock()
	f.forumTopicEditGate = gate
	f.forumTopicEditStarted = started
	f.mu.Unlock()
	defer close(gate)
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("topic rename did not reach Telegram")
	}
	send(update(2, 11, "/status"))
	waitFor(t, func() bool { return f.has(11, "fixture/safe") })
	waitInputDone(t, db, 2)
}

func TestNewNamesPreviouslyUnboundTopicFromWorkspace(t *testing.T) {
	f, db, send := setupBridge(t)
	workspace := filepath.Join(t.TempDir(), "project")
	send(update(1, 11, "/new "+workspace))
	waitBinding(t, db, 11)
	waitFor(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.forumTopicEdits) == 1
	})
	f.mu.Lock()
	edits := append([]map[string]any(nil), f.forumTopicEdits...)
	f.mu.Unlock()
	if len(edits) != 1 || edits[0]["chat_id"] != float64(-10) || edits[0]["message_thread_id"] != float64(11) || edits[0]["name"] != "project" {
		t.Fatalf("topic edits = %+v", edits)
	}
	send(update(2, 11, "/close"))
	waitInputDone(t, db, 2)
	send(update(3, 11, "/new "+filepath.Join(t.TempDir(), "replacement")))
	waitFor(t, func() bool {
		binding, err := db.Binding(99, -10, 11)
		return err == nil && binding.Generation > 1
	})
	f.mu.Lock()
	editCount := len(f.forumTopicEdits)
	f.mu.Unlock()
	if editCount != 1 {
		t.Fatalf("existing topic was renamed during replacement: %d edits", editCount)
	}
}
func TestUnauthorizedUpdateCannotSpawn(t *testing.T) {
	_, db, send := setupBridge(t)
	u := update(1, 11, "/new "+t.TempDir())
	u.Message.From.ID = 666
	send(u)
	waitFor(t, func() bool {
		var state string
		_ = db.DB.QueryRow("SELECT state FROM inbox WHERE id=1").Scan(&state)
		return state == "ignored"
	})
	var raw []byte
	var offset int64
	requireStoreOK(t, db.DB.QueryRow("SELECT raw FROM inbox WHERE id=1").Scan(&raw))
	requireStoreOK(t, db.DB.QueryRow("SELECT value FROM meta WHERE key='offset'").Scan(&offset))
	if len(raw) != 0 || offset != 2 {
		t.Fatalf("ignored update retained payload or lost offset: raw=%q offset=%d", raw, offset)
	}
	if _, e := db.Binding(99, -10, 11); e == nil {
		t.Fatal("unauthorized binding")
	}
}
func TestSplitPreservesUnicodeAndLength(t *testing.T) {
	text := strings.Repeat("字😀<&>\n", 1800)
	parts := split(text, 3800)
	if strings.Join(parts, "") != text {
		t.Fatal("content changed")
	}
	for _, p := range parts {
		if len(utf16.Encode([]rune(p))) > 3800 {
			t.Fatal("Telegram length exceeded")
		}
	}
}
func TestProgressToolPayloadUTF16Boundary(t *testing.T) {
	exact := `"` + strings.Repeat("a", 98) + `"`
	if got := progressToolPayload([]byte(exact)); got != exact {
		t.Fatalf("exactly 100 UTF-16 units were truncated: %q", got)
	}
	for _, tc := range []struct {
		raw, want string
	}{
		{`"` + strings.Repeat("a", 98) + `b"`, `"` + strings.Repeat("a", 98) + "…"},
		{`"` + strings.Repeat("a", 96) + `😀b"`, `"` + strings.Repeat("a", 96) + "😀…"},
		{`"` + strings.Repeat("a", 97) + `😀"`, `"` + strings.Repeat("a", 97) + "…"},
	} {
		got := progressToolPayload([]byte(tc.raw))
		if got != tc.want || utf16Length(got) > maxToolDetailUnits {
			t.Fatalf("payload boundary %q -> %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestProgressOffKeepsInternalTextWithoutLiveDelivery(t *testing.T) {
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "off"}}), taskState: taskState{busy: true}})
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"checking bridge"}}`))
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"read-1","toolName":"read","args":{"path":"private"}}`))
	w.event([]byte(`{"type":"tool_execution_update","toolCallId":"read-1","partialResult":"private output"}`))
	w.flushPreview()
	w.typing()
	if w.stream.String() != "checking bridge" || len(w.progress.ActiveTools) != 1 || w.progress.ActiveTools["read-1"].Args != "" || w.progress.ActiveTools["read-1"].Detail != "" {
		t.Fatal("off mode stopped internal progress tracking")
	}
	if w.previewBusy || w.previewID != 0 || w.lastPreview != "" {
		t.Fatal("off mode started live progress delivery")
	}
	if !w.lastTyping.IsZero() {
		t.Fatal("off mode sent a typing action")
	}
}

func TestProgressTypingOnlySuppressesMessagesButSendsTyping(t *testing.T) {
	w, f, _ := setupWorkspaceWorker(t)
	w.b.cfg.ProgressMode = "typing-only"
	w.b.cfg.ShowThinking = true
	w.active, w.busy = 10, true
	allowInitialProgress(w)
	w.previewResult = make(chan previewResult, 1)
	f.typingRequests = make(chan context.Context, 1)
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"checking bridge"}}`))
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"read-1","toolName":"read","args":{"path":"private"}}`))
	w.event([]byte(`{"type":"tool_execution_update","toolCallId":"read-1","partialResult":"private output"}`))
	w.flushPreview()
	w.typing()
	if w.stream.String() != "checking bridge" || len(w.progress.ActiveTools) != 1 || w.progress.ActiveTools["read-1"].Args != "" || w.progress.ActiveTools["read-1"].Detail != "" {
		t.Fatal("typing-only mode changed internal progress tracking")
	}
	if w.previewBusy || w.previewID != 0 || w.lastPreview != "" {
		t.Fatal("typing-only mode started live progress delivery")
	}
	select {
	case <-f.typingRequests:
		w.stopTyping()
	case <-time.After(time.Second):
		t.Fatal("typing-only mode did not reach sendChatAction")
	}
	w.previewID = 42
	w.flushPreview()
	w.background.Wait()
	if w.previewBusy || f.messageCount() != 0 {
		t.Fatal("typing-only mode sent or edited a progress message")
	}
}

const progressSummaryEvent = `{"type":"message_update","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private"},{"type":"thinking","thinking":"Reviewing files","summary":true,"thinkingSignature":"signature"}]},"assistantMessageEvent":{"type":"thinking_delta","contentIndex":1,"delta":"untrusted delta"}}`

func TestProgressThinkingVisibility(t *testing.T) {
	for _, tc := range []struct {
		mode             string
		enabled, visible bool
	}{
		{"summary", false, false}, {"verbose", false, false},
		{"summary", true, true}, {"verbose", true, true},
		{"off", true, false}, {"typing-only", true, false},
	} {
		w := testWorker(t, &worker{taskState: taskState{active: 10, busy: true}})
		w.b.cfg.ProgressMode, w.b.cfg.ShowThinking = tc.mode, tc.enabled
		for _, marker := range []string{"summary", "titles"} {
			w.event([]byte(strings.Replace(progressSummaryEvent, "summary", marker, 1)))
			preview := w.renderProgress()
			if strings.Contains(preview, "Thinking...") != tc.visible || strings.Contains(preview, "Reviewing files") != tc.visible || strings.Contains(preview, "private") || strings.Contains(preview, "signature") || strings.Contains(preview, "untrusted delta") {
				t.Fatalf("mode %s, enabled %t, %s: unexpected preview %q", tc.mode, tc.enabled, marker, preview)
			}
		}
	}
}

func TestProgressThinkingOnlyShowsMarkedSummary(t *testing.T) {
	w, f, _ := setupWorkspaceWorker(t)
	w.b.cfg.ProgressMode, w.b.cfg.ShowThinking = "summary", true
	w.active, w.busy = 10, true
	w.previewResult = make(chan previewResult, 1)
	requireStoreOK(t, w.b.db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, w.b.db.Mark(10, "submitted"))
	w.event([]byte(progressSummaryEvent))
	sendRealtimePreview(t, w)
	if !f.has(11, "Reviewing files") {
		t.Fatal("provider summary missing from Telegram progress")
	}
	for _, block := range []string{
		`{"type":"thinking","thinking":"private","summary":false}`,
		`{"type":"thinking","thinking":"private"}`,
		`{"type":"redactedThinking","thinking":"private","summary":true}`,
		`{"type":"redactedThinking","thinking":"private","titles":true}`,
		`{"type":"thinking","thinking":"private","titles":false}`,
		`{"type":"thinking","thinking":"private","titles":"true"}`,
	} {
		w.event([]byte(`{"type":"message_update","message":{"role":"assistant","content":[` + block + `]},"assistantMessageEvent":{"type":"thinking_delta","contentIndex":0,"delta":"private"}}`))
		preview := w.renderProgress()
		if !strings.Contains(preview, "Thinking...") || strings.Contains(preview, "private") || strings.Contains(preview, "Reviewing files") {
			t.Fatalf("expected only the thinking phase: %q", preview)
		}
	}
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"thinking_end","content":"private"}}`))
	if strings.Contains(w.renderProgress(), "Thinking") {
		t.Fatal("thinking phase survived thinking_end")
	}
	w.event([]byte(progressSummaryEvent))
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"answer"}}`))
	sendRealtimePreview(t, w)
	if strings.Contains(w.lastPreview, "Thinking") || !strings.Contains(w.lastPreview, "answer") {
		t.Fatalf("stale thinking preview after answer: %q", w.lastPreview)
	}
}

func TestProgressThinkingTitlesShareSummaryBudget(t *testing.T) {
	w, f, _ := setupWorkspaceWorker(t)
	w.b.cfg.ProgressMode, w.b.cfg.ShowThinking = "summary", true
	w.b.cfg.ThinkingMaxLength = 15
	w.active, w.busy = 10, true
	w.previewResult = make(chan previewResult, 1)
	requireStoreOK(t, w.b.db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, w.b.db.Mark(10, "submitted"))
	const snapshot = `{"type":"message_update","message":{"role":"assistant","content":[
		{"type":"thinking","summary":true,"thinking":"Read"},
		{"type":"thinking","thinking":"private"},
		{"type":"thinking","titles":true,"thinking":"Check\n\nEdit\n","thinkingSignature":"signature"}]},
		"assistantMessageEvent":{"type":"thinking_delta","contentIndex":2,"delta":"private"}}`
	w.event([]byte(snapshot))
	first := sendRealtimePreview(t, w)
	if !f.has(11, "Read\nCheck\nEdit") || f.has(11, "private") || f.has(11, "signature") {
		t.Fatal("title lines were lost or unmarked text entered the progress message")
	}
	w.event([]byte(strings.Replace(snapshot, `Edit\n`, `Edit\nTest\n`, 1)))
	next := sendRealtimePreview(t, w)
	if next.id != first.id || next.created || w.progress.Thinking.summary != "Check\nEdit\nTest" {
		t.Fatal("title refresh did not drop just the oldest complete line")
	}
	w.event([]byte(`{"type":"auto_retry_start"}`))
	if strings.Contains(w.renderProgress(), "Check") || w.hasAssistantBody() || len(researchReplies(t, w, 10)) != 0 {
		t.Fatal("temporary titles survived retry or entered formal delivery")
	}
}

func TestProgressThinkingGroupsAdjacentSummaries(t *testing.T) {
	w, f, _ := setupWorkspaceWorker(t)
	w.b.cfg.ProgressMode, w.b.cfg.ShowThinking = "summary", true
	w.active, w.busy = 10, true
	w.previewResult = make(chan previewResult, 1)
	requireStoreOK(t, w.b.db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, w.b.db.Mark(10, "submitted"))
	w.event([]byte(progressSummaryEvent))
	first := sendRealtimePreview(t, w)
	const snapshot = `{"type":"message_update","message":{"role":"assistant","content":[
		{"type":"thinking","summary":true,"thinking":"previous phase"},
		{"type":"text","text":"answer"},
		{"type":"thinking","summary":true,"thinking":"Reviewing files"},
		{"type":"thinking","summary":false,"thinking":"private"},
		{"type":"thinking","summary":true,"thinking":"NEXT"},
		{"type":"thinking","summary":true,"thinking":"future"}]},
		"assistantMessageEvent":{"type":"thinking_delta","contentIndex":4}}`
	w.event([]byte(strings.NewReplacer("NEXT", "", "thinking_delta", "thinking_start").Replace(snapshot)))
	if w.renderProgress() != first.text {
		t.Fatal("empty new block erased the previous summary")
	}
	for _, tc := range []struct{ next, want string }{
		{"Checking", "Checking"},
		{"Checking results", "Checking results"},
		{`Checking\nresults again`, "Checking\nresults again"},
		{`**Checking results**\n\n**Verifying**\r\n \t\r\n\r\n**Done**`, "<b>Checking results</b>\n<b>Verifying</b>\n<b>Done</b>"},
		{`**One**\n\u00a0\n  **Two**`, "<b>One</b>\n<b>Two</b>"},
	} {
		w.event([]byte(strings.Replace(snapshot, "NEXT", tc.next, 1)))
		edited := sendRealtimePreview(t, w)
		if edited.created || edited.id != first.id {
			t.Fatal("summary update replaced the progress message")
		}
		f.mu.Lock()
		text := f.messages[len(f.messages)-1]["text"].(string)
		f.mu.Unlock()
		_, summary, _ := strings.Cut(text, "<b>Thinking summary:</b>\n")
		if summary != "Reviewing files\n"+tc.want {
			t.Fatalf("unexpected Telegram summary: %q", summary)
		}
	}
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"toolcall_start"}}`))
	if strings.Contains(w.renderProgress(), "Reviewing files") {
		t.Fatal("tool call retained the previous thinking run")
	}
}

func TestProgressThinkingConfiguredLength(t *testing.T) {
	for _, limit := range []int{1, 7, 1500, 2200} {
		w := testWorker(t, &worker{taskState: taskState{active: 10, busy: true}})
		w.b.cfg.ProgressMode, w.b.cfg.ShowThinking = "summary", true
		w.b.cfg.ThinkingMaxLength = limit
		want := strings.Repeat("x", limit-1) + "Z"
		w.event([]byte(strings.Replace(progressSummaryEvent, "Reviewing files", "prefix"+want, 1)))
		_, summary, _ := strings.Cut(telegram.ConvertMarkdown(w.renderProgress()), "<b>Thinking summary:</b>\n")
		if summary != want {
			t.Fatalf("limit %d: unexpected rendered summary length %d", limit, utf16Length(summary))
		}
	}
}

func TestProgressThinkingIgnoresTrimmedWhitespaceInBudget(t *testing.T) {
	w := testWorker(t, &worker{taskState: taskState{active: 10, busy: true}})
	w.b.cfg.ProgressMode, w.b.cfg.ShowThinking = "summary", true
	for _, tc := range []struct {
		limit int
		input string
		want  string
	}{
		{7, `old\n    new`, "old\nnew"},
		{6, `old\n    new`, "new"},
		{7, `old  \r\n\t\u00a0new  `, "old\nnew"},
	} {
		w.b.cfg.ThinkingMaxLength = tc.limit
		w.event([]byte(strings.Replace(progressSummaryEvent, "Reviewing files", tc.input, 1)))
		_, summary, _ := strings.Cut(telegram.ConvertMarkdown(w.renderProgress()), "<b>Thinking summary:</b>\n")
		if summary != tc.want {
			t.Fatalf("limit %d, input %q: got %q, want %q", tc.limit, tc.input, summary, tc.want)
		}
	}
}

func TestProgressThinkingTailAndReset(t *testing.T) {
	w := testWorker(t, &worker{taskState: taskState{active: 10, busy: true}})
	w.b.cfg.ProgressMode, w.b.cfg.ShowThinking = "verbose", true
	const maxThinkingUnits = config.DefaultThinkingMaxLength
	long := strings.Replace(progressSummaryEvent, "Reviewing files", "old prefix"+strings.Repeat("\U00010000", maxThinkingUnits)+"tail", 1)
	w.event([]byte(long))
	preview := w.renderProgress()
	if !strings.Contains(preview, "tail") || strings.Contains(preview, "old prefix") || strings.Contains(preview, "\uFFFD") || utf16Length(w.progress.Thinking.summary) > maxThinkingUnits {
		t.Fatalf("unbounded or damaged thinking preview: %q", preview)
	}
	newest := strings.Repeat("x", maxThinkingUnits-3)
	multi := strings.Replace(progressSummaryEvent, `"thinking":"private"`, `"summary":true,"thinking":"old\uD800\uDC00"`, 1)
	w.event([]byte(strings.Replace(multi, "Reviewing files", newest, 1)))
	if w.progress.Thinking.summary != newest {
		t.Fatal("summary retained part of an older block")
	}
	exact := strings.Replace(multi, `old\uD800\uDC00`, `\uD800\uDC00`, 1)
	w.event([]byte(strings.Replace(exact, "Reviewing files", newest, 1)))
	if w.progress.Thinking.summary != "\U00010000\n"+newest {
		t.Fatal("summary dropped a complete line that fit exactly")
	}
	w.b.cfg.ThinkingMaxLength = 23
	w.event([]byte(strings.Replace(progressSummaryEvent, "Reviewing files", `**Older heading**\n**Latest**\n**Done**`, 1)))
	_, summary, _ := strings.Cut(telegram.ConvertMarkdown(w.renderProgress()), "<b>Thinking summary:</b>\n")
	if summary != "<b>Latest</b>\n<b>Done</b>" {
		t.Fatalf("expected only complete recent headings, got %q", summary)
	}
	w.event([]byte(`{"type":"auto_retry_start"}`))
	w.event([]byte(`{"type":"auto_retry_end"}`))
	if strings.Contains(w.renderProgress(), "Thinking") {
		t.Fatal("retry reused the old thinking preview")
	}
}

func TestProgressRenderingTracksConcurrentToolsAndLifecycle(t *testing.T) {
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "summary"}}), taskState: taskState{active: 10, busy: true}})
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"PRIVATE"}}`))
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"checking bridge"}}`))
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"read-1","toolName":"read","arguments":{"path":"SECRET path"},"result":"SECRET result"}`))
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"bash-1","toolName":"bash"}`))
	if got := w.progressStatus(); got != "Running tools..." {
		t.Fatalf("concurrent tool status = %q", got)
	}
	w.event([]byte(`{"type":"tool_execution_update","toolCallId":"read-1","partialResult":"SECRET partial"}`))
	w.event([]byte(`{"type":"tool_execution_end","toolCallId":"read-1","result":"SECRET final"}`))
	if len(w.progress.ActiveTools) != 1 || w.progress.ActiveTools["bash-1"].Name != "bash" {
		t.Fatal("ending one tool removed a concurrent tool")
	}
	progress := w.renderProgress()
	for _, want := range []string{"**Status:** Running tool...", "**Tools:**\n- bash: running"} {
		if !strings.Contains(progress, want) {
			t.Fatalf("summary progress missing %q: %q", want, progress)
		}
	}
	if len(w.progress.RecentTools) != 0 || w.progress.EarlierTools != 0 {
		t.Fatalf("summary recorded completed tools: %+v", w.progress)
	}
	for _, hidden := range []string{"Recent tools:", "read: completed", "PRIVATE", "SECRET path", "SECRET partial", "SECRET final", "toolCallId"} {
		if strings.Contains(progress, hidden) {
			t.Fatalf("summary progress leaked %q: %q", hidden, progress)
		}
	}
	w.b.cfg.ProgressMode = "verbose"
	w.event([]byte(`{"type":"tool_execution_end","toolCallId":"bash-1","isError":true,"result":"SECRET result"}`))
	verbose := w.renderProgress()
	for _, want := range []string{"**Status:** Running\n\n**Recent tools:**\n- bash: failed (", "Result: `\"SECRET result\"`"} {
		if !strings.Contains(verbose, want) {
			t.Fatalf("verbose progress missing %q: %q", want, verbose)
		}
	}
	for _, hidden := range []string{"read: completed", "PRIVATE"} {
		if strings.Contains(verbose, hidden) {
			t.Fatalf("verbose progress leaked %q: %q", hidden, verbose)
		}
	}
	w.b.cfg.ProgressMode = "summary"
	got := w.renderProgress()
	if strings.Contains(got, "Recent tools:") || strings.Contains(got, "bash: failed") || !strings.Contains(got, "**Status:** Running") {
		t.Fatalf("summary showed verbose tool history: %q", got)
	}
}

func TestVerboseToolDetailsStayWithCallAndTruncate(t *testing.T) {
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "verbose"}}), taskState: taskState{active: 10, busy: true}})
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"read-1","toolName":"read","args":{"path":"a.txt"}}`))
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"bash-1","toolName":"bash","args":{"command":"echo hello"}}`))
	w.event([]byte(`{"type":"tool_execution_update","toolCallId":"read-1","partialResult":"reading first"}`))
	w.event([]byte(`{"type":"tool_execution_update","toolCallId":"bash-1","partialResult":"running second"}`))
	w.event([]byte(`{"type":"tool_execution_update","toolCallId":"unknown","partialResult":"unrelated"}`))
	progress := w.renderProgress()
	for _, want := range []string{"- bash: running\n  Args: `{\"command\":\"echo hello\"}`\n  Update: `\"running second\"`", "- read: running\n  Args: `{\"path\":\"a.txt\"}`\n  Update: `\"reading first\"`"} {
		if !strings.Contains(progress, want) {
			t.Fatalf("concurrent tool detail missing %q: %q", want, progress)
		}
	}
	if strings.Contains(progress, "unrelated") {
		t.Fatalf("unknown tool update became visible: %q", progress)
	}
	w.event([]byte(fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":"read-1","result":%q}`, strings.Repeat("😀", 200))))
	w.event([]byte(`{"type":"tool_execution_end","toolCallId":"bash-1"}`))
	progress = w.renderProgress()
	for _, want := range []string{"- read: completed (", "Result: `\"😀", "…", "- bash: completed (", "Update: `\"running second\"`"} {
		if !strings.Contains(progress, want) {
			t.Fatalf("completed tool detail missing %q: %q", want, progress)
		}
	}
	if strings.Contains(progress, "reading first") || utf16Length(progress) > maxProgressUnits {
		t.Fatalf("stale or unbounded tool detail: %q", progress)
	}
}

func TestVerboseToolPayloadRendersLiterally(t *testing.T) {
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "verbose"}}), taskState: taskState{active: 10, busy: true}})
	w.event([]byte(fmt.Sprintf(`{"type":"tool_execution_start","toolCallId":"bash-1","toolName":"bash","args":{"command":%q}}`, "echo **secret** `tick` <tag>")))
	w.event([]byte("{\"type\":\"tool_execution_update\",\"toolCallId\":\"bash-1\",\"partialResult\":{\n\"content\":\"**secret** <tag>\"}}"))
	got := telegram.ConvertMarkdown(w.renderProgress())
	for _, want := range []string{"<code>{\"command\":\"echo **secret** `tick` &lt;tag&gt;\"}</code>", "<pre>{\n\"content\":\"**secret** &lt;tag&gt;\"}</pre>"} {
		if !strings.Contains(got, want) {
			t.Fatalf("raw tool data changed by Telegram formatting: missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "<b>secret</b>") || strings.Contains(got, "<i>secret</i>") {
		t.Fatalf("tool data was interpreted as Markdown: %q", got)
	}
}

func TestVerboseProgressKeepsAssistantBodyOutOfToolActivity(t *testing.T) {
	db, err := store.Open(t.TempDir())
	requireStoreOK(t, err)
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Submit(10, 42))
	fake := &fakeHTTP{}
	previous := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = previous }()
	ctx, cancel := context.WithCancel(context.Background())
	w := testWorker(t, &worker{
		b:             testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "verbose"}, db: db, tg: newTestTelegram(t)}),
		key:           target{chat: -10, thread: 11},
		ctx:           ctx,
		cancel:        cancel,
		binding:       store.Binding{Generation: 1},
		turn:          1,
		taskState:     taskState{active: 10, activeReplyTo: 2, owner: 7, busy: true},
		previewResult: make(chan previewResult, 1),
		confirms:      make(map[string]confirmation),
	})
	w.progress.StartedAt = time.Now().Add(-progressInitialDelay)
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Inspecting source"}}`))
	w.event([]byte(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Inspecting source"}]}}`))
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"read-1","toolName":"read"}`))
	deliverReplies(t, w)
	done := make(chan struct{})
	go func() {
		w.run()
		close(done)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("worker did not stop")
		}
	}()
	waitFor(t, func() bool { return fake.messageCount() == 2 })
	fake.mu.Lock()
	defer fake.mu.Unlock()
	formal, _ := fake.messages[0]["text"].(string)
	preview, _ := fake.messages[1]["text"].(string)
	if !strings.Contains(formal, "Inspecting source") || strings.Contains(formal, "read: running") {
		t.Fatalf("formal body was lost or mixed with later tool state: %q", formal)
	}
	if strings.Contains(preview, "Inspecting source") || !strings.Contains(preview, "read: running") {
		t.Fatalf("new preview did not follow the separate formal body: %q", preview)
	}
}

func TestManualCompactionDoesNotReuseTaskProgress(t *testing.T) {
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "summary"}}), progressTransport: progressTransport{previewID: 42}})
	w.beginSessionOperation(sessionOperationCompact)
	if got := w.renderProgress(); got != "" {
		t.Fatalf("manual compaction rendered task progress: %q", got)
	}
}

func TestAgentStartPreservesRetryState(t *testing.T) {
	w := testWorker(t, &worker{taskState: taskState{active: 10, busy: true}})
	w.event([]byte(`{"type":"auto_retry_start"}`))
	if !w.progress.Retrying {
		t.Fatal("auto_retry_start did not enable retry state")
	}
	w.event([]byte(`{"type":"agent_start"}`))
	if !w.progress.Retrying {
		t.Fatal("agent_start cleared active retry state")
	}
	w.event([]byte(`{"type":"auto_retry_end"}`))
	if w.progress.Retrying {
		t.Fatal("auto_retry_end did not clear retry state")
	}
}

func TestHostToolCompletionWaitsForToolExecutionEnd(t *testing.T) {
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "verbose"}}), taskState: taskState{active: 10, busy: true}})
	w.event([]byte(`{"type":"tool_execution_start","toolCallId":"tool-1","toolName":"telegram_send"}`))
	w.event([]byte(`{"type":"host_tool_call","id":"host-1","toolCallId":"tool-1","toolName":"telegram_send","arguments":{"path":"out.png"}}`))
	if progress := w.renderProgress(); !strings.Contains(progress, `{"path":"out.png"}`) || !strings.Contains(progress, "Args: `") {
		t.Fatalf("host tool arguments missing from active progress: %q", progress)
	}
	w.event([]byte(`{"type":"host_tool_cancel","targetId":"host-1"}`))
	if _, ok := w.progress.ActiveTools["tool-1"]; !ok {
		t.Fatal("host tool event ended progress before tool_execution_end")
	}
	w.event([]byte(`{"type":"tool_execution_end","toolCallId":"tool-1"}`))
	if len(w.progress.ActiveTools) != 0 {
		t.Fatal("tool_execution_end did not clear active host tool")
	}
	if progress := w.renderProgress(); !strings.Contains(progress, `{"path":"out.png"}`) || !strings.Contains(progress, "telegram_send: completed") {
		t.Fatalf("host tool arguments missing from completed progress: %q", progress)
	}
}

func TestProgressStatusPriorityAndBounds(t *testing.T) {
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "verbose"}}), taskState: taskState{active: 10, busy: true}})
	w.startProgressTool("tool-1", "bash")
	w.compacting = true
	if !strings.Contains(w.renderProgress(), "**Status:** Compacting context...") {
		t.Fatal("compaction status was not rendered")
	}
	w.progress.Retrying = true
	progress := w.renderProgress()
	if !strings.Contains(progress, "**Status:** Retrying automatically...") || len(utf16.Encode([]rune(progress))) > maxProgressUnits {
		t.Fatalf("retry priority or progress bound failed: %d UTF-16 units", len(utf16.Encode([]rune(progress))))
	}
	const completedToolCalls = 9
	for i := range completedToolCalls {
		id := fmt.Sprintf("tool-%d", i)
		w.event([]byte(fmt.Sprintf(`{"type":"tool_execution_start","toolCallId":%q,"toolName":%q}`, id, id)))
		w.event([]byte(fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":%q,"isError":%t,"result":{"content":[{"type":"text","text":"PRIVATE RESULT"}]}}`, id, i == completedToolCalls-1)))
	}
	progress = w.renderProgress()
	for _, want := range []string{"4 earlier omitted", "tool-4: completed", "tool-8: failed"} {
		if !strings.Contains(progress, want) {
			t.Fatalf("tool history missing %q: %q", want, progress)
		}
	}
	if strings.Index(progress, "tool-4: completed") >= strings.Index(progress, "tool-8: failed") {
		t.Fatalf("recent tool history reordered: %q", progress)
	}
	if strings.Count(progress, "- tool-") != 5 || strings.Contains(progress, "tool-3: completed") || !strings.Contains(progress, "PRIVATE RESULT") || utf16Length(progress) > maxProgressUnits {
		t.Fatalf("unbounded or sensitive tool history: %q", progress)
	}
	for i := range maxActiveTools {
		id := fmt.Sprintf("heavy-%d", i)
		w.event([]byte(fmt.Sprintf(`{"type":"tool_execution_start","toolCallId":%q,"toolName":%q,"args":{"command":%q}}`, id, id, strings.Repeat("`", 120))))
		w.event([]byte(fmt.Sprintf(`{"type":"tool_execution_update","toolCallId":%q,"partialResult":%q}`, id, strings.Repeat("`", 120))))
	}
	progress = w.renderProgress()
	if utf16Length(progress) > maxProgressUnits || strings.Contains(progress, "Output:") {
		t.Fatalf("tool/status progress exceeded Telegram budget or included body: %d UTF-16 units", utf16Length(progress))
	}
}

func TestProgressCompletionFences(t *testing.T) {
	for _, result := range []previewResult{
		{generation: 6, turn: 8, id: 99, text: "stale generation"},
		{generation: 7, turn: 9, id: 99, text: "stale turn"},
	} {
		w := testWorker(t, &worker{binding: store.Binding{Generation: 7}, turn: 8, progressTransport: progressTransport{previewBusy: true, previewID: 42, lastPreview: "current", finishing: true}})
		w.previewFinished(result)
		if w.previewID != 42 || w.lastPreview != "current" || !w.finishing {
			t.Fatalf("stale progress result changed current turn: %#v", w)
		}
	}
	w := testWorker(t, &worker{binding: store.Binding{Generation: 7}, turn: 8, progressTransport: progressTransport{previewBusy: true, previewID: 42, lastPreview: "current"}})
	w.previewFinished(previewResult{generation: 7, turn: 8, id: 42, text: "failed", err: errors.New("edit failed")})
	if w.progressSuppressed || w.lastPreview != "current" || w.previewID != 42 {
		t.Fatal("edit failure was not retained for a later retry")
	}
}

func TestProgressEditCannotRestoreClearedAssociation(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	requireStoreOK(t, db.CompleteInboxWithReplies(context.Background(), 10, 7, 8, []string{"reply"}))
	requireStoreOK(t, db.SetProgressMessage(10, 7, 77))
	requireStoreOK(t, db.ClearProgressMessage(10, 77))
	fake := &fakeHTTP{}
	previous := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = previous }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{
		b:                 testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "summary"}, db: db, tg: newTestTelegram(t), fatal: make(chan error, 1)}),
		binding:           store.Binding{Generation: 7},
		turn:              8,
		ctx:               ctx,
		cancel:            cancel,
		taskState:         taskState{active: 10, busy: true},
		progressTransport: progressTransport{previewID: 77, lastPreview: "current"},
		previewResult:     make(chan previewResult, 1),
		confirms:          make(map[string]confirmation),
	})
	w.flushPreview()
	result := <-w.previewResult
	if result.created {
		t.Fatal("Edit response was marked as a newly created progress message")
	}
	w.previewFinished(result)
	var progressID int64
	requireStoreOK(t, db.DB.QueryRow("SELECT COUNT(*) FROM progress_messages WHERE inbox_id=10").Scan(&progressID))
	if progressID != 0 {
		t.Fatalf("late edit restored progress association: %d", progressID)
	}
	select {
	case err := <-w.b.fatal:
		t.Fatalf("late edit made bridge fatal: %v", err)
	default:
	}
}

func TestProgressAssociationFailureDeletesSentMessage(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	_, err = db.DB.Exec(`CREATE TRIGGER reject_progress_association BEFORE INSERT ON progress_messages BEGIN SELECT RAISE(FAIL,'injected progress association failure'); END`)
	requireStoreOK(t, err)
	fake := &fakeHTTP{}
	previous := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = previous }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{
		b:             testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "summary"}, db: db, tg: newTestTelegram(t), fatal: make(chan error, 1)}),
		binding:       store.Binding{Generation: 1},
		ctx:           ctx,
		cancel:        cancel,
		taskState:     taskState{active: 10, owner: 7, busy: true},
		turn:          1,
		previewResult: make(chan previewResult, 1),
		confirms:      make(map[string]confirmation),
	})
	w.flushPreview()
	result := <-w.previewResult
	if result.err != nil || result.id == 0 {
		t.Fatalf("initial progress send failed: %+v", result)
	}
	w.previewFinished(result)
	waitFor(t, func() bool { return len(fake.deletedMessageIDs()) == 1 })
	if got := fake.deletedMessageIDs(); len(got) != 1 || got[0] != result.id {
		t.Fatalf("orphan progress deletion = %v, want [%d]", got, result.id)
	}
	select {
	case err := <-w.b.fatal:
		if err == nil {
			t.Fatal("association failure reported a nil fatal error")
		}
	default:
		t.Fatal("association failure did not remain fatal")
	}
}

func TestProgressModeDoesNotChangeDurableCompletion(t *testing.T) {
	for _, mode := range []string{"off", "typing-only", "summary", "verbose"} {
		t.Run(mode, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
				t.Fatal(err)
			}
			if err = db.Mark(10, "submitted"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: mode}, db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
			w.b.cfg.ShowThinking = true
			w.event([]byte(progressSummaryEvent))
			w.stream.WriteString("answer")
			w.finish()
			output, err := db.NextOutput()
			if err != nil || output.Text != "answer" {
				t.Fatalf("durable output = %#v, err = %v", output, err)
			}
			var state string
			if err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil || state != "done" {
				t.Fatalf("inbox state = %q, err = %v", state, err)
			}
		})
	}
}

func TestReplyCommitFailurePreservesUncommittedBody(t *testing.T) {
	for _, kind := range []string{"done", "cancelled", "uncertain", "research"} {
		t.Run(kind, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			requireStoreOK(t, err)
			defer db.Close()
			requireStoreOK(t, db.Accept(10, []byte(`{}`)))
			requireStoreOK(t, db.Mark(10, "submitted"))
			_, err = db.DB.Exec("CREATE TRIGGER reject_reply BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'reply rejected'); END")
			requireStoreOK(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			last := &terminalAssistant{}
			w := testWorker(t, &worker{
				b:   testBridge(t, &Bridge{db: db, fatal: make(chan error, 1)}),
				ctx: ctx, cancel: cancel, taskState: taskState{active: 10, owner: 7, busy: true},
				lastAssistant: last,
			})
			w.stream.WriteString("streamed reply")
			switch kind {
			case "done":
				w.finish()
			case "cancelled":
				w.finishCancelled("cancelled notice")
			case "uncertain":
				w.finishUncertain("uncertain notice")
			case "research":
				w.research.root, w.research.roundOpen = true, true
				w.commitResearchRound()
			}
			if ctx.Err() == nil || w.active != 10 || !w.busy || w.owner != 7 || queueState(t, w, 10) != "submitted" {
				t.Fatal("failed reply transaction lost the uncommitted task")
			}
			var outputs int
			requireStoreOK(t, db.DB.QueryRow("SELECT count(*) FROM outbox").Scan(&outputs))
			if outputs != 0 {
				t.Fatal("failed reply transaction left partial output")
			}
			if w.stream.String() != "streamed reply" || w.lastAssistant != last {
				t.Fatal("output cache was cleared before the reply transaction committed")
			}
			if kind == "research" && (!w.research.root || !w.research.roundOpen) {
				t.Fatal("failed round commit ended the research owner")
			}
		})
	}
}

func TestBridgeFailPreservesUnexpectedErrorsDuringShutdown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		shutdown bool
		err      error
		want     bool
	}{
		{name: "live cancellation", err: context.Canceled, want: true},
		{name: "shutdown cancellation", shutdown: true, err: context.Canceled},
		{name: "wrapped shutdown cancellation", shutdown: true, err: fmt.Errorf("append replies: %w", context.Canceled)},
		{name: "independent deadline", shutdown: true, err: context.DeadlineExceeded, want: true},
		{name: "storage failure", shutdown: true, err: errors.New("storage failed"), want: true},
		{name: "RPC failure", shutdown: true, err: errors.New("RPC transport failed"), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			b := &Bridge{ctx: ctx, fatal: make(chan error, 1)}
			if tc.shutdown {
				cancel()
			}
			b.fail(tc.err)
			select {
			case err := <-b.fatal:
				if !tc.want || err != tc.err {
					t.Fatalf("fatal error = %v, want reported=%t, original=%v", err, tc.want, tc.err)
				}
			default:
				if tc.want {
					t.Fatalf("unexpected error was not reported: %v", tc.err)
				}
			}
		})
	}
}

func TestShutdownDuringAssistantAppendPreservesPendingReply(t *testing.T) {
	db, err := store.Open(t.TempDir())
	requireStoreOK(t, err)
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := testBridge(t, &Bridge{db: db, ctx: ctx, fatal: make(chan error, 1)})
	w := testWorker(t, &worker{
		b: b, key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel,
		taskState: taskState{active: 10, owner: 7, busy: true},
	})
	assistantMessage(t, w, "Committed reply.")
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Pending reply."}}`))
	cancel()
	// Model an event selected just as shutdown cancels its append transaction.
	assistantMessage(t, w, "Pending reply.")
	if queueState(t, w, 10) != "submitted" || w.stream.String() != "Pending reply." {
		t.Fatal("cancelled append lost the uncommitted task or reply")
	}
	w.teardownWorker(false)
	if queueState(t, w, 10) != "uncertain" {
		t.Fatal("shutdown did not durably settle the interrupted task")
	}
	rows := researchReplies(t, w, 10)
	if len(rows) != 3 || !strings.Contains(rows[0], "Committed reply.") || !strings.Contains(rows[1], "Pending reply.") || rows[2] == "" {
		t.Fatalf("shutdown lost the committed body, pending reply, or interruption notice: %q", rows)
	}
	select {
	case err := <-b.fatal:
		t.Fatalf("normal shutdown reported a fatal error: %v", err)
	default:
	}
}

func TestDeliveryCleansDoneProgressAfterAllReplies(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	requireStoreOK(t, db.CompleteInboxWithReplies(context.Background(), 10, 7, 8, []string{"first", "second"}))
	requireStoreOK(t, db.SetProgressMessage(10, 7, 77))
	fake := &fakeHTTP{}
	previous := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = previous }()
	b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t)})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.deliver(ctx) }()
	waitFor(t, func() bool {
		ids := fake.deletedMessageIDs()
		return len(ids) == 1 && ids[0] == 77
	})
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "done" {
		t.Fatalf("inbox state = %q, want done", state)
	}
	var progressID int64
	requireStoreOK(t, db.DB.QueryRow("SELECT COUNT(*) FROM progress_messages WHERE inbox_id=10").Scan(&progressID))
	if progressID != 0 {
		t.Fatalf("progress association remained after delivery: %d", progressID)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("delivery loop returned error: %v", err)
	}
}

func TestProgressDeletionTransientFailureRetainsAssociation(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	requireStoreOK(t, db.CompleteInboxWithReplies(context.Background(), 10, 7, 8, []string{"reply"}))
	requireStoreOK(t, db.SetProgressMessage(10, 7, 77))
	out, err := db.NextOutput()
	requireStoreOK(t, err)
	requireStoreOK(t, db.MarkOutput(out.ID, "sending"))
	requireStoreOK(t, db.MarkOutput(out.ID, "done"))
	fake := &fakeHTTP{progressDeleteStatus: http.StatusInternalServerError}
	previous := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = previous }()
	b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t)})
	b.cleanupDeliveredProgress(context.Background(), 10)
	var progressID int64
	requireStoreOK(t, db.DB.QueryRow("SELECT COALESCE(MAX(message_id),0) FROM progress_messages WHERE inbox_id=10").Scan(&progressID))
	if progressID != 77 {
		t.Fatalf("failed deletion cleared progress association: %d", progressID)
	}
	fake.progressDeleteStatus = 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		b.runProgressJanitor(ctx, 10*time.Millisecond)
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitFor(t, func() bool {
		return db.DB.QueryRow("SELECT COUNT(*) FROM progress_messages WHERE inbox_id=10").Scan(&progressID) == nil && progressID == 0
	})
}

func TestProgressDeletionPermanentFailureClearsAssociation(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	requireStoreOK(t, db.CompleteInboxWithReplies(context.Background(), 10, 7, 8, []string{"reply"}))
	requireStoreOK(t, db.SetProgressMessage(10, 7, 77))
	out, err := db.NextOutput()
	requireStoreOK(t, err)
	requireStoreOK(t, db.MarkOutput(out.ID, "sending"))
	requireStoreOK(t, db.MarkOutput(out.ID, "done"))
	fake := &fakeHTTP{progressDeleteStatus: http.StatusBadRequest}
	previous := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = previous }()
	b := testBridge(t, &Bridge{db: db, tg: newTestTelegram(t)})
	b.cleanupDeliveredProgress(context.Background(), 10)
	var progressID int64
	requireStoreOK(t, db.DB.QueryRow("SELECT COUNT(*) FROM progress_messages WHERE inbox_id=10").Scan(&progressID))
	if progressID != 0 {
		t.Fatalf("permanent deletion failure retained progress association: %d", progressID)
	}
}

func TestProgressDeliveryFailureDoesNotAffectWorker(t *testing.T) {
	db, err := store.Open(t.TempDir())
	requireStoreOK(t, err)
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{}`)))
	requireStoreOK(t, db.Submit(10, 42))
	fake := &fakeHTTP{failProgress: true}
	old := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = old }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{ProgressMode: "summary"}, db: db, tg: newTestTelegram(t), fatal: make(chan error, 1)}),
		binding:       store.Binding{Generation: 1},
		ctx:           ctx,
		cancel:        cancel,
		taskState:     taskState{active: 10, owner: 7, busy: true},
		turn:          1,
		previewResult: make(chan previewResult, 1),
		confirms:      make(map[string]confirmation)})
	w.flushPreview()
	result := <-w.previewResult
	if result.err == nil {
		t.Fatal("failed Telegram progress delivery was reported as successful")
	}
	w.previewFinished(result)
	w.flushPreview()
	if !w.progressSuppressed || !w.busy || w.previewBusy || w.lastPreview != "" || w.previewID != 0 || len(w.confirms) != 0 || w.previewStopToken != "" {
		t.Fatal("initial progress failure changed worker task state incorrectly")
	}
	fake.mu.Lock()
	calls := fake.progressCalls
	fake.mu.Unlock()
	if calls != 1 {
		t.Fatalf("initial progress send retried %d times", calls)
	}
	select {
	case err := <-w.b.fatal:
		t.Fatalf("progress failure made daemon fatal: %v", err)
	default:
	}
}

func TestFinalPersistsWhilePreviewIsInFlight(t *testing.T) {
	db, e := store.Open(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if e = db.Accept(10, []byte(`{"update_id":10}`)); e != nil {
		t.Fatal(e)
	}
	if e = db.Mark(10, "submitted"); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, progressTransport: progressTransport{previewBusy: true}, confirms: map[string]confirmation{}})
	w.stream.WriteString("answer")
	w.finish()
	o, e := db.NextOutput()
	if e != nil || o.Text != "answer" {
		t.Fatalf("final was not persisted before preview completion: %v", e)
	}
	if !w.finishing {
		t.Fatal("preview finalization was not deferred")
	}
}

func TestTerminalRPCFailureIsUncertainAndSanitized(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
		t.Fatal(err)
	}
	if err = db.Mark(10, "submitted"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"partial answer"}}`))
	w.event([]byte(`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"partial answer"}],"stopReason":"error","errorMessage":"SECRET upstream diagnostics"}]}`))
	var state string
	if err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil || state != "uncertain" {
		t.Fatalf("terminal failure state = %q, error %v", state, err)
	}
	output := strings.Join(researchReplies(t, w, 10), "\n")
	if !strings.Contains(output, "omp reported that the task failed") || strings.Count(output, "partial answer") != 1 || strings.Contains(output, "SECRET") {
		t.Fatalf("terminal failure output = %q", output)
	}
}

func TestAssistantOverflowBeforeTerminalIsUncertain(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	before := w.binding
	requireStoreOK(t, w.b.db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, w.b.db.Mark(10, "submitted"))
	w.active, w.busy = 10, true
	w.stream.WriteString("partial answer" + strings.Repeat("x", maxAssistantOutputBytes-len("partial answer")-2))
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"more"}}`))
	var state string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "uncertain" || w.client != nil || !w.binding.Running || !sameBindingIdentity(w.binding, before) {
		t.Fatalf("preterminal overflow state=%s runtime=%v binding=%+v", state, w.client, w.binding)
	}
	reply := strings.Join(researchReplies(t, w, 10), "\n")
	if !strings.Contains(reply, "resource budget") || !strings.Contains(reply, "partial answer") {
		t.Fatalf("missing partial answer and overflow notice: %q", reply)
	}
}

func TestFinalizedAssistantOverflowBeforeTerminalIsUncertain(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	before := w.binding
	requireStoreOK(t, w.b.db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, w.b.db.Mark(10, "submitted"))
	w.active, w.busy = 10, true
	message, err := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", maxAssistantOutputBytes+1)}}}})
	requireStoreOK(t, err)
	w.event(message)
	var state string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "uncertain" || w.client != nil || !w.binding.Running || !sameBindingIdentity(w.binding, before) {
		t.Fatalf("finalized preterminal overflow state=%s runtime=%v", state, w.client)
	}
}

func TestStreamedAssistantMessageEndReplacesPendingBudget(t *testing.T) {
	db, err := store.Open(t.TempDir())
	requireStoreOK(t, err)
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
	text := strings.Repeat("a", 21*(1<<20)/10)
	for start := 0; start < len(text); start += 256 << 10 {
		end := min(start+256<<10, len(text))
		delta, err := json.Marshal(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": text[start:end]}})
		requireStoreOK(t, err)
		w.event(delta)
	}
	messageEnd, err := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}}})
	requireStoreOK(t, err)
	w.event(messageEnd)
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "done" {
		t.Fatalf("streamed 2.1 MiB reply finished as %s, want done", state)
	}
	rows, err := db.DB.Query("SELECT text FROM outbox WHERE inbox_id=10 ORDER BY id")
	requireStoreOK(t, err)
	defer rows.Close()
	count, bytes, last := 0, 0, ""
	for rows.Next() {
		requireStoreOK(t, rows.Scan(&last))
		count++
		bytes += len(last)
	}
	requireStoreOK(t, rows.Err())
	if count == 0 || count > maxFinalReplyMessages || bytes > maxFinalReplyBytes || last != replyTruncatedNotice {
		t.Fatalf("reply display budget: parts=%d bytes=%d last=%q", count, bytes, last)
	}
}

func TestFinalizedAssistantAndNewStreamShareBudget(t *testing.T) {
	for _, continued := range []bool{false, true} {
		t.Run(fmt.Sprintf("continued=%t", continued), func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			command("/new " + t.TempDir())
			requireStoreOK(t, w.b.db.Accept(10, []byte(`{"update_id":10}`)))
			requireStoreOK(t, w.b.db.Mark(10, "submitted"))
			w.active, w.busy = 10, true
			message, err := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", 2<<20)}}}})
			requireStoreOK(t, err)
			w.event(message)
			if continued {
				w.event([]byte(`{"type":"agent_end","isTerminal":false,"messages":[]}`))
				w.event([]byte(`{"type":"agent_start"}`))
			}
			delta, err := json.Marshal(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "delta": strings.Repeat("y", (2<<20)+1)}})
			requireStoreOK(t, err)
			w.event(delta)
			var state string
			requireStoreOK(t, w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
			if state != "uncertain" {
				t.Fatalf("combined assistant output over budget finished as %s", state)
			}
		})
	}
}

func TestTerminalDisplayOverflowStillCompletes(t *testing.T) {
	db, err := store.Open(t.TempDir())
	requireStoreOK(t, err)
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
	terminal, err := json.Marshal(map[string]any{"type": "agent_end", "isTerminal": true, "messages": []any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": strings.Repeat("answer\n", maxFinalReplyBytes/7)}}}}})
	requireStoreOK(t, err)
	w.event(terminal)
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "done" {
		t.Fatalf("terminal display overflow state = %q", state)
	}
	rows, err := db.DB.Query("SELECT text FROM outbox WHERE inbox_id=10 ORDER BY id")
	requireStoreOK(t, err)
	defer rows.Close()
	count, bytes := 0, 0
	last := ""
	for rows.Next() {
		requireStoreOK(t, rows.Scan(&last))
		count++
		bytes += len(last)
		if utf16Length(last) > telegram.MaxMessageUTF16 {
			t.Fatalf("part %d exceeds Telegram limit", count)
		}
	}
	requireStoreOK(t, rows.Err())
	if count == 0 || count > maxFinalReplyMessages || bytes > maxFinalReplyBytes || last != replyTruncatedNotice {
		t.Fatalf("display budget: parts=%d bytes=%d last=%q", count, bytes, last)
	}
}

func TestNormalTerminalCompletionIsDone(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
		t.Fatal(err)
	}
	if err = db.Mark(10, "submitted"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","content":[{"type":"text","text":"final answer"}],"stopReason":"stop"}]}`))
	var state string
	if err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil || state != "done" {
		t.Fatalf("normal terminal state = %q, error %v", state, err)
	}
	o, err := db.NextOutput()
	if err != nil || o.Text != "final answer" {
		t.Fatalf("normal terminal output = %q, error %v", o.Text, err)
	}
}

func TestContinuationRepliesPreserveEarlierRounds(t *testing.T) {
	for _, tc := range []struct {
		name, firstText, firstEnd, lastText, lastEnd string
	}{
		{"compacted", "complete result", `[]`, "follow-up", `[]`},
		{"terminal messages", "complete result", `[]`, "follow-up", `[{"role":"assistant","content":[{"type":"text","text":"follow-up"}]}]`},
		{"changed earlier snapshot ignored", "original question", `[{"role":"assistant","content":[{"type":"text","text":"changed snapshot"}]}]`, "follow-up", `[]`},
		{"changed current snapshot ignored", "complete result", `[]`, "original follow-up", `[{"role":"assistant","content":[{"type":"text","text":"changed follow-up"}]}]`},
		{"headerless paragraphs", "First paragraph.\n\nSecond paragraph.", `[]`, "Final paragraph.\n\nMore final text.", `[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			requireStoreOK(t, err)
			defer db.Close()
			requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
			requireStoreOK(t, db.Mark(10, "submitted"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
			w.event([]byte(`{"type":"agent_start"}`))
			assistantMessage(t, w, tc.firstText)
			w.event([]byte(`{"type":"agent_end","isTerminal":false,"messages":` + tc.firstEnd + `}`))
			var count int
			requireStoreOK(t, db.DB.QueryRow("SELECT count(*) FROM outbox WHERE inbox_id=10").Scan(&count))
			if count != 1 || queueState(t, w, 10) != "submitted" {
				t.Fatal("nonterminal round did not queue its body while preserving the root")
			}
			w.event([]byte(`{"type":"agent_start"}`))
			assistantMessage(t, w, tc.lastText)
			w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":` + tc.lastEnd + `}`))
			finalReplyStatus(t, w, 10, tc.firstText, tc.lastText)
			requireStoreOK(t, db.Accept(11, []byte(`{"update_id":11}`)))
			requireStoreOK(t, db.Mark(11, "submitted"))
			w.beginTask(queued{id: 11})
			w.event([]byte(`{"type":"agent_start"}`))
			w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","content":[{"type":"text","text":"next task"}]}]}`))
			parts := researchReplies(t, w, 11)
			if len(parts) != 1 || replyBody(t, w, 11, 0) != "next task" {
				t.Fatalf("previous task output leaked into next root: %q", parts)
			}
		})
	}
}

func TestCompactedTerminalEventsUseMessageEndMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, preview, message, state, want, hidden string
	}{
		{
			name:    "aborted",
			preview: "partial answer",
			message: `{"role":"assistant","content":[{"type":"text","text":"partial answer"}],"stopReason":"aborted","errorMessage":"Request was aborted"}`,
			state:   "cancelled",
			want:    "Task was cancelled before completion.",
			hidden:  "Request was aborted",
		},
		{
			name:    "error",
			preview: "partial answer",
			message: `{"role":"assistant","stopReason":"error","errorStatus":500,"errorMessage":"SECRET diagnostics"}`,
			state:   "uncertain",
			want:    "omp reported that the task failed",
			hidden:  "SECRET diagnostics",
		},
		{
			name:    "upstream model not found",
			preview: "partial answer",
			message: `{"role":"assistant","stopReason":"error","errorMessage":"The upstream could not find the corresponding model."}`,
			state:   "uncertain",
			want:    "Reason: The upstream could not find the corresponding model.",
		},
		{
			name:    "structured rate limit status",
			preview: "partial answer",
			message: `{"role":"assistant","stopReason":"error","errorStatus":429,"errorMessage":"Resource exhausted"}`,
			state:   "uncertain",
			want:    "rate-limited by the model provider",
			hidden:  "Resource exhausted",
		},
		{
			name:    "structured rate limit classification",
			preview: "partial answer",
			message: `{"role":"assistant","stopReason":"error","errorClassificationMessage":"rate_limit_error","errorMessage":"Resource exhausted"}`,
			state:   "uncertain",
			want:    "rate-limited by the model provider",
			hidden:  "rate_limit_error",
		},
		{
			name:    "rate limited",
			preview: "partial answer",
			message: `{"role":"assistant","stopReason":"error","errorMessage":"429 Too Many Requests"}`,
			state:   "uncertain",
			want:    "rate-limited by the model provider",
			hidden:  "429 Too Many Requests",
		},
		{
			name:    "embedded status code is not rate limit",
			preview: "partial answer",
			message: `{"role":"assistant","stopReason":"error","errorMessage":"request-id=abc429xyz"}`,
			state:   "uncertain",
			want:    "omp reported that the task failed",
			hidden:  "request-id=abc429xyz",
		},
		{
			name:    "rewritten normal",
			preview: "old streamed answer",
			message: `{"role":"assistant","content":[{"type":"text","text":"rewritten final answer"}],"stopReason":"stop"}`,
			state:   "done",
			want:    "rewritten final answer",
			hidden:  "old streamed answer",
		},
		{
			name:    "normal without delta",
			message: `{"role":"assistant","content":[{"type":"text","text":"final answer"}],"stopReason":"stop"}`,
			state:   "done",
			want:    "final answer",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
				t.Fatal(err)
			}
			if err = db.Mark(10, "submitted"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
			w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"` + tc.preview + `"}}`))
			w.event([]byte(`{"type":"message_end","message":` + tc.message + `}`))
			w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[],"messageCount":1}`))
			var state string
			if err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil || state != tc.state {
				t.Fatalf("compacted terminal state = %q, error %v; want %q", state, err, tc.state)
			}
			output := strings.Join(researchReplies(t, w, 10), "\n")
			if !strings.Contains(output, tc.want) || tc.hidden != "" && strings.Contains(output, tc.hidden) {
				t.Fatalf("compacted terminal output = %q", output)
			}
			if tc.preview == "partial answer" && strings.Count(output, "partial answer") != 1 {
				t.Fatalf("interrupted snapshot dropped or duplicated its truthful partial body: %q", output)
			}
		})
	}
}

func TestTerminalFailureNoticeRedactsSensitiveDetails(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
		t.Fatal(err)
	}
	if err = db.Mark(10, "submitted"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
	w.event([]byte(`{"type":"agent_end","messages":[{"role":"assistant","stopReason":"error","errorMessage":"Upstream could not find model. API_KEY=hidden-value request-id=trace-123 https://provider.example/models /home/worker/model.json"}]}`))
	output, err := db.NextOutput()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.Text, "Upstream could not find model") {
		t.Fatalf("terminal failure reason missing: %q", output.Text)
	}
	for _, sensitive := range []string{"hidden-value", "trace-123", "provider.example", "/home/worker/model.json"} {
		if strings.Contains(output.Text, sensitive) {
			t.Errorf("terminal failure exposed %q: %q", sensitive, output.Text)
		}
	}
}

func TestTerminalFailureNoticeRedactsJSONCredentials(t *testing.T) {
	detail := `Model not found; quota exceeded; capacity unavailable; invalid parameters; API_KEY=key0; API_KEY: key1; api-token=key2; api_token=key3; token=key4; access_token=key5; refresh_token=key6; Authorization: Bearer key7; Authorization: Basic dXNlcjpwYXNz; Authorization: Token token0; Authorization: ApiKey api-key0; password=key8; secret=key9; client_secret=key10; JSON {"api_key":"json0","Authorization":"Bearer json1","access_token":"json2","refresh_token":"json3","password":"json4","client_secret":"json5"}; 'api_key':'single0'`
	notice := (&worker{b: &Bridge{}}).terminalFailureNotice(rpcEvent{Messages: []message{{Role: "assistant", StopReason: "error", ErrorMessage: detail}}})
	for _, useful := range []string{"Model not found", "quota exceeded", "capacity unavailable", "invalid parameters"} {
		if !strings.Contains(notice, useful) {
			t.Errorf("terminal failure detail lost %q: %q", useful, notice)
		}
	}
	for _, authorization := range []string{"Authorization: Basic [redacted]", "Authorization: Token [redacted]", "Authorization: ApiKey [redacted]"} {
		if !strings.Contains(notice, authorization) {
			t.Errorf("terminal failure did not preserve redacted authorization %q: %q", authorization, notice)
		}
	}
	for _, credential := range []string{"key0", "key1", "key2", "key3", "key4", "key5", "key6", "key7", "key8", "key9", "key10", "dXNlcjpwYXNz", "token0", "api-key0", "json0", "json1", "json2", "json3", "json4", "json5", "single0"} {
		if strings.Contains(notice, credential) {
			t.Errorf("terminal failure exposed credential %q: %q", credential, notice)
		}
	}
}

func TestAgentStartClearsTerminalMetadata(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
		t.Fatal(err)
	}
	if err = db.Mark(10, "submitted"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
	w.event([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"aborted","errorMessage":"Request was aborted"}}`))
	w.event([]byte(`{"type":"agent_start"}`))
	w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"final answer"}}`))
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
	var state string
	if err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil || state != "done" {
		t.Fatalf("post-agent-start state = %q, error %v", state, err)
	}
}

func TestTerminalAbortIsCancelled(t *testing.T) {
	for _, tc := range []struct {
		name, event, body, hidden string
	}{
		{
			name:   "partial output",
			event:  `{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","content":[{"type":"text","text":"partial answer"}],"stopReason":"aborted","errorMessage":"Request was aborted"}]}`,
			body:   "partial answer",
			hidden: "Request was aborted",
		},
		{
			name:   "empty output",
			event:  `{"type":"agent_end","isTerminal":true,"messages":[{"role":"assistant","stopReason":"aborted","errorMessage":"Stopped by user"}]}`,
			hidden: "Stopped by user",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
				t.Fatal(err)
			}
			if err = db.Mark(10, "submitted"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
			w.event([]byte(tc.event))
			var state string
			if err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil || state != "cancelled" {
				t.Fatalf("terminal abort state = %q, error %v", state, err)
			}
			replies := researchReplies(t, w, 10)
			wantParts := 1
			if tc.body != "" {
				wantParts++
			}
			if len(replies) != wantParts {
				t.Fatalf("terminal abort lost its body or cancellation notice: %q", replies)
			}
			if tc.body != "" && replyBody(t, w, 10, 0) != tc.body {
				t.Fatalf("terminal abort changed partial body: %q", replies)
			}
			if strings.TrimSpace(replies[len(replies)-1]) == "" || strings.Contains(strings.Join(replies, "\n"), tc.hidden) {
				t.Fatalf("terminal abort omitted its notice or exposed native error: %q", replies)
			}
		})
	}
}

func TestNonterminalAgentEndDoesNotCompleteInput(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
		t.Fatal(err)
	}
	if err = db.Mark(10, "submitted"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
	w.event([]byte(`{"type":"agent_end","isTerminal":false,"messages":[{"role":"assistant","stopReason":"error"}]}`))
	var state string
	if err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil || state != "submitted" || w.active != 10 {
		t.Fatalf("nonterminal agent end state = %q, active %d, error %v", state, w.active, err)
	}
}

func TestTerminalWithoutTextIsUncertain(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
		t.Fatal(err)
	}
	if err = db.Mark(10, "submitted"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{db: db}), ctx: ctx, cancel: cancel, taskState: taskState{active: 10, busy: true}, confirms: map[string]confirmation{}})
	w.event([]byte(`{"type":"agent_end"}`))
	var state string
	if err = db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil || state != "uncertain" {
		t.Fatalf("empty terminal state = %q, error %v", state, err)
	}
}

func TestDispatchWaitsForPreviewCleanup(t *testing.T) {
	w := testWorker(t, &worker{client: &omp.Client{}, progressTransport: progressTransport{finishing: true}, queue: []queued{{id: 1}}})
	w.dispatch()
	if len(w.queue) != 1 {
		t.Fatal("next prompt dispatched before prior preview cleanup")
	}
}

func TestDispatchWaitsForControlOperation(t *testing.T) {
	w := testWorker(t, &worker{client: &omp.Client{}, controlOp: controlStatus, queue: []queued{{id: 1}}})
	w.dispatch()
	if len(w.queue) != 1 {
		t.Fatal("next prompt dispatched while a control operation was pending")
	}
}

func TestReplacementShutdownRetainsCapacitySlot(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	if len(w.b.slots) != 1 {
		t.Fatal("running worker did not hold capacity slot")
	}
	w.teardownWorker(false)
	if len(w.b.slots) != 1 {
		t.Fatal("replacement shutdown released its capacity slot")
	}
	<-w.b.slots
}

func TestStartFailureRetainsStartupIntent(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	w.b.cfg.OMP = filepath.Join(t.TempDir(), "missing-omp")
	w.start(false, t.TempDir(), "", false)
	if w.startIntent == nil {
		t.Fatal("failed start discarded startup intent")
	}
	intents, err := w.b.db.PendingStarts(w.b.bot.ID)
	if err != nil || len(intents) != 1 || intents[0] != *w.startIntent {
		t.Fatalf("failed start durable intent = %+v, error %v", intents, err)
	}
}

func TestExpiredStartIntentWaitsForRuntimeToStop(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	w.b.cfg.DatabaseRetentionDays = 90
	w.b.cfg.OMP = filepath.Join(t.TempDir(), "missing-omp")
	w.start(false, t.TempDir(), "", false)
	if w.startIntent == nil {
		t.Fatal("failed start did not retain intent")
	}
	cutoff := time.Now().AddDate(0, 0, -90).Unix()
	if _, err := w.b.db.DB.Exec("UPDATE startup_intents SET created_at=? WHERE bot=? AND chat=? AND thread=?", cutoff-1, w.startIntent.Bot, w.startIntent.Chat, w.startIntent.Thread); err != nil {
		t.Fatal(err)
	}
	w.b.cfg.DatabaseRetentionDays = 0
	w.expireStartIntent(time.Now())
	if w.startIntent == nil {
		t.Fatal("disabled retention removed intent")
	}
	w.b.cfg.DatabaseRetentionDays = 90
	w.runtime = runtimeStarting
	w.expireStartIntent(time.Now())
	if w.startIntent == nil {
		t.Fatal("active runtime start lost intent")
	}
	w.runtime = runtimeReleased
	w.expireStartIntent(time.Now())
	if w.startIntent != nil {
		t.Fatal("stopped runtime retained expired intent")
	}
	intents, err := w.b.db.PendingStarts(w.b.bot.ID)
	if err != nil || len(intents) != 0 {
		t.Fatalf("expired intent remained in database: %+v, %v", intents, err)
	}
}

func TestFailedUICallbackMarksUpdateUncertain(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	before := w.binding
	w.confirms["ui"] = confirmation{action: "ui", uiID: "ui-request", uiClientID: w.client.ID(), method: "confirm", generation: w.binding.Generation, user: 7, expires: time.Now().Add(time.Minute)}
	_ = w.client.Close()
	if err := w.b.db.Accept(99, []byte(`{"update_id":99}`)); err != nil {
		t.Fatal(err)
	}
	w.handle(incoming{id: 99, callback: &telegram.CallbackQuery{ID: "callback", From: telegram.User{ID: 7}, Data: "ui:0"}})
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=99").Scan(&state); err != nil || state != "uncertain" {
		t.Fatalf("failed UI callback state = %q, error %v", state, err)
	}
	if w.client != nil || !w.binding.Running || !sameBindingIdentity(w.binding, before) {
		t.Fatal("failed UI callback did not preserve the logical session")
	}
	command("/name recovered after UI failure")
	if w.client == nil || !sameBindingIdentity(w.binding, before) {
		t.Fatal("idle UI failure did not allow lazy session recovery")
	}
}

func TestFinalReplyWriteFailureDoesNotCompleteInput(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	if err := w.b.db.Accept(10, []byte(`{"update_id":10}`)); err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Mark(10, "submitted"); err != nil {
		t.Fatal(err)
	}
	_, err := w.b.db.DB.Exec(`CREATE TRIGGER reject_final_part BEFORE INSERT ON outbox WHEN INSTR(NEW.text,'second')>0 BEGIN SELECT RAISE(FAIL,'injected final failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	w.active, w.busy = 10, true
	w.stream.WriteString(strings.Repeat("x", telegram.MaxMessageUTF16) + "\n\nsecond")
	w.finish()
	var state string
	if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "submitted" {
		t.Fatalf("failed final reply marked input %q", state)
	}
	var outputs int
	if err := w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&outputs); err != nil {
		t.Fatal(err)
	}
	if outputs != 0 {
		t.Fatal("failed final reply left partial output")
	}
}

func (f *fakeHTTP) button(after int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.messages) - 1; i >= after; i-- {
		m := f.messages[i]
		markup, ok := m["reply_markup"].(map[string]any)
		if !ok {
			continue
		}
		rows := markup["inline_keyboard"].([]any)
		return rows[0].([]any)[0].(map[string]any)["callback_data"].(string)
	}
	return ""
}

func (f *fakeHTTP) messageCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

func (f *fakeHTTP) deletedMessageIDs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]int64, 0, len(f.deletedMessages))
	for _, message := range f.deletedMessages {
		if id, ok := message["message_id"].(float64); ok {
			ids = append(ids, int64(id))
		}
	}
	return ids
}

func waitBinding(t *testing.T, db *store.Store, thread int64) {
	t.Helper()
	waitFor(t, func() bool { b, err := db.Binding(99, -10, thread); return err == nil && b.Session != "" })
}

func waitInputDone(t *testing.T, db *store.Store, id int64) {
	t.Helper()
	waitFor(t, func() bool {
		var state string
		return db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state) == nil && state == "done"
	})
}
func TestConfirmationOwnerReplayAndCompactCompletion(t *testing.T) {
	f, db, send := setupBridge(t)
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	old, _ := db.Binding(99, -10, 11)
	marker := filepath.Join(old.Workspace, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	after := f.messageCount()
	send(update(2, 11, "/new"))
	waitFor(t, func() bool { return f.button(after) != "" })
	token := f.button(after)
	callback := func(id, user int64, data string) {
		send(telegram.Update{UpdateID: id, CallbackQuery: &telegram.CallbackQuery{ID: fmt.Sprint(id), From: telegram.User{ID: user}, Message: update(0, 11, "").Message, Data: data}})
	}
	callback(3, 8, token)
	waitFor(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.callbacks) > 0 })
	current, _ := db.Binding(99, -10, 11)
	if current.Generation != old.Generation {
		t.Fatal("another allowed user approved replacement")
	}
	callback(4, 7, token)
	waitFor(t, func() bool { b, e := db.Binding(99, -10, 11); return e == nil && b.Generation > old.Generation })
	replaced, _ := db.Binding(99, -10, 11)
	if replaced.Session == old.Session {
		t.Fatal("new reused previous session")
	}
	if replaced.Workspace != old.Workspace {
		t.Fatal("replacement changed the working directory")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatal("new removed old workspace files")
	}
	callback(5, 7, token)
	waitFor(t, func() bool {
		var state string
		_ = db.DB.QueryRow("SELECT state FROM inbox WHERE id=5").Scan(&state)
		return state == "done"
	})
	current, _ = db.Binding(99, -10, 11)
	if current.Generation != replaced.Generation {
		t.Fatal("consumed callback replaced session again")
	}
	send(update(6, 11, "/compact"))
	send(update(8, 11, "after compact"))
	waitFor(t, func() bool { return f.has(11, "answer: after compact") })
}

func TestResumeDoesNotRecreateMissingWorkspace(t *testing.T) {
	_, db, send := setupBridge(t)
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	send(update(2, 11, "/close"))
	waitInputDone(t, db, 2)
	before, err := db.Binding(99, -10, 11)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(before.Workspace); err != nil {
		t.Fatal(err)
	}
	send(update(3, 11, "/resume"))
	waitInputDone(t, db, 3)
	after, err := db.Binding(99, -10, 11)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("failed resume replaced durable binding")
	}
	if _, err := os.Stat(before.Workspace); !os.IsNotExist(err) {
		t.Fatal("missing workspace silently recreated")
	}
}

func TestNewUsesSelectedDirectory(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	source := t.TempDir()
	marker := filepath.Join(source, "source.txt")
	if err := os.WriteFile(marker, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	workspace, err := resolveWorkspace(w.b.cfg.WorkspaceRoot, source)
	if err != nil {
		t.Fatal(err)
	}
	command("/new " + source)
	if w.client == nil {
		t.Fatal("new worker failed to start")
	}
	if w.binding.Workspace != workspace || workspace != source {
		t.Fatal("new did not use the selected directory directly")
	}
	info, err := w.client.SessionInfo(w.ctx)
	if err != nil || info.CWD != source {
		t.Fatalf("omp cwd does not match selected directory: %+v, %v", info, err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "untouched" {
		t.Fatal("source content changed")
	}
}

func TestNewNameCreatesAndReusesDirectory(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	workspace := filepath.Join(w.b.cfg.WorkspaceRoot, "test")
	command("/new test")
	if w.client == nil || w.binding.Workspace != workspace {
		t.Fatal("named workspace was not created directly under the configured root")
	}
	first := w.binding
	marker := filepath.Join(first.Workspace, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	command("/close")
	command("/new")
	if w.client == nil || w.binding.Workspace != workspace || w.binding.Session == first.Session {
		t.Fatal("new did not retain the named directory with a fresh session")
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatal("previous workspace contents changed")
	}
}

func TestNewCreatesMissingAbsoluteDirectory(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	workspace := filepath.Join(t.TempDir(), "missing", "project")
	command("/new " + workspace)
	if w.client == nil || w.binding.Workspace != workspace {
		t.Fatal("new did not create and select the missing absolute directory")
	}
	info, err := w.client.SessionInfo(w.ctx)
	if err != nil || info.CWD != workspace {
		t.Fatalf("omp did not start in the created absolute directory: %+v, %v", info, err)
	}
}

func TestNewRejectsAbsoluteFile(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	command("/new " + file)
	if w.client != nil || len(w.b.slots) != 0 {
		t.Fatal("new started a worker for a regular file")
	}
	if _, err := w.b.db.Binding(99, -10, 11); err == nil {
		t.Fatalf("new bound a regular file: %v", err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
		t.Fatal("new modified the selected regular file")
	}
}

// Drive commands synchronously so configuration changes and expiry do not race the actor.
func setupWorkspaceWorker(t *testing.T) (*worker, *fakeHTTP, func(string)) {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeHTTP{}
	old := http.DefaultTransport
	http.DefaultTransport = f
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	dataDir := t.TempDir()
	w := testWorker(t, &worker{b: testBridge(t, &Bridge{cfg: config.Config{OMP: binary, WorkspaceRoot: t.TempDir(), DataDir: dataDir}, db: db, tg: newTestTelegram(t), bot: telegram.User{ID: 99}, slots: make(chan struct{}, 1)}), key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel, confirms: make(map[string]confirmation)})
	w.resumeResults = make(chan resumeListResult, 4)
	t.Cleanup(func() {
		// Stop worker-owned background lanes before releasing the runtime.
		cancel()
		w.teardownWorker(true)
		w.background.Wait()
		http.DefaultTransport = old
		db.Close()
	})
	var id int64
	return w, f, func(text string) {
		id++
		u := update(id, 11, text)
		raw, err := json.Marshal(u)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
		w.handle(incoming{id: id, msg: u.Message})
		drainControlOperations(t, w)
		if os.Getenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS") == "" && w.nativeCatalog.cancel != nil {
			select {
			case result := <-w.nativeCatalog.results:
				w.commandCatalogFinished(result)
			case <-time.After(5 * time.Second):
				t.Fatal("fixture command discovery did not complete")
			}
		}
	}
}

func TestStartOperationWaitsForPreviousAcknowledgement(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondStarted := make(chan struct{})
	w.startOperation("first", w.client, func(ctx context.Context) (json.RawMessage, error) {
		close(firstStarted)
		select {
		case <-releaseFirst:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}, 0, "")
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("first RPC did not start")
	}
	w.startOperation("second", w.client, func(context.Context) (json.RawMessage, error) {
		close(secondStarted)
		return nil, nil
	}, 0, "")
	select {
	case <-secondStarted:
		t.Fatal("second RPC started before the first acknowledgement")
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseFirst)
	if result := waitOperation(t, w); result.kind != "first" {
		t.Fatalf("first RPC result kind = %q", result.kind)
	} else {
		w.operationReturned(result)
	}
	if result := waitOperation(t, w); result.kind != "second" {
		t.Fatalf("second RPC result kind = %q", result.kind)
	} else {
		w.operationReturned(result)
	}
}

func TestRPCOperationTimeouts(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		kind        string
		work        time.Duration
		cancelAfter time.Duration
		wantErr     error
		wantElapsed time.Duration
	}{
		{name: "compact exceeds ordinary deadline", kind: "compact", work: 31 * time.Second, wantElapsed: 31 * time.Second},
		{name: "compact remains bounded", kind: "compact", work: 181 * time.Second, wantErr: context.DeadlineExceeded, wantElapsed: 180 * time.Second},
		{name: "handoff exceeds ordinary deadline", kind: "handoff", work: 31 * time.Second, wantElapsed: 31 * time.Second},
		{name: "handoff remains bounded", kind: "handoff", work: 181 * time.Second, wantErr: context.DeadlineExceeded, wantElapsed: 180 * time.Second},
		{name: "handoff respects worker cancellation", kind: "handoff", work: 31 * time.Second, cancelAfter: time.Second, wantErr: context.Canceled, wantElapsed: time.Second},
		{name: "other operations retain deadline", kind: "status", work: 31 * time.Second, wantErr: context.DeadlineExceeded, wantElapsed: 30 * time.Second},
		{name: "compact respects worker cancellation", kind: "compact", work: 31 * time.Second, cancelAfter: time.Second, wantErr: context.Canceled, wantElapsed: time.Second},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				w := testWorker(t, &worker{ctx: ctx, rpcOperations: []rpcOperation{{
					kind: scenario.kind,
					call: func(ctx context.Context) (json.RawMessage, error) {
						select {
						case <-time.After(scenario.work):
							return nil, nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					},
				}}})
				if scenario.cancelAfter > 0 {
					go func() {
						time.Sleep(scenario.cancelAfter)
						cancel()
					}()
				}
				started := time.Now()
				w.dispatchRPCOperation()
				w.background.Wait()
				if time.Since(started) != scenario.wantElapsed {
					t.Fatalf("operation took %v, want %v", time.Since(started), scenario.wantElapsed)
				}
				var result operationResult
				select {
				case result = <-w.operations:
				default:
					if scenario.wantErr != context.Canceled {
						t.Fatal("operation completed without delivering its result")
					}
					return
				}
				if !errors.Is(result.err, scenario.wantErr) {
					t.Fatalf("operation returned %v, want %v", result.err, scenario.wantErr)
				}
			})
		})
	}
}

func TestReviewDialogBeforePromptAck(t *testing.T) {
	for _, action := range []string{"select", "cancel", "stop"} {
		t.Run(action, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "rpc-trace")
			t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_TRACE", trace)
			f, db, send := setupBridge(t)
			send(update(1, 11, "/new "+t.TempDir()))
			waitBinding(t, db, 11)
			send(update(2, 11, "/review"))

			// Use the original Telegram Send, not the latest edit or progress ID.
			var menuID int64
			waitFor(t, func() bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				for i, msg := range f.messages {
					text, _ := msg["text"].(string)
					if msg["message_thread_id"] == float64(11) && strings.Contains(text, "Review Mode") {
						menuID = int64(i + 1)
						return true
					}
				}
				return false
			})
			var state string
			requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state))
			if state != "submitted" {
				t.Fatalf("review settled before the selection: %s", state)
			}
			want := "done"
			if action == "stop" {
				want = "uncertain"
				send(update(3, 11, "/stop"))
			} else {
				label := "Review uncommitted changes"
				if action == "cancel" {
					label = "Cancel"
					want = "cancelled"
				}
				msg := update(menuID, 11, "Review Mode").Message
				msg.From = &telegram.User{ID: 99, IsBot: true}
				send(telegram.Update{UpdateID: 3, CallbackQuery: &telegram.CallbackQuery{
					ID: "review-choice", From: telegram.User{ID: 7}, Message: msg, Data: askTestButton(t, f, label),
				}})
			}
			waitInputDone(t, db, 3)
			waitFor(t, func() bool {
				err := db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state)
				return err == nil && state == want
			})
			send(update(4, 11, "after dialog"))
			waitInputDone(t, db, 4)
			waitFor(t, func() bool { return f.has(11, "answer: after dialog") })
			if f.has(11, "Review completed for uncommitted changes") != (action == "select") || researchTraceCount(trace, "prompt", "/review") != 1 {
				t.Fatal("review result was lost, delivered after cancellation, or replayed")
			}
		})
	}
}

func TestIdleReviewWithArgumentsCompletes(t *testing.T) {
	f, db, send := setupBridge(t)
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	send(update(2, 11, "/review staged changes"))
	waitFor(t, func() bool { return f.has(11, "answer: /review staged changes") })
	waitInputDone(t, db, 2)
	send(update(3, 11, "after review"))
	waitFor(t, func() bool { return f.has(11, "answer: after review") })
	waitInputDone(t, db, 3)
}

func TestUnknownSlashTextRunsAsOrdinaryPrompt(t *testing.T) {
	f, db, send := setupBridge(t)
	send(update(1, 11, "/new "+t.TempDir()))
	waitBinding(t, db, 11)
	for i, text := range []string{
		"/opt/tmp 是什么目录 做什么用的",
		"/tmp",
		"/foo/bar 这个路径不存在",
		"/stauts",
		"/opt/user@host/file 是什么",
		"/tmp/foo@bar",
		"/stauts@fixture_bot",
	} {
		id := int64(i + 2)
		send(update(id, 11, text))
		waitFor(t, func() bool { return f.has(11, "answer: "+text) })
		waitInputDone(t, db, id)
	}
}

func TestFailedPromptAckRetiresClientAndPreservesSession(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.fatal = make(chan error, 1)
	w.b.cfg.QueueCapacity = 4
	command("/new " + t.TempDir())
	if w.client == nil {
		t.Fatal("fixture did not start")
	}
	client, before := w.client, w.binding
	command("failed-prompt-ack")
	command("/review must not run")
	w.dispatch()
	result := waitOperation(t, w)
	w.operationReturned(result)
	for id, want := range map[int64]string{2: "uncertain", 3: "cancelled"} {
		var state string
		if err := w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=?", id).Scan(&state); err != nil || state != want {
			t.Fatalf("input %d: state=%q, want=%q, err=%v", id, state, want, err)
		}
	}
	if w.client != nil || len(w.queue) != 0 {
		t.Fatal("failed prompt retained a client or queued work")
	}
	select {
	case <-client.Done():
	default:
		t.Fatal("uncertain process still running")
	}
	binding, err := w.b.db.Binding(99, -10, 11)
	if err != nil || !binding.Running || !sameBindingIdentity(binding, before) {
		t.Fatalf("uncertain submission changed or closed the session binding: %+v, %v", binding, err)
	}
	select {
	case err := <-w.b.fatal:
		t.Fatalf("duplicate uncertain transition reported fatal error: %v", err)
	default:
	}
}

func TestOversizedPromptRejectedBeforeWriteKeepsSession(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	before, client := w.binding, w.client
	requireStoreOK(t, w.b.db.Accept(2, []byte(`{"update_id":2}`)))
	requireStoreOK(t, w.b.db.Submit(2, 2))
	w.beginTask(queued{id: 2, replyTo: 2})
	w.startOperation("prompt", client, func(ctx context.Context) (json.RawMessage, error) {
		return client.Call(ctx, "prompt", map[string]any{"message": strings.Repeat("x", client.FrameLimit())})
	}, 2, "")
	result := waitOperation(t, w)
	if !errors.Is(result.err, omp.ErrRequestTooLarge) {
		t.Fatalf("oversized prompt error = %v", result.err)
	}
	w.operationReturned(result)
	var state string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT state FROM inbox WHERE id=2").Scan(&state))
	if state != "cancelled" || w.active != 0 || w.client != client || !sameBindingIdentity(w.binding, before) {
		t.Fatalf("pre-write rejection changed session: state=%q active=%d client=%v binding=%+v", state, w.active, w.client, w.binding)
	}
	if _, err := client.Call(context.Background(), "get_state", nil); err != nil {
		t.Fatalf("runtime stopped after pre-write rejection: %v", err)
	}
}

func TestFailedResponseMarksTaskUncertainOnce(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	requireStoreOK(t, db.Accept(10, []byte(`{"update_id":10}`)))
	requireStoreOK(t, db.Mark(10, "submitted"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := testBridge(t, &Bridge{db: db, fatal: make(chan error, 1)})
	w := testWorker(t, &worker{
		b: b, key: target{chat: -10, thread: 11}, ctx: ctx, cancel: cancel,
		binding: store.Binding{Bot: 99, Chat: -10, Thread: 11}, taskState: taskState{active: 10},
		confirms: make(map[string]confirmation),
	})
	w.event([]byte(`{"type":"response","success":false}`))
	var state string
	requireStoreOK(t, db.DB.QueryRow("SELECT state FROM inbox WHERE id=10").Scan(&state))
	if state != "uncertain" {
		t.Fatalf("failed response state = %q, want uncertain", state)
	}
	select {
	case err := <-b.fatal:
		t.Fatalf("duplicate uncertain response transition reported fatal error: %v", err)
	default:
	}
}

func TestUnboundNewUsesWorkspaceRoot(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	root := filepath.Join(w.b.cfg.WorkspaceRoot, "default-workspace")
	w.b.cfg.WorkspaceRoot = root
	command("/new")
	if w.client == nil {
		t.Fatal("unbound new did not start a native session")
	}
	binding, err := w.b.db.Binding(99, -10, 11)
	if err != nil || binding.Workspace != root || !binding.Running {
		t.Fatalf("default workspace binding = %+v, err=%v", binding, err)
	}
	info, err := w.client.SessionInfo(w.ctx)
	if err != nil || info.CWD != root {
		t.Fatalf("native default directory = %q, err=%v", info.CWD, err)
	}
}

func TestClosedNewReusesPersistedDirectoryAfterRootChange(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	before, err := w.b.db.Binding(99, -10, 11)
	if err != nil {
		t.Fatal(err)
	}
	command("/close")
	w.b.cfg.WorkspaceRoot = t.TempDir()
	command("/new")
	after, err := w.b.db.Binding(99, -10, 11)
	if err != nil {
		t.Fatal(err)
	}
	if after.Workspace != before.Workspace || after.Session == before.Session {
		t.Fatal("closed new did not create a fresh session in the exact persisted directory")
	}
	entries, err := os.ReadDir(w.b.cfg.WorkspaceRoot)
	if err != nil || len(entries) != 0 {
		t.Fatal("no-argument new used changed configured root")
	}
}

func TestExplicitNewFreezesDirectoryAndRejectsInvalidConfirmations(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	before, err := w.b.db.Binding(99, -10, 11)
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	workspace, err := resolveWorkspace(w.b.cfg.WorkspaceRoot, source)
	if err != nil {
		t.Fatal(err)
	}
	menuAfter := f.messageCount()
	command("/new " + source)
	data := f.button(menuAfter)
	if data == "" {
		t.Fatal("replacement did not request confirmation")
	}
	assertUnchanged := func() {
		t.Helper()
		got, err := w.b.db.Binding(99, -10, 11)
		if err != nil || got != before {
			t.Fatal("unapproved replacement changed binding")
		}
	}
	assertUnchanged()
	click := func(user int64, token string) {
		w.callback(&telegram.CallbackQuery{ID: "confirm", From: telegram.User{ID: user}, Message: update(0, 11, "").Message, Data: token})
	}
	click(8, data)
	assertUnchanged()
	token, _, _ := strings.Cut(data, ":")
	c := w.confirms[token]
	c.expires = time.Now().Add(-time.Second)
	w.confirms[token] = c
	click(7, data)
	assertUnchanged()
	menuAfter = f.messageCount()
	command("/new " + source)
	data = f.button(menuAfter)
	if err := os.Remove(source); err != nil {
		t.Fatal(err)
	}
	w.b.cfg.WorkspaceRoot = t.TempDir()
	click(7, data)
	after, err := w.b.db.Binding(99, -10, 11)
	if err != nil || after.Workspace != workspace || after.Session == before.Session {
		t.Fatalf("replacement did not use frozen directory: %+v, %v", after, err)
	}
	if info, err := os.Stat(workspace); err != nil || !info.IsDir() {
		t.Fatalf("replacement did not recreate selected directory: %v", err)
	}
	click(7, data)
	replayed, err := w.b.db.Binding(99, -10, 11)
	if err != nil || replayed != after {
		t.Fatal("replayed confirmation changed binding")
	}
}

func TestInvalidNewPreservesRunningSession(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	before, err := w.b.db.Binding(99, -10, 11)
	if err != nil {
		t.Fatal(err)
	}
	client := w.client
	assertUsable := func() {
		t.Helper()
		got, err := w.b.db.Binding(99, -10, 11)
		if err != nil || got != before || w.client != client {
			t.Fatal("invalid new replaced running session")
		}
		if _, err := w.call("get_state", nil); err != nil {
			t.Fatalf("original session no longer usable: %v", err)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"relative/path", file} {
		command("/new " + input)
		assertUsable()
		if len(w.confirms) != 0 {
			t.Fatal("invalid source requested confirmation")
		}
	}
	source := t.TempDir()
	workspace, err := resolveWorkspace(w.b.cfg.WorkspaceRoot, source)
	if err != nil {
		t.Fatal(err)
	}
	after := f.messageCount()
	command("/new " + source)
	data := f.button(after)
	if data == "" {
		t.Fatal("replacement did not request confirmation")
	}
	if err := os.Remove(workspace); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workspace, []byte("obstruction"), 0600); err != nil {
		t.Fatal(err)
	}
	w.callback(&telegram.CallbackQuery{ID: "conflict", From: telegram.User{ID: 7}, Message: update(0, 11, "").Message, Data: data})
	assertUsable()
	if data, err := os.ReadFile(workspace); err != nil || string(data) != "obstruction" {
		t.Fatal("new modified conflicting directory file")
	}
}

func TestWorkerExitIdentityDoesNotDeleteReplacement(t *testing.T) {
	key := target{chat: -10, thread: 11}
	oldWorker := &worker{}
	newWorker := &worker{}
	workers := map[target]*worker{key: newWorker}
	removeExitedWorker(workers, workerExit{key: key, worker: oldWorker})
	if workers[key] != newWorker {
		t.Fatal("stale worker exit removed replacement worker")
	}
	removeExitedWorker(workers, workerExit{key: key, worker: newWorker})
	if _, ok := workers[key]; ok {
		t.Fatal("matching worker exit did not remove worker")
	}
}

func TestIdleWorkerRequestsExit(t *testing.T) {
	oldTimeout := logicalWorkerIdleTimeout
	logicalWorkerIdleTimeout = 10 * time.Millisecond
	t.Cleanup(func() { logicalWorkerIdleTimeout = oldTimeout })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := testBridge(t, &Bridge{cfg: config.Config{QueueCapacity: 1}, ctx: ctx, workerExits: make(chan workerExit, 1)})
	w := b.newWorker(ctx, target{chat: -10, thread: 11}, store.Binding{}, false, nil)
	b.runWorker(w)
	var exit workerExit
	select {
	case exit = <-b.workerExits:
	case <-time.After(3 * time.Second):
		t.Fatal("idle worker did not request exit")
	}
	if exit.key != w.key || exit.worker != w || !w.exitRequestedState() {
		t.Fatalf("worker exit = %+v, worker=%p, requested=%t", exit, w, w.exitRequestedState())
	}
	b.wg.Wait()
}

func TestRateLimitTextFallbackRequiresRequestsPhrase(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{text: "Too Many Requests", want: true},
		{text: "rate_limit_error", want: true},
		{text: "too many request IDs", want: false},
	} {
		if got := isRateLimitedError(tc.text); got != tc.want {
			t.Fatalf("isRateLimitedError(%q) = %t, want %t", tc.text, got, tc.want)
		}
	}
}

func TestPollerDrainsPendingInputsAcrossBatches(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for id := int64(1); id <= int64(pendingInputBatchSize+1); id++ {
		if err := db.Accept(id, []byte("invalid update")); err != nil {
			t.Fatal(err)
		}
	}
	fake := &fakeHTTP{updates: make(chan telegram.Update, 1)}
	previous := http.DefaultTransport
	http.DefaultTransport = fake
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	cfg := config.Config{Token: "fake", AllowedUsers: []int64{7}, AllowedChats: []int64{-10}, WorkspaceRoot: t.TempDir(), OMP: binary, DataDir: dir, MaxWorkers: 2, QueueCapacity: 4, OMPArgsFingerprint: strings.Repeat("a", 64)}
	logs := testLogs(t)
	go func() { done <- Run(ctx, cfg, db, logs, testAppVersion) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("pending batch poller did not stop")
		}
		http.DefaultTransport = previous
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	waitFor(t, func() bool {
		var ignored int
		return db.DB.QueryRow("SELECT COUNT(*) FROM inbox WHERE state='ignored'").Scan(&ignored) == nil && ignored == pendingInputBatchSize+1
	})
}

func TestCancelPendingPromptsAcrossBatches(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	b := testBridge(t, &Bridge{db: db})
	for id := int64(1); id <= int64(pendingInputBatchSize+1); id++ {
		raw, err := json.Marshal(update(id, 11, "ordinary prompt"))
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Accept(id, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.cancelPendingPrompts("test"); err != nil {
		t.Fatal(err)
	}
	var cancelled int
	if err := db.DB.QueryRow("SELECT COUNT(*) FROM inbox WHERE state='cancelled'").Scan(&cancelled); err != nil {
		t.Fatal(err)
	}
	if cancelled != pendingInputBatchSize+1 {
		t.Fatalf("cancelled prompts = %d, want %d", cancelled, pendingInputBatchSize+1)
	}
}
