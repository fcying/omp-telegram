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
	phases, closed, total int
}

func (c *statusTodoCounts) UnmarshalJSON(raw []byte) error {
	*c = statusTodoCounts{}
	var phases []struct {
		Tasks []struct {
			Status string `json:"status"`
		} `json:"tasks"`
	}
	if json.Unmarshal(raw, &phases) != nil {
		return nil
	}
	next := statusTodoCounts{phases: len(phases)}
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

func formatStatus(language i18n.Language, s statusState, workspace, sessionID, home string, queued int) string {
	if s.SessionID != "" {
		sessionID = s.SessionID
	}
	session := menuText(sessionID, 128)
	if session == "" {
		session = i18n.Text(language, i18n.Msg.Unavailable)
	}
	if name := menuText(s.SessionName, 160); name != "" {
		session = i18n.Text(language, i18n.Msg.NamedSessionIdentity, name, session)
	}
	text := i18n.Text(language, i18n.Msg.DetailedStatus,
		clipUTF16(statusWorkspace(workspace, home), 1024), session, s.modelText(language), s.thinkingText(language), s.fastText(language), s.contextText(language),
		statusBoolText(language, s.IsStreaming, i18n.Msg.Yes, i18n.Msg.No), statusBoolText(language, s.IsCompacting, i18n.Msg.Yes, i18n.Msg.No), queued, s.speedText(language))
	if s.Loop != nil {
		text += "\n" + i18n.Text(language, i18n.Msg.LoopStatus, menuText(s.Loop.State, 32))
		if limit := s.Loop.Limit; limit != nil && limit.Kind == "iterations" {
			text += " - " + i18n.Text(language, i18n.Msg.LoopRemaining, limit.Remaining)
		}
	}
	return text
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

func formatRuntimeStatus(language i18n.Language, s detailedStatusState, workspace, sessionID, home string, queued int, idle time.Duration, connected bool) string {
	text := formatStatus(language, s.statusState, workspace, sessionID, home, queued)
	if s.ModelPresets.active != "" {
		text += "\n" + i18n.Text(language, i18n.Msg.StatusModelPreset, s.ModelPresets.active)
	}
	bounds := s.CompactionBoundaries
	if bounds.Threshold > 0 {
		text += "\n" + i18n.Text(language, i18n.Msg.StatusAutoCompact, statusDecimal(bounds.Threshold))
		if bounds.Prepare != nil {
			text += i18n.Text(language, i18n.Msg.StatusPrepareCompact, statusDecimal(*bounds.Prepare))
		}
	}
	addFlag := func(label i18n.Message, flag omp.OptionalBool, yes, no i18n.Message) {
		if flag.Value != nil {
			text += "\n" + i18n.Text(language, label, statusBoolText(language, flag.Value, yes, no))
		}
	}
	addFlag(i18n.Msg.StatusPlanMode, s.PlanModeEnabled, i18n.Msg.On, i18n.Msg.Off)
	addFlag(i18n.Msg.StatusFastSupported, s.FastModeSupported, i18n.Msg.Yes, i18n.Msg.No)
	addFlag(i18n.Msg.StatusExtendedContext, s.ExtendedContextEnabled, i18n.Msg.On, i18n.Msg.Off)
	addFlag(i18n.Msg.StatusAdvisor, s.AdvisorEnabled, i18n.Msg.On, i18n.Msg.Off)
	if s.Advisors.known {
		text += "\n" + i18n.Text(language, i18n.Msg.StatusAdvisorCount, s.Advisors.count)
	}
	if s.Advisors.known || s.AdvisorEnabled.Value != nil && *s.AdvisorEnabled.Value {
		reviewing := i18n.Text(language, i18n.Msg.Unavailable)
		if s.Advisors.reviewingKnown {
			reviewing = strconv.Itoa(s.Advisors.reviewing)
		}
		text += "\n" + i18n.Text(language, i18n.Advisor.Status, reviewing)
	}
	addFlag(i18n.Msg.StatusComputerActive, s.ComputerActive, i18n.Msg.Yes, i18n.Msg.No)
	if todo := s.TodoPhases; todo.phases > 0 {
		text += "\n" + i18n.Text(language, i18n.Msg.StatusTodoCounts, todo.phases, todo.closed, todo.total)
	}
	runtime := i18n.Msg.RuntimeReleased
	if connected {
		runtime = i18n.Msg.RuntimeConnected
	}
	return text + i18n.Text(language, i18n.Msg.RuntimeStatus, i18n.Text(language, runtime), statusIdle(language, idle))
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
