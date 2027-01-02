package bridge

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/telegram"
)

func TestPauseIdlePinsProcessUntilContinue(t *testing.T) {
	w, _, trace := nativeWorker(t, "fast")
	nativeCatalogReady(t, w)
	client := w.client
	w.b.cfg.IdleTimeout = time.Minute
	nativeInput(t, w, 10, "/pause", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 10) == "done" })
	w.releaseIdleRuntime(time.Now().Add(12 * time.Hour))
	if w.client != client || w.canReleaseRuntime() || !w.pause.active() {
		t.Fatal("idle release discarded a paused process")
	}
	nativeInput(t, w, 11, "work after pause", false)
	nativeInput(t, w, 12, "/status", false)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() })
	if !strings.Contains(nativeOutputs(t, w), "OMP: connected | Paused:") || queueState(t, w, 11) != "pending" || researchTraceCount(trace, "prompt", "work after pause") != 0 {
		t.Fatal("status lost the pause or released waiting work")
	}
	nativeInput(t, w, 13, "/pause off", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 11) == "done" && !w.rpcOperationActive })
	if w.pause.blocked() || w.client != client || researchTraceCount(trace, "prompt", "work after pause") != 1 {
		t.Fatal("continue did not release the original input exactly once")
	}
}

func TestPauseGoalStopAndRuntimeReplacement(t *testing.T) {
	w, trace := goalFixture(t, "running")
	fixtureStartGoal(t, w)
	client := w.client
	nativeInput(t, w, 101, "/pause on", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
	nativeInput(t, w, 102, "waiting during pause", false)
	w.probeStuckTask(time.Now().Add(12 * time.Hour))
	if w.idleProbe.cancel != nil || w.active != 100 || !w.pause.active() || queueState(t, w, 102) != "pending" || len(w.queue) != 1 {
		t.Fatal("paused goal was reclaimed or consumed a new message")
	}
	nativeInput(t, w, 103, "/stop", false)
	nativeUntil(t, w, func() bool { return !w.taskActive() && w.client == nil })
	if w.pause.blocked() || queueState(t, w, 102) != "cancelled" {
		t.Fatal("Stop retained the process pause or queued work")
	}
	nativeInput(t, w, 104, "new input", false)
	w.pauseFinished(pauseResult{client: client, paused: true})
	nativeUntil(t, w, func() bool { return queueState(t, w, 104) == "done" })
	if w.client == client || w.pause.active() || researchTraceCount(trace, "prompt", "waiting during pause") != 0 || researchTraceCount(trace, "prompt", "new input") != 1 {
		t.Fatal("retired pause affected replacement session")
	}
}

func TestPauseProgressRefreshesAfterLateReceipt(t *testing.T) {
	w, f := progressStopWorker(t)
	w.b.cfg.StatusBar.Progress = [][]string{}
	flush := func() previewResult {
		t.Helper()
		w.flushPreview()
		if !w.previewBusy {
			t.Fatal("unchanged text suppressed a new pause keyboard")
		}
		select {
		case p := <-w.previewResult:
			requireStoreOK(t, p.err)
			return p
		case <-time.After(5 * time.Second):
			t.Fatal("progress request did not finish")
			return previewResult{}
		}
	}
	pending := flush()
	id := pending.id
	token := pending.stopToken
	for range 2 {
		// Deliver the old send, then an old edit, after a whole pause cycle.
		w.applyPause(true, w.pause.through)
		w.applyPause(false, w.pause.through)
		w.previewFinished(pending)
		next := flush()
		buttons := pickerButtons(t, f)
		if next.id != id || next.created || next.text != pending.text || len(buttons) != 3 || buttons[2]["callback_data"] != w.pauseButton(token).CallbackData {
			t.Fatal("progress failed to replace only the stale pause keyboard")
		}
		pending = next
	}
	w.previewFinished(pending)
	w.flushPreview()
	if w.previewBusy {
		t.Fatal("already current keyboard was edited again")
	}
	data := pickerButtons(t, f)[2]["callback_data"].(string)
	w.callback(&telegram.CallbackQuery{ID: "refreshed", Data: data, From: telegram.User{ID: 7}, Message: &telegram.Message{MessageID: id, Chat: telegram.Chat{ID: w.key.chat}, MessageThreadID: w.key.thread}})
	nativeUntil(t, w, func() bool { return w.pause.active() && w.pause.cancel == nil })
}

func TestPauseProgressControls(t *testing.T) {
	w, f, stop, messageID := activeProgressStop(t)
	token, _ := stopConfirmation(t, w, stop)
	button := func(label string) string {
		t.Helper()
		buttons := pickerButtons(t, f)
		for _, b := range buttons {
			if b["text"] == label {
				return b["callback_data"].(string)
			}
		}
		t.Fatalf("missing %s button", label)
		return ""
	}
	click := func(user int64, data string) {
		w.callback(&telegram.CallbackQuery{ID: "pause", Data: data, From: telegram.User{ID: user}, Message: &telegram.Message{MessageID: int64(messageID), Chat: telegram.Chat{ID: w.key.chat}, MessageThreadID: w.key.thread}})
	}
	pause := button("Pause")
	click(8, pause)
	if w.pause.blocked() {
		t.Fatal("non-owner paused the task")
	}
	click(7, pause)
	nativeUntil(t, w, func() bool { return w.pause.cancel == nil })
	if w.progressStatus() != w.tr(i18n.Pause.Paused) || w.previewStopToken != token {
		t.Fatal("pause did not keep the active Stop token")
	}
	w.flushPreview()
	select {
	case p := <-w.previewResult:
		w.previewFinished(p)
	case <-time.After(5 * time.Second):
		t.Fatal("no paused progress edit")
	}
	resume := button("Continue")
	click(7, pause)
	if w.pause.cancel != nil {
		t.Fatal("stale Pause button toggled the state")
	}
	click(7, resume)
	nativeUntil(t, w, func() bool { return !w.pause.blocked() })
	click(7, pause)
	if w.pause.blocked() || !w.taskRunning() || w.previewStopToken != token {
		t.Fatal("old click was reused after continue")
	}
}

func TestPauseLostAckConfirmsBeforeDispatch(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_HOLD_RPC", "set_paused")
	t.Setenv("OMP_TELEGRAM_FIXTURE_PAUSE_CHECK", "on")
	w, _, trace := nativeWorker(t, "fast")
	nativeCatalogReady(t, w)
	client := w.client
	nativeInput(t, w, 10, "/pause on", false)
	nativeInput(t, w, 11, "queued while confirming", false)
	select {
	case result := <-w.pause.results:
		w.pauseFinished(result)
	case <-time.After(12 * time.Second):
		t.Fatal("lost ACK did not trigger a bounded read")
	}
	w.dispatch()
	if !w.pause.active() || w.canReleaseRuntime() || queueState(t, w, 10) != "done" || queueState(t, w, 11) != "pending" ||
		researchTraceCount(trace, "set_paused", "true") != 1 || researchTraceCount(trace, "pause_check", "on") != 1 {
		t.Fatal("lost ACK released the queue, retried the mutation or lost the confirmed pause")
	}
	nativeInput(t, w, 12, "/pause off", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 11) == "done" })
	if w.client != client || researchTraceCount(trace, "prompt", "queued while confirming") != 1 {
		t.Fatal("confirmed continuation did not release the original input once")
	}
}

func TestPauseReadbackAndEventOrdering(t *testing.T) {
	for _, mode := range []string{"missing", "rejected", "off", "event", "newer-event"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PAUSE_CHECK", mode)
			w, _, trace := nativeWorker(t, "fast")
			nativeCatalogReady(t, w)
			nativeInput(t, w, 10, "/pause on", false)
			if mode == "newer-event" {
				waitFixtureRPCTrace(t, trace, "pause_check", mode)
				nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{"type": "paused_changed", "paused": false}})
				researchEventBarrier(t, w)
			}
			nativeUntil(t, w, func() bool { return w.pause.cancel == nil && w.rpcEventsConsumed >= w.client.QueuedEventSequence() })
			if researchTraceCount(trace, "pause_check", mode) != 1 || researchTraceCount(trace, "set_paused", "true") != 1 || strings.Contains(nativeOutputs(t, w), "PRIVATE") {
				t.Fatal("wrong confirmation count or leaked diagnostics")
			}
			switch mode {
			case "missing", "rejected":
				if !w.pause.unknown || w.canReleaseRuntime() || queueState(t, w, 10) != "uncertain" || !strings.Contains(nativeOutputs(t, w), "Could not confirm") || w.pauseButton("token").Text != w.tr(i18n.Pause.ContinueButton) {
					t.Fatal("inconclusive readback released a possibly paused process")
				}
				nativeInput(t, w, 11, "waiting for confirmation", false)
				nativeInput(t, w, 12, "/pause", false)
				if queueState(t, w, 11) != "pending" || queueState(t, w, 12) != "cancelled" {
					t.Fatal("unknown state allowed dispatch or an implicit toggle")
				}
				if mode == "missing" {
					nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{"type": "paused_changed", "paused": true}})
					nativeUntil(t, w, func() bool { return !w.pause.unknown })
					if !w.pause.active() || queueState(t, w, 11) != "pending" {
						t.Fatal("late pause event released pending input")
					}
				}
				nativeInput(t, w, 13, "/pause off", false)
				nativeUntil(t, w, func() bool { return queueState(t, w, 11) == "done" })
			case "event":
				if !w.pause.active() || w.pause.unknown {
					t.Fatal("an observed pause was lost on failed readback")
				}
			default:
				if w.pause.blocked() || queueState(t, w, 10) != "uncertain" {
					t.Fatal("an older or contradicted pause won over confirmed running state")
				}
				nativeInput(t, w, 11, "not paused", false)
				nativeUntil(t, w, func() bool { return queueState(t, w, 11) == "done" })
			}
		})
	}
}

func TestPauseUnknownWriterAndReadbackTimeout(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_PAUSE_CHECK", "missing")
	w, _, trace := nativeWorker(t, "fast")
	nativeCatalogReady(t, w)
	researchEventBarrier(t, w)
	nativeInput(t, w, 10, "/pause on", false)
	nativeUntil(t, w, func() bool { return w.pause.cancel == nil })
	through := w.pause.through
	if !w.pause.unknown || through == 0 || queueState(t, w, 10) != "uncertain" {
		t.Fatal("first inconclusive control did not retain its nonzero event boundary")
	}
	nativeInput(t, w, 11, "waiting for resume", false)
	// Occupy the actual client writer across both deadlines. The test-only
	// request is withdrawn before any frame can be written.
	client := w.client
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = client.CallGuarded(w.ctx, client.ReserveRequestID(), "get_state", nil, func() error {
			close(entered)
			select {
			case <-release:
			case <-w.ctx.Done():
			}
			return errControlWithdrawn
		})
	}()
	func() {
		defer func() { close(release); <-done }()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("fixture did not acquire the RPC writer")
		}
		nativeInput(t, w, 12, "/pause off", false)
		select {
		case result := <-w.pause.results:
			w.pauseFinished(result)
		case <-time.After(13 * time.Second):
			t.Fatal("pause writer and readback did not respect their deadlines")
		}
		w.dispatch()
		output := nativeOutputs(t, w)
		if !w.pause.unknown || w.pause.through != through || queueState(t, w, 12) != "uncertain" || queueState(t, w, 11) != "pending" ||
			strings.Count(output, w.tr(i18n.Pause.Unconfirmed)) != 2 || strings.Contains(output, w.tr(i18n.Pause.Off)) || researchTraceCount(trace, "set_paused", "false") != 0 {
			t.Fatal("a timed-out control borrowed the old pause state or released pending work")
		}
	}()
	nativeInput(t, w, 13, "/pause off", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 11) == "done" })
	if queueState(t, w, 13) != "done" || researchTraceCount(trace, "set_paused", "false") != 1 || researchTraceCount(trace, "prompt", "waiting for resume") != 1 {
		t.Fatal("explicit resume replayed a timed-out write or lost waiting work")
	}
}

func TestPauseZeroBoundaryRequiresWriterAdmission(t *testing.T) {
	w, _, _ := nativeWorker(t, "fast")
	nativeCatalogReady(t, w)
	for _, tc := range []struct {
		id      int64
		entered bool
		want    string
	}{{10, false, "uncertain"}, {11, true, "done"}} {
		u := update(tc.id, 11, "/pause on")
		raw, err := json.Marshal(u)
		requireStoreOK(t, err)
		requireStoreOK(t, w.b.db.Accept(tc.id, raw))
		w.mark(tc.id, "submitted")
		w.pause.inbox, w.pause.cancel = tc.id, func() {}
		// Only an admitted write can use the first event to confirm a lost ACK.
		w.event([]byte(`{"type":"paused_changed","paused":true}`))
		w.pauseFinished(pauseResult{client: w.client, guardEntered: tc.entered, paused: true})
		if queueState(t, w, tc.id) != tc.want || !w.pause.active() {
			t.Fatalf("incorrect pause outcome at boundary zero, admitted=%t", tc.entered)
		}
	}
}

func TestPauseUnknownCannotConfirmFromStaleState(t *testing.T) {
	w, _, _ := nativeWorker(t, "fast")
	nativeCatalogReady(t, w)
	w.pause.unknown = true
	w.pause.through = 9
	w.pause.inbox = 10
	w.pause.cancel = func() {}
	u := update(10, 11, "/pause off")
	raw, err := json.Marshal(u)
	requireStoreOK(t, err)
	requireStoreOK(t, w.b.db.Accept(10, raw))
	w.mark(10, "submitted")
	off := false
	w.pauseFinished(pauseResult{client: w.client, guardEntered: true, paused: false, observed: &off, through: 8})
	if queueState(t, w, 10) != "uncertain" || !w.pause.blocked() || strings.Contains(nativeOutputs(t, w), w.tr(i18n.Pause.Off)) || !strings.Contains(nativeOutputs(t, w), w.tr(i18n.Pause.Unconfirmed)) {
		t.Fatal("unknown pause was reported as confirmed off")
	}
}

func TestPauseRefusalPreservesTask(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_REJECT_RPC", "set_paused")
	w, _, trace := nativeWorker(t, "fast")
	nativeCatalogReady(t, w)
	fastRoot(t, w)
	client := w.client
	nativeInput(t, w, 101, "/pause on", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "cancelled" })
	if w.client != client || w.pause.blocked() || w.active != 100 || !strings.Contains(nativeOutputs(t, w), "19.9.2") || strings.Contains(nativeOutputs(t, w), "PRIVATE") || researchTraceCount(trace, "prompt", "/pause on") != 0 {
		t.Fatal("unsupported pause changed the task or leaked native diagnostics")
	}
}
