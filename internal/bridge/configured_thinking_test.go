package bridge

import (
	"strings"
	"testing"
	"time"
)

func configuredThinkingProgress(t *testing.T, w *worker) string {
	t.Helper()
	allowInitialProgress(w)
	now := time.Now()
	if w.progressNative.next.After(now) {
		now = w.progressNative.next
	}
	w.refreshProgressNative(now)
	w.progressNativeFinished(receiveProgressNative(t, w))
	return w.renderProgress()
}

func TestConfiguredThinkingSnapshotWithoutEffort(t *testing.T) {
	_, trace := fixtureRPCControlFiles(t, "")
	t.Setenv("OMP_TELEGRAM_FIXTURE_THINKING_LEVELS", `["auto","low","medium","high"]`)
	t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", "auto")
	t.Setenv("OMP_TELEGRAM_FIXTURE_EFFORT_MODE", "unknown-ack")
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	if w.client == nil || w.configuredThinking != "auto" {
		t.Fatal("startup failed to use the configured selector from session identity")
	}
	w.configuredThinking = "low"
	command("/status")
	if got := statusFields(nativeOutputs(t, w))["Thinking"]; got != "auto" {
		t.Fatalf("status used stale cache instead of configured snapshot: %q", got)
	}
	w.configuredThinking = "auto"
	command("/model")
	clickKeyboard(w, 7, pickerButtons(t, f)[0]["callback_data"].(string))
	if w.configuredThinking != "low" {
		t.Fatalf("role switch lost verified effort: %q", w.configuredThinking)
	}
	w.configuredThinking = "high"
	command("/model fixture/manual")
	if w.configuredThinking != "low" {
		t.Fatalf("direct switch did not refresh effort: %q", w.configuredThinking)
	}
	if n := researchTraceCount(trace, "effort_query", ""); n != 0 {
		t.Fatalf("issued %d unnecessary /effort commands", n)
	}
}

func TestNonAdjustableThinkingClearsStartupAndModelSwitchSelectors(t *testing.T) {
	_, trace := fixtureRPCControlFiles(t, "")
	t.Setenv("OMP_TELEGRAM_FIXTURE_THINKING_LEVELS", `[]`)
	t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", "off")
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	if w.client == nil || w.configuredThinking != "" {
		t.Fatalf("startup retained non-adjustable selector %q", w.configuredThinking)
	}
	w.configuredThinking = "high"
	command("/status")
	if got := statusFields(nativeOutputs(t, w))["Thinking"]; got != "n/a" {
		t.Fatalf("status displayed non-adjustable thinking: %q", got)
	}
	command("/model fixture/manual")
	if got := nativeOutputs(t, w); w.configuredThinking != "" || !strings.Contains(got, "Model switched to fixture/manual.") || strings.Contains(got, "thinking query failed") {
		t.Fatalf("direct switch retained %q or misreported success: %q", w.configuredThinking, got)
	}
	w.configuredThinking = "low"
	command("/model")
	button := pickerButtons(t, f)[2] // slow selects deep, which retains auto.
	messageID := f.messageCount()
	clickKeyboard(w, 7, button["callback_data"].(string))
	if got := settingsMenuResult(t, f, messageID); w.configuredThinking != "" || !strings.Contains(got, "Model switched to fixture/deep.") || strings.Contains(got, "thinking query failed") {
		t.Fatalf("role switch retained %q or misreported success: %q", w.configuredThinking, got)
	}
	if n := researchTraceCount(trace, "effort_query", ""); n != 0 {
		t.Fatalf("explicit empty levels triggered %d /effort commands", n)
	}
}

func TestConfiguredThinkingSnapshotWinsAcrossReplyBars(t *testing.T) {
	for _, tc := range []struct {
		name, levels, configured string
		showAuto                 bool
	}{
		{"auto", `["auto","medium","high"]`, "auto", true},
		{"invalid", `["auto","medium","high"]`, "PRIVATE_SELECTOR", false},
		{"retained auto", `[]`, "auto", false},
		{"retained off", `[]`, "off", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_THINKING_LEVELS", tc.levels)
			t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", tc.configured)
			w, _, _, trace := replyStatusWorker(t)
			w.configuredThinking = "high"
			sampleRunningReplyCapacity(t, w)
			replyStatusMessage(t, w, 100, 1000, 1100)
			progress, intermediate := w.progressNativeStatus(), w.intermediateAssistantHeader()
			endReplyStatus(w)
			w.operationReturned(receiveReplyStatus(t, w))
			for _, header := range []string{progress, intermediate, finalReplyStatus(t, w, 2, "answer")} {
				if !strings.Contains(header, "safe") || strings.Contains(header, "PRIVATE") || strings.ContainsAny(header, "⦸◑◒") || strings.Contains(header, "⟳") != tc.showAuto {
					t.Fatalf("header inferred, leaked or replaced the configured selector: %q", header)
				}
			}
			if n := researchTraceCount(trace, "effort_query", ""); n != 0 {
				t.Fatalf("present configured selector caused %d /effort commands", n)
			}
		})
	}
}

func TestConfiguredThinkingStartupAndLazyResume(t *testing.T) {
	for _, resumed := range []bool{false, true} {
		name := "new"
		if resumed {
			name = "resumed"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", "auto")
			w, _, command := setupWorkspaceWorker(t)
			w.b.cfg.ProgressMode = "summary"
			w.b.cfg.QueueCapacity = 1
			command("/new " + t.TempDir())
			before, client := w.binding, w.client
			want := "⟳"
			if resumed {
				w.releaseRuntime(true)
				if w.configuredThinking != "" {
					t.Fatal("released runtime retained configured thinking")
				}
				t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", "low")
				command("/name lazy restored")
				if w.client == nil || w.client == client || !sameBindingIdentity(w.binding, before) {
					t.Fatal("lazy resume did not preserve the session on a new runtime")
				}
				want = "◔"
			}
			command("missing-terminal")
			w.dispatch()
			drainWatchdogEvents(t, w)
			if text := configuredThinkingProgress(t, w); !strings.Contains(text, want+" ") || strings.Contains(text, "◑ ") {
				t.Fatalf("progress used effective medium instead of configured thinking: %q", text)
			}
		})
	}
}

func TestConfiguredThinkingEventsOverrideEffectiveSnapshots(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", "low")
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.ProgressMode = "summary"
	w.b.cfg.QueueCapacity = 1
	command("/new " + t.TempDir())
	command("missing-terminal")
	w.dispatch()
	drainWatchdogEvents(t, w)
	for _, change := range []struct {
		event              map[string]any
		configured, symbol string
	}{
		{map[string]any{"type": "thinking_level_changed", "thinkingLevel": "high", "configured": "auto"}, "auto", "⟳"},
		{map[string]any{"type": "thinking_level_changed", "thinkingLevel": "xhigh"}, "xhigh", "◕"},
	} {
		nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": change.event})
		nativeUntil(t, w, func() bool { return w.configuredThinking == change.configured })
		if text := configuredThinkingProgress(t, w); !strings.Contains(text, change.symbol+" ") || strings.Contains(text, "◑ ") {
			t.Fatalf("progress lost configured event precedence: %q", text)
		}
	}
}

func TestConfiguredThinkingResyncsModelRolesAndThinkingSelection(t *testing.T) {
	for _, scenario := range []struct {
		name, initial, command, symbol string
		index                          int
	}{
		{"role auto", "low", "/model", "⟳", 2},
		{"role manual", "auto", "/model", "◔", 0},
		{"thinking manual", "auto", "/thinking", "◒", 6},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", scenario.initial)
			w, f, command := setupWorkspaceWorker(t)
			w.b.cfg.ProgressMode = "summary"
			w.b.cfg.QueueCapacity = 1
			command("/new " + t.TempDir())
			command(scenario.command)
			selected := pickerButtons(t, f)[scenario.index]["callback_data"].(string)
			clickKeyboard(w, 7, selected)
			command("missing-terminal")
			w.dispatch()
			drainWatchdogEvents(t, w)
			if text := configuredThinkingProgress(t, w); !strings.Contains(text, scenario.symbol+" ") {
				t.Fatalf("new configuration was not synchronized before the next task: %q", text)
			}
		})
	}
}
