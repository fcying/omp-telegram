package bridge

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
)

// Decode only fields that are safe to display, never raw model configuration.
type statusState struct {
	omp.ThinkingSnapshot
	ConfiguredThinking string `json:"-"` // Actor fallback for legacy snapshots only.

	Model           omp.Model     `json:"model"`
	SessionID       string        `json:"sessionId"`
	SessionName     string        `json:"sessionName"`
	Loop            *loopSnapshot `json:"loop"`
	FastModeEnabled *bool         `json:"fastModeEnabled"`
	FastModeActive  *bool         `json:"fastModeActive"`
	IsStreaming     *bool         `json:"isStreaming"`
	IsCompacting    *bool         `json:"isCompacting"`
	TokensPerSecond *float64      `json:"tokensPerSecond"`
	ContextUsage    *struct {
		Tokens        *int64   `json:"tokens"`
		ContextWindow *int64   `json:"contextWindow"`
		Percent       *float64 `json:"percent"`
	} `json:"contextUsage"`
}

// Only /status reads these fields. Recurring bar probes don't need to walk
// the advisor roster or task lists, and neither view needs their text.
type detailedStatusState struct {
	statusState
	Goal                   statusGoal `json:"goal"`
	research               string
	paused                 string
	PlanModeEnabled        omp.OptionalBool   `json:"planModeEnabled"`
	FastModeSupported      omp.OptionalBool   `json:"fastModeSupported"`
	ExtendedContextEnabled omp.OptionalBool   `json:"extendedContextEnabled"`
	AdvisorEnabled         omp.OptionalBool   `json:"advisorEnabled"`
	ComputerActive         omp.OptionalBool   `json:"computerActive"`
	Advisors               statusAdvisorCount `json:"advisors"`
	TodoPhases             statusTodoCounts   `json:"todoPhases"`
	CompactionBoundaries   statusCompaction   `json:"compactionBoundaries"`
	ModelPresets           statusModelPreset  `json:"modelPresets"`
}

// Optional metadata must not invalidate unrelated status fields on older or newer runtimes.
type statusModelPreset struct {
	active string
}

func (p *statusModelPreset) UnmarshalJSON(raw []byte) error {
	var preset struct {
		Active string `json:"active"`
	}
	p.active = ""
	err := json.Unmarshal(raw, &preset)
	if err == nil {
		p.active = menuText(preset.Active, 128)
	}
	return nil
}

type statusCompaction struct {
	Threshold float64  `json:"thresholdPercent"`
	Prepare   *float64 `json:"speculationPercent"`
}

func (c *statusCompaction) UnmarshalJSON(raw []byte) error {
	type bounds statusCompaction
	var next bounds
	err := json.Unmarshal(raw, &next)
	if err != nil || next.Threshold <= 0 || next.Threshold > 100 {
		*c = statusCompaction{}
		return nil
	}
	if next.Prepare != nil && (*next.Prepare < 0 || *next.Prepare > next.Threshold) {
		next.Prepare = nil
	}
	*c = statusCompaction(next)
	return nil
}

// Only explicit null means no goal. Ignore the objective and keep malformed
// accounting independent of the state and the rest of /status.
type statusGoal struct {
	label *i18n.Message
	usage string
}

func (g *statusGoal) UnmarshalJSON(raw []byte) error {
	*g = statusGoal{}
	var mode *goalMode[struct {
		Status      string          `json:"status"`
		TokensUsed  json.RawMessage `json:"tokensUsed"`
		TokenBudget json.RawMessage `json:"tokenBudget"`
	}]
	err := json.Unmarshal(raw, &mode)
	if err != nil {
		return nil
	}
	if mode == nil {
		g.label = &i18n.Msg.Off
		return nil
	}
	if mode.Goal == nil {
		return nil
	}
	switch mode.Goal.Status {
	case "active":
		g.label = &i18n.Msg.StatusGoalActive
	case "paused":
		g.label = &i18n.Pause.Paused
	case "budget-limited":
		g.label = &i18n.Msg.StatusGoalLimited
	case "complete":
		g.label = &i18n.Msg.StatusGoalComplete
	case "dropped":
		g.label = &i18n.Msg.StatusGoalDropped
	default:
		return nil
	}
	used, ok := goalCounter(mode.Goal.TokensUsed)
	if ok {
		g.usage = statusTokens(used)
		budget, valid := goalCounter(mode.Goal.TokenBudget)
		if valid && budget > 0 {
			g.usage += " / " + statusTokens(budget)
		}
	}
	return nil
}

type statusAdvisorCount struct {
	count, reviewing      int
	known, reviewingKnown bool
}

func (c *statusAdvisorCount) UnmarshalJSON(raw []byte) error {
	*c = statusAdvisorCount{}
	var roster []*struct {
		Reviewing omp.OptionalBool `json:"reviewing"`
	}
	if json.Unmarshal(raw, &roster) != nil || roster == nil {
		return nil
	}
	next := statusAdvisorCount{count: len(roster), known: true, reviewingKnown: true}
	for _, advisor := range roster {
		if advisor == nil {
			return nil
		}
		// A running advisor can be idle. Only explicit flags establish the total.
		if reviewing := advisor.Reviewing.Value; reviewing == nil {
			next.reviewingKnown = false
		} else if *reviewing {
			next.reviewing++
		}
	}
	*c = next
	return nil
}

type statusTodoCounts struct {
	closed, total int
	known         bool
}

func (c *statusTodoCounts) UnmarshalJSON(raw []byte) error {
	*c = statusTodoCounts{}
	var phases []struct {
		Tasks []struct {
			Status string `json:"status"`
		} `json:"tasks"`
	}
	err := json.Unmarshal(raw, &phases)
	if err != nil || phases == nil {
		return nil
	}
	next := statusTodoCounts{known: true}
	for _, phase := range phases {
		if phase.Tasks == nil {
			return nil
		}
		next.total += len(phase.Tasks)
		for _, task := range phase.Tasks {
			switch task.Status {
			case "completed", "abandoned": // OMP's isClosedTodo
				next.closed++
			case "pending", "in_progress":
			default:
				return nil // Don't report partial counts for an unknown schema.
			}
		}
	}
	*c = next
	return nil
}

type statusView uint8

const (
	statusOverview statusView = iota
	statusContext
)

type statusModeResult struct {
	view         statusView
	boundSession string
	breakdown    json.RawMessage
	epoch        uint64
	sessionID    string
	known        bool
	enabled      bool
	temporary    bool
}

func (s statusState) sessionText(language i18n.Language, sessionID string) string {
	if s.SessionID != "" {
		sessionID = s.SessionID
	}
	session := menuText(sessionID, 128)
	if session == "" {
		session = i18n.Text(language, i18n.Msg.Unavailable)
	}
	name := menuText(s.SessionName, 160)
	if name != "" {
		session = i18n.Text(language, i18n.Msg.NamedSessionIdentity, name, session)
	}
	return session
}

func (s statusState) modelText(language i18n.Language) string {
	if s.Model.Provider != "" && s.Model.ID != "" {
		return menuText(s.Model.Provider+"/"+s.Model.ID, 256)
	}
	return i18n.Text(language, i18n.Msg.Unavailable)
}

func (s statusState) thinkingText(language i18n.Language) string {
	if thinking := menuText(s.ThinkingSelector().Or(s.ConfiguredThinking), 32); thinking != "" {
		return thinking
	}
	return i18n.Text(language, i18n.Msg.Unavailable)
}

func (s statusState) fastText(language i18n.Language) string {
	fast := statusBoolText(language, s.FastModeActive, i18n.Msg.On, i18n.Msg.Off)
	if s.FastModeEnabled != nil && (s.FastModeActive == nil || *s.FastModeActive != *s.FastModeEnabled) {
		fast = i18n.Text(language, i18n.Msg.Setting, fast, statusBoolText(language, s.FastModeEnabled, i18n.Msg.On, i18n.Msg.Off))
	}
	return fast
}

func (s statusState) contextText(language i18n.Language) string {
	if usage := s.ContextUsage; usage != nil && usage.Tokens != nil && usage.ContextWindow != nil && *usage.Tokens >= 0 && *usage.ContextWindow > 0 {
		percent := float64(*usage.Tokens) / float64(*usage.ContextWindow) * 100
		if usage.Percent != nil && validStatusNumber(*usage.Percent) {
			percent = *usage.Percent
		}
		return fmt.Sprintf("%.0f%% (%s / %s)", percent, statusTokens(*usage.Tokens), statusTokens(*usage.ContextWindow))
	}
	return i18n.Text(language, i18n.Msg.Unavailable)
}

func (s statusState) speedText(language i18n.Language) string {
	if s.TokensPerSecond != nil && validStatusNumber(*s.TokensPerSecond) {
		return statusDecimal(*s.TokensPerSecond) + " tok/s"
	}
	return i18n.Text(language, i18n.Msg.Unavailable)
}

func (s detailedStatusState) activityText(language i18n.Language, idle time.Duration) string {
	compacting := s.IsCompacting != nil && *s.IsCompacting
	var activity string
	switch {
	case s.paused != "":
		activity = i18n.Text(language, i18n.Pause.Duration, s.paused)
	case s.IsStreaming != nil && *s.IsStreaming:
		activity = i18n.Text(language, i18n.Msg.StatusRunning)
	case compacting:
		return i18n.Text(language, i18n.Msg.StatusCompacting)
	case s.IsStreaming == nil || s.IsCompacting == nil:
		return i18n.Text(language, i18n.Msg.StatusUnknownActivity)
	default:
		return i18n.Text(language, i18n.Msg.StatusIdle, statusIdle(language, idle))
	}
	if compacting {
		activity += " | " + i18n.Text(language, i18n.Msg.StatusCompacting)
	}
	return activity
}

func formatRuntimeStatus(language i18n.Language, s detailedStatusState, workspace, sessionID, home string, queued int, idle time.Duration, connected bool) string {
	var text strings.Builder
	line := func(label i18n.Message, values ...any) {
		if text.Len() != 0 {
			text.WriteByte('\n')
		}
		text.WriteString(i18n.Text(language, label, values...))
	}
	line(i18n.Msg.DetailedStatus, clipUTF16(statusWorkspace(workspace, home), 1024), s.sessionText(language, sessionID), s.modelText(language))
	if s.ModelPresets.active != "" {
		line(i18n.Msg.StatusModelPreset, s.ModelPresets.active)
	}
	var fast string
	if s.FastModeSupported.Value != nil && !*s.FastModeSupported.Value {
		fast = i18n.Text(language, i18n.Msg.StatusFastUnsupported)
	} else {
		fast = s.fastText(language)
	}
	line(i18n.Msg.StatusModelSettings, s.thinkingText(language), fast)
	line(i18n.Msg.StatusContext, s.contextText(language))
	if s.ExtendedContextEnabled.Value != nil && *s.ExtendedContextEnabled.Value {
		line(i18n.Msg.StatusExtendedContext)
	}
	bounds := s.CompactionBoundaries
	if bounds.Threshold > 0 {
		line(i18n.Msg.StatusAutoCompact, statusDecimal(bounds.Threshold))
		if bounds.Prepare != nil {
			text.WriteString(i18n.Text(language, i18n.Msg.StatusPrepareCompact, statusDecimal(*bounds.Prepare)))
		}
	}
	if s.Advisors.count > 0 || s.AdvisorEnabled.Value != nil && *s.AdvisorEnabled.Value {
		line(i18n.Msg.StatusAdvisor, statusBoolText(language, s.AdvisorEnabled.Value, i18n.Msg.On, i18n.Msg.Off))
		if s.Advisors.known {
			text.WriteString(i18n.Text(language, i18n.Msg.StatusAdvisorCount, s.Advisors.count))
		}
		reviewing := i18n.Text(language, i18n.Msg.Unavailable)
		if s.Advisors.reviewingKnown {
			reviewing = strconv.Itoa(s.Advisors.reviewing)
		}
		text.WriteString(i18n.Text(language, i18n.Advisor.Status, reviewing))
	}
	if s.ComputerActive.Value != nil && *s.ComputerActive.Value {
		line(i18n.Msg.StatusComputerActive)
	}

	text.WriteByte('\n')
	todo := s.TodoPhases
	var counts string
	switch {
	case !todo.known:
		counts = i18n.Text(language, i18n.Msg.Unavailable)
	case todo.total == 0:
		counts = "0"
	default:
		counts = strconv.Itoa(todo.closed) + "/" + strconv.Itoa(todo.total)
	}
	plan := statusBoolText(language, s.PlanModeEnabled.Value, i18n.Msg.On, i18n.Msg.Off)
	line(i18n.Msg.StatusTodoPlan, counts, plan)
	goal := i18n.Text(language, i18n.Msg.Unavailable)
	if s.SessionID != "" && s.SessionID == sessionID && s.Goal.label != nil {
		goal = i18n.Text(language, *s.Goal.label)
		if s.Goal.usage != "" {
			goal += " (" + s.Goal.usage + ")"
		}
	}
	line(i18n.Msg.StatusGoal, goal)
	if s.research != "" {
		text.WriteString(s.research)
	} else {
		line(i18n.Msg.StatusResearchUnknown)
	}
	if s.Loop != nil {
		line(i18n.Msg.LoopStatus, menuText(s.Loop.State, 32))
		limit := s.Loop.Limit
		if limit != nil && limit.Kind == "iterations" {
			text.WriteString(" - " + i18n.Text(language, i18n.Msg.LoopRemaining, limit.Remaining))
		}
	}

	text.WriteByte('\n')
	runtime := i18n.Msg.RuntimeReleased
	if connected {
		runtime = i18n.Msg.RuntimeConnected
	}
	line(i18n.Msg.RuntimeStatus, i18n.Text(language, runtime), s.activityText(language, idle))
	line(i18n.Msg.StatusActivity, queued, s.speedText(language))
	return text.String()
}

func (w *worker) releaseStatusRuntime(result operationResult, valid bool) {
	mode, ok := result.meta.(*statusModeResult)
	if !ok || mode == nil || !mode.temporary || w.statusReleaseClientID == 0 {
		return
	}
	if w.plan.tracked || !w.canReleaseRuntime() || w.statusReleaseClientID != w.client.ID() {
		w.statusReleaseClientID = 0
		return
	}
	if valid {
		idle, settled, pending := rpcIdleState(result.data)
		if !idle || !settled || pending {
			w.statusReleaseClientID = 0
			return
		}
	}
	w.finishPendingStatusRelease()
}

func (w *worker) finishPendingStatusRelease() {
	defer w.beginConsumerPhase("runtime", "finish_pending_status_release").end()
	if w.statusReleaseClientID == 0 {
		return
	}
	if w.controlOp == controlStatus {
		return
	}
	if !w.canReleaseRuntime() || w.client.ID() != w.statusReleaseClientID || len(w.input) != 0 || !w.sessionDurable() {
		w.statusReleaseClientID = 0
		return
	}
	client := w.client
	// Bound event handling so a busy extension cannot starve control commands.
	for range 32 {
		select {
		case raw, open := <-client.Events():
			if !open {
				w.failed()
				return
			}
			w.event(raw)
			if w.client != client || w.statusReleaseClientID != client.ID() || !w.canReleaseRuntime() {
				w.statusReleaseClientID = 0
				return
			}
		default:
			goto drained
		}
	}
	return

drained:
	// Byte credit also covers frames not yet handed to the actor.
	if client.BufferedOutput() {
		return
	}
	w.statusReleaseClientID = 0
	w.releaseRuntimeWithReason(true, "explicit")
}

func statusIdle(language i18n.Language, idle time.Duration) string {
	if idle < 0 {
		return i18n.Text(language, i18n.Msg.Unavailable)
	}
	if idle < time.Minute {
		return idle.Round(time.Second).String()
	}
	return idle.Round(time.Minute).String()
}

func statusWorkspace(workspace, home string) string {
	if filepath.IsAbs(workspace) && filepath.IsAbs(home) {
		if rel, err := filepath.Rel(home, workspace); err == nil {
			if rel == "." {
				return "~"
			}
			if filepath.IsLocal(rel) {
				return "~" + string(filepath.Separator) + rel
			}
		}
	}
	return workspace
}

func statusBoolText(language i18n.Language, value *bool, yes, no i18n.Message) string {
	if value == nil {
		return i18n.Text(language, i18n.Msg.Unavailable)
	}
	if *value {
		return i18n.Text(language, yes)
	}
	return i18n.Text(language, no)
}

func validStatusNumber(n float64) bool {
	return n >= 0 && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func statusDecimal(n float64) string {
	return strings.TrimSuffix(strconv.FormatFloat(n, 'f', 1, 64), ".0")
}

func statusTokens(n int64) string {
	if n >= 1000000 {
		return statusDecimal(float64(n)/1000000) + "M"
	}
	if n >= 1000 {
		return statusDecimal(float64(n)/1000) + "k"
	}
	return strconv.FormatInt(n, 10)
}
