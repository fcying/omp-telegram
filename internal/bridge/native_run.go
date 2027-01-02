package bridge

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

// Native loops and guided interviews can start more than one agent run.
// Keep the owner through the last settled snapshot, not just the first yield.
type nativeRun struct {
	op, session string
	epoch       uint64
	started     bool
}

type loopSnapshot struct {
	State string `json:"state"`
	Limit *struct {
		Kind      string `json:"kind"`
		Remaining int    `json:"remaining"`
	} `json:"limit"`
}

func nativeRunAllowed(raw json.RawMessage, op string) (allowed, planning bool) {
	var state struct {
		Loop     json.RawMessage `json:"loop"`
		Planning bool            `json:"planModeEnabled"`
	}
	err := json.Unmarshal(raw, &state)
	if err != nil || state.Planning {
		return false, state.Planning
	}
	return string(state.Loop) == "null" || len(state.Loop) == 0 && op != "loop", false
}

func managedCommand(text, bot string) bool {
	command, _, _ := parseSlashInvocation(strings.TrimLeftFunc(text, slashCommandWhitespace), bot)
	switch strings.ToLower(command) {
	case "/goal", "/guided-goal", "/guided_goal", "/loop", "/tan", "/pause":
		return true
	}
	return false
}

// Require an inline plain prompt and an explicit limit. In particular OMP
// parses a separate time unit before its shell condition flags.
func loopPrompt(arg string) (string, bool) {
	end := strings.IndexFunc(arg, slashCommandWhitespace)
	if end <= 0 {
		return "", false
	}
	limit := strings.ToLower(arg[:end])
	prompt := strings.TrimFunc(arg[end:], slashCommandWhitespace)
	if prompt == "" || strings.HasPrefix(prompt, "--") || strings.HasPrefix(prompt, "/") {
		return "", false
	}
	amount := limit
	if strings.ContainsAny(limit[len(limit)-1:], "smh") {
		amount = limit[:len(limit)-1]
	} else {
		word := prompt
		i := strings.IndexFunc(prompt, slashCommandWhitespace)
		if i >= 0 {
			word = prompt[:i]
		}
		switch strings.ToLower(word) {
		case "s", "sec", "secs", "second", "seconds", "m", "min", "mins", "minute", "minutes", "h", "hr", "hrs", "hour", "hours":
			return "", false
		}
	}
	n, err := strconv.ParseUint(amount, 10, 31)
	if err != nil || n == 0 {
		return "", false
	}
	return "/loop " + limit + " " + prompt, true
}

func (w *worker) handleLoop(in incoming, arg string) {
	if strings.EqualFold(arg, "off") {
		// No native write until goalCommandFinished takes this exact owner.
		if w.goalCommand != nil && w.goalCommand.op == "loop" {
			if !w.consumeFinalAction() {
				return
			}
			w.cancelGoalCommand()
		}
		if !w.loopRunning() {
			w.mark(in.id, store.InboxDone)
			w.say(w.tr(i18n.Msg.LoopOff))
			return
		}
		if w.controlOp == controlStatus {
			w.cancelStatusForControl()
		}
		if w.goalCommand != nil && w.goalCommand.op == "get" {
			w.cancelGoalCommand()
		}
		w.beginNativeControl(in, "/loop off")
		return
	}
	text, ok := loopPrompt(arg)
	if !ok {
		w.mark(in.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.HelpLoop))
		return
	}
	w.beginGoalOperation(in, "loop", text)
}

func (w *worker) loopRunning() bool {
	return w.steerFence.run != nil && w.steerFence.run.op == "loop"
}

func (w *worker) managedRun() bool {
	return w.steerFence.goal != nil || w.loopRunning()
}

func (w *worker) refreshLoopProbe() {
	w.cancelSteerProbe()
	w.steerFence.revision++
	w.steerFence.nextProbe = time.Time{}
	w.probeSteeredQuiescence()
}

func (w *worker) startNativeRun(c *goalCommand, goal *nativeGoal, through uint64) {
	name := "loop"
	if c.op == "guided" {
		name = "guided-goal"
	}
	client := w.client
	if !client.CommandCatalog().HasBuiltinCommand(name) || goal != nil && goal.Status != "complete" && goal.Status != "dropped" {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.LoopUnavailable))
		return
	}
	// Don't burn a one-shot shortcut on a snapshot already known to be
	// stale. The writer still rechecks under the gate for later changes.
	if w.finalAction != nil && c.checkSubmission(client, through) != nil {
		w.mark(c.input.id, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.GoalIdleRequired))
		return
	}
	q := queued{id: c.input.id, user: c.input.msg.From.ID, replyTo: c.input.msg.MessageID, kind: queuedNativeCommand, nativeName: name, text: c.text}
	if !w.consumeFinalAction() {
		return
	}
	submitted := w.submit(q)
	if !submitted {
		return
	}
	w.pendingSubmission = &pendingSubmission{q: q}
	w.beginRootSubmission(q)
	w.research.root = false
	w.steerFence = steerFence{active: true, run: &nativeRun{op: c.op, session: c.session, epoch: c.epoch}}
	if c.op == "guided" {
		w.steerFence.goal = &goalRoot{op: "guided", session: c.session, epoch: c.epoch, activated: true, accepted: true}
	}
	w.sendRootPrompt(client, q, c, through)
}

func (w *worker) nativeRunSubmissionFailed(err error, p *pendingSubmission) {
	var notice i18n.Message
	switch {
	case errors.Is(err, errGoalScopeChanged):
		w.releaseRuntimeWithReason(true, "failure")
		w.endControlOperation()
		w.finishCancelled(w.tr(i18n.Msg.GoalScopeChanged))
		return
	case errors.Is(err, errGoalPreflightChanged):
		notice = i18n.Msg.GoalIdleRequired
	case errors.Is(err, omp.ErrRequestTooLarge):
		notice = i18n.Msg.PromptExceedsOmpRPCFrameLimitNoTaskSubmitted
	default:
		w.retireTaskRuntime(w.tr(i18n.Msg.NativeRunFailed))
		return
	}
	// No prompt was written. Unrelated frames buffered behind the preflight
	// belong to the live runtime, never to the cancelled root.
	w.finishCancelled(w.tr(notice))
	if p != nil {
		for _, raw := range p.held {
			w.event(raw)
		}
	}
}
