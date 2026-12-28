package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/i18n"
	"omp-telegram/internal/media"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

func configureTestArgPresets(b *Bridge, presets [][]string, fingerprint string, index int) {
	b.argsMu.Lock()
	b.argsPresets = cloneArgPresets(presets)
	b.argsFingerprint = fingerprint
	b.argsIndex = index
	b.argsMu.Unlock()
}

func newArgsTestPeer(t *testing.T, w *worker, thread int64) *worker {
	t.Helper()
	ctx, cancel := context.WithCancel(w.ctx)
	peer := testWorker(t, &worker{
		b: w.b, key: target{chat: w.key.chat, thread: thread}, ctx: ctx, cancel: cancel,
		confirms: make(map[string]confirmation),
	})
	t.Cleanup(func() {
		peer.teardownWorker(true)
		cancel()
		peer.background.Wait()
	})
	return peer
}

func readStringArgvTrace(t *testing.T, path string) [][]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var trace [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			t.Fatal(err)
		}
		trace = append(trace, args)
	}
	return trace
}

func writeProfileSessionFixtures(t *testing.T, profiles map[string][]resumeFixtureSession) {
	t.Helper()
	raw, err := json.Marshal(profiles)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSIONS_BY_PROFILE", string(raw))
}

func writeFixtureSessionFile(t *testing.T, id, cwd string) {
	t.Helper()
	path := filepath.Join(os.Getenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT"), id+".jsonl")
	raw, err := json.Marshal(map[string]string{"type": "session", "id": id, "cwd": cwd})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
}

func testConfigOverlay(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "omp-config.json")
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func persistTestSelection(t *testing.T, b *Bridge, index int) {
	t.Helper()
	if err := b.db.SetOMPArgsSelection(index, b.argsFingerprint, len(b.argsPresets)); err != nil {
		t.Fatal(err)
	}
}

func requireArgsSelection(t *testing.T, b *Bridge, want int) {
	t.Helper()
	index, _ := b.argsPresetSelection(target{})
	var stored int
	if err := b.db.DB.QueryRow("SELECT preset_index FROM omp_args_selection").Scan(&stored); err != nil || index != want || stored != want {
		t.Fatalf("preset selection: memory=%d stored=%d error=%v, want %d", index, stored, err, want)
	}
}

func requireArgsBinding(t *testing.T, w *worker, before store.Binding) {
	t.Helper()
	stored, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	if err != nil || !sameBindingIdentity(w.binding, before) || !sameBindingIdentity(stored, before) || w.sessionID != before.SessionID || !w.b.sessionInUse(before.SessionID) {
		t.Fatalf("preset switch changed binding or claim: memory=%+v stored=%+v error=%v, before=%+v", w.binding, stored, err, before)
	}
}

func TestIdleArgsSwitchResumesSameSessionAndLeavesPeersAlone(t *testing.T) {
	for _, tc := range []struct{ menu, perTopic bool }{{}, {menu: true}, {menu: true, perTopic: true}} {
		t.Run(fmt.Sprintf("menu=%t/per-topic=%t", tc.menu, tc.perTopic), func(t *testing.T) {
			tracePath := filepath.Join(t.TempDir(), "argv.jsonl")
			t.Setenv("OMP_TELEGRAM_FIXTURE_ARGV_TRACE", tracePath)
			w, f, command := setupWorkspaceWorker(t)
			one, two := testConfigOverlay(t), testConfigOverlay(t)
			presets := [][]string{{"--config", one}, {"--config", two}}
			if tc.perTopic {
				w.b.cfg.OMPArgsPerTopic = true
				w.b.cfg.OMPArgs = presets
				w.b.cfg.OMPArgsFingerprint = strings.Repeat("2", 64)
				requireStoreOK(t, w.b.initializeArgsSelection())
			} else {
				configureTestArgPresets(w.b, presets, strings.Repeat("2", 64), 1)
			}
			w.b.slots = make(chan struct{}, 3)
			command("/new " + t.TempDir())
			oldClient, before := w.client, w.binding
			peer := newArgsTestPeer(t, w, 12)
			if failure := peer.start(false, t.TempDir(), "", false); failure != "" {
				t.Fatal(failure)
			}
			peerClient, peerBefore := peer.client, peer.binding
			if tc.menu {
				command("/args")
				buttons := pickerButtons(t, f)
				clickKeyboard(w, 7, buttons[1]["callback_data"].(string))
				drainControlOperations(t, w)
			} else {
				command("/args 2")
			}
			requireArgsSelection(t, w.b, 2)
			peerConfig := two
			if tc.perTopic {
				if !strings.Contains(w.statusArgsPreset(), "next start: 2") || !strings.Contains(peer.statusArgsPreset(), "next start: 1") {
					t.Fatal("status did not report independent choices")
				}
				peerConfig = one
			}
			requireArgsBinding(t, w, before)
			requireArgsBinding(t, peer, peerBefore)
			if w.client == nil || w.client == oldClient || w.runtime != runtimeConnected || strings.Join(w.launchArgs, "\x00") != strings.Join([]string{"--config", two}, "\x00") {
				t.Fatalf("idle switch did not immediately reconnect with selected argv: %v", w.launchArgs)
			}
			select {
			case <-oldClient.Done():
			default:
				t.Fatal("replaced process was not stopped")
			}
			if peer.client != peerClient || strings.Join(peer.launchArgs, "\x00") != strings.Join([]string{"--config", one}, "\x00") {
				t.Fatal("switch mutated another conversation's connected process")
			}
			select {
			case <-peerClient.Done():
				t.Fatal("switch stopped another conversation's process")
			default:
			}
			future := newArgsTestPeer(t, w, 13)
			if failure := future.start(false, t.TempDir(), "", false); failure != "" {
				t.Fatal(failure)
			}
			if strings.Join(future.launchArgs, "\x00") != strings.Join([]string{"--config", two}, "\x00") {
				t.Fatalf("new conversation did not inherit the latest global preset: %v", future.launchArgs)
			}
			trace := readStringArgvTrace(t, tracePath)
			if len(trace) != 4 || !strings.Contains(strings.Join(trace[2], "\x00"), before.Session) || !strings.Contains(strings.Join(trace[2], "\x00"), two) || !strings.Contains(strings.Join(trace[3], "\x00"), two) {
				t.Fatalf("switch did not resume the same session followed by a new selected-preset launch: %v", trace)
			}
			peer.releaseRuntimeWithReason(true, "idle")
			_, err := peer.ensureRuntime()
			requireStoreOK(t, err)
			if strings.Join(peer.launchArgs, "\x00") != strings.Join([]string{"--config", peerConfig}, "\x00") {
				t.Fatalf("peer lazy resume used wrong argv: %v", peer.launchArgs)
			}
			requireArgsBinding(t, peer, peerBefore)
			if tc.perTopic {
				unbound := newArgsTestPeer(t, w, 14)
				unbound.handleArgsCommand("1", 7)
				requireArgsSelection(t, w.b, 1)
				var inherited int
				err := w.b.db.DB.QueryRow("SELECT preset_index FROM omp_topic_args_selection WHERE bot=? AND chat=? AND thread=?", w.b.bot.ID, future.key.chat, future.key.thread).Scan(&inherited)
				requireStoreOK(t, err)
				if inherited != 2 {
					t.Fatalf("first launch saved preset %d, want 2", inherited)
				}
				future.releaseRuntimeWithReason(true, "idle")
				_, err = future.ensureRuntime()
				requireStoreOK(t, err)
				if strings.Join(future.launchArgs, "\x00") != strings.Join([]string{"--config", two}, "\x00") {
					t.Fatalf("inherited preset followed a later global switch: %v", future.launchArgs)
				}
			}
		})
	}
}

func TestFirstUnboundStartPersistsLaunchedArgsPresetAfterGlobalSwitch(t *testing.T) {
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "argv.jsonl")
	started := filepath.Join(dir, "rpc-started")
	release := filepath.Join(dir, "rpc-release")
	t.Setenv("OMP_TELEGRAM_FIXTURE_ARGV_TRACE", tracePath)
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_START_MARKER", started)
	t.Setenv("OMP_TELEGRAM_FIXTURE_RPC_START_RELEASE", release)
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	w, _, _ := setupWorkspaceWorker(t)
	w.b.cfg.OMPArgsPerTopic = true
	w.b.cfg.OMPArgs = [][]string{{"--profile", "updated"}, {"--profile", "initial"}}
	w.b.cfg.OMPArgsFingerprint = strings.Repeat("a", 64)
	requireStoreOK(t, w.b.initializeArgsSelection())
	peer := newArgsTestPeer(t, w, 12)
	peer.handleArgsCommand("2", 7)
	requireArgsSelection(t, w.b, 2)

	workspace := t.TempDir()
	done := make(chan struct{})
	var failure string
	t.Cleanup(func() {
		// Reap a gated startup before tearing down the worker and its store.
		w.cancel()
		<-done
	})
	go func() {
		defer close(done)
		failure = w.start(false, workspace, "", false)
	}()

	// The fixture writes this marker after recording argv and before sending ready.
	waitFor(t, func() bool { _, err := os.Stat(started); return err == nil })
	trace := readStringArgvTrace(t, tracePath)
	if len(trace) != 1 {
		t.Fatalf("expected one launch before the global switch, got %v", trace)
	}
	profile := slices.Index(trace[0], "--profile")
	if profile < 0 || profile+1 >= len(trace[0]) || trace[0][profile+1] != "initial" {
		t.Fatalf("first launch argv = %q, want --profile initial (preset 2)", trace[0])
	}
	peer.handleArgsCommand("1", 7)
	requireArgsSelection(t, w.b, 1)
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if failure != "" {
			t.Fatalf("first start failed: %s", failure)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first start did not complete after releasing the fixture")
	}

	binding, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	requireStoreOK(t, err)
	if !binding.Running || binding.Generation != 1 || binding.SessionID == "" {
		t.Fatalf("first start did not save a running binding: %+v", binding)
	}
	var inherited int
	err = w.b.db.DB.QueryRow("SELECT preset_index FROM omp_topic_args_selection WHERE bot=? AND chat=? AND thread=?", w.b.bot.ID, w.key.chat, w.key.thread).Scan(&inherited)
	requireStoreOK(t, err)
	if inherited != 2 {
		t.Fatalf("saved inherited preset = %d, want preset 2 matching launch argv %q", inherited, trace[0])
	}
	requireArgsSelection(t, w.b, 1)
}

func TestArgsMenuRejectsSelectionIfConversationBecameBusy(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_HOLD_RPC", "prompt")
	w, f, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("3", 64), 1)
	persistTestSelection(t, w.b, 1)
	command("/new " + t.TempDir())
	command("/args")
	buttons := pickerButtons(t, f)
	oldClient, before := w.client, w.binding
	command("task after opening menu")
	w.dispatch()
	if !w.taskActive() {
		t.Fatal("fixture did not become busy after opening the menu")
	}
	clickKeyboard(w, 7, buttons[1]["callback_data"].(string))
	drainControlOperations(t, w)
	requireArgsSelection(t, w.b, 1)
	requireArgsBinding(t, w, before)
	if w.client != oldClient || !w.taskActive() {
		t.Fatal("stale menu selection interrupted the running task")
	}
}

func TestArgsSwitchRejectsNativePendingOrUnknownState(t *testing.T) {
	for _, state := range []string{"pending", "unknown"} {
		t.Run(state, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_ABORT_STATE", state)
			w, _, command := setupWorkspaceWorker(t)
			configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("4", 64), 1)
			persistTestSelection(t, w.b, 1)
			command("/new " + t.TempDir())
			oldClient, before := w.client, w.binding
			command("/args 2")
			requireArgsSelection(t, w.b, 1)
			requireArgsBinding(t, w, before)
			if w.client != oldClient || w.controlInProgress() {
				t.Fatal("unsettled native state changed the process or retained control")
			}
			select {
			case <-oldClient.Done():
				t.Fatal("unsettled native process was stopped")
			default:
			}
		})
	}
}

func TestArgsSwitchStateQueryFailureKeepsProcessAndSelection(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("5", 64), 1)
	persistTestSelection(t, w.b, 1)
	command("/new " + t.TempDir())
	oldClient, before := w.client, w.binding
	w.handleArgsCommand("2", 7)
	if !w.controlInProgress() {
		t.Fatal("connected preset switch did not schedule an asynchronous state query")
	}
	result := waitOperation(t, w)
	result.err = context.DeadlineExceeded
	w.operationReturned(result)
	drainControlOperations(t, w)
	requireArgsSelection(t, w.b, 1)
	requireArgsBinding(t, w, before)
	if w.client != oldClient {
		t.Fatal("failed native idle check replaced the process")
	}
	select {
	case <-oldClient.Done():
		t.Fatal("failed native idle check stopped the process")
	default:
	}
}

func TestArgsSwitchCancelledQueryCannotApplyLateResult(t *testing.T) {
	for _, action := range []string{"stop", "close"} {
		t.Run(action, func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("9", 64), 1)
			persistTestSelection(t, w.b, 1)
			command("/new " + t.TempDir())
			oldClient, before := w.client, w.binding
			w.handleArgsCommand("2", 7)
			late := waitOperation(t, w)
			if action == "stop" {
				w.stop()
			} else {
				w.closeLogicalSession()
			}
			w.operationReturned(late)
			drainControlOperations(t, w)
			requireArgsSelection(t, w.b, 1)
			if action == "stop" {
				requireArgsBinding(t, w, before)
				if w.client != oldClient {
					t.Fatal("cancelled args query restarted the idle stopped session")
				}
			} else if w.client != nil || w.binding.Running {
				t.Fatal("cancelled args query reopened the closed session")
			}
		})
	}
}

func TestArgsSwitchResumeFailureRetainsBindingAndSavedSelection(t *testing.T) {
	for _, released := range []bool{false, true} {
		t.Run(fmt.Sprintf("released=%t", released), func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("6", 64), 1)
			command("/new " + t.TempDir())
			before := w.binding
			if released {
				w.releaseRuntime(true)
			}
			w.b.cfg.OMP = filepath.Join(t.TempDir(), "missing-omp")
			command("/args 2")
			requireArgsSelection(t, w.b, 2)
			requireArgsBinding(t, w, before)
			if w.client != nil || w.runtime != runtimeReleased || len(w.b.slots) != 0 {
				t.Fatal("failed resume retained a runtime or leaked a process slot")
			}
			var reply string
			if err := w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&reply); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.ToLower(reply), "fail") {
				t.Fatalf("failed restore did not report failure: %q", reply)
			}
		})
	}
}

func TestArgsDefaultModelFailureRetainsSessionAndReportsFailure(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("6", 64), 1)
	command("/new " + t.TempDir())
	before := w.binding
	t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "model_role")
	command("/args 2")
	requireArgsSelection(t, w.b, 2)
	requireArgsBinding(t, w, before)
	if w.client != nil || w.runtime != runtimeReleased || len(w.b.slots) != 0 {
		t.Fatal("unconfirmed default model left a usable runtime or leaked a slot")
	}
	var reply string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&reply))
	if !strings.Contains(reply, "could not be applied") {
		t.Fatalf("default model failure was reported as successful args application: %q", reply)
	}
}

func TestArgsContinuationRollsBackFailedStartAndCommitsRetry(t *testing.T) {
	for _, failure := range []string{"model_role", "set_host_tools", "save"} {
		t.Run(failure, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
			w, _, command := setupWorkspaceWorker(t)
			w.b.cfg.AutoSessionName = true
			configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("6", 64), 1)
			command("/new " + t.TempDir())
			before := w.binding
			if !before.AutoSessionNamePending {
				t.Fatal("new session did not have naming eligibility")
			}
			w.releaseRuntime(true)
			const id = "bbbbbbbb-2222-4222-8222-222222222222"
			file := filepath.Join(filepath.Dir(before.Session), id+".jsonl")
			header, err := json.Marshal(map[string]string{"type": "session", "id": id, "cwd": before.Workspace, "parentSession": before.SessionID, "continuationOf": before.SessionID})
			requireStoreOK(t, err)
			requireStoreOK(t, os.WriteFile(file, header, 0600))
			t.Setenv("OMP_TELEGRAM_FIXTURE_CONTINUATION", file)
			if failure == "save" {
				_, err = w.b.db.DB.Exec(`CREATE TRIGGER reject_continuation BEFORE UPDATE OF session ON bindings BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
				requireStoreOK(t, err)
			} else {
				t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", failure)
			}
			command("/args 2")
			requireArgsBinding(t, w, before)
			if w.client != nil || w.b.sessionInUse(id) || w.claimedSession != before.Session {
				t.Fatal("failed restore leaked the continuation or lost its predecessor")
			}
			_, err = w.b.db.DB.Exec("DROP TRIGGER IF EXISTS reject_continuation")
			requireStoreOK(t, err)
			t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "")
			_, err = w.ensureRuntime()
			requireStoreOK(t, err)
			stored, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
			requireStoreOK(t, err)
			if stored != w.binding || stored.Session != file || stored.SessionID != id || stored.AutoSessionNamePending || w.b.sessionInUse(before.SessionID) || !w.b.sessionInUse(id) {
				t.Fatalf("continuation did not commit consistently: stored=%+v memory=%+v", stored, w.binding)
			}
		})
	}
}

func TestArgsSwitchRequiresDurableSessionBeforeRetiringProcess(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("7", 64), 1)
	persistTestSelection(t, w.b, 1)
	command("/new " + t.TempDir())
	oldClient, before := w.client, w.binding
	if err := os.Remove(before.Session); err != nil {
		t.Fatal(err)
	}
	command("/args 2")
	requireArgsSelection(t, w.b, 1)
	requireArgsBinding(t, w, before)
	if w.client != oldClient {
		t.Fatal("non-durable session was retired by a preset switch")
	}
	select {
	case <-oldClient.Done():
		t.Fatal("non-durable session process was stopped")
	default:
	}
}

func TestArgsSwitchMatchingLaunchArgumentsDoesNotRestart(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "same"}, {"--profile", "same"}}, strings.Repeat("8", 64), 1)
	command("/new " + t.TempDir())
	oldClient, before := w.client, w.binding
	command("/args 2")
	requireArgsSelection(t, w.b, 2)
	requireArgsBinding(t, w, before)
	if w.client != oldClient {
		t.Fatal("matching launch arguments caused an unnecessary restart")
	}
}

func TestArgsSwitchWithoutOpenBindingOnlySavesSelection(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%t", closed), func(t *testing.T) {
			w, _, command := setupWorkspaceWorker(t)
			configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("9", 64), 1)
			if closed {
				command("/new " + t.TempDir())
				command("/close")
			}
			before := w.binding
			command("/args 2")
			requireArgsSelection(t, w.b, 2)
			if w.client != nil || !sameBindingIdentity(w.binding, before) || len(w.b.slots) != 0 {
				t.Fatal("preset selection opened or mutated an absent/closed session")
			}
		})
	}
}

func TestArgsCommandMenuFallsBackToPresetNumbersAndPersistsSelection(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	first := "private-args-canary-one"
	second := "private-args-canary-two"
	configureTestArgPresets(w.b, [][]string{{"--model", first}, {"--model", second}}, strings.Repeat("a", 64), 1)
	command("/args")
	text, _ := pickerView(t, f)
	buttons := pickerButtons(t, f)
	if !strings.Contains(text, "Current OMP argument preset: 1") || !strings.Contains(text, "1. * Preset 1") || !strings.Contains(text, "2. Preset 2") || len(buttons) != 3 || buttons[0]["text"] != "* 1" || buttons[1]["text"] != "2" || buttons[2]["text"] != "Cancel" {
		t.Fatalf("preset menu = %q, %v", text, buttons)
	}
	messageID := int64(f.messageCount())
	var outboxBefore int
	if err := w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&outboxBefore); err != nil {
		t.Fatal(err)
	}
	w.callback(&telegram.CallbackQuery{
		ID: "args-menu", From: telegram.User{ID: 7},
		Message: &telegram.Message{MessageID: messageID, MessageThreadID: w.key.thread, Chat: telegram.Chat{ID: w.key.chat}},
		Data:    buttons[1]["callback_data"].(string),
	})
	if index, _ := w.b.argsPresetSelection(w.key); index != 2 {
		t.Fatalf("selected preset = %d, want 2", index)
	}
	requireFinishedSessionPicker(t, f, messageID, "Selected OMP argument preset 2.")
	var outboxAfter int
	if err := w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&outboxAfter); err != nil {
		t.Fatal(err)
	}
	if outboxAfter != outboxBefore {
		t.Fatalf("menu selection queued a duplicate reply: outbox rows %d -> %d", outboxBefore, outboxAfter)
	}
	var storedIndex int
	var fingerprint string
	if err := w.b.db.DB.QueryRow("SELECT preset_index,args_fingerprint FROM omp_args_selection").Scan(&storedIndex, &fingerprint); err != nil {
		t.Fatal(err)
	}
	if storedIndex != 2 || fingerprint != strings.Repeat("a", 64) {
		t.Fatalf("persisted selection = %d, %q", storedIndex, fingerprint)
	}
}

func TestArgsCommandMenuUsesConfiguredLabels(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	first := "private-args-canary-plus"
	second := "private-args-canary-pro"
	configureTestArgPresets(w.b, [][]string{{"--profile", first}, {"--profile", second}}, strings.Repeat("d", 64), 1)
	w.b.cfg.OMPArgsLabels = []string{"Plus", "Pro"}
	command("/args")
	text, _ := pickerView(t, f)
	buttons := pickerButtons(t, f)
	if strings.Contains(text, "\n\n") || !strings.Contains(text, "Current OMP argument preset: 1") || !strings.Contains(text, "1. * Plus") || !strings.Contains(text, "2. Pro") || len(buttons) != 3 || buttons[0]["text"] != "* 1" || buttons[1]["text"] != "2" || buttons[2]["text"] != "Cancel" {
		t.Fatalf("labeled preset menu = %q, %v", text, buttons)
	}
	if strings.Contains(text, first) || strings.Contains(text, second) {
		t.Fatalf("raw argv appeared despite configured labels: %q", text)
	}
	messageID := int64(f.messageCount())
	var outboxBefore int
	if err := w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&outboxBefore); err != nil {
		t.Fatal(err)
	}
	w.callback(&telegram.CallbackQuery{
		ID: "args-labeled", From: telegram.User{ID: 7},
		Message: &telegram.Message{MessageID: messageID, MessageThreadID: w.key.thread, Chat: telegram.Chat{ID: w.key.chat}},
		Data:    buttons[1]["callback_data"].(string),
	})
	requireFinishedSessionPicker(t, f, messageID, "Selected OMP argument preset 2: Pro.")
	var outboxAfter int
	if err := w.b.db.DB.QueryRow("SELECT COUNT(*) FROM outbox").Scan(&outboxAfter); err != nil {
		t.Fatal(err)
	}
	if outboxAfter != outboxBefore {
		t.Fatalf("labeled menu selection queued a duplicate reply: outbox rows %d -> %d", outboxBefore, outboxAfter)
	}
	command("/args 2")
	var directReply string
	if err := w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&directReply); err != nil {
		t.Fatal(err)
	}
	if directReply != "Selected OMP argument preset 2: Pro." {
		t.Fatalf("direct preset selection reply = %q", directReply)
	}
}

func TestArgsCommandMenuUsesPresetNumbersWhenLabelsMismatch(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	first := "private-args-canary-one"
	second := "private-args-canary-two"
	configureTestArgPresets(w.b, [][]string{{"--model", first}, {"--model", second}}, strings.Repeat("e", 64), 1)
	w.b.cfg.OMPArgsLabels = []string{"Only one label"}
	command("/args")
	text, _ := pickerView(t, f)
	buttons := pickerButtons(t, f)
	if len(buttons) != 3 || buttons[0]["text"] != "* 1" || buttons[1]["text"] != "2" || buttons[2]["text"] != "Cancel" || !strings.Contains(text, "Preset 1") || !strings.Contains(text, "Preset 2") {
		t.Fatalf("mismatched labels did not fall back to preset numbers: %q, %v", text, buttons)
	}
	if strings.Contains(text, first) || strings.Contains(text, second) {
		t.Fatalf("raw argv appeared after a label-count mismatch: %q", text)
	}
}

func TestArgsMenuKeepsOwnerGenerationRulesAcrossTopics(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("b", 64), 1)
	persistTestSelection(t, w.b, 1)
	command("/args")
	buttons := pickerButtons(t, f)
	data := buttons[0]["callback_data"].(string)
	messageID := int64(f.messageCount())
	peer := newArgsTestPeer(t, w, 12)
	peer.handleArgsCommand("2", 7)
	if index, _ := w.b.argsPresetSelection(w.key); index != 2 {
		t.Fatalf("cross-topic selection = %d, want 2", index)
	}
	query := &telegram.CallbackQuery{ID: "wrong-owner", From: telegram.User{ID: 8}, Message: &telegram.Message{MessageID: messageID}, Data: data}
	w.callback(query)
	if index, _ := w.b.argsPresetSelection(w.key); index != 2 {
		t.Fatalf("wrong-owner callback changed selection to %d", index)
	}
	w.binding.Generation++
	query.ID = "stale-generation"
	query.From.ID = 7
	w.callback(query)
	if index, _ := w.b.argsPresetSelection(w.key); index != 2 {
		t.Fatalf("stale-generation callback changed selection to %d", index)
	}
	command("/args")
	buttons = pickerButtons(t, f)
	if buttons[1]["text"] != "* 2" {
		t.Fatalf("global current preset was not shown in the menu: %v", buttons)
	}
	messageID = int64(f.messageCount())
	w.callback(&telegram.CallbackQuery{ID: "owner-selection", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: messageID}, Data: buttons[0]["callback_data"].(string)})
	var storedIndex int
	if err := w.b.db.DB.QueryRow("SELECT preset_index FROM omp_args_selection").Scan(&storedIndex); err != nil || storedIndex != 1 {
		t.Fatalf("cross-topic persisted preset = %d, error %v; want 1", storedIndex, err)
	}
}

func TestArgsSelectionSerializesConcurrentTopics(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}, {"--profile", "three"}}, strings.Repeat("c", 64), 1)
	persistTestSelection(t, w.b, 1)
	peer := newArgsTestPeer(t, w, 12)
	var group sync.WaitGroup
	for range 10 {
		group.Add(2)
		go func() { defer group.Done(); w.handleArgsCommand("2", 7) }()
		go func() { defer group.Done(); peer.handleArgsCommand("3", 7) }()
	}
	group.Wait()
	index, _ := w.b.argsPresetSelection(w.key)
	var stored int
	if err := w.b.db.DB.QueryRow("SELECT preset_index FROM omp_args_selection").Scan(&stored); err != nil || stored != index {
		t.Fatalf("global preset=%d, stored=%d, error=%v", index, stored, err)
	}
}

func TestArgsInvalidIndexAndFailedWriteDoNotChangeSelection(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "one"}, {"--profile", "two"}}, strings.Repeat("d", 64), 1)
	persistTestSelection(t, w.b, 1)
	for _, arg := range []string{"bad", "0", "3", "1 2"} {
		command("/args " + arg)
		if index, _ := w.b.argsPresetSelection(w.key); index != 1 {
			t.Fatalf("invalid /args %q changed selection to %d", arg, index)
		}
	}
	if _, err := w.b.db.DB.Exec(`CREATE TRIGGER fail_omp_args_selection BEFORE INSERT ON omp_args_selection BEGIN SELECT RAISE(ABORT, 'injected selection failure'); END`); err != nil {
		t.Fatal(err)
	}
	command("/args 2")
	if index, _ := w.b.argsPresetSelection(w.key); index != 1 {
		t.Fatalf("failed persistence changed memory to preset %d", index)
	}
	var stored int
	if err := w.b.db.DB.QueryRow("SELECT preset_index FROM omp_args_selection").Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("failed transaction changed persisted preset to %d, error %v", stored, err)
	}
}

func TestBridgeStartupLoadsDurableArgsSelectionAndResetsFingerprint(t *testing.T) {
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	firstConfig := config.Config{OMPArgs: [][]string{{"--profile", "one"}, {"--profile", "two"}}, OMPArgsFingerprint: strings.Repeat("e", 64)}
	first := testBridge(t, &Bridge{cfg: firstConfig, db: db})
	if err := first.initializeArgsSelection(); err != nil {
		t.Fatal(err)
	}
	if err := first.selectArgsPreset(target{}, 2); err != nil {
		t.Fatal(err)
	}
	restarted := testBridge(t, &Bridge{cfg: firstConfig, db: db})
	if err := restarted.initializeArgsSelection(); err != nil {
		t.Fatal(err)
	}
	if index, count := restarted.argsPresetSelection(target{}); index != 2 || count != 2 || strings.Join(restarted.selectedArgsSnapshot(target{}), " ") != "--profile two" {
		t.Fatalf("same-config restart selection = %d/%d, args %v", index, count, restarted.selectedArgsSnapshot(target{}))
	}
	changed := testBridge(t, &Bridge{cfg: config.Config{OMPArgs: [][]string{{"--profile", "changed-one"}, {"--profile", "changed-two"}}, OMPArgsFingerprint: strings.Repeat("f", 64)}, db: db})
	if err := changed.initializeArgsSelection(); err != nil {
		t.Fatal(err)
	}
	if index, _ := changed.argsPresetSelection(target{}); index != 1 || strings.Join(changed.selectedArgsSnapshot(target{}), " ") != "--profile changed-one" {
		t.Fatalf("changed-config recovery = preset %d, args %v", index, changed.selectedArgsSnapshot(target{}))
	}
	var stored int
	var fingerprint string
	if err := db.DB.QueryRow("SELECT preset_index,args_fingerprint FROM omp_args_selection").Scan(&stored, &fingerprint); err != nil || stored != 1 || fingerprint != strings.Repeat("f", 64) {
		t.Fatalf("reset selection = %d, %q, error %v", stored, fingerprint, err)
	}
	empty := &Bridge{}
	if args := empty.selectedArgsSnapshot(target{}); len(args) != 0 {
		t.Fatalf("empty direct config args = %v, want an empty singleton preset", args)
	}
	if presets := empty.argsPresetsSnapshot(); len(presets) != 1 || len(presets[0]) != 0 {
		t.Fatalf("empty direct config presets = %#v", presets)
	}
}

func TestBridgeTopicArgsSelectionAcrossGlobalModeRestart(t *testing.T) {
	for _, tc := range []struct {
		name              string
		changeFingerprint bool
		wantTopic         int
		wantDormantRows   int
	}{
		{name: "changed_fingerprint", changeFingerprint: true, wantTopic: 1, wantDormantRows: 0},
		{name: "unchanged_fingerprint", wantTopic: 2, wantDormantRows: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			requireStoreOK(t, err)
			defer db.Close()
			bot := telegram.User{ID: 99}
			chosen := target{chat: -10, thread: 11}
			unseeded := target{chat: -10, thread: 12}
			start := func(cfg config.Config) *Bridge {
				t.Helper()
				b := testBridge(t, &Bridge{cfg: cfg, db: db, bot: bot})
				requireStoreOK(t, b.initializeArgsSelection())
				return b
			}
			original := config.Config{
				OMPArgs:            [][]string{{"--profile", "one"}, {"--profile", "two"}},
				OMPArgsFingerprint: strings.Repeat("a", 64),
				OMPArgsPerTopic:    true,
			}
			first := start(original)
			requireStoreOK(t, first.selectArgsPreset(chosen, 2))
			requireStoreOK(t, db.Save(store.Binding{Bot: bot.ID, Chat: unseeded.chat, Thread: unseeded.thread, Workspace: "/workspace", Session: "/session", Generation: 1}))

			globalConfig := original
			globalConfig.OMPArgsPerTopic = false
			if tc.changeFingerprint {
				globalConfig.OMPArgs = [][]string{{"--profile", "changed-one"}, {"--profile", "changed-two"}}
				globalConfig.OMPArgsFingerprint = strings.Repeat("b", 64)
			}
			global := start(globalConfig)
			// Keep the shared preset distinct from any remaining dormant choice.
			requireStoreOK(t, global.selectArgsPreset(chosen, 1))
			if index, _ := global.argsPresetSelection(chosen); index != 1 {
				t.Errorf("global mode used topic preset %d, want shared preset 1", index)
			}
			var dormantRows int
			requireStoreOK(t, db.DB.QueryRow("SELECT COUNT(*) FROM omp_topic_args_selection WHERE bot=?", bot.ID).Scan(&dormantRows))
			if dormantRows != tc.wantDormantRows {
				t.Errorf("global mode left %d topic rows, want %d without seeding any bindings", dormantRows, tc.wantDormantRows)
			}

			restarted := start(original)
			if index, _ := restarted.argsPresetSelection(chosen); index != tc.wantTopic {
				t.Errorf("reenabling per-topic mode restored preset %d, want %d", index, tc.wantTopic)
			}
		})
	}
}

func TestArgsLabelsFallbackWarnsWithoutBlockingStartup(t *testing.T) {
	for _, tc := range []struct {
		name        string
		labels      []string
		wantWarning bool
		wantLabels  int
	}{
		{name: "missing", wantWarning: true},
		{name: "mismatched", labels: []string{"Only one"}, wantWarning: true},
		{name: "blank", labels: []string{"First", "  "}, wantWarning: true},
		{name: "matching", labels: []string{"First", "Second"}, wantLabels: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var output bytes.Buffer
			b := &Bridge{
				cfg: config.Config{
					OMPArgs:            [][]string{{"--model", "private-canary-one"}, {"--model", "private-canary-two"}},
					OMPArgsFingerprint: strings.Repeat("f", 64),
					OMPArgsLabels:      tc.labels,
				},
				db:  db,
				log: slog.New(slog.NewTextHandler(&output, nil)),
			}
			if err := b.initializeArgsSelection(); err != nil {
				t.Fatalf("label issue blocked startup: %v", err)
			}
			if warned := strings.Contains(output.String(), "omp_args_labels_fallback"); warned != tc.wantWarning {
				t.Fatalf("warning = %t, want %t: %s", warned, tc.wantWarning, output.String())
			}
			if strings.Contains(output.String(), "private-canary") {
				t.Fatal("startup warning exposed raw arguments")
			}
			_, count, labels := b.argsMenuSnapshot(target{})
			if count != 2 || len(labels) != tc.wantLabels {
				t.Fatalf("menu labels = %v for %d presets, want %d labels", labels, count, tc.wantLabels)
			}
		})
	}
}

func TestBusyArgsSwitchKeepsSelectionAndActiveClient(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "argv.jsonl")
	t.Setenv("OMP_TELEGRAM_FIXTURE_ARGV_TRACE", tracePath)
	t.Setenv("OMP_TELEGRAM_FIXTURE_HOLD_RPC", "prompt")
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.QueueCapacity = 4
	one, two := testConfigOverlay(t), testConfigOverlay(t)
	configureTestArgPresets(w.b, [][]string{{"--config", one}, {"--config", two}}, strings.Repeat("1", 64), 1)
	persistTestSelection(t, w.b, 1)
	w.b.slots = make(chan struct{}, 2)
	command("/new " + t.TempDir())
	oldClient, before := w.client, w.binding
	command("active task")
	w.dispatch()
	if !w.taskActive() && w.pendingSubmission == nil {
		t.Fatal("fixture did not keep the original client busy")
	}
	command("/args 2")
	requireArgsSelection(t, w.b, 1)
	if w.client != oldClient || (!w.taskActive() && w.pendingSubmission == nil) || !sameBindingIdentity(w.binding, before) || strings.Join(w.launchArgs, "\x00") != strings.Join([]string{"--config", one}, "\x00") {
		t.Fatal("rejected preset switch interrupted or mutated the active session")
	}
	peer := newArgsTestPeer(t, w, 12)
	if failure := peer.start(false, t.TempDir(), "", false); failure != "" {
		t.Fatalf("future start failed: %s", failure)
	}
	if strings.Join(peer.launchArgs, "\x00") != strings.Join([]string{"--config", one}, "\x00") {
		t.Fatalf("rejected switch changed future launch arguments: %v", peer.launchArgs)
	}
	trace := readStringArgvTrace(t, tracePath)
	if len(trace) != 2 || !strings.Contains(strings.Join(trace[0], "\x00"), one) || !strings.Contains(strings.Join(trace[1], "\x00"), one) {
		t.Fatalf("rejected switch changed fixture launch argv: %v", trace)
	}
}

func TestConnectedModelQueryUsesLaunchPresetAfterSelectionChanges(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "model.jsonl")
	t.Setenv("OMP_TELEGRAM_FIXTURE_MODEL_TRACE", tracePath)
	w, _, command := setupWorkspaceWorker(t)
	one, two := testConfigOverlay(t), testConfigOverlay(t)
	configureTestArgPresets(w.b, [][]string{{"--config", one}, {"--config", two}}, strings.Repeat("2", 64), 1)
	command("/new " + t.TempDir())
	modelUpdate := update(9000, w.key.thread, "/model")
	modelRaw, err := json.Marshal(modelUpdate)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.b.db.Accept(9000, modelRaw); err != nil {
		t.Fatal(err)
	}
	w.handle(incoming{id: 9000, msg: modelUpdate.Message})
	peer := newArgsTestPeer(t, w, 12)
	peer.handleArgsCommand("2", 7)
	requireArgsSelection(t, w.b, 2)
	drainControlOperations(t, w)
	data, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var record map[string]string
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	if len(records) != 2 {
		t.Fatalf("model lookup trace = %v", records)
	}
	for _, record := range records {
		if !strings.Contains(record["config_files"], one) || strings.Contains(record["config_files"], two) {
			t.Fatalf("old connected model query used changed args: %v", records)
		}
	}
}

func TestReleasedArgsSwitchImmediatelyResumesSameSession(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "argv.jsonl")
	t.Setenv("OMP_TELEGRAM_FIXTURE_ARGV_TRACE", tracePath)
	w, _, command := setupWorkspaceWorker(t)
	one, two := testConfigOverlay(t), testConfigOverlay(t)
	configureTestArgPresets(w.b, [][]string{{"--config", one}, {"--config", two}}, strings.Repeat("3", 64), 1)
	command("/new " + t.TempDir())
	oldClient, before := w.client, w.binding
	w.releaseRuntime(true)
	if w.launchArgs != nil || w.client != nil {
		t.Fatal("release retained a connected-runtime argument snapshot")
	}
	command("/args 2")
	requireArgsSelection(t, w.b, 2)
	requireArgsBinding(t, w, before)
	if w.client == nil || w.client == oldClient || w.runtime != runtimeConnected || strings.Join(w.launchArgs, "\x00") != strings.Join([]string{"--config", two}, "\x00") {
		t.Fatalf("preset switch did not immediately resume: client changed=%t, args=%v", w.client != oldClient, w.launchArgs)
	}
	trace := readStringArgvTrace(t, tracePath)
	if len(trace) != 2 || !strings.Contains(strings.Join(trace[1], "\x00"), two) || !strings.Contains(strings.Join(trace[1], "\x00"), before.Session) {
		t.Fatalf("immediate resume fixture argv = %v", trace)
	}
}

func TestBindingNameLookupKeepsItsStartingPreset(t *testing.T) {
	w, _, _ := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "old"}, {"--profile", "current"}}, strings.Repeat("4", 64), 1)
	workspace := t.TempDir()
	sessionID := "abcd0000-0000-4000-8000-000000000000"
	writeProfileSessionFixtures(t, map[string][]resumeFixtureSession{
		"old":     {{ID: sessionID, CWD: workspace, Title: "Old profile name", UpdatedAt: "2026-10-01T00:00:00Z"}},
		"current": {{ID: sessionID, CWD: workspace, Title: "Current profile name", UpdatedAt: "2026-10-01T00:00:00Z"}},
	})
	gate := filepath.Join(t.TempDir(), "list-gate")
	release := filepath.Join(t.TempDir(), "list-release")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_GATE", gate)
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_LIST_RELEASE", release)
	entry := store.BindingListEntry{Binding: &store.Binding{Bot: w.b.bot.ID, Chat: w.key.chat, Thread: w.key.thread, Workspace: workspace, SessionID: sessionID, Generation: 1}}
	w.lookupBindingNames([]store.BindingListEntry{entry}, 1)
	waitFor(t, func() bool { _, err := os.Stat(gate); return err == nil })
	if err := w.b.selectArgsPreset(w.key, 2); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	var result bindingNamesResult
	select {
	case result = <-w.bindingNameResults:
	case <-time.After(5 * time.Second):
		t.Fatal("binding-name lookup did not finish")
	}
	if result.names[0] != "Old profile name" {
		t.Fatalf("binding-name metadata used the changed preset: %+v", result.names)
	}
}

func TestExportPickerUsesOriginatingPresetAfterGlobalSwitch(t *testing.T) {
	renderTrace := filepath.Join(t.TempDir(), "render.jsonl")
	t.Setenv("OMP_TELEGRAM_FIXTURE_RENDER_TRACE", renderTrace)
	w, f, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "old"}, {"--profile", "current"}}, strings.Repeat("5", 64), 1)
	command("/new " + t.TempDir())
	selectedID := "abcd0000-0000-4000-8000-000000000000"
	writeFixtureSessionFile(t, selectedID, w.binding.Workspace)
	writeProfileSessionFixtures(t, map[string][]resumeFixtureSession{
		"old":     {{ID: selectedID, CWD: w.binding.Workspace, Title: "Old profile session", UpdatedAt: "2026-10-01T00:00:00Z"}},
		"current": {},
	})
	command("/export")
	w.resumeListed(finishResumeList(t, w))
	if err := w.b.selectArgsPreset(w.key, 2); err != nil {
		t.Fatal(err)
	}
	buttons := pickerButtons(t, f)
	messageID := int64(f.messageCount())
	w.callback(&telegram.CallbackQuery{ID: "old-export-picker", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: messageID}, Data: buttons[0]["callback_data"].(string)})
	result := finishExport(t, w)
	if result.err != nil {
		t.Fatalf("originating-profile export failed: %v", result.err)
	}
	w.exportFinished(result)
	trace := readStringArgvTrace(t, renderTrace)
	if len(trace) != 1 {
		t.Fatalf("export renderer trace = %v", trace)
	}
	joined := strings.Join(trace[0], "\x00")
	if !strings.Contains(joined, "--profile\x00old") || strings.Contains(joined, "--profile\x00current") {
		t.Fatalf("export renderer did not keep the picker profile: %v", trace)
	}
}

func TestSessionDeleteUsesOriginatingPickerPreset(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_DELETE", "success")
	tracePath := filepath.Join(t.TempDir(), "argv.jsonl")
	t.Setenv("OMP_TELEGRAM_FIXTURE_ARGV_TRACE", tracePath)
	w, f, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "old"}, {"--profile", "current"}}, strings.Repeat("6", 64), 1)
	command("/new " + t.TempDir())
	selectedID := "abcd0000-0000-4000-8000-000000000000"
	writeFixtureSessionFile(t, selectedID, w.binding.Workspace)
	writeProfileSessionFixtures(t, map[string][]resumeFixtureSession{
		"old":     {{ID: selectedID, CWD: w.binding.Workspace, Title: "Old profile session", UpdatedAt: "2026-10-01T00:00:00Z"}},
		"current": {},
	})
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	deleteButton := deletePickerButton(t, f, 0)
	pickerMessageID := int64(f.messageCount())
	if err := w.b.selectArgsPreset(w.key, 2); err != nil {
		t.Fatal(err)
	}
	w.callback(&telegram.CallbackQuery{ID: "old-delete-picker", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: pickerMessageID}, Data: deleteButton["callback_data"].(string)})
	var confirmationToken string
	var deletion confirmation
	for token, c := range w.confirms {
		if c.action == "session_delete" {
			confirmationToken, deletion = token, c
			break
		}
	}
	if confirmationToken == "" || strings.Join(deletion.ompArgs, " ") != "--profile old" {
		t.Fatalf("delete confirmation lost originating args: %+v", deletion)
	}
	buttons := pickerButtons(t, f)
	w.callback(&telegram.CallbackQuery{ID: "confirm-delete", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: deletion.messageID}, Data: buttons[0]["callback_data"].(string)})
	result := awaitSessionDelete(t, w)
	w.sessionDeleteFinished(result)
	if result.err != nil {
		t.Fatalf("fixture session deletion failed: %v", result.err)
	}
	trace := readStringArgvTrace(t, tracePath)
	matched := false
	for _, args := range trace {
		joined := strings.Join(args, "\x00")
		if strings.Contains(joined, selectedID) && strings.Contains(joined, "--profile\x00old") && !strings.Contains(joined, "--profile\x00current") {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("native deletion did not use the originating profile: %v", trace)
	}
}

func TestResumePickerRejectsChangedPresetWithoutReplacingRuntime(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "old"}, {"--profile", "current"}}, strings.Repeat("7", 64), 1)
	command("/new " + t.TempDir())
	before := w.binding
	oldClient := w.client
	if oldClient == nil {
		t.Fatal("fixture session did not start")
	}

	selectedID := "abcd0000-0000-4000-8000-000000000000"
	writeFixtureSessionFile(t, selectedID, before.Workspace)
	writeProfileSessionFixtures(t, map[string][]resumeFixtureSession{
		"old":     {{ID: selectedID, CWD: before.Workspace, Title: "Old profile session", UpdatedAt: "2026-10-01T00:00:00Z"}},
		"current": {},
	})
	command("/resume")
	w.resumeListed(finishResumeList(t, w))
	text, _ := pickerView(t, f)
	buttons := resumeButtons(t, f)
	if !strings.Contains(text, "Old profile session") || len(buttons) == 0 {
		t.Fatalf("old-profile picker did not show its session: %q, %v", text, buttons)
	}

	peer := newArgsTestPeer(t, w, 12)
	peer.handleArgsCommand("2", 7)
	if index, _ := w.b.argsPresetSelection(w.key); index != 2 {
		t.Fatalf("other topic selected preset %d, want 2", index)
	}
	clickResume(w, 7, buttons[0]["callback_data"].(string))
	requireFinishedSessionPicker(t, f, 1, "OMP argument preset changed. Use /resume again.")
	requireNoSessionSelectionReceipt(t, f)
	if w.client != oldClient || w.runtime != runtimeConnected || w.startIntent != nil || !sameBindingIdentity(w.binding, before) {
		t.Fatal("stale Resume picker closed or replaced the active runtime")
	}
	stored, err := w.b.db.Binding(w.b.bot.ID, w.key.chat, w.key.thread)
	if err != nil || !sameBindingIdentity(stored, before) {
		t.Fatalf("stale Resume picker changed the stored binding: %+v, error %v", stored, err)
	}
}

func TestExplicitResumePlanRequiresVerifiedContinuation(t *testing.T) {
	const child = "abcd1111-1111-4111-8111-111111111111"
	const middle = "abcd2222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name  string
		carry bool
	}{
		{"continuation", true},
		{"already notified chain", true},
		{"ordinary fork", false},
		{"copied parent", false},
		{"same ID copy", false},
		{"parent prefix", false},
		{"wrong child header", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "on")
			w, _, trace := nativeWorker(t, "enabled")
			nativeCatalogReady(t, w)
			before := w.binding
			root := filepath.Dir(before.Session)
			id, parent := child, before.SessionID
			if tc.name == "copied parent" || tc.name == "same ID copy" {
				root = t.TempDir()
				t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", root)
				writeFixtureSessionFile(t, before.SessionID, before.Workspace)
			}
			switch tc.name {
			case "already notified chain":
				writeSessionHeader(t, root, middle+".jsonl", middle, before.SessionID)
				parent = middle
				w.releaseRuntime(true)
				w.restoreBinding()
			case "parent prefix":
				// The parent really is the saved file, but only a prefix of
				// the saved full ID survives in its header.
				parent = before.SessionID[:8]
				writeSessionHeader(t, root, filepath.Base(before.Session), parent, "")
				requireStoreOK(t, os.Link(before.Session, filepath.Join(root, parent+".jsonl")))
			case "same ID copy":
				id = before.SessionID
			}
			if id == child {
				header := map[string]string{"type": "session", "cwd": before.Workspace, "id": child, "parentSession": parent}
				if tc.name != "ordinary fork" {
					header["continuationOf"] = parent
				}
				if tc.name == "wrong child header" {
					header["id"] = middle
				}
				raw, err := json.Marshal(header)
				requireStoreOK(t, err)
				requireStoreOK(t, os.WriteFile(filepath.Join(root, child+".jsonl"), raw, 0600))
			}
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
			nativeInput(t, w, 100, "/resume "+id, false)
			nativeCatalogReady(t, w)
			if w.binding.Generation != before.Generation+1 || w.binding.Session != filepath.Join(root, id+".jsonl") {
				t.Fatalf("explicit resume did not publish the selected file: %+v", w.binding)
			}
			if w.plan.reset != tc.carry {
				t.Fatalf("Plan reset pending=%v, want %v", w.plan.reset, tc.carry)
			}
			if tc.carry {
				if strings.Count(nativeOutputs(t, w), w.tr(i18n.Msg.PlanReset)) != 1 {
					t.Fatal("continuation lost or duplicated the Plan reset notice")
				}
				nativeInput(t, w, 101, "blocked after continuation", false)
				if queueState(t, w, 101) != "cancelled" || researchTraceCount(trace, "prompt", "blocked after continuation") != 0 {
					t.Fatal("continuation submitted work before an explicit Plan choice")
				}
			}
		})
	}
}

func TestResumeStartUsesValidatedArgsSnapshotAfterGlobalSwitch(t *testing.T) {
	tracePath := filepath.Join(t.TempDir(), "argv.jsonl")
	t.Setenv("OMP_TELEGRAM_FIXTURE_ARGV_TRACE", tracePath)
	w, _, command := setupWorkspaceWorker(t)
	fingerprint := strings.Repeat("8", 64)
	configureTestArgPresets(w.b, [][]string{{"--profile", "old"}, {"--profile", "current"}}, fingerprint, 1)
	command("/new " + t.TempDir())
	before := w.binding
	args, current := w.b.argsPresetSnapshotIfCurrent(w.key, 1, fingerprint)
	if !current {
		t.Fatal("initial resume preset was not current")
	}

	selectedID := "abcd0000-0000-4000-8000-000000000000"
	writeFixtureSessionFile(t, selectedID, before.Workspace)
	peer := newArgsTestPeer(t, w, 12)
	peer.handleArgsCommand("2", 7)
	w.startFencedWithArgs(true, selectedID, before.Workspace, true, before.Generation, w.b.bindingsEpoch.Load(), args)
	if w.client == nil || w.sessionID != selectedID || strings.Join(w.launchArgs, "\x00") != "--profile\x00old" {
		t.Fatalf("resume did not use its verified preset snapshot: client=%v session=%q args=%v", w.client != nil, w.sessionID, w.launchArgs)
	}
	trace := readStringArgvTrace(t, tracePath)
	if len(trace) != 2 || !strings.Contains(strings.Join(trace[1], "\x00"), "old") || strings.Contains(strings.Join(trace[1], "\x00"), "current") {
		t.Fatalf("resume launch reread the changed preset: %v", trace)
	}
}

func TestIncomingCleanupUnionsAllPresetVisibilityAndRetainsOnAnyFailure(t *testing.T) {
	dataDir := t.TempDir()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workspaceWithSession, workspaceFailure := t.TempDir(), t.TempDir()
	retainedID := "abcd0000-0000-4000-8000-000000000000"
	cutoff := time.Now().AddDate(0, 0, -90)
	updated := cutoff.Add(time.Hour).Format(time.RFC3339Nano)
	writeProfileSessionFixtures(t, map[string][]resumeFixtureSession{
		"current": {},
		"legacy":  {{ID: retainedID, CWD: workspaceWithSession, Title: "legacy-visible", UpdatedAt: updated}},
	})
	b := testBridge(t, &Bridge{
		cfg: config.Config{DataDir: dataDir, OMP: binary}, db: db, bot: telegram.User{ID: 99},
		resumeSlots: make(chan struct{}, 2),
	})
	configureTestArgPresets(b, [][]string{{"--profile", "current"}, {"--profile", "legacy"}}, strings.Repeat("7", 64), 1)
	inbox := filepath.Join(dataDir, "attachments", "inbox")
	addOwned := func(name, sessionID, workspace string) string {
		t.Helper()
		path := filepath.Join(inbox, "incoming-"+name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := media.WriteIncomingOwner(dataDir, path, media.IncomingOwner{SessionID: sessionID, Workspace: workspace}); err != nil {
			t.Fatal(err)
		}
		old := cutoff.Add(-time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		return path
	}
	visible := addOwned("visible-only-in-legacy", retainedID, workspaceWithSession)
	if removed, err := b.cleanupIncomingAttachments(context.Background(), cutoff); err != nil || removed != 0 {
		t.Fatalf("union cleanup removed %d directories, error %v", removed, err)
	}
	if _, err := os.Stat(visible); err != nil {
		t.Fatalf("session visible only in the old preset lost its attachment: %v", err)
	}
	failed := addOwned("list-failure", "missing-session", workspaceFailure)
	t.Setenv("OMP_TELEGRAM_FIXTURE_FAIL_PROFILE", "legacy")
	if removed, err := b.cleanupIncomingAttachments(context.Background(), cutoff); err != nil || removed != 0 {
		t.Fatalf("failed-preset cleanup removed %d directories, error %v", removed, err)
	}
	if _, err := os.Stat(failed); err != nil {
		t.Fatalf("list failure did not conservatively retain attachment: %v", err)
	}
}

func TestArgsMenuPagesLargePresetSets(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	presets := make([][]string, 11)
	for i := range presets {
		presets[i] = []string{"--profile", fmt.Sprintf("profile-%d", i+1)}
	}
	configureTestArgPresets(w.b, presets, strings.Repeat("9", 64), 1)
	command("/args")
	text, rows := pickerView(t, f)
	if !strings.Contains(text, "Page 1/2") || !strings.Contains(text, "Current OMP argument preset: 1") || len(rows) != 4 || len(rows[0]) != 5 || len(rows[1]) != 5 || len(rows[2]) != 1 || len(rows[3]) != 1 || rows[2][0]["text"] != "Next" || rows[3][0]["text"] != "Cancel" {
		t.Fatalf("first args page has invalid five-column layout: %q, rows=%v", text, rows)
	}
	for index := range 10 {
		want := fmt.Sprint(index + 1)
		if index == 0 {
			want = "* " + want
		}
		if got := rows[index/5][index%5]["text"]; got != want {
			t.Fatalf("args button %d = %v, want %q", index, got, want)
		}
	}
	messageID := int64(f.messageCount())
	w.callback(&telegram.CallbackQuery{ID: "args-next-page", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: messageID}, Data: rows[2][0]["callback_data"].(string)})
	text, rows = pickerView(t, f)
	if !strings.Contains(text, "Page 2/2") || len(rows) != 1 || len(rows[0]) != 3 || rows[0][0]["text"] != "11" || rows[0][1]["text"] != "Previous" || rows[0][2]["text"] != "Cancel" {
		t.Fatalf("second args page has invalid compact layout: %q, rows=%v", text, rows)
	}
	messageID = int64(f.messageCount())
	w.callback(&telegram.CallbackQuery{ID: "args-last-preset", From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: messageID}, Data: rows[0][0]["callback_data"].(string)})
	if index, _ := w.b.argsPresetSelection(w.key); index != 11 {
		t.Fatalf("paged args selection = %d, want 11", index)
	}
}

func TestArgsMenuDoesNotDisplayLongRawArgs(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	first := strings.Repeat("a", 2000)
	second := strings.Repeat("b", 2000)
	configureTestArgPresets(w.b, [][]string{{"--profile", first}, {"--profile", second}}, strings.Repeat("c", 64), 1)
	command("/args")
	text, _ := pickerView(t, f)
	buttons := pickerButtons(t, f)
	if !strings.Contains(text, "Current OMP argument preset: 1") || len(buttons) != 3 || buttons[0]["text"] != "* 1" || buttons[1]["text"] != "2" || buttons[2]["text"] != "Cancel" {
		t.Fatalf("long-args menu = %q, %v", text, buttons)
	}
	if strings.Contains(text, first) || strings.Contains(text, second) {
		t.Fatal("long raw arguments appeared in the menu")
	}
}

func TestArgsCancelKeepsOperationContextAndSelection(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--model", "private-first"}, {"--model", "private-second"}}, strings.Repeat("a", 64), 2)
	persistTestSelection(t, w.b, 2)
	command("/args")
	buttons := pickerButtons(t, f)
	messageID := f.messageCount()
	selectFirst := buttons[0]["callback_data"].(string)
	clickKeyboard(w, 7, buttons[len(buttons)-1]["callback_data"].(string))
	text := assertFinishedMenu(t, f, messageID, "Cancel")
	if !strings.Contains(text, "OMP argument preset") || strings.Contains(text, "private-first") || strings.Contains(text, "private-second") {
		t.Fatalf("cancel receipt lost its operation or exposed raw arguments: %q", text)
	}
	clickKeyboard(w, 7, selectFirst)
	if after := assertFinishedMenu(t, f, messageID, "Cancel"); after != text {
		t.Fatal("replayed selection changed the canceled receipt")
	}
	index, _ := w.b.argsPresetSelection(w.key)
	var stored int
	if err := w.b.db.DB.QueryRow("SELECT preset_index FROM omp_args_selection").Scan(&stored); err != nil || index != 2 || stored != 2 || len(w.confirms) != 0 {
		t.Fatalf("cancel changed or retained selection: memory=%d stored=%d error=%v", index, stored, err)
	}
}

func TestArgsLongLabelsKeepLiteralContentAndPresetIdentity(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	configureTestArgPresets(w.b, [][]string{{"--profile", "PRIVATE_FIRST"}, {"--profile", "PRIVATE_SECOND"}}, strings.Repeat("f", 64), 1)
	persistTestSelection(t, w.b, 1)
	w.b.setLanguage(i18n.Chinese)
	w.b.cfg.OMPArgsLabels = []string{"Cancel " + strings.Repeat("中文 <raw> **label** ", 160), "Preset 2 中文"}
	command("/args")
	body, _ := pickerView(t, f)
	buttons := pickerButtons(t, f)
	if !strings.Contains(html.UnescapeString(body), "1. * Cancel") || strings.Contains(body, "<raw>") || buttons[0]["text"] != "* 1" {
		t.Fatalf("long preset label was hidden or interpreted: %q; %v", body, buttons)
	}
	stale := buttons[0]["callback_data"].(string)
	var selected string
	for page := 0; page < 20; page++ {
		for _, button := range buttons {
			if button["text"] == "2" {
				selected = button["callback_data"].(string)
			}
		}
		if selected != "" {
			break
		}
		clickKeyboard(w, 7, askTestButton(t, f, w.tr(i18n.Msg.Next)))
		body, _ = pickerView(t, f)
		buttons = pickerButtons(t, f)
		requireArgsSelection(t, w.b, 1)
	}
	if selected == "" || !strings.Contains(body, "Preset 2 中文") || strings.Contains(body, "PRIVATE_") {
		t.Fatal("content paging lost the original configured label or exposed raw argv")
	}
	clickKeyboard(w, 7, stale)
	requireArgsSelection(t, w.b, 1)
	clickKeyboard(w, 7, selected)
	requireArgsSelection(t, w.b, 2)
}
