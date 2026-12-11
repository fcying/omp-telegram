package bridge

import (
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"omp-telegram/internal/omp"
	"omp-telegram/internal/store"
	"omp-telegram/internal/telegram"
)

func TestGoalSteerAdmissionClosesAtOwnershipBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name string
		goal goalRoot
		want bool
	}{
		{name: "unstarted"},
		{name: "live", goal: goalRoot{started: true}, want: true},
		{name: "completed while answering", goal: goalRoot{started: true, completedAt: 1}},
		{name: "ended", goal: goalRoot{started: true, runEnded: true}},
		{name: "closing", goal: goalRoot{started: true, steeringClosed: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &worker{
				client:           &omp.Client{},
				runtimeLifecycle: runtimeLifecycle{runtime: runtimeConnected},
				taskState:        taskState{active: 1},
				steerFence:       steerFence{active: true, goal: &tc.goal},
			}
			if got := w.canSteer(); got != tc.want {
				t.Fatalf("canSteer = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestClosedGoalRequeuesDeferredTextWithReplyAndFIFO(t *testing.T) {
	w := &worker{
		client:     &omp.Client{},
		taskState:  taskState{active: 1},
		steerFence: steerFence{active: true, goal: &goalRoot{started: true, completedAt: 1}},
		queue:      []queued{{id: 2}, {id: 4}, {id: 6}},
	}
	for _, id := range []int64{3, 5} {
		msg := &telegram.Message{
			From:           &telegram.User{ID: 7},
			MessageID:      100 + id,
			ReplyToMessage: &telegram.Message{Text: "quoted text"},
		}
		w.deferredSteers = append(w.deferredSteers, deferredSteer{
			input:  incoming{id: id, msg: msg},
			prompt: preparePromptText(msg, "independent work"),
			text:   "independent work",
			owner:  steerRequest{rootID: w.active, clientID: w.client.ID()},
		})
	}
	// Closing must preserve the text even when dispatching a steer would
	// still be blocked by another operation.
	w.rpcOperationActive = true
	w.dispatchDeferredSteers()
	var ids []int64
	for _, q := range w.queue {
		ids = append(ids, q.id)
		if q.id == 3 || q.id == 5 {
			msg := &telegram.Message{ReplyToMessage: &telegram.Message{Text: "quoted text"}}
			if q.kind != queuedPrompt || q.text != preparePromptText(msg, "independent work") ||
				q.displayText != "independent work" || q.user != 7 || q.replyTo != 100+q.id {
				t.Errorf("deferred inbox %d lost its prompt or reply: %+v", q.id, q)
			}
		}
	}
	if !slices.Equal(ids, []int64{2, 3, 4, 5, 6}) || len(w.deferredSteers) != 0 || len(w.steers) != 0 {
		t.Fatalf("pending FIFO = %v, deferred = %d, submitted steers = %d", ids, len(w.deferredSteers), len(w.steers))
	}
}

func TestGoalSteerGraceAllowsReceiptBeforeReprobe(t *testing.T) {
	db, err := store.Open(t.TempDir())
	requireStoreOK(t, err)
	t.Cleanup(func() { requireStoreOK(t, db.Close()) })
	const inboxID = 2
	u := update(inboxID, 11, "steer")
	raw, err := json.Marshal(u)
	requireStoreOK(t, err)
	requireStoreOK(t, db.Accept(inboxID, raw))
	requireStoreOK(t, db.Submit(inboxID, u.Message.MessageID))
	w := &worker{
		b:          &Bridge{db: db},
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		client:     &omp.Client{},
		taskState:  taskState{active: 1},
		steerFence: steerFence{active: true, goal: &goalRoot{accepted: true, started: true}},
		steers:     map[string]steerRequest{"9": {inboxID: inboxID, rootID: 1}},
	}
	now := time.Unix(100, 0)
	if w.steeredProbeReady(now) {
		t.Fatal("started a settlement probe before the goal yielded")
	}
	w.steerFence.terminalSeen = true
	w.rpcOperationActive = true
	if w.steeredProbeReady(now) {
		t.Fatal("started a settlement probe ahead of the steer acknowledgment")
	}
	w.rpcOperationActive = false
	if !w.steeredProbeReady(now) {
		t.Fatal("yielded goal could not probe while awaiting a receipt")
	}
	if w.steerFence.goalSteerReceiptsExpired(now) || w.steeredProbeReady(now.Add(goalSteerReceiptGrace/2)) {
		t.Fatal("first idle snapshot did not give the steer its receipt grace")
	}
	if !w.steeredProbeReady(now.Add(goalSteerReceiptGrace)) {
		t.Fatal("the grace deadline would not wake a fresh settlement probe")
	}
	// Keep the new probe in flight when the receipt arrives; the receipt still
	// wins, and the snapshot must not subsequently expire this ticket.
	w.steerFence.probeCancel = func() {}
	w.steerResult(rpcEvent{ID: "9", Status: "completed"})
	if state := queueState(t, w, inboxID); state != "done" || len(w.steers) != 0 {
		t.Fatalf("receipt lost during settlement: inbox state = %q, outstanding = %d", state, len(w.steers))
	}
}

func TestNewGoalRunRejectsOldSettlementProbe(t *testing.T) {
	w := &worker{
		client:    &omp.Client{},
		taskState: taskState{active: 1},
		steerFence: steerFence{
			active: true, goal: &goalRoot{accepted: true, started: true},
			terminalSeen: true, receiptDeadline: time.Unix(100, 0),
		},
	}
	old := steerProbeResult{client: w.client, rootID: w.active, revision: w.steerFence.revision, settled: true}
	w.newSteeredRun()
	w.steeredQuiescenceFinished(old)
	if w.active != 1 || w.steerFence.settled || !w.steerFence.receiptDeadline.IsZero() {
		t.Fatal("the previous run's idle snapshot survived the next goal run")
	}
}
