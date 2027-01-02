package bridge

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/config"
	"omp-telegram/internal/i18n"
)

func statusFields(text string) map[string]string {
	fields := make(map[string]string)
	for line := range strings.SplitSeq(text, "\n") {
		for field := range strings.SplitSeq(line, " | ") {
			key, value, ok := strings.Cut(field, ": ")
			if ok {
				fields[key] = value
			}
		}
	}
	return fields
}

func TestStatusDisplaysWhitelistedNativeMetrics(t *testing.T) {
	var state statusState
	if err := json.Unmarshal([]byte(`{
		"sessionId":"abcdef12-3456-7890", "sessionName":"Bugfix HAL",
		"model":{"provider":"openai","id":"gpt-5.6","headers":{"Authorization":"SECRET"}},
		"systemPrompt":"PRIVATE", "thinkingLevel":"high",
		"fastModeEnabled":false,"fastModeActive":false,
		"contextUsage":{"tokens":82000,"contextWindow":128000,"percent":64.0625},
		"isStreaming":true,"isCompacting":false,"queuedMessageCount":99,"tokensPerSecond":87
	}`), &state); err != nil {
		t.Fatal(err)
	}
	state.ConfiguredThinking = "auto"
	text := formatRuntimeStatus("en", detailedStatusState{statusState: state}, "/home/test/project/foo", "saved-id", "/home/test", 2, 0, true)
	fields := statusFields(text)
	for key, want := range map[string]string{
		"Workspace": "~/project/foo", "Session": "Bugfix HAL", "Model": "openai/gpt-5.6",
		"Fast": "off", "Context": "64% (82k / 128k)",
		"OMP": "connected", "Queued": "2", "Speed": "87 tok/s",
	} {
		if fields[key] != want {
			t.Errorf("%s=%q, want %q", key, fields[key], want)
		}
	}
	if !strings.Contains(text, "OMP: connected | Running\nQueued: 2 | Speed: 87 tok/s") || strings.Contains(text, "Idle:") || strings.Contains(text, "Compacting") {
		t.Fatal("running status showed idle or inactive compaction")
	}
	if fields["Session ID"] != state.SessionID || strings.Contains(text, "saved-id") {
		t.Fatal("named session did not retain the actual session identity")
	}
	if strings.Contains(text, "SECRET") || strings.Contains(text, "PRIVATE") || strings.Contains(text, "Authorization") {
		t.Fatal("status leaked non-whitelisted native state")
	}
}

func TestStatusUsesConfiguredThinkingInsteadOfEffectiveLevel(t *testing.T) {
	for _, scenario := range []struct{ configured, want string }{
		{"auto", "auto"}, {"low", "low"}, {"", "n/a"},
	} {
		for _, effective := range []string{"medium", "high"} {
			t.Run(scenario.want+"/"+effective, func(t *testing.T) {
				var state statusState
				if err := json.Unmarshal([]byte(`{"thinkingLevel":"`+effective+`"}`), &state); err != nil {
					t.Fatal(err)
				}
				state.ConfiguredThinking = scenario.configured
				got := statusFields(formatRuntimeStatus("en", detailedStatusState{statusState: state}, "/work", "session", "", 0, 0, true))["Thinking"]
				if got != scenario.want {
					t.Fatalf("configured %q with effective %q displayed %q", scenario.configured, effective, got)
				}
			})
		}
	}
}

func TestNativeStatusCannotSupplyConfiguredThinking(t *testing.T) {
	var state statusState
	if err := json.Unmarshal([]byte(`{
		"model":{"id":"answer-model"},"thinkingLevel":"high",
		"configuredThinking":"auto","ConfiguredThinking":"max","configured":"low"
	}`), &state); err != nil {
		t.Fatal(err)
	}
	if state.ConfiguredThinking != "" {
		t.Fatal("native JSON supplied the actor-owned thinking projection")
	}
	got := statusFields(formatRuntimeStatus("en", detailedStatusState{statusState: state}, "/work", "session", "", 0, 0, true))["Thinking"]
	if got != "n/a" {
		t.Fatalf("native state supplied configured thinking to detailed status: %q", got)
	}
	for _, text := range []string{renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, nil, false, true)), renderCompactFields((config.StatusBar{}).Fields("final"), compactFields("en", state, &replyMetrics{}, false, true))} {
		if !strings.Contains(text, "answer-model") || strings.ContainsAny(text, "⦸○◔◑◒◕◉⟳") || strings.Contains(text, "high") {
			t.Fatalf("unknown configured thinking inferred a native level: %s", text)
		}
	}
}

func TestDetailedStatusShowsOnlyKnownFlagsAndCounts(t *testing.T) {
	var state detailedStatusState
	requireStoreOK(t, json.Unmarshal([]byte(`{
		"sessionId":"session","goal":null,
		"model":{"id":"safe","provider":"fixture"},
		"modelPresets":{"active":"Coding_1","names":["PRIVATE","Coding_1"]},
		"compactionBoundaries":{"thresholdPercent":92.5,"speculationPercent":80},
		"thinkingLevel":"medium","configuredThinkingLevel":"auto",
		"planModeEnabled":false,"fastModeSupported":false,"fastModeEnabled":true,"fastModeActive":false,
		"extendedContextEnabled":true,"computerActive":false,"advisorEnabled":true,
		"advisors":[{"name":"PRIVATE","model":{"id":"PRIVATE"}},{"status":"PRIVATE"}],
		"todoPhases":[{"name":"PRIVATE","tasks":[{"content":"PRIVATE","status":"completed"},{"status":"pending"}]},
			{"tasks":[{"status":"in_progress","notes":["PRIVATE"]},{"status":"abandoned","details":"PRIVATE"}]}]
	}`), &state))
	state.ConfiguredThinking = "low"
	for _, lang := range []i18n.Language{i18n.English, i18n.Chinese} {
		state.research = i18n.Text(lang, i18n.Msg.AutoresearchModeDisabled)
		text := formatRuntimeStatus(lang, state, "/work", "session", "", 0, 0, true)
		on := i18n.Text(lang, i18n.Msg.On)
		off := i18n.Text(lang, i18n.Msg.Off)
		for _, want := range []string{
			strings.Join([]string{
				"fixture/safe",
				i18n.Text(lang, i18n.Msg.StatusModelPreset, "Coding_1"),
				i18n.Text(lang, i18n.Msg.StatusModelSettings, "auto", i18n.Text(lang, i18n.Msg.StatusFastUnsupported)),
			}, "\n"),
			strings.Join([]string{
				i18n.Text(lang, i18n.Msg.StatusContext, i18n.Text(lang, i18n.Msg.Unavailable)),
				i18n.Text(lang, i18n.Msg.StatusExtendedContext),
				i18n.Text(lang, i18n.Msg.StatusAutoCompact, "92.5") + i18n.Text(lang, i18n.Msg.StatusPrepareCompact, "80"),
			}, "\n"),
			i18n.Text(lang, i18n.Msg.StatusTodoPlan, "2/4", off) + "\n" + i18n.Text(lang, i18n.Msg.StatusGoal, off) + state.research,
			i18n.Text(lang, i18n.Msg.StatusAdvisor, on) + i18n.Text(lang, i18n.Msg.StatusAdvisorCount, 2),
			"auto",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("missing %q in %q", want, text)
			}
		}
		if strings.Contains(text, "PRIVATE") || strings.Contains(text, "medium") || strings.Contains(text, "%!") {
			t.Fatalf("detailed status exposed private or incorrect values: %q", text)
		}
	}
}

func TestStatusCompactIdleAndOptionalActivity(t *testing.T) {
	var s detailedStatusState
	requireStoreOK(t, json.Unmarshal([]byte(`{
		"sessionId":"abc","model":{"id":"sample","provider":"local"},"configuredThinkingLevel":"high",
		"fastModeSupported":true,"fastModeActive":false,"extendedContextEnabled":false,
		"contextUsage":{"tokens":369400,"contextWindow":500000},"tokensPerSecond":29.3,
		"compactionBoundaries":{"thresholdPercent":85,"speculationPercent":78.6},
		"planModeEnabled":false,"goal":null,"advisorEnabled":false,"advisors":[],"computerActive":false,
		"isStreaming":false,"isCompacting":false,"todoPhases":[{"tasks":[{"status":"completed"},{"status":"pending"}]}]
	}`), &s))
	s.research = i18n.Text(i18n.English, i18n.Msg.AutoresearchModeDisabled)
	text := formatRuntimeStatus("en", s, "/work", "abc", "", 0, 3*time.Second, true)
	want := `Workspace: /work
Session: abc

Model: local/sample
Thinking: high | Fast: off
Context: 74% (369.4k / 500k)
Auto compact: 85% (prepare: 78.6%)

Todo: 1/2 | Plan: off
Goal: off
Autoresearch: off

OMP: connected | Idle: 3s
Queued: 0 | Speed: 29.3 tok/s`
	if text != want {
		t.Fatalf("unexpected idle summary:\n%s", text)
	}
	requireStoreOK(t, json.Unmarshal([]byte(`{"computerActive":true,"isCompacting":true,"advisors":[{"reviewing":true}]}`), &s))
	text = formatRuntimeStatus("en", s, "/work", "abc", "", 0, 0, true)
	if !strings.Contains(text, "Advisor: off | 1 configured | 1 reviewing\nComputer use: loaded") || !strings.Contains(text, "OMP: connected | Compacting\n") || strings.Contains(text, "Idle:") {
		t.Fatalf("active features were hidden or shown as idle:\n%s", text)
	}
}

func TestStatusActivityWithPartialState(t *testing.T) {
	for _, tc := range []struct{ raw, paused, want string }{
		{`{"isStreaming":false}`, "", "Activity: n/a"},
		{`{"isCompacting":false}`, "", "Activity: n/a"},
		{`{"isStreaming":true}`, "", "Running"},
		{`{"isCompacting":true}`, "", "Compacting"},
		{`{"isStreaming":false}`, "32s", "Paused: 32s"},
		{`{"isStreaming":true,"isCompacting":true}`, "", "Running | Compacting"},
		{`{"isStreaming":true,"isCompacting":true}`, "32s", "Paused: 32s | Compacting"},
	} {
		var state detailedStatusState
		requireStoreOK(t, json.Unmarshal([]byte(tc.raw), &state))
		state.paused = tc.paused
		text := formatRuntimeStatus("en", state, "/work", "session", "", 0, 3*time.Second, true)
		if !strings.Contains(text, "OMP: connected | "+tc.want+"\n") {
			t.Errorf("state %s, pause %q: want %q in %q", tc.raw, tc.paused, tc.want, text)
		}
	}
}

func TestStatusEmptyTodo(t *testing.T) {
	for _, raw := range []string{`[]`, `[{"tasks":[]}]`} {
		var state detailedStatusState
		requireStoreOK(t, json.Unmarshal([]byte(`{"sessionId":"s","goal":null,"planModeEnabled":false,"todoPhases":`+raw+`}`), &state))
		en := formatRuntimeStatus(i18n.English, state, "/work", "s", "", 0, 0, true)
		zh := formatRuntimeStatus(i18n.Chinese, state, "/work", "s", "", 0, 0, true)
		if !strings.Contains(en, "\nTodo: 0 | Plan: off\nGoal: off\n") || !strings.Contains(zh, "\n待办: 0 | 计划: 关闭\n目标: 关闭\n") {
			t.Errorf("empty todo list %s: got %q / %q", raw, en, zh)
		}
	}
}

func TestStatusGoalSummary(t *testing.T) {
	for _, tc := range []struct{ raw, en, zh string }{
		{`{"sessionId":"s","goal":null}`, "off", "关闭"},
		{`{"sessionId":"s","goal":{"goal":{"status":"active","objective":"PRIVATE","tokensUsed":0,"tokenBudget":5000}}}`, "Active (0 / 5k)", "进行中 (0 / 5k)"},
		{`{"sessionId":"s","goal":{"goal":{"status":"paused","tokensUsed":23,"tokenBudget":"PRIVATE"}}}`, "Paused (23)", "已暂停 (23)"},
		{`{"sessionId":"s","goal":{"goal":{"status":"budget-limited","tokensUsed":-1}}}`, "Budget limited", "预算受限"},
		{`{"sessionId":"s","goal":{"goal":{"status":"complete"}}}`, "Complete", "已完成"},
		{`{"sessionId":"s","goal":{"goal":{"status":"dropped"}}}`, "Dropped", "已移除"},
		{`{"sessionId":"s"}`, "n/a", "不可用"},
		{`{"sessionId":"s","goal":false}`, "n/a", "不可用"},
		{`{"sessionId":"s","goal":{}}`, "n/a", "不可用"},
		{`{"sessionId":"s","goal":{"goal":{"status":"PRIVATE"}}}`, "n/a", "不可用"},
		{`{"sessionId":"other","goal":{"goal":{"status":"active","tokensUsed":123}}}`, "n/a", "不可用"},
	} {
		var state detailedStatusState
		requireStoreOK(t, json.Unmarshal([]byte(tc.raw), &state))
		en := formatRuntimeStatus(i18n.English, state, "/work", "s", "", 0, 0, true)
		zh := formatRuntimeStatus(i18n.Chinese, state, "/work", "s", "", 0, 0, true)
		if !strings.Contains(en, "\nTodo: n/a | Plan: n/a\nGoal: "+tc.en+"\nAutoresearch:") || !strings.Contains(zh, "\n待办: 不可用 | 计划: 不可用\n目标: "+tc.zh+"\n自动研究:") || strings.Contains(en+zh, "PRIVATE") {
			t.Errorf("goal summary for %s: got %q / %q", tc.raw, en, zh)
		}
	}
}

func TestStatusAdvisorReviewingCounts(t *testing.T) {
	for _, tc := range []struct {
		roster, configured, en, zh string
	}{
		{`[]`, "0", "0", "0"},
		{`[{"status":"running","reviewing":false}]`, "1", "0", "0"},
		{`[{"name":"PRIVATE","reviewing":true},{"model":{"id":"PRIVATE"},"reviewing":false},{"reviewing":true}]`, "3", "2", "2"},
		{`[{"status":"running"}]`, "1", "n/a", "不可用"},
		{`[{"reviewing":true},{"reviewing":null}]`, "2", "n/a", "不可用"},
		{`[{"reviewing":"true"}]`, "1", "n/a", "不可用"},
		{`[null]`, "", "n/a", "不可用"},
	} {
		var state detailedStatusState
		requireStoreOK(t, json.Unmarshal([]byte(`{"advisorEnabled":true,"advisors":`+tc.roster+`}`), &state))
		en := formatRuntimeStatus(i18n.English, state, "/work", "id", "", 0, 0, true)
		zh := formatRuntimeStatus(i18n.Chinese, state, "/work", "id", "", 0, 0, true)
		wantEN, wantZH := "Advisor: on", "顾问: "+i18n.Text(i18n.Chinese, i18n.Msg.On)
		if tc.configured != "" {
			wantEN += " | " + tc.configured + " configured"
			wantZH += " | 已配置 " + tc.configured
		}
		if !strings.Contains(en, wantEN+" | "+tc.en+" reviewing\n") || !strings.Contains(zh, wantZH+" | 审查中 "+tc.zh+"\n") || strings.Contains(en+zh, "PRIVATE") {
			t.Errorf("unexpected advisor projection for %s: %q / %q", tc.roster, en, zh)
		}
	}
}

func TestDetailedStatusOmitsUnknownOrPartialCounts(t *testing.T) {
	baseline := formatRuntimeStatus("en", detailedStatusState{}, "/work", "id", "", 0, 0, true)
	for _, raw := range []string{
		`{"modelPresets":{"active":null,"names":["PRIVATE"]},"compactionBoundaries":null}`,
		`{"modelPresets":{"active":["PRIVATE"]},"compactionBoundaries":{"thresholdPercent":"PRIVATE"}}`,
		`{"modelPresets":"PRIVATE","compactionBoundaries":{"thresholdPercent":101}}`,
		`{"planModeEnabled":null,"fastModeSupported":null,"advisorEnabled":null,"advisors":null,"todoPhases":null}`,
		`{"planModeEnabled":"false","fastModeSupported":0,"extendedContextEnabled":{},"advisorEnabled":[],"computerActive":"PRIVATE"}`,
		`{"advisors":[null],"todoPhases":[{"tasks":[{"status":"completed"}]},{}]}`,
		`{"advisors":"PRIVATE","todoPhases":[{"tasks":[{"status":"PRIVATE"}]}]}`,
	} {
		var state detailedStatusState
		requireStoreOK(t, json.Unmarshal([]byte(raw), &state))
		if got := formatRuntimeStatus("en", state, "/work", "id", "", 0, 0, true); got != baseline {
			t.Fatalf("unknown fields were displayed as confirmed: %q", got)
		}
	}
}

func TestStatusCompactionWithoutPreparation(t *testing.T) {
	var state detailedStatusState
	requireStoreOK(t, json.Unmarshal([]byte(`{"compactionBoundaries":{"thresholdPercent":90,"speculationPercent":null},"modelPresets":false}`), &state))
	text := formatRuntimeStatus("en", state, "/work", "id", "", 0, 0, true)
	if statusFields(text)["Auto compact"] != "90%" || strings.Contains(text, "Model preset") {
		t.Fatalf("invented optional status data: %q", text)
	}
}

func TestStatusRendersNativeContextPercentage(t *testing.T) {
	var state statusState
	if err := json.Unmarshal([]byte(`{"contextUsage":{"tokens":67300,"contextWindow":272000,"percent":24.74}}`), &state); err != nil {
		t.Fatal(err)
	}
	got := statusFields(formatRuntimeStatus("en", detailedStatusState{statusState: state}, "/work", "id", "", 0, 0, true))["Context"]
	if got != "25% (67.3k / 272k)" {
		t.Fatalf("native context percentage rendered as %q, want 25%% (67.3k / 272k)", got)
	}
}

func TestStatusDistinguishesMissingMetricsFromZero(t *testing.T) {
	missing := statusFields(formatRuntimeStatus("en", detailedStatusState{}, "/work", "saved-id", "", 0, 0, true))
	for _, key := range []string{"Thinking", "Fast", "Context", "Speed", "Activity", "Goal", "Plan", "Autoresearch"} {
		if missing[key] != "n/a" {
			t.Errorf("absent %s was reported as %q", key, missing[key])
		}
	}
	if missing["Session"] != "saved-id" {
		t.Fatal("unnamed session lost fallback identity")
	}
	var zero statusState
	if err := json.Unmarshal([]byte(`{"fastModeActive":false,"isStreaming":false,"isCompacting":false,"tokensPerSecond":0,"contextUsage":{"tokens":0,"contextWindow":128000}}`), &zero); err != nil {
		t.Fatal(err)
	}
	fields := statusFields(formatRuntimeStatus("en", detailedStatusState{statusState: zero}, "/work", "saved-id", "", 0, 0, true))
	if fields["Context"] != "0% (0 / 128k)" || fields["Speed"] != "0 tok/s" || fields["Fast"] != "off" || fields["Idle"] != "0s" {
		t.Fatalf("valid zero metrics became missing: %v", fields)
	}
}

func TestStatusKeepsFastSettingSeparateFromActualState(t *testing.T) {
	for _, scenario := range []struct{ raw, want string }{
		{`{"fastModeEnabled":true,"fastModeActive":false}`, "off (setting: on)"},
		{`{"fastModeEnabled":false,"fastModeActive":true}`, "on (setting: off)"},
		{`{"fastModeEnabled":true}`, "n/a (setting: on)"},
	} {
		var state statusState
		if err := json.Unmarshal([]byte(scenario.raw), &state); err != nil {
			t.Fatal(err)
		}
		got := statusFields(formatRuntimeStatus("en", detailedStatusState{statusState: state}, "/work", "id", "", 0, 0, true))["Fast"]
		if got != scenario.want {
			t.Fatalf("fast state=%q, want=%q", got, scenario.want)
		}
	}
}

func TestStatusHomeAbbreviationRespectsDirectoryBoundaries(t *testing.T) {
	for _, scenario := range []struct{ path, want string }{
		{"/home/test", "~"},
		{"/home/test/project  files", "~/project  files"},
		{"/home/test-other/project", "/home/test-other/project"},
		{"/var/project", "/var/project"},
	} {
		got := statusFields(formatRuntimeStatus("en", detailedStatusState{}, scenario.path, "id", "/home/test", 0, 0, true))["Workspace"]
		if got != scenario.want {
			t.Errorf("workspace %q rendered as %q, want %q", scenario.path, got, scenario.want)
		}
	}
}

func TestStatusGoalWhileRunning(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_GOAL", "running")
	t.Setenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS", "goal")
	t.Setenv("OMP_TELEGRAM_FIXTURE_SESSION_ROOT", t.TempDir())
	w, fake, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	nativeCatalogReady(t, w)
	fixtureStartGoal(t, w)
	owner := w.steerFence.goal
	nativeInput(t, w, 101, "/status", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() })
	deliverReplies(t, w)
	if !fake.has(w.key.thread, "\nGoal: Active") || !fake.has(w.key.thread, "Queued: 0 | Speed:") || fake.has(w.key.thread, "run this goal") || w.steerFence.goal != owner || w.active != 100 {
		t.Fatal("status failed to report the running goal privately without interrupting its task")
	}
}

func TestStatusCommandPublishesDetailedReply(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", "auto")
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	client := w.client
	command("/status")
	if w.client != client || len(w.b.slots) != 1 {
		t.Fatal("status released an already-connected runtime")
	}
	var text string
	if err := w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&text); err != nil {
		t.Fatal(err)
	}
	fields := statusFields(text)
	if fields["Model"] != "fixture/safe" || fields["Thinking"] != "auto" || fields["Queued"] != "0" {
		t.Fatalf("status command omitted configured thinking or native model state: %v", fields)
	}
	if strings.Contains(text, "SECRET") || strings.Contains(text, "PRIVATE") {
		t.Fatal("status command leaked native secrets")
	}
}

func TestStatusUnknownPlanPreservesSessionAndGuard(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "unknown-type")
	t.Setenv("OMP_TELEGRAM_FIXTURE_CONFIGURED_THINKING", "auto")
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	client := w.client
	if client == nil || w.plan.tracked {
		t.Fatal("unreadable Plan mode prevented startup or implied active Plan")
	}
	tracked := w.trackPlan(true)
	if !tracked {
		t.Fatal("could not record possible Plan entry")
	}
	command("/status")
	var text string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&text))
	fields := statusFields(text)
	if w.client != client || !w.plan.tracked || fields["Model"] != "fixture/safe" || fields["Thinking"] != "auto" || strings.Contains(text, "PRIVATE") {
		t.Fatal("unknown Plan mode cleared the guard, hid other fields or leaked raw state")
	}
}

func TestClosedStatusDoesNotRestartRuntime(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	command("/close")
	before := w.binding
	command("/status")
	if w.client != nil || w.runtime != runtimeReleased || len(w.b.slots) != 0 || w.binding != before {
		t.Fatal("status restarted or changed a closed session")
	}
}

func TestStatusShowsGlobalPresetWithoutArguments(t *testing.T) {
	w, _, command := setupWorkspaceWorker(t)
	w.b.cfg.OMPArgsLabels = []string{"Default", "Pro"}
	w.b.argsMu.Lock()
	w.b.argsPresets = [][]string{{"--first"}, {"--token", "SECRET-ARGUMENT"}}
	w.b.argsFingerprint = strings.Repeat("a", 64)
	w.b.argsIndex = 1
	w.b.argsMu.Unlock()
	command("/new " + t.TempDir())
	client := w.client
	if err := w.b.selectArgsPreset(w.key, 2); err != nil {
		t.Fatal(err)
	}
	command("/status")
	var text string
	if err := w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&text); err != nil {
		t.Fatal(err)
	}
	if w.client != client || !strings.Contains(text, "Next args: 2 (Pro)") || strings.Contains(text, "SECRET-ARGUMENT") || strings.Contains(text, "--token") {
		t.Fatalf("status did not safely show the selected global preset: %q", text)
	}
	command("/close")
	w.b.cfg.OMPArgsLabels = nil
	command("/status")
	if err := w.b.db.DB.QueryRow("SELECT text FROM outbox ORDER BY id DESC LIMIT 1").Scan(&text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "Next args: 2") || strings.Contains(text, "SECRET-ARGUMENT") || w.client != nil {
		t.Fatalf("closed status did not safely show the numbered preset: %q", text)
	}
}

func TestChineseStatusPreservesNativeIdentityAndPaths(t *testing.T) {
	state := statusState{}
	state.Model.Provider = "Workspace"
	state.Model.ID = "on"
	state.SessionName = "Session ID: on 中文"
	text := formatRuntimeStatus("zh", detailedStatusState{statusState: state}, "/Workspace/on", "session-id", "", 3, 0, true)
	for _, native := range []string{"/Workspace/on", "Workspace/on", "Session ID: on 中文", "session-id"} {
		if !strings.Contains(text, native) {
			t.Fatalf("localized status changed native data %q: %q", native, text)
		}
	}
	if !strings.Contains(text, "工作区: ") || !strings.Contains(text, "排队: 3") || strings.Contains(text, "%!s") {
		t.Fatalf("status labels or formatted arguments were not localized: %q", text)
	}
}

func TestChineseStatusLocalizesMissingValuesWithoutTranslatingNativeSentinels(t *testing.T) {
	missing := formatRuntimeStatus("zh", detailedStatusState{}, "/work", "", "", 0, -1, false)
	if strings.Contains(missing, "n/a") || !strings.Contains(missing, "运行状态: 不可用") {
		t.Fatalf("Bridge-owned missing values were not localized: %q", missing)
	}
	state := statusState{SessionName: "n/a", ConfiguredThinking: "n/a"}
	state.Model.Provider = "on"
	state.Model.ID = "off"
	text := formatRuntimeStatus("zh", detailedStatusState{statusState: state}, "/n/a", "n/a", "", 0, 0, true)
	for _, native := range []string{"/n/a", "on/off", "会话: n/a", "思考: n/a"} {
		if !strings.Contains(text, native) {
			t.Fatalf("native value %q was translated: %q", native, text)
		}
	}
}

func TestTypedStatusValuesRenderAtTheirSource(t *testing.T) {
	active, inactive := true, false
	for _, scenario := range []struct {
		language         i18n.Language
		yes, no, missing string
	}{
		{i18n.English, "yes", "no", "n/a"},
		{i18n.Chinese, "是", "否", "不可用"},
	} {
		for _, item := range []struct {
			value *bool
			want  string
		}{
			{&active, scenario.yes}, {&inactive, scenario.no}, {nil, scenario.missing},
		} {
			if got := statusBoolText(scenario.language, item.value, i18n.Msg.Yes, i18n.Msg.No); got != item.want {
				t.Fatalf("boolean in %s = %q, want %q", scenario.language, got, item.want)
			}
		}
		state := statusState{}
		for _, got := range []string{state.contextText(scenario.language), state.speedText(scenario.language), statusIdle(scenario.language, -time.Second)} {
			if got != scenario.missing {
				t.Fatalf("missing status in %s = %q, want %q", scenario.language, got, scenario.missing)
			}
		}
		if got := statusIdle(scenario.language, 90*time.Second); got != "2m0s" {
			t.Fatalf("valid idle duration in %s = %q", scenario.language, got)
		}
	}
}
