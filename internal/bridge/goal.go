package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

type goalRoot struct {
	session, op, objective, id   string
	previousID, budget           string
	epoch, activatedAt           uint64
	activated, accepted, started bool
	foreignRun                   bool
	completedAt                  uint64
	dropped                      bool
	pausing, steeringClosed      bool
	runEnded                     bool
	stopCutoff                   *omp.EventCutoff
	stopDeadline                 time.Time
	status                       string
}

type goalCommand struct {
	input                  incoming
	session, op, text      string
	epoch, catalogRevision uint64
	cancel                 context.CancelFunc
	target                 *nativeGoal
	updateEvent            uint64
}

type nativeGoal struct {
	ID          string  `json:"id"`
	Status      string  `json:"status"`
	Objective   string  `json:"objective"`
	TokenBudget *uint64 `json:"tokenBudget,omitempty"`
	inactive    bool
	exiting     bool
}

func (g *nativeGoal) budgetText() string {
	if g.TokenBudget == nil {
		return "off"
	}
	return strconv.FormatUint(*g.TokenBudget, 10)
}

func (g *nativeGoal) active() bool {
	return g != nil && !g.inactive && !g.exiting && (g.Status == "active" || g.Status == "budget-limited")
}

type goalMode[T any] struct {
	Goal    *T     `json:"goal"`
	Enabled *bool  `json:"enabled"`
	Mode    string `json:"mode"`
}

func readGoalMode[T any](raw json.RawMessage) (session string, mode *goalMode[T], supported bool) {
	var state struct {
		Session string          `json:"sessionId"`
		Goal    json.RawMessage `json:"goal"`
	}
	if json.Unmarshal(raw, &state) != nil || len(state.Goal) == 0 {
		return "", nil, false
	}
	if json.Unmarshal(state.Goal, &mode) != nil {
		return "", nil, false
	}
	return state.Session, mode, mode == nil || mode.Goal != nil
}

func readGoalState(raw json.RawMessage) (session string, goal *nativeGoal, supported bool) {
	session, mode, supported := readGoalMode[nativeGoal](raw)
	if !supported || mode == nil {
		return session, nil, supported
	}
	if mode.Goal.Status == "" {
		return session, nil, false
	}
	mode.Goal.inactive = mode.Enabled != nil && !*mode.Enabled
	mode.Goal.exiting = mode.Mode == "exiting"
	return session, mode.Goal, true
}

// Keep best-effort accounting separate from nativeGoal: malformed counters
// must neither hide a readable objective nor weaken mutation/ACK validation.
type goalDisplay struct {
	ID              string          `json:"id"`
	Status          string          `json:"status"`
	Objective       string          `json:"objective"`
	TokenBudget     json.RawMessage `json:"tokenBudget"`
	TokensUsed      json.RawMessage `json:"tokensUsed"`
	TimeUsedSeconds json.RawMessage `json:"timeUsedSeconds"`
}

func goalCounter(raw json.RawMessage) (int64, bool) {
	// OMP accounts in whole tokens and seconds. Stay within JS safe integers.
	n, err := strconv.ParseUint(string(raw), 10, 53)
	return int64(n), err == nil
}

func (w *worker) goalStatusText(raw json.RawMessage, session string) (string, bool) {
	id, mode, supported := readGoalMode[goalDisplay](raw)
	if !supported || id != session {
		return "", false
	}
	if mode == nil {
		return w.tr(i18n.Msg.GoalNone), true
	}
	g := mode.Goal
	if g.Status == "" {
		return "", false
	}
	language := w.b.language()
	lines := make([]string, 0, 5)
	lines = append(lines, i18n.Text(language, i18n.Msg.GoalStatus, menuText(g.Status, 40), menuText(g.Objective, 700)))
	used, hasUsage := goalCounter(g.TokensUsed)
	if hasUsage {
		lines = append(lines, i18n.Text(language, i18n.Msg.GoalTokensUsed, used))
	}
	if len(g.TokenBudget) == 0 || string(g.TokenBudget) == "null" {
		lines = append(lines, i18n.Text(language, i18n.Msg.GoalBudget, "off"))
	} else if budget, ok := goalCounter(g.TokenBudget); ok && budget > 0 {
		lines = append(lines, i18n.Text(language, i18n.Msg.GoalBudget, strconv.FormatInt(budget, 10)))
		if hasUsage {
			lines = append(lines, i18n.Text(language, i18n.Msg.GoalTokensRemaining, max(0, budget-used)))
		}
	}
	if seconds, ok := goalCounter(g.TimeUsedSeconds); ok {
		lines = append(lines, i18n.Text(language, i18n.Msg.GoalTimeUsed, doctorSeconds(seconds)))
	}
	return strings.Join(lines, "\n"), true
}

func goalOperation(arg string) string {
	op, _ := parseGoalArguments(arg)
	return op
}

// A recognized verb with bad arguments is never a new objective. Split only
// the verb: newlines and repeated spaces inside an objective are significant.
func parseGoalArguments(arg string) (op, text string) {
	arg = strings.TrimFunc(arg, slashCommandWhitespace)
	verb := arg
	if i := strings.IndexFunc(arg, slashCommandWhitespace); i >= 0 {
		verb, text = arg[:i], strings.TrimLeftFunc(arg[i:], slashCommandWhitespace)
	}
	verb = strings.ToLower(verb)
	switch verb {
	case "", "status", "show":
		op = "get"
	case "off", "drop":
		op = "drop"
	case "resume", "pause":
		op = verb
	case "set":
		if text == "" {
			return "invalid", ""
		}
		return "set", text
	case "budget":
		if strings.EqualFold(text, "off") {
			return "budget", "off"
		}
		// OMP requires a positive JavaScript safe integer, not e.g. 12k or 1e6.
		n, err := strconv.ParseUint(text, 10, 53)
		if err != nil || n == 0 {
			return "invalid", ""
		}
		return "budget", strconv.FormatUint(n, 10)
	default:
		return "create", arg
	}
	if text != "" {
		return "invalid", ""
	}
	return op, ""
}

var errGoalResearchEnabled = errors.New("autoresearch enabled during goal preflight")
var errGoalPreflightChanged = errors.New("goal preflight superseded before submission")
var errGoalScopeChanged = errors.New("native goal session changed before submission")
var errGoalPauseStale = errors.New("native goal settlement changed before pause")

func (w *worker) pendingNativeUI() bool {
	if w.ask != nil || w.askSending != 0 {
		return true
	}
	for _, c := range w.confirms {
		if c.action == "ui" {
			return true
		}
	}
	return false
}

func (w *worker) invalidateGoalSettlementForUI() {
	if !w.managedRun() || !w.pendingNativeUI() {
		return
	}
	if request := w.replyStatus.pending; request != nil {
		request.cancel()
		w.replyStatus.pending = nil
	}
	w.steerFence.revision++
	w.steerFence.settled = false
	w.steerFence.receiptDeadline = time.Time{}
	w.cancelSteerProbe()
}

func (w *worker) goalMutationBlocked() bool {
	return w.sessionControlBusy() || w.taskActive() || w.steerFence.active || len(w.queue) != 0 ||
		w.research.disablePending || w.pendingNativeUI()
}

func (w *worker) handleGoalCommand(in incoming, arg string) {
	op, text := parseGoalArguments(arg)
	if op == "invalid" {
		w.mark(in.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalUsage))
		return
	}
	w.beginGoalOperation(in, op, text)
}

func (w *worker) beginGoalOperation(in incoming, op, arg string) {
	blocked := w.controlInProgress() || w.sessionOperationActive()
	if op != "get" {
		blocked = blocked || w.goalMutationBlocked()
	}
	if blocked {
		w.mark(in.id, store.InboxCancelled)
		if op == "get" {
			w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
			return
		}
		w.say(w.tr(i18n.Msg.GoalIdleRequired))
		return
	}
	client, err := w.ensureRuntime()
	if err != nil {
		w.mark(in.id, store.InboxCancelled)
		w.say(w.errorText(err))
		return
	}
	if w.plan.reset && op != "get" {
		w.rejectPlanInput(in.id)
		return
	}
	queryCtx, cancel := context.WithCancel(w.ctx)
	c := &goalCommand{input: in, session: w.sessionID, op: op, text: arg, epoch: client.CommandCatalog().Epoch, cancel: cancel}
	w.goalCommand = c
	w.startOrderedOperation("goal_state", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		if err := queryCtx.Err(); err != nil {
			return nil, 0, err
		}
		if op != "get" {
			if client.CommandCatalog().State == omp.CatalogUnknown {
				if _, err := client.RefreshCommandCatalog(queryCtx); err != nil && client.CommandCatalog().State == omp.CatalogUnknown {
					return nil, 0, err
				}
			}
			catalog := client.CommandCatalog()
			c.catalogRevision = catalog.Revision
			if catalogSupportsResearch(catalog) {
				modeCtx, modeCancel := context.WithTimeout(queryCtx, 5*time.Second)
				defer modeCancel()
				enabled, err := client.AutoresearchMode(modeCtx)
				if err != nil {
					return nil, 0, err
				}
				if enabled {
					return nil, 0, errGoalResearchEnabled
				}
			}
		}
		return client.CallWithEventBoundary(queryCtx, "get_state", nil)
	}, 0, "", c)
}

// Pause and drop stay on the control lane. Operations capable of starting
// turns transfer ownership to a goalRoot before the first write instead.
func (c *goalCommand) mutating() bool { return c.target != nil }

func (c *goalCommand) observeGoalUpdate(g *nativeGoal, seq uint64) {
	if !c.mutating() || c.updateEvent != 0 || g == nil || g.ID != c.target.ID || g.Objective != c.target.Objective {
		return
	}
	if c.op == "pause" && g.Status == "paused" || c.op == "drop" && g.Status == "dropped" {
		c.updateEvent = seq
	}
}

func (c *goalCommand) confirmed(result operationResult) bool {
	var ack struct {
		Goal json.RawMessage `json:"goal"`
	}
	if result.err != nil || result.cancelled || c.updateEvent == 0 || c.updateEvent > result.events || json.Unmarshal(result.data, &ack) != nil {
		return false
	}
	if c.op == "drop" {
		return string(ack.Goal) == "null"
	}
	var g nativeGoal
	return json.Unmarshal(ack.Goal, &g) == nil && g.ID == c.target.ID && g.Objective == c.target.Objective && g.Status == "paused"
}

// Pending status and admission requests have not changed native state.
func (w *worker) cancelGoalCommand() {
	c := w.goalCommand
	if c == nil {
		return
	}
	w.goalCommand = nil
	c.cancel()
	state := store.InboxCancelled
	if c.mutating() {
		state = store.InboxUncertain
	}
	w.mark(c.input.id, state)
}

func (w *worker) goalCommandFinished(result operationResult) {
	c, _ := result.meta.(*goalCommand)
	if c == nil || w.goalCommand != c {
		return
	}
	client := w.client
	if client != nil && client.ID() == result.clientID && result.err == nil && !result.cancelled {
		if !w.consumeRPCPrefix(client, result.events) {
			if w.goalCommand == c {
				w.cancelGoalCommand()
			}
			return
		}
		if w.goalCommand != c {
			return
		}
	}
	w.goalCommand = nil
	if c.mutating() && errors.Is(result.err, errGoalScopeChanged) {
		w.mark(c.input.id, store.InboxCancelled)
		w.releaseRuntimeWithReason(true, "failure")
		w.say(w.tr(i18n.Msg.GoalScopeChanged))
		return
	}
	if client == nil || client.ID() != result.clientID || w.binding.Generation != result.generation || !w.goalSessionCurrent(c.session, c.epoch) {
		if c.mutating() {
			w.mark(c.input.id, store.InboxUncertain)
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		} else {
			w.mark(c.input.id, store.InboxCancelled)
		}
		return
	}
	if c.mutating() {
		switch {
		case errors.Is(result.err, errGoalPreflightChanged):
			w.mark(c.input.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.GoalIdleRequired))
		case errors.Is(result.err, omp.ErrRequestTooLarge):
			w.mark(c.input.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.PromptExceedsOmpRPCFrameLimitNoTaskSubmitted))
		case !c.confirmed(result):
			w.mark(c.input.id, store.InboxUncertain)
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		default:
			w.mark(c.input.id, store.InboxDone)
			w.touchBinding()
			if c.op == "pause" {
				w.say(w.tr(i18n.Msg.GoalPaused))
			} else {
				w.say(w.tr(i18n.Msg.GoalDropped))
			}
		}
		return
	}
	if errors.Is(result.err, errGoalResearchEnabled) {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalIdleRequired))
		return
	}
	if c.op == "get" {
		text, supported := w.goalStatusText(result.data, c.session)
		if result.err != nil || result.cancelled || !supported {
			w.mark(c.input.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.GoalUnavailable))
			return
		}
		if w.consumeFinalAction() && w.mark(c.input.id, store.InboxDone) {
			w.say(text)
		}
		return
	}
	session, goal, supported := readGoalState(result.data)
	if result.err != nil || result.cancelled || !supported || session != c.session {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalUnavailable))
		return
	}
	allowed, planning := nativeRunAllowed(result.data, c.op)
	if planning {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalPlanMode))
		return
	}
	idle, settled, pending := rpcIdleState(result.data)
	if !idle || !settled || pending || w.goalMutationBlocked() || w.rpcLastAgentStart > result.events ||
		client.CommandCatalog().Revision != c.catalogRevision || !allowed || goal != nil && goal.exiting {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalIdleRequired))
		return
	}
	if c.op == "loop" || c.op == "guided" {
		w.startNativeRun(c, goal, result.events)
		return
	}
	w.submitGoalMutation(c, goal, client, result.events)
}

func (w *worker) submitGoalMutation(c *goalCommand, goal *nativeGoal, client *omp.Client, through uint64) {
	check := func() error { return c.checkSubmission(client, through) }
	if goal != nil && (goal.ID == "" || goal.Objective == "") {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalUnavailable))
		return
	}
	if (c.op == "pause" || c.op == "budget") && !goal.active() {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalNotActive))
		return
	}
	if c.op == "drop" || c.op == "pause" {
		if goal == nil {
			w.mark(c.input.id, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.GoalNone))
			return
		}
		if !w.consumeFinalAction() || !w.mark(c.input.id, store.InboxSubmitted) {
			return
		}
		c.target = goal
		w.goalCommand = c
		kind := "goal_drop"
		if c.op == "pause" {
			kind = "goal_control"
		}
		w.startOrderedOperation(kind, client, func(ctx context.Context) (json.RawMessage, uint64, error) {
			return client.CallGuarded(ctx, client.ReserveRequestID(), "goal", map[string]any{"op": c.op}, check)
		}, 0, "", c)
		return
	}
	if c.op == "resume" && (goal == nil || goal.Status != "paused") {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalNotPaused))
		return
	}
	// Empty/finished goals need only structured create. Never drop first or
	// resume a paused goal to make it eligible for an in-place replacement.
	unfinished := goal != nil && goal.Status != "complete" && goal.Status != "dropped"
	if c.op == "set" && !unfinished {
		c.op = "create"
	}
	if unfinished && (c.op == "create" || c.op == "set" && !goal.active()) {
		w.mark(c.input.id, store.InboxCancelled)
		if goal.Status == "paused" {
			w.say(w.tr(i18n.Msg.GoalAlreadyPaused))
		} else {
			w.say(w.tr(i18n.Msg.GoalRejected, menuText(goal.Status, 40)))
		}
		return
	}
	// v19.8.8 only exposes replacement and re-budgeting via the builtin.
	// Its replacement objective is dispatched as a prompt (including skills),
	// not as inert metadata. Do not execute another command in its place.
	if c.op == "set" && strings.HasPrefix(c.text, "/") {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalUsage))
		return
	}
	if (c.op == "set" || c.op == "budget") && !client.CommandCatalog().HasBuiltinCommand("goal") {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalUnavailable))
		return
	}
	if !w.consumeFinalAction() {
		return
	}
	q := queued{id: c.input.id, user: c.input.msg.From.ID, replyTo: c.input.msg.MessageID}
	if !w.submit(q) {
		return
	}
	// Until the writer rechecks the snapshot, a wake can still belong to
	// the idle runtime. Keep its events intact if no mutation is sent.
	w.pendingSubmission = &pendingSubmission{q: q}
	w.beginRootSubmission(q)
	// The admitted owner is goal, even if a previous branch left stale research mode cached.
	w.research.root = false
	root := &goalRoot{session: c.session, epoch: c.epoch, op: c.op, objective: c.text}
	switch c.op {
	case "resume", "budget":
		root.objective, root.id = goal.Objective, goal.ID
		if c.op == "budget" {
			root.budget = c.text
		}
	case "set":
		root.previousID = goal.ID
	}
	w.steerFence = steerFence{active: true, goal: root}
	if c.op == "set" || c.op == "budget" {
		// Even a local budget ACK can schedule an automatic continuation.
		// Keep the same owner across admission, all turns and final pause.
		requestID := client.ReserveRequestID()
		w.rootRequestID = requestID
		w.startOrderedOperation("goal_start", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
			return client.CallGuarded(ctx, requestID, "prompt", map[string]any{"message": "/goal " + c.op + " " + c.text}, check)
		}, q.id, "")
		return
	}
	fields := map[string]any{"op": c.op}
	if c.op == "create" {
		fields["objective"] = c.text
	}
	w.startOrderedOperation("goal_start", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		return client.CallGuarded(ctx, client.ReserveRequestID(), "goal", fields, check)
	}, q.id, "")
}

// These mutations target the current goal, not a wire-level goal ID. Refuse
// an intervening native update, wake or catalog change on the mutation lane.
func (c *goalCommand) checkSubmission(client *omp.Client, through uint64) error {
	catalog := client.CommandCatalog()
	if catalog.SessionID != c.session || catalog.Epoch != c.epoch {
		return errGoalScopeChanged
	}
	if catalog.Revision != c.catalogRevision || client.QueuedEventSequence() != through || client.BufferedOutput() {
		return errGoalPreflightChanged
	}
	return nil
}

func callGoalInScope(ctx context.Context, client *omp.Client, session string, epoch uint64, fields map[string]any) (json.RawMessage, uint64, error) {
	catalog := client.CommandCatalog()
	if catalog.SessionID != session || catalog.Epoch != epoch {
		return nil, 0, errGoalScopeChanged
	}
	return client.CallWithEventBoundary(ctx, "goal", fields)
}

func (g *goalRoot) matchesActivation(native *nativeGoal) bool {
	if native.ID == "" || native.ID == g.previousID || native.Objective != g.objective || g.id != "" && native.ID != g.id {
		return false
	}
	if g.op == "budget" {
		return native.active() && native.budgetText() == g.budget
	}
	return native.Status == "active" || g.op == "resume" && native.Status == "budget-limited"
}

func (w *worker) goalSessionCurrent(session string, epoch uint64) bool {
	if session == "" || w.sessionID != session || w.client == nil {
		return false
	}
	catalog := w.client.CommandCatalog()
	return catalog.SessionID == session && catalog.Epoch == epoch
}

// A guided interview can span ordinary prompts. A successful create result
// provides both the operation and identity, unlike a goal accounting event.
func (w *worker) adoptToolGoal(raw []byte) {
	if !w.taskRunning() || w.research.root || w.client == nil || w.steerFence.goal != nil || w.steerFence.run != nil || w.controlOp == controlAbort {
		return
	}
	var event struct {
		Result struct {
			IsError bool `json:"isError"`
			Details struct {
				Op   string      `json:"op"`
				Goal *nativeGoal `json:"goal"`
			} `json:"details"`
		} `json:"result"`
	}
	err := json.Unmarshal(raw, &event)
	g := event.Result.Details.Goal
	if err != nil || event.Result.IsError || event.Result.Details.Op != "create" || g == nil || g.Status != "active" || g.ID == "" {
		return
	}
	// The reader may already have observed a round trip to another session.
	// Only the scope of the original prompt can own this tool result.
	if !w.goalSessionCurrent(w.sessionID, w.rootEpoch) {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	w.steerFence.active = true
	w.steerFence.goal = &goalRoot{op: "guided", session: w.sessionID, epoch: w.rootEpoch,
		id: g.ID, objective: g.Objective, activated: true, accepted: true, started: true}
	w.newSteeredRun()

	// Ordinary prompts allow cancellable mode reads. A stale result must not
	// start research, block Stop, or retire the newly adopted Goal as research.
	if c := w.research.control; c != nil && c.phase == "mode" {
		switch c.intent {
		case "route":
			w.cancelResearchControl()
		case "off":
			// Only the lookup was sent, not a native disable command.
			w.endResearchControl(c)
			w.mark(c.inbox, store.InboxCancelled)
		case "stop":
			// Stop was already requested before the tool result arrived.
			w.endResearchControl(c)
			w.requestAbort(w.tr(i18n.Msg.AbortRequestedQueuedPromptsCleared))
		}
	}
}

// OMP may issue a terminal ticket without ever starting an agent, even
// when agentInvoked is true (e.g. the cost gate dropped the prompt).
func (w *worker) rootDropped(e rpcEvent) bool {
	return e.Type == "prompt_result" && e.ID != "" && e.ID == w.rootRequestID && (e.Status == "aborted" || e.Status == "error")
}

// The activation event precedes continuation and its ACK. Turns that happen
// between get_state and activation are not owned by this Telegram task.
func (w *worker) goalOwnsEvent(goal *goalRoot, e rpcEvent) bool {
	if goal.stopCutoff != nil {
		seq, seen := goal.stopCutoff.Sequence()
		if seen && w.rpcEventsConsumed > seq {
			_, tracked := w.steers[e.ID]
			return e.Type == "prompt_result" && tracked && w.goalSessionCurrent(goal.session, goal.epoch)
		}
	}
	if !w.goalSessionCurrent(goal.session, goal.epoch) {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return false
	}
	if !goal.started && goal.stopCutoff == nil && w.rootDropped(e) {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return false
	}
	if e.Type == "goal_updated" {
		native := e.Goal
		if native == nil {
			return false
		}
		if goal.op == "guided" && goal.activated && goal.id == "" {
			if native.Status != "active" || native.ID == "" {
				return false
			}
			goal.id, goal.objective = native.ID, native.Objective
		}
		if !goal.activated && goal.matchesActivation(native) {
			if goal.foreignRun {
				// Native can attach goal mode to a streaming run. Its output
				// cannot safely be attributed to this newly submitted task.
				w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
				return false
			}
			goal.id, goal.activated, goal.activatedAt = native.ID, true, w.rpcEventsConsumed
		}
		if goal.activated && native.ID != goal.id {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
			return false
		}
		if goal.activated && native.Status == "budget-limited" {
			goal.steeringClosed = true
		}
		if goal.activated && native.Status == "complete" && goal.completedAt == 0 {
			goal.completedAt = w.rpcEventsConsumed
		}
		if goal.activated && native.Status == "dropped" {
			goal.dropped = true
		}
		return false
	}
	// OMP owns the active session's lifecycle, including extension and background wakes.
	if goal.activated {
		switch e.Type {
		case "prompt_result":
			// Replacement dispatches the new objective as a first-turn prompt.
			// A local failure after the native write isn't a successful no-run
			// goal, and replaying it would replace the objective a second time.
			if goal.op == "set" && e.ID == w.rootRequestID && e.AgentInvoked != nil && !*e.AgentInvoked && goal.stopCutoff == nil {
				w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
				return false
			}
		case "agent_start":
			goal.runEnded = false
		case "agent_end":
			goal.runEnded = e.IsTerminal == nil || *e.IsTerminal
		}
		return true
	}
	switch e.Type {
	case "agent_start":
		goal.foreignRun = true
	case "agent_end":
		if e.IsTerminal == nil || *e.IsTerminal {
			goal.foreignRun = false
		}
	case "extension_ui_request":
		if goalInteractiveUI(e.Method) {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		}
	case "host_tool_call":
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
	case "available_commands_update", "session_info_update", "thinking_level_changed":
		return true
	}
	return false
}

func goalInteractiveUI(method string) bool {
	switch method {
	case "ask", "form", "editor", "input", "confirm", "select":
		return true
	default:
		return false
	}
}

func (w *worker) goalStopAcknowledged(result operationResult) {
	goal, client := w.steerFence.goal, w.client
	if !w.consumeRPCPrefix(client, result.events) {
		if w.steerFence.goal == goal {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		}
		return
	}
	if len(w.steers) != 0 {
		// OMP reports withdrawn prompt tickets on the next macrotask. Wait
		// briefly for those correlated results, never for unrelated activity.
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
	waiting:
		for w.client == client && len(w.steers) != 0 {
			select {
			case raw, open := <-client.Events():
				if !open {
					break waiting
				}
				w.event(raw)
			case <-timer.C:
				break waiting
			case <-w.ctx.Done():
				return
			}
		}
	}
	if w.client == client {
		w.completeAbort(true, result.message)
	}
}

func (w *worker) goalStopTimedOut(now time.Time) {
	goal := w.steerFence.goal
	if goal == nil || goal.stopCutoff == nil || now.Before(goal.stopDeadline) {
		return
	}
	if _, seen := goal.stopCutoff.Sequence(); !seen {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
	}
}

// A builtin refusal also returns a successful local prompt ACK. It is not
// proof of mutation: require the expected goal_updated in the ACK prefix.
func (g *goalRoot) acceptedStart(result operationResult) bool {
	if result.err != nil || result.cancelled || !g.activated || g.activatedAt > result.events {
		return false
	}
	if g.op == "budget" || g.op == "set" {
		var ack struct {
			AgentInvoked *bool `json:"agentInvoked"`
		}
		if len(result.data) != 0 && json.Unmarshal(result.data, &ack) != nil {
			return false
		}
		if g.op == "budget" {
			return ack.AgentInvoked != nil && !*ack.AgentInvoked
		}
		// The returned first-turn prompt normally has no response data.
		return ack.AgentInvoked == nil || *ack.AgentInvoked
	}
	var ack struct {
		Goal *nativeGoal `json:"goal"`
	}
	return json.Unmarshal(result.data, &ack) == nil && ack.Goal != nil && g.matchesActivation(ack.Goal)
}

func (w *worker) goalStarted(result operationResult) {
	goal := w.steerFence.goal
	if goal == nil {
		return
	}
	p := w.pendingSubmission
	w.pendingSubmission = nil
	if errors.Is(result.err, omp.ErrRequestTooLarge) || errors.Is(result.err, errGoalPreflightChanged) || errors.Is(result.err, errGoalScopeChanged) {
		w.nativeRunSubmissionFailed(result.err, p)
		return
	}
	// For a written goal the activation event, not the ACK, is the boundary.
	for _, raw := range p.held {
		w.event(raw)
		if w.steerFence.goal != goal {
			return
		}
	}
	if !w.consumeRPCPrefix(w.client, result.events) {
		if w.steerFence.goal == goal {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		}
		return
	}
	if !goal.activated && w.goalSessionCurrent(goal.session, goal.epoch) {
		var reason i18n.Message
		switch {
		case errors.Is(result.err, omp.ErrGoalDisabled):
			reason = i18n.Msg.GoalDisabled
		case errors.Is(result.err, omp.ErrGoalPlanMode):
			reason = i18n.Msg.GoalPlanMode
		case errors.Is(result.err, omp.ErrGoalNoTools):
			reason = i18n.Msg.GoalNoTools
		}
		if reason != (i18n.Message{}) {
			w.finishCancelled(w.tr(reason))
			return
		}
	}
	if !w.goalSessionCurrent(goal.session, goal.epoch) || !goal.acceptedStart(result) {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	goal.accepted = true
	w.touchBinding()
	// With RPC continuation disabled or abandoned, creation may never start a run.
	if !goal.started {
		w.steerFence.terminalSeen = true
	}
	w.maybeFinishSteeredRoot()
}

// A fresh prompt can re-arm an active goal even after OMP reports it settled.
// Pause before handing the session back to the ordinary queue.
func (w *worker) pauseQuiescentGoal(goal *goalRoot) {
	goal.pausing = true
	client := w.client
	session, epoch, id, through := goal.session, goal.epoch, goal.id, w.rpcEventsConsumed
	w.startOrderedOperation("goal_pause", client, func(ctx context.Context) (json.RawMessage, uint64, error) {
		// Recheck on the mutation lane: queued controls or native wakes can
		// make the original idle snapshot stale before we get here.
		probeCtx, cancel := context.WithTimeout(ctx, idleProbeTimeout)
		raw, events, err := client.CallWithEventBoundary(probeCtx, "get_state", nil)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, events, errGoalPauseStale
		}
		if err != nil {
			return nil, events, err
		}
		idle, settled, pending := rpcIdleState(raw)
		nativeSession, native, supported := readGoalState(raw)
		if !supported || nativeSession != session {
			return nil, events, errGoalScopeChanged
		}
		// This guards already-observable changes, not an atomic native
		// compare-and-pause. In particular, never pause a known exiting goal.
		if !idle || !settled || pending || native == nil || native.ID != id || native.Status != "active" ||
			events != through || client.QueuedEventSequence() != events || client.BufferedOutput() {
			return nil, events, errGoalPauseStale
		}
		return callGoalInScope(ctx, client, session, epoch, map[string]any{"op": "pause"})
	}, w.active, "")
}

func (w *worker) goalPaused(result operationResult) {
	goal := w.steerFence.goal
	if goal == nil {
		return
	}
	stale := errors.Is(result.err, errGoalPauseStale)
	if result.cancelled || result.err != nil && !stale {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	consumed := w.consumeRPCPrefix(w.client, result.events)
	if !consumed || !w.goalSessionCurrent(goal.session, goal.epoch) {
		if w.steerFence.goal == goal {
			w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		}
		return
	}
	if stale {
		goal.pausing = false
		w.steerFence.settled = false
		return
	}
	var ack struct {
		Goal json.RawMessage `json:"goal"`
	}
	var native *nativeGoal
	if json.Unmarshal(result.data, &ack) != nil || json.Unmarshal(ack.Goal, &native) != nil {
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	completed := goal.completedAt != 0 && goal.completedAt <= result.events
	switch {
	case native != nil && native.ID == goal.id && native.Status == "paused":
		goal.status = "paused"
	case completed && (native == nil || native.ID == goal.id && native.Status == "complete"):
		// A same-session wake completed the goal before the pause took effect.
		goal.status = "complete"
	default:
		w.retireTaskRuntime(w.tr(i18n.Msg.GoalOutcomeUncertain))
		return
	}
	goal.pausing = false
	w.steerFence.settled = false
	w.maybeFinishSteeredRoot()
}
