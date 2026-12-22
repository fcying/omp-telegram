package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
)

var errControlWithdrawn = errors.New("native control withdrawn before submission")

// Native controls own only their submission, never the running task's lifecycle.
type nativeControlRequest struct {
	finalAction  *finalActionDispatch
	client       *omp.Client
	generation   int64
	epoch        uint64
	sessionID    string
	inbox        int64
	text         string
	phase        string
	ctx          context.Context
	cancel       context.CancelFunc
	lookupCancel context.CancelFunc
}

func (w *worker) beginNativeControl(in incoming, text string) {
	if w.controlInProgress() || w.sessionOperationActive() {
		w.say(w.tr(i18n.Msg.SessionOperationStillLoading))
		w.mark(in.id, store.InboxCancelled)
		return
	}
	client, err := w.ensureRuntime()
	if err != nil {
		w.say(w.errorText(err))
		w.mark(in.id, store.InboxCancelled)
		return
	}
	catalog := client.CommandCatalog()
	ctx, cancel := context.WithCancel(w.ctx)
	c := &nativeControlRequest{finalAction: w.finalAction, client: client, generation: w.binding.Generation,
		epoch: catalog.Epoch, sessionID: w.sessionID, inbox: in.id, text: text, ctx: ctx, cancel: cancel}
	w.nativeControl = c
	w.beginControlOperation(controlNative)
	if catalog.State == omp.CatalogUnknown {
		c.phase = "catalog"
		lookupCtx, lookupCancel := context.WithTimeout(c.ctx, 15*time.Second)
		c.lookupCancel = lookupCancel
		w.startOperation("native_control", client, func(context.Context) (json.RawMessage, error) {
			defer lookupCancel()
			_, err := client.RefreshCommandCatalog(lookupCtx)
			return nil, err
		}, 0, "", c)
		return
	}
	w.submitNativeControl(c)
}

func (w *worker) nativeControlScope(c *nativeControlRequest) bool {
	if w.nativeControl != c || w.client != c.client || w.binding.Generation != c.generation || w.sessionID != c.sessionID {
		return false
	}
	catalog := c.client.CommandCatalog()
	return catalog.Epoch == c.epoch && catalog.SessionID == c.sessionID
}

func (w *worker) endNativeControl(c *nativeControlRequest) {
	if w.nativeControl != c {
		return
	}
	c.cancel()
	w.nativeControl = nil
	if w.controlOp == controlNative {
		w.endControlOperation()
	}
}

func (w *worker) cancelNativeControl() {
	c := w.nativeControl
	if c == nil {
		return
	}
	w.endNativeControl(c)
	if c.phase != "prompt" {
		w.releaseFinalAction(c.finalAction)
	}
	state := store.InboxCancelled
	if c.phase == "prompt" {
		state = store.InboxUncertain
	}
	w.mark(c.inbox, state)
}

func (w *worker) submitNativeControl(c *nativeControlRequest) {
	name := "fast"
	switch c.text {
	case "/loop off":
		name = "loop"
	case "/plan on", "/plan off":
		name = "plan"
	}
	builtin := c.client.CommandCatalog().HasBuiltinCommand(name)
	// Headless hosts may not offer /plan. An explicit choice of normal
	// mode is still safe if get_state proves that planning is off.
	if !w.nativeControlScope(c) || !builtin && c.text != "/plan off" {
		if name == "plan" {
			w.clearQueue()
			w.notifyPlanReset()
		}
		w.endNativeControl(c)
		w.mark(c.inbox, store.InboxCancelled)
		w.say(w.tr(i18n.Msg.NativeControlUnavailable))
		return
	}
	if !w.consumeFinalAction() {
		w.endNativeControl(c)
		return
	}
	if !w.mark(c.inbox, store.InboxSubmitted) {
		w.endNativeControl(c)
		return
	}
	c.phase = "prompt"
	w.startOperation("native_control", c.client, func(context.Context) (json.RawMessage, error) {
		ctx, cancel := context.WithTimeout(c.ctx, 15*time.Second)
		defer cancel()
		if builtin {
			ack, _, err := c.client.CallGuarded(ctx, c.client.ReserveRequestID(), "prompt", map[string]any{"message": c.text}, func() error {
				catalog := c.client.CommandCatalog()
				if catalog.Epoch != c.epoch || catalog.SessionID != c.sessionID || !catalog.HasBuiltinCommand(name) {
					return errControlWithdrawn
				}
				return nil
			})
			if name != "plan" || err != nil {
				return ack, err
			}
			if !localControlAck(ack) {
				return nil, nil
			}
		}
		return c.client.Call(ctx, "get_state", nil)
	}, 0, "", c)
}

func localControlAck(data json.RawMessage) bool {
	var acknowledgment struct {
		AgentInvoked *bool `json:"agentInvoked"`
	}
	err := json.Unmarshal(data, &acknowledgment)
	return err == nil && acknowledgment.AgentInvoked != nil && !*acknowledgment.AgentInvoked
}

func (w *worker) nativeControlFinished(result operationResult) {
	c, ok := result.meta.(*nativeControlRequest)
	if !ok || w.nativeControl != c {
		return
	}
	if c.phase == "catalog" {
		if c.client.CommandCatalog().State == omp.CatalogUnknown {
			w.endNativeControl(c)
			w.mark(c.inbox, store.InboxCancelled)
			w.say(w.tr(i18n.Msg.NativeControlUnavailable))
			return
		}
		w.submitNativeControl(c)
		return
	}
	confirmed := w.nativeControlScope(c) && result.err == nil && !result.cancelled
	choice := c.text == "/plan on" || c.text == "/plan off"
	reset := w.plan.reset
	if confirmed && choice {
		var state struct {
			Session  string `json:"sessionId"`
			Planning *bool  `json:"planModeEnabled"`
		}
		err := json.Unmarshal(result.data, &state)
		confirmed = err == nil && state.Session == c.sessionID && state.Planning != nil && *state.Planning == (c.text == "/plan on")
		if confirmed {
			confirmed = w.confirmPlanChoice(*state.Planning)
		}
	} else if confirmed {
		confirmed = localControlAck(result.data)
	}
	if confirmed {
		if choice && reset {
			w.say(w.tr(i18n.Msg.PlanChoiceConfirmed, c.text))
		}
		w.endNativeControl(c)
		w.mark(c.inbox, store.InboxDone)
		w.touchBinding()
		return
	}
	current := w.client == c.client && w.binding.Generation == c.generation
	uncertain := !errors.Is(result.err, errControlWithdrawn) && (result.err == nil || uncertainOperationOutcome(result.err, result.cancelled))
	if current && choice {
		w.clearQueue()
		if !uncertain {
			w.notifyPlanReset()
		}
	}
	w.endNativeControl(c)
	if uncertain {
		w.mark(c.inbox, store.InboxUncertain)
	} else {
		w.mark(c.inbox, store.InboxCancelled)
	}
	if current && uncertain {
		w.retireTaskRuntime(w.tr(i18n.Msg.NativeControlUnconfirmed))
		return
	}
	if current {
		w.say(w.tr(i18n.Msg.NativeControlUnconfirmed))
	}
}

func (w *worker) stopNativeControl(notice string) {
	if w.steerFence.goal != nil || w.steerFence.run != nil {
		w.cancelNativeControl()
		w.requestAbort(notice)
		return
	}
	// Preserve autonomous and steered owners' existing shutdown boundaries.
	if w.research.control != nil || w.research.root || w.research.enabled || w.research.disablePending {
		w.handleResearchStop()
		return
	}
	if w.steerFence.active {
		w.stopSteeredRoot()
		return
	}
	w.completeAbort(true, notice)
}
