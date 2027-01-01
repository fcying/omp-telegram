package bridge

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

type modelSettings struct {
	Model              omp.Model            `json:"model"`
	ThinkingLevel      string               `json:"thinkingLevel"`
	ConfiguredThinking omp.ThinkingSelector `json:"configuredThinkingLevel"`
	ThinkingLevels     json.RawMessage      `json:"thinkingLevels"`
	IsStreaming        bool                 `json:"isStreaming"`
	IsCompacting       bool                 `json:"isCompacting"`
}

// get_state reports the resolved model, not the role that selected it.
type confirmedModelRole struct {
	name  string
	model omp.Model
}

// The saved choice only disambiguates aliases. Never send it to a resumed OMP.
func (w *worker) restoreModelRole() {
	saved, err := w.b.db.ModelRole(w.binding)
	if err != nil {
		w.b.storeLog.Warn("model role marker unavailable", "event", "binding_read_failed", "reason", "model_role", "error_kind", "persistence")
		return
	}
	w.selectedRole = confirmedModelRole{name: saved.Role, model: omp.Model{Provider: saved.Provider, ID: saved.ModelID}}
}

func (w *worker) saveModelRole(role confirmedModelRole) bool {
	w.selectedRole = role
	err := w.b.db.SetModelRole(w.binding, store.ModelRoleSelection{Role: role.name, Provider: role.model.Provider, ModelID: role.model.ID})
	if err != nil {
		w.b.storeLog.Warn("model role marker not saved", "event", "binding_write_failed", "reason", "model_role", "error_kind", "persistence")
		return false
	}
	return true
}

type modelOperationRequest struct {
	action             string
	user               int64
	messageID          int64
	role               string
	provider           string
	modelID            string
	requested          string
	current            omp.Model
	thinkingAdvertised bool
}

type modelSelectionResult struct {
	omp.Model
	ConfiguredThinking  string `json:"configuredThinking"`
	ThinkingUnavailable bool   `json:"thinkingUnavailable"`
}

type thinkingSelectionResult struct {
	ThinkingLevel       string `json:"thinkingLevel"`
	ConfiguredThinking  string `json:"configuredThinking"`
	ThinkingUnavailable bool   `json:"thinkingUnavailable"`
}

func modelSelectionWithThinking(ctx context.Context, client *omp.Client, model omp.Model, verified *omp.ThinkingSelector) (json.RawMessage, error) {
	queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// Role selection already verified the new model via get_state. A direct
	// set_model returns only the model; never reuse its pre-switch selector.
	if verified == nil {
		raw, err := client.Call(queryCtx, "get_state", nil)
		var state struct {
			omp.ThinkingSnapshot
			Model omp.Model `json:"model"`
		}
		if err != nil || json.Unmarshal(raw, &state) != nil || state.Model != model {
			return json.Marshal(modelSelectionResult{Model: model, ThinkingUnavailable: true})
		}
		selector := state.ThinkingSelector()
		verified = &selector
	}
	configured, err := client.ResolveThinking(queryCtx, *verified)
	// The mutation is already confirmed; this optional read cannot undo it.
	return json.Marshal(modelSelectionResult{Model: model, ConfiguredThinking: configured, ThinkingUnavailable: err != nil})
}

func (w *worker) beginModelState(request modelOperationRequest) bool {
	if w.controlInProgress() {
		w.finishMenuOrSay(request.messageID, w.tr(i18n.Msg.SessionOperationStillLoading))
		return false
	}
	if w.sessionControlBusy() || len(w.queue) != 0 {
		w.finishMenuOrSay(request.messageID, w.tr(i18n.Msg.WaitCurrentTaskQueueFinishBeforeChangingModelSettings))
		return false
	}
	client, err := w.ensureRuntime()
	if err != nil {
		text := w.errorText(err)
		w.finishMenuOrSay(request.messageID, text)
		return false
	}
	w.beginControlOperation(controlModel)
	w.modelMenuID = request.messageID
	w.startOperation("model_state", client, func(ctx context.Context) (json.RawMessage, error) {
		return client.Call(ctx, "get_state", nil)
	}, 0, "", request)
	return true
}

func (w *worker) interruptModelMenu() {
	messageID := w.modelMenuID
	w.modelMenuID = 0
	w.finishMenu(messageID, w.tr(i18n.Msg.SettingsChangeInterruptedResultCouldNotConfirmed))
}

func (w *worker) modelOperationFailure(action string) string {
	switch action {
	case "model_select", "model_switch":
		return w.tr(i18n.Msg.ModelSwitchCouldNotConfirmedUseStatusCheckActual)
	case "thinking_select", "thinking_picker":
		return w.tr(i18n.Msg.ThinkingLevelChangeCouldNotConfirmedOpenThinkingCheck)
	default:
		return w.tr(i18n.Msg.FailedReadModelSettings)
	}
}

func (w *worker) modelOperationFinished(result operationResult) {
	request, ok := result.meta.(modelOperationRequest)
	if !ok {
		w.endControlOperation()
		return
	}
	if result.err != nil || result.cancelled {
		w.endControlOperation()
		switch result.kind {
		case "model_set_role":
			// SetModelRole fails closed when any native selection step is unconfirmed.
			w.releaseRuntimeWithReason(true, "failure")
		case "model_verify_thinking":
			w.releaseRuntimeWithReason(true, "failure")
		case "model_set_model", "model_set_thinking":
			if uncertainOperationOutcome(result.err, result.cancelled) {
				w.releaseRuntimeWithReason(true, "failure")
			}
		}
		w.finishMenuOrSay(request.messageID, w.modelOperationFailure(request.action))
		return
	}
	client, connected := w.runtimeClient()
	if !connected || client.ID() != result.clientID {
		w.endControlOperation()
		w.finishMenu(request.messageID, w.modelOperationFailure(request.action))
		return
	}
	switch result.kind {
	case "model_state":
		var state modelSettings
		if json.Unmarshal(result.data, &state) != nil {
			w.endControlOperation()
			w.finishMenuOrSay(request.messageID, w.modelOperationFailure(request.action))
			return
		}
		if w.selectedRole.name != "" && state.Model.Provider != "" && state.Model.ID != "" && w.selectedRole.model != state.Model {
			w.saveModelRole(confirmedModelRole{})
		}
		if state.IsStreaming || state.IsCompacting {
			w.endControlOperation()
			w.finishMenuOrSay(request.messageID, w.tr(i18n.Msg.WaitCurrentTaskFinishBeforeChangingModelSettings))
			return
		}
		switch request.action {
		case "model_picker":
			request.current = state.Model
			w.startModelRoles(client, request)
		case "model_select":
			w.startOperation("model_set_role", client, func(ctx context.Context) (json.RawMessage, error) {
				model, thinking, err := client.SetModelRole(ctx, request.role)
				if err != nil {
					return nil, err
				}
				return modelSelectionWithThinking(ctx, client, model, &thinking)
			}, 0, "", request)
		case "model_switch":
			w.startOperation("model_set_model", client, func(ctx context.Context) (json.RawMessage, error) {
				raw, err := client.Call(ctx, "set_model", map[string]any{"provider": request.provider, "modelId": request.modelID})
				if err != nil {
					return nil, err
				}
				var model omp.Model
				if err := json.Unmarshal(raw, &model); err != nil {
					return nil, err
				}
				return modelSelectionWithThinking(ctx, client, model, nil)
			}, 0, "", request)
		case "thinking_picker":
			w.showThinkingPickerReady(request.user, state)
		case "thinking_select":
			// A menu can outlive a model switch or a change to the effort ceiling.
			// Never downgrade an advertised menu to the legacy fallback on click.
			levels := state.thinkingOptions()
			if state.Model != request.current || (request.thinkingAdvertised && state.ThinkingLevels == nil) ||
				!slices.Contains(levels, request.requested) {
				w.endControlOperation()
				w.finishMenuOrSay(request.messageID, w.tr(i18n.Msg.ThinkingSelectionUnavailableOpenThinkingChooseAgain))
				return
			}
			w.startOperation("model_set_thinking", client, func(ctx context.Context) (json.RawMessage, error) {
				return client.Call(ctx, "set_thinking_level", map[string]any{"level": request.requested})
			}, 0, "", request)
		}
	case "model_roles":
		var roles []omp.ModelRole
		if json.Unmarshal(result.data, &roles) != nil {
			w.endControlOperation()
			w.finishMenuOrSay(request.messageID, w.tr(i18n.Msg.CannotReadOMPSCycleRolesConfigurationUseModel))
			return
		}
		w.showModelPickerReady(request.user, request.current, roles)
	case "model_set_role", "model_set_model":
		var model modelSelectionResult
		if json.Unmarshal(result.data, &model) != nil || model.Provider == "" || model.ID == "" {
			w.endControlOperation()
			if result.kind == "model_set_model" {
				w.releaseRuntimeWithReason(true, "failure")
			}
			w.finishMenuOrSay(request.messageID, w.modelOperationFailure(request.action))
			return
		}
		w.endControlOperation()
		w.touchBinding()
		var selected confirmedModelRole
		if result.kind == "model_set_role" {
			selected = confirmedModelRole{name: request.role, model: model.Model}
		}
		saved := w.saveModelRole(selected)
		w.configuredThinking = model.ConfiguredThinking
		text := w.tr(i18n.Msg.ModelSwitched, menuText(model.Provider+"/"+model.ID, 256))
		stopping := client.Stopping()
		if model.ThinkingUnavailable {
			w.configuredThinking = ""
			if stopping {
				text += w.tr(i18n.Msg.ModelSwitchedThinkingUnavailableRuntimeClosed)
			} else {
				text += w.tr(i18n.Msg.ModelSwitchedThinkingUnavailable)
			}
		}
		if stopping {
			// Retire before the actor can dispatch another call to this client.
			w.releaseRuntimeWithReason(true, "failure")
		}
		if result.kind == "model_set_role" {
			text += w.tr(i18n.Msg.Role, menuText(request.role, 120))
		}
		if !saved {
			text += "\n" + w.tr(i18n.Msg.ModelRoleNotSaved)
		}
		w.finishMenuOrSay(request.messageID, text)
	case "model_set_thinking":
		w.startOperation("model_verify_thinking", client, func(ctx context.Context) (json.RawMessage, error) {
			raw, err := client.Call(ctx, "get_state", nil)
			if err != nil {
				return nil, err
			}
			var state struct {
				omp.ThinkingSnapshot
				ThinkingLevel string `json:"thinkingLevel"`
			}
			if err := json.Unmarshal(raw, &state); err != nil {
				return nil, err
			}
			queryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			configured, err := client.ResolveThinking(queryCtx, state.ThinkingSelector())
			return json.Marshal(thinkingSelectionResult{
				ThinkingLevel: state.ThinkingLevel, ConfiguredThinking: configured, ThinkingUnavailable: err != nil,
			})
		}, 0, "", request)
	case "model_verify_thinking":
		var state thinkingSelectionResult
		if json.Unmarshal(result.data, &state) != nil || !state.validResult() {
			w.endControlOperation()
			w.releaseRuntimeWithReason(true, "failure")
			w.finishMenuOrSay(request.messageID, w.tr(i18n.Msg.OMPDidNotReportResultingThinkingLevelChangeCould))
			return
		}
		w.endControlOperation()
		w.touchBinding()
		w.configuredThinking = state.ConfiguredThinking
		text := w.tr(i18n.Msg.ThinkingLevel, state.ThinkingLevel)
		if state.ConfiguredThinking == "auto" {
			text = w.tr(i18n.Msg.ThinkingConfiguredEffective, state.ConfiguredThinking, w.effectiveThinkingText(state.ThinkingLevel))
		} else if state.ThinkingLevel != request.requested && (request.requested != "auto" || state.ConfiguredThinking != "") {
			text = w.tr(i18n.Msg.ThinkingLevelOMPAdjustedRequestedLevel, state.ThinkingLevel, request.requested)
		}
		stopping := client.Stopping()
		if state.ThinkingUnavailable {
			w.configuredThinking = ""
			if stopping {
				text += w.tr(i18n.Msg.ThinkingChangedQueryUnavailableRuntimeClosed)
			} else {
				text += w.tr(i18n.Msg.ThinkingChangedQueryUnavailable)
			}
		}
		if stopping {
			// Retire before the actor can dispatch another call to this client.
			w.releaseRuntimeWithReason(true, "failure")
		}
		w.finishMenuOrSay(request.messageID, text)
	default:
		w.endControlOperation()
		w.finishMenu(request.messageID, w.modelOperationFailure(request.action))
	}
}

func (w *worker) startModelRoles(client *omp.Client, request modelOperationRequest) {
	workspace := w.binding.Workspace
	args := cloneArgv(w.launchArgs)
	binary := w.b.cfg.OMP
	environment := w.b.cfg.OMPEnvironment
	w.startOperation("model_roles", client, func(ctx context.Context) (json.RawMessage, error) {
		roles, err := omp.CycleRoles(ctx, omp.Config{Binary: binary, CWD: workspace, Args: args, Environment: environment})
		if err != nil {
			return nil, err
		}
		return json.Marshal(roles)
	}, 0, "", request)
}

func (w *worker) showModelPicker(user int64) {
	w.beginModelState(modelOperationRequest{action: "model_picker", user: user})
}

func currentModelRoleIndex(current omp.Model, models []omp.ModelRole, selected confirmedModelRole) int {
	if current.Provider == "" || current.ID == "" {
		return -1
	}
	identity := current.Provider + "/" + current.ID
	match, directMatches := -1, 0
	for i, role := range models {
		selector, _, _ := strings.Cut(role.Selector, ":")
		// Local configuration can change without switching the running model.
		matches := selector == identity || role.AliasTarget == identity
		if role.Role == selected.name && selected.model == current && matches {
			return i
		}
		if selector == identity {
			match = i
			directMatches++
		}
	}
	if directMatches != 1 {
		return -1
	}
	return match
}

func (w *worker) showModelPickerReady(user int64, current omp.Model, models []omp.ModelRole) {
	if len(models) == 0 {
		w.endControlOperation()
		w.say(w.tr(i18n.Msg.NoCycleRolesConfiguredOMPUseModelProviderModel))
		return
	}
	// Telegram allows at most 100 inline buttons, including Cancel.
	if len(models) > 99 {
		w.endControlOperation()
		w.say(w.tr(i18n.Msg.TooManyCycleRolesTelegramMenuUseModelProvider))
		return
	}
	entries := make([]askOption, len(models))
	currentRole := currentModelRoleIndex(current, models, w.selectedRole)
	for i, model := range models {
		label := model.Role
		if model.Selector != "" {
			label += " - " + model.Selector
		}
		if i == currentRole {
			label = "* " + label
		}
		entries[i].Label = label
	}
	request := confirmation{action: "model", method: "select", user: user, models: models, uiPages: selectionPages(entries), uiQuestion: askQuestion{Options: entries}}
	identity := w.tr(i18n.Msg.NoneSelected)
	if current.Provider != "" && current.ID != "" {
		identity = menuText(current.Provider+"/"+current.ID, 256)
	}
	w.endControlOperation()
	request.uiQuestion.Question = w.tr(i18n.Msg.ChooseOMPCycleRoleCurrentModel, identity)
	w.showModelPage(request, 0)
}

func (w *worker) showModelPage(c confirmation, page int) {
	if page < 0 || page >= len(c.uiPages) {
		return
	}
	c.page = page
	current := c.uiPages[page]
	c.options = nil
	var buttons []string
	for index := current.start; index < current.end; index++ {
		c.options = append(c.options, c.uiQuestion.Options[index].Label)
		buttons = append(buttons, strconv.Itoa(index+1))
	}
	if page > 0 {
		c.options = append(c.options, "Previous")
		buttons = append(buttons, w.tr(i18n.Msg.Previous))
	}
	if page+1 < len(c.uiPages) {
		c.options = append(c.options, "Next")
		buttons = append(buttons, w.tr(i18n.Msg.Next))
	}
	buttons = append(buttons, w.tr(i18n.Msg.Cancel))
	title := c.uiQuestion.Question
	if len(c.uiPages) > 1 {
		title += w.tr(i18n.Msg.Page, page+1, len(c.uiPages))
	}
	title += current.literalLine()
	w.confirm(c, title, buttons)
}

func (w *worker) selectModel(c confirmation, index int) {
	if index == len(c.options) {
		w.finishConfirmation(c, index)
		return
	}
	if index < 0 || index >= len(c.options) {
		return
	}
	current := c.uiPages[c.page]
	if index >= current.end-current.start {
		page := c.page
		switch c.options[index] {
		case "Previous":
			page--
		case "Next":
			page++
		default:
			return
		}
		w.finishMenu(c.messageID, w.tr(i18n.Msg.PageChanged))
		w.showModelPage(c, page)
		return
	}
	w.finishConfirmation(c, index)
	w.beginModelState(modelOperationRequest{action: "model_select", messageID: c.messageID, role: c.models[current.start+index].Role})
}

func (w *worker) switchModel(provider, id string) {
	w.beginModelState(modelOperationRequest{action: "model_switch", provider: provider, modelID: id})
}

// Older runtimes did not advertise model-specific selectors.
var thinkingLevels = [...]string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

func validEffectiveThinking(level string) bool {
	return level != "auto" && omp.ValidThinkingSelector(level)
}

// Unlike get_state, the event omits configured when it equals thinkingLevel.
func configuredThinkingEvent(e rpcEvent) string {
	if e.Configured != nil {
		if omp.ValidThinkingSelector(*e.Configured) {
			return *e.Configured
		}
	} else if validEffectiveThinking(e.ThinkingLevel) {
		return e.ThinkingLevel
	}
	return ""
}

func (s thinkingSelectionResult) validResult() bool {
	// A sparse effort ladder can leave auto without a provisional level.
	return validEffectiveThinking(s.ThinkingLevel) || (s.ThinkingLevel == "" && s.ConfiguredThinking == "auto")
}

func (w *worker) effectiveThinkingText(level string) string {
	if level == "" {
		return w.tr(i18n.Msg.Unavailable)
	}
	return level
}

func (s modelSettings) thinkingOptions() []string {
	if s.ConfiguredThinking.Invalid() {
		return nil
	}
	if s.ThinkingLevels == nil {
		if !validEffectiveThinking(s.ThinkingLevel) {
			return nil
		}
		return thinkingLevels[:]
	}
	// Only a missing field means legacy. An explicit [] means no dial, and
	// malformed lists (including null) must not enable unsupported selectors.
	var levels []string
	if json.Unmarshal(s.ThinkingLevels, &levels) != nil || !omp.ValidThinkingSelectors(levels) {
		return nil
	}
	if s.ThinkingLevel != "" && !validEffectiveThinking(s.ThinkingLevel) {
		return nil
	}
	return levels
}

func (w *worker) thinkingLevelLabel(level string) string {
	switch level {
	case "auto":
		return w.tr(i18n.Msg.ThinkingAuto)
	case "persistent":
		return w.tr(i18n.Msg.ThinkingPersistent)
	case "off":
		return w.tr(i18n.Msg.Off)
	case "minimal":
		return w.tr(i18n.Msg.Minimal)
	case "low":
		return w.tr(i18n.Msg.Low)
	case "medium":
		return w.tr(i18n.Msg.Medium)
	case "high":
		return w.tr(i18n.Msg.High)
	case "xhigh":
		return w.tr(i18n.Msg.Xhigh)
	case "max":
		return w.tr(i18n.Msg.Max)
	default:
		return level
	}
}

func (w *worker) showThinkingPicker(user int64) {
	w.beginModelState(modelOperationRequest{action: "thinking_picker", user: user})
}

func (w *worker) showThinkingPickerReady(user int64, state modelSettings) {
	w.endControlOperation()
	levels := state.thinkingOptions()
	if levels == nil {
		if state.ThinkingLevels == nil && state.ThinkingLevel == "" {
			w.say(w.tr(i18n.Msg.OMPDidNotReportThinkingLevelSession))
		} else {
			w.say(w.tr(i18n.Msg.FailedReadModelSettings))
		}
		return
	}
	if len(levels) == 0 {
		w.configuredThinking = ""
		w.say(w.tr(i18n.Msg.NoThinkingLevels))
		return
	}
	// The title shows the effective level. Only star a configured choice,
	// never the provisional level selected by auto.
	w.configuredThinking = state.ConfiguredThinking.Or(w.configuredThinking)
	current := w.configuredThinking
	labels := make([]string, 0, len(levels)+1)
	for _, level := range levels {
		label := w.thinkingLevelLabel(level)
		if level == current {
			label = "* " + label
		}
		labels = append(labels, label)
	}
	labels = append(labels, w.tr(i18n.Msg.Cancel))
	w.confirm(confirmation{
		action: "thinking", method: "select", user: user, options: levels,
		thinkingModel: state.Model, thinkingAdvertised: state.ThinkingLevels != nil,
	}, w.tr(i18n.Msg.ChooseThinkingLevelCurrentEffectiveLevelOMPMayAdjust, w.effectiveThinkingText(state.ThinkingLevel)), labels)
}

func (w *worker) selectThinking(c confirmation, index int) {
	if index < 0 || index >= len(c.options) || !omp.ValidThinkingSelector(c.options[index]) {
		w.finishMenu(c.messageID, w.tr(i18n.Msg.ThinkingSelectionUnavailableOpenThinkingChooseAgain))
		return
	}
	w.beginModelState(modelOperationRequest{
		action: "thinking_select", messageID: c.messageID, requested: c.options[index],
		current: c.thinkingModel, thinkingAdvertised: c.thinkingAdvertised,
	})
}
