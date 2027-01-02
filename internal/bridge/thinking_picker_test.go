package bridge

import (
	"encoding/json"
	"strings"
	"testing"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/telegram"
)

func assertThinkingLevel(t *testing.T, w *worker, want string) {
	t.Helper()
	raw, err := w.call("get_state", nil)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Level string `json:"thinkingLevel"`
		Runs  int    `json:"fixtureRootPrompts"`
	}
	if err := json.Unmarshal(raw, &state); err != nil || state.Level != want || state.Runs != 0 {
		t.Fatalf("thinking state = %+v, want level %q and no model run, err=%v", state, want, err)
	}
}

func TestThinkingPickerAdvertisedSelectorsAndAuto(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_THINKING_LEVELS", `["auto","medium","high","persistent"]`)
	// A current runtime reports its configured selector directly. Even the
	// first /effort query would fail, despite the verified get_state response.
	t.Setenv("OMP_TELEGRAM_FIXTURE_EFFORT_AFTER", "1")
	t.Setenv("OMP_TELEGRAM_FIXTURE_EFFORT_MODE", "reject")
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	command("/thinking")
	buttons := pickerButtons(t, f)
	want := []string{"auto", "* medium", "high", "persistent", w.tr(i18n.Msg.Cancel)}
	if len(buttons) != len(want) {
		t.Fatalf("model-specific options = %v, want %v", buttons, want)
	}
	for i, label := range want {
		if buttons[i]["text"] != label {
			t.Fatalf("button %d = %v, want %q", i, buttons[i], label)
		}
	}
	messageID := f.messageCount()
	clickKeyboard(w, 7, buttons[0]["callback_data"].(string))
	if got := settingsMenuResult(t, f, messageID); got != i18n.Text(i18n.English, i18n.Msg.ThinkingConfiguredEffective, "auto", "medium") {
		t.Fatalf("auto was adjusted or reported as a fixed level: %q", got)
	}
	assertThinkingLevel(t, w, "medium")
	command("/status")
	configured := statusFields(nativeOutputs(t, w))["Thinking"]
	if configured != "auto" {
		t.Fatalf("status reported Thinking %q, want the configured selector auto", configured)
	}
	w.b.setLanguage(i18n.Chinese)
	command("/thinking")
	title, _ := pickerView(t, f)
	buttons = pickerButtons(t, f)
	if !strings.Contains(title, "medium") || len(buttons) != len(want) ||
		buttons[0]["text"] != "* "+i18n.Text(i18n.Chinese, i18n.Msg.ThinkingAuto) ||
		buttons[1]["text"] != i18n.Text(i18n.Chinese, i18n.Msg.Medium) ||
		buttons[3]["text"] != i18n.Text(i18n.Chinese, i18n.Msg.ThinkingPersistent) {
		t.Fatalf("localized menu mixed up configured and effective thinking: %q, %v", title, buttons)
	}
	messageID = f.messageCount()
	clickKeyboard(w, 7, buttons[3]["callback_data"].(string))
	assertThinkingLevel(t, w, "persistent")
	if got := settingsMenuResult(t, f, messageID); got != i18n.Text(i18n.Chinese, i18n.Msg.ThinkingLevel, "persistent") {
		t.Fatalf("translated selection did not use the native selector: %q", got)
	}
}

func TestThinkingPickerRejectsInvalidAdvertisements(t *testing.T) {
	for _, levels := range []string{`[]`, `null`, `"low"`, `["low",null]`, `["low","low"]`, `["auto","inherit"]`, `["low","PRIVATE_SELECTOR"]`} {
		t.Run(levels, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_THINKING_LEVELS", levels)
			w, _, command := setupWorkspaceWorker(t)
			command("/new " + t.TempDir())
			w.configuredThinking = "auto"
			command("/thinking")
			text := nativeOutputs(t, w)
			want := i18n.Msg.FailedReadModelSettings
			if levels == "[]" {
				want = i18n.Msg.NoThinkingLevels
				if w.configuredThinking != "" {
					t.Fatal("non-adjustable picker retained a stale selector")
				}
			}
			if len(w.confirms) != 0 || !strings.Contains(text, w.tr(want)) || strings.Contains(text, "PRIVATE_SELECTOR") {
				t.Fatalf("unsupported options enabled a menu or leaked native data: %q", text)
			}
		})
	}
}

func TestThinkingPickerRejectsStaleSelectors(t *testing.T) {
	for _, scenario := range []string{"model", "withdrawn", "missing", "invalid", "empty"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_THINKING_LEVELS", `["off","auto","medium"]`)
			_, trace := fixtureRPCControlFiles(t, "")
			w, f, command := setupWorkspaceWorker(t)
			command("/new " + t.TempDir())
			command("/thinking")
			messageID := f.messageCount()
			button := pickerButtons(t, f)[0]
			if button["text"] != "off" {
				t.Fatalf("advertised off was not offered: %v", button)
			}
			if scenario == "model" {
				command("/model fixture/other")
			}
			w.callback(&telegram.CallbackQuery{ID: "stale-effort", From: telegram.User{ID: 7}, Data: button["callback_data"].(string)})
			result := waitOperation(t, w)
			var state map[string]json.RawMessage
			requireStoreOK(t, json.Unmarshal(result.data, &state))
			switch scenario {
			case "withdrawn":
				state["thinkingLevels"] = json.RawMessage(`["auto","medium"]`)
			case "missing":
				delete(state, "thinkingLevels")
			case "invalid":
				state["thinkingLevels"] = json.RawMessage(`["off","off"]`)
			case "empty":
				state["thinkingLevels"] = json.RawMessage(`[]`)
				state["configuredThinkingLevel"] = json.RawMessage(`"off"`)
			}
			var err error
			result.data, err = json.Marshal(state)
			requireStoreOK(t, err)
			w.operationReturned(result)
			drainControlOperations(t, w)
			if got := settingsMenuResult(t, f, messageID); got != w.tr(i18n.Msg.ThinkingSelectionUnavailableOpenThinkingChooseAgain) || researchTraceCount(trace, "set_thinking_level", "") != 0 {
				t.Fatalf("stale choice allowed a mutation or did not explain recovery: %q", got)
			}
			assertThinkingLevel(t, w, "medium")
		})
	}
}

func TestThinkingPickerWithoutProvisionalLevel(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	w.showThinkingPicker(7)
	result := waitOperation(t, w)
	result.data = json.RawMessage(`{"configuredThinkingLevel":"auto","thinkingLevels":["auto","max"]}`)
	w.operationReturned(result)
	text, _ := pickerView(t, f)
	buttons := pickerButtons(t, f)
	if !strings.Contains(text, "Current effective level: n/a") || len(buttons) != 3 || buttons[0]["text"] != "* auto" || buttons[1]["text"] != "max" {
		t.Fatalf("missing provisional effort hid or invented a selector: %q, %v", text, buttons)
	}
}

func TestThinkingPickerOwnerAdjustmentAndReplay(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	before := w.binding
	command("/thinking")
	buttons := resumeButtons(t, f)
	if buttons[3]["text"] != "* medium" {
		t.Fatalf("current thinking level button = %+v", buttons[3])
	}
	assertThinkingLevel(t, w, "medium")
	messageID := f.messageCount()
	data := buttons[6]["callback_data"].(string)
	clickKeyboard(w, 8, data)
	if len(w.confirms) != 1 {
		t.Fatal("unauthorized selection consumed the thinking menu")
	}
	assertThinkingLevel(t, w, "medium")
	f.failKeyboardClear = true
	clickKeyboard(w, 7, data)
	completed := settingsMenuResult(t, f, messageID)
	if !strings.Contains(completed, "Thinking level: high") || !strings.Contains(completed, "adjusted the requested max") {
		t.Fatalf("thinking menu reported the requested rather than verified level: %q", completed)
	}
	assertThinkingLevel(t, w, "high")
	if !sameBindingIdentity(w.binding, before) {
		t.Fatal("thinking change replaced the session")
	}
	if _, err := w.call("set_thinking_level", map[string]any{"level": "low"}); err != nil {
		t.Fatal(err)
	}
	clickKeyboard(w, 7, data)
	assertThinkingLevel(t, w, "low")
	if got := settingsMenuResult(t, f, messageID); got != completed {
		t.Fatal("replayed thinking callback changed the completed menu")
	}
}

func TestThinkingPickerRejectsUnavailableActions(t *testing.T) {
	for _, scenario := range []string{"cancel", "busy", "compacting", "queue", "generation", "rpc-failure"} {
		t.Run(scenario, func(t *testing.T) {
			w, f, command := setupWorkspaceWorker(t)
			command("/new " + t.TempDir())
			if scenario == "rpc-failure" {
				command("/model fixture/reject-thinking")
			}
			client := w.client
			command("/thinking")
			buttons := resumeButtons(t, f)
			messageID := f.messageCount()
			index := 2
			switch scenario {
			case "cancel":
				index = len(buttons) - 1
			case "busy":
				w.busy = true
			case "compacting":
				w.compacting = true
			case "queue":
				w.b.cfg.QueueCapacity = 1
				command("deferred")
			case "generation":
				w.binding.Generation++
			}
			clickKeyboard(w, 7, buttons[index]["callback_data"].(string))
			assertThinkingLevel(t, w, "medium")
			if scenario == "generation" {
				if len(w.confirms) != 0 {
					t.Fatal("expired thinking menu remained actionable")
				}
				return
			}
			completed := settingsMenuResult(t, f, messageID)
			if scenario == "cancel" {
				if !strings.Contains(completed, "thinking level") {
					t.Fatalf("cancelled thinking menu lost its operation context: %q", completed)
				}
			} else if strings.Contains(completed, "Thinking level:") {
				t.Fatalf("rejected thinking selection appeared successful: %q", completed)
			}
			if scenario == "rpc-failure" {
				if w.client != client || completed != w.tr(i18n.Msg.ThinkingLevelChangeCouldNotConfirmedOpenThinkingCheck) {
					t.Fatalf("expected a rejected mutation on a reusable client: %q", completed)
				}
				command("/close")
				if got := settingsMenuResult(t, f, messageID); got != completed {
					t.Fatal("closing after a native thinking rejection rewrote its failure")
				}
				assertSettingsMenuNeverInterrupted(t, f, messageID)
			}
		})
	}
}

func TestThinkingMenuStaysPendingUntilVerified(t *testing.T) {
	w, f, command := setupWorkspaceWorker(t)
	command("/new " + t.TempDir())
	command("/thinking")
	messageID := f.messageCount()
	data := resumeButtons(t, f)[6]["callback_data"].(string)
	w.callback(&telegram.CallbackQuery{ID: "verify-thinking-menu", From: telegram.User{ID: 7}, Data: data})
	for _, kind := range []string{"model_state", "model_set_thinking", "model_verify_thinking"} {
		pending, rows := pickerView(t, f)
		if !strings.Contains(pending, "Applying") || strings.Contains(pending, "Thinking level:") || len(rows) != 0 {
			t.Fatalf("thinking menu showed success before %s verified the result: %q", kind, pending)
		}
		result := waitOperation(t, w)
		if result.kind != kind {
			t.Fatalf("thinking operation = %q, want %q", result.kind, kind)
		}
		w.operationReturned(result)
	}
	completed := settingsMenuResult(t, f, messageID)
	if !strings.Contains(completed, "Thinking level: high") || !strings.Contains(completed, "adjusted the requested max") {
		t.Fatalf("verified thinking menu = %q", completed)
	}
	assertThinkingLevel(t, w, "high")
	command("/close")
	if got := settingsMenuResult(t, f, messageID); got != completed {
		t.Fatal("closing after verified thinking success rewrote its result")
	}
	assertSettingsMenuNeverInterrupted(t, f, messageID)
}

func TestConsumedThinkingMenuInterruptedAtUncertainEdges(t *testing.T) {
	for _, scenario := range []struct {
		name, heldKind, actualLevel string
		replace                     bool
	}{
		{name: "close before mutation", heldKind: "model_state", actualLevel: "medium"},
		{name: "replace before verification receipt", heldKind: "model_verify_thinking", actualLevel: "high", replace: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			w, f, command := setupWorkspaceWorker(t)
			command("/new " + t.TempDir())
			before, client := w.binding, w.client
			command("/thinking")
			messageID := f.messageCount()
			data := resumeButtons(t, f)[6]["callback_data"].(string)
			var replacement string
			if scenario.replace {
				command("/new " + t.TempDir())
				replacement = resumeButtons(t, f)[0]["callback_data"].(string)
			}
			w.callback(&telegram.CallbackQuery{ID: "interrupt-thinking", From: telegram.User{ID: 7}, Data: data})
			var stale operationResult
			for _, kind := range []string{"model_state", "model_set_thinking", "model_verify_thinking"} {
				result := waitOperation(t, w)
				if result.kind != kind || result.err != nil || result.cancelled {
					t.Fatalf("thinking operation at %s did not succeed: %+v", kind, result)
				}
				if kind == scenario.heldKind {
					stale = result
					break
				}
				w.operationReturned(result)
			}
			assertThinkingLevel(t, w, scenario.actualLevel)
			pending, rows := pickerView(t, f)
			if !strings.Contains(pending, "Applying") || strings.Contains(pending, "Thinking level:") || len(rows) != 0 || !w.controlInProgress() {
				t.Fatalf("thinking menu was not awaiting %s: %q", scenario.heldKind, pending)
			}
			if scenario.replace {
				w.callback(&telegram.CallbackQuery{ID: "replace-thinking-runtime", From: telegram.User{ID: 7}, Data: replacement})
				if w.client == nil || w.client == client || w.binding.Generation <= before.Generation || !w.binding.Running || len(w.b.slots) != 1 {
					t.Fatal("replacement did not install a new native session")
				}
				assertThinkingLevel(t, w, "medium")
			} else {
				command("/close")
				if w.client != nil || w.binding.Running || len(w.b.slots) != 0 {
					t.Fatal("close retained the thinking runtime or capacity")
				}
			}
			if w.controlInProgress() || len(w.confirms) != 0 {
				t.Fatal("thinking interruption retained control or actionable menus")
			}
			interrupted := settingsMenuResult(t, f, messageID)
			if !strings.Contains(strings.ToLower(interrupted), "interrupted") || !strings.Contains(interrupted, "could not be confirmed") || strings.Contains(interrupted, "Thinking level:") {
				t.Fatalf("uncertain thinking change appeared successful: %q", interrupted)
			}
			w.operationReturned(stale)
			clickKeyboard(w, 7, data)
			if got := settingsMenuResult(t, f, messageID); got != interrupted {
				t.Fatal("stale thinking result or callback replay rewrote the interruption")
			}
			if !scenario.replace {
				if w.client != nil || w.binding.Running || w.controlInProgress() {
					t.Fatal("pre-mutation result or replay revived the closed runtime")
				}
				return
			}
			command("/thinking")
			current, currentClient := w.binding, w.client
			text, keyboard := pickerView(t, f)
			button := resumeButtons(t, f)[0]["callback_data"].(string)
			w.operationReturned(stale)
			clickKeyboard(w, 7, data)
			after, afterKeyboard := pickerView(t, f)
			if after != text || len(afterKeyboard) != len(keyboard) || resumeButtons(t, f)[0]["callback_data"].(string) != button || len(w.confirms) != 1 || w.client != currentClient || !sameBindingIdentity(w.binding, current) {
				t.Fatal("old thinking verification changed the current session or menu")
			}
			assertThinkingLevel(t, w, "medium")
			if got := settingsMenuResult(t, f, messageID); got != interrupted {
				t.Fatal("late verification rewrote the original interruption after a new menu opened")
			}
		})
	}
}
