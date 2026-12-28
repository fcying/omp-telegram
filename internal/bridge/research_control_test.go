package bridge

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-telegram/internal/i18n"
	"omp-telegram/internal/telegram"
)

func runResearchActor(t *testing.T, w *worker) (func(int64, string), func()) {
	t.Helper()
	w.input = make(chan incoming, 16)
	stopped := make(chan struct{})
	go func() { defer close(stopped); w.run() }()
	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			w.cancel()
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("research actor did not stop")
			}
		})
	}
	t.Cleanup(shutdown)
	return func(id int64, text string) {
		u := update(id, 11, text)
		raw, err := json.Marshal(u)
		requireStoreOK(t, err)
		requireStoreOK(t, w.b.db.Accept(id, raw))
		w.input <- incoming{id: id, msg: u.Message}
	}, shutdown
}

func researchClearCallback(t *testing.T, w *worker, text string) *telegram.CallbackQuery {
	t.Helper()
	nativeInput(t, w, 100, text, false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
	f := http.DefaultTransport.(*fakeHTTP)
	buttons := resumeButtons(t, f)
	return &telegram.CallbackQuery{ID: "research-control-clear", From: telegram.User{ID: 7},
		Message: &telegram.Message{MessageID: int64(f.messageCount()), MessageThreadID: w.key.thread, Chat: telegram.Chat{ID: w.key.chat}},
		Data:    buttons[0]["callback_data"].(string)}
}

func TestAutoresearchOffPreservesActiveOrdinaryOwnerAndQueue(t *testing.T) {
	for _, staleProof := range []bool{false, true} {
		t.Run(map[bool]string{false: "recorded-off", true: "fresh-mode-query"}[staleProof], func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeInput(t, w, 100, "wait", false)
			researchBarrier(t, w)
			client, binding, root, turn := w.client, w.binding, w.rootRequestID, w.turn
			nativeInput(t, w, 101, "/followup ordinary queued work", false)
			if staleProof {
				nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "unrelated_command"})
				w.commandCatalogUpdated()
				nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			}
			nativeInput(t, w, 102, "/autoresearch off", false)
			if staleProof {
				waitFixtureRPCTrace(t, trace, "entries_waiting", "")
				if w.active != 100 || queueState(t, w, 100) != "submitted" {
					t.Fatal("mode lookup retired an ordinary owner")
				}
				nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
			}
			nativeUntil(t, w, func() bool { return queueState(t, w, 102) == "done" })
			if w.client != client || !sameBindingIdentity(w.binding, binding) || w.rootRequestID != root || w.turn != turn || w.active != 100 ||
				queueState(t, w, 100) != "submitted" || queueState(t, w, 101) != "pending" || w.resumeFailed || w.research.disablePending {
				t.Fatal("off interrupted or changed the ordinary task, session, or deferred queue")
			}
			if researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
				t.Fatal("off was submitted as a busy native prompt or steer")
			}
			nativeRPC(t, w, "fixture_finish_root", nil)
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "root completed" || w.client != client ||
				researchTraceCount(trace, "prompt", "wait") != 1 || researchTraceCount(trace, "prompt", "ordinary queued work") != 1 {
				t.Fatal("ordinary task and queued work did not finish exactly once on their original client")
			}
		})
	}
}

func TestAutoresearchModeLookupAcrossDiscoveryRefresh(t *testing.T) {
	for _, scenario := range []string{"unchanged-discovery", "changed-source", "native-update"} {
		t.Run(scenario, func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			client, binding := w.client, w.binding
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			nativeInput(t, w, 100, "/autoresearch", false)
			waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			if c := w.research.control; c == nil || c.intent != "route" || c.phase != "mode" {
				t.Fatal("toggle did not wait for native mode confirmation")
			}
			switch scenario {
			case "changed-source":
				nativeRPC(t, w, "fixture_catalog_update", map[string]any{
					"sourceName": "autoresearch", "source": "file", "skipUpdate": true,
				})
			case "native-update":
				// An unsolicited update can reload implementations without changing names.
				nativeRPC(t, w, "fixture_catalog_update", nil)
				researchEventBarrier(t, w)
			}
			ctx, cancel := context.WithTimeout(w.ctx, 3*time.Second)
			_, err := client.RefreshCommandCatalog(ctx)
			cancel()
			requireStoreOK(t, err)
			nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
			nativeUntil(t, w, func() bool {
				state := queueState(t, w, 100)
				return state == "done" || state == "cancelled"
			})
			if w.client != client || !sameBindingIdentity(w.binding, binding) {
				t.Fatal("discovery refresh replaced the native session")
			}
			if scenario == "unchanged-discovery" {
				if queueState(t, w, 100) != "done" || w.resumeFailed || !w.research.known || !w.research.enabled || w.taskActive() {
					t.Fatal("unchanged discovery canceled the toggle or lost its confirmed enabled mode")
				}
				if researchTraceCount(trace, "prompt", "/autoresearch") != 1 {
					t.Fatal("unchanged discovery lost or replayed the native toggle")
				}
				return
			}
			nativeUntil(t, w, func() bool { return !w.rpcOperationActive && len(w.rpcOperations) == 0 })
			if queueState(t, w, 100) != "cancelled" || !w.resumeFailed || w.research.known || researchTraceCount(trace, "prompt", "/autoresearch") != 0 {
				t.Fatal("changed discovery or native update admitted input under stale mode evidence")
			}
		})
	}
}

func TestAutoresearchReadOnlyOffPreservesQueuedCompletionAcrossCatalogUpdate(t *testing.T) {
	for _, invalidateCatalog := range []bool{false, true} {
		t.Run(map[bool]string{false: "stable-scope", true: "reader-invalidated-scope"}[invalidateCatalog], func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeInput(t, w, 100, "wait", false)
			researchBarrier(t, w)
			client, binding := w.client, w.binding
			nativeInput(t, w, 101, "/followup preserved work", false)
			nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "first_update"})
			researchEventBarrier(t, w)
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			nativeInput(t, w, 102, "/autoresearch off", false)
			waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			if c := w.research.control; c == nil || c.intent != "off" || c.text != "" {
				t.Fatal("did not enter the read-only off query")
			}
			// Let the reader update the snapshot before the actor consumes the preceding completion.
			nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{
				"type": "agent_end", "isTerminal": true,
				"messages": []any{map[string]any{"role": "assistant", "content": []any{map[string]any{
					"type": "text", "text": "ordinary root final reply",
				}}}},
			}})
			if invalidateCatalog {
				nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "second_update"})
			}
			researchEventBarrier(t, w)
			awaitReplyStatus(t, w)
			if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "ordinary root final reply" || w.taskActive() {
				t.Fatal("read-only off lost the ordinary root completion or final reply")
			}
			if w.client != client || !sameBindingIdentity(w.binding, binding) || queueState(t, w, 101) != "pending" {
				t.Fatal("read-only off changed the runtime, binding or preserved queue")
			}
			if invalidateCatalog {
				if queueState(t, w, 102) != "uncertain" || !w.research.disablePending || !w.resumeFailed {
					t.Fatal("invalidated read-only off did not retain the uncertain control and queue pause")
				}
				nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
				nativeUntil(t, w, func() bool { return !w.rpcOperationActive && len(w.rpcOperations) == 0 })
				if queueState(t, w, 102) != "uncertain" || !w.research.disablePending || !w.resumeFailed || queueState(t, w, 101) != "pending" {
					t.Fatal("stale mode result changed the failed control or released preserved work")
				}
			} else if queueState(t, w, 102) != "submitted" || w.research.disablePending || w.resumeFailed {
				t.Fatal("ordinary completion failed a still-valid read-only off query")
			}
		})
	}
}

func TestAutoresearchRouteScopeFailurePreservesOrdinaryCompletion(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	nativeInput(t, w, 100, "wait", false)
	researchBarrier(t, w)
	client, binding := w.client, w.binding
	nativeInput(t, w, 101, "/followup preserved work", false)
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
	nativeInput(t, w, 102, "/autoresearch next goal", false)
	waitFixtureRPCTrace(t, trace, "entries_waiting", "")
	// The reader sees the catalog update before the actor handles the preceding completion.
	nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{
		"type": "agent_end", "isTerminal": true,
		"messages": []any{map[string]any{"role": "assistant", "content": []any{map[string]any{
			"type": "text", "text": "ordinary root final reply",
		}}}},
	}})
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "updated_command"})
	researchEventBarrier(t, w)
	awaitReplyStatus(t, w)
	if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "ordinary root final reply" || w.taskActive() {
		t.Fatal("route scope failure lost the ordinary task completion or final reply")
	}
	if w.client != client || !sameBindingIdentity(w.binding, binding) || queueState(t, w, 102) != "cancelled" ||
		queueState(t, w, 101) != "pending" || !w.resumeFailed || researchTraceCount(trace, "prompt", "/autoresearch next goal") != 0 {
		t.Fatal("failed route changed the runtime, submitted research or lost the queue pause")
	}
	nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
	nativeUntil(t, w, func() bool { return !w.rpcOperationActive && len(w.rpcOperations) == 0 })
	if queueState(t, w, 102) != "cancelled" || queueState(t, w, 101) != "pending" || !w.resumeFailed || w.client != client {
		t.Fatal("stale route result changed the canceled goal or released preserved work")
	}
}

func TestAutoresearchStartupToggleDisablesWithoutWaitingForRoot(t *testing.T) {
	for _, explicitOff := range []bool{false, true} {
		t.Run(map[bool]string{false: "toggle", true: "off-during-toggle-lookup"}[explicitOff], func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "agent_start"})
			nativeInput(t, w, 100, "/autoresearch continuous goal", false)
			nativeUntil(t, w, func() bool { return w.research.accepted && !w.rpcOperationActive })
			waitFixtureRPCTrace(t, trace, "research_control_waiting", "agent_start")
			nativeInput(t, w, 101, "/autoresearch", false)
			if queueState(t, w, 100) != "submitted" || queueState(t, w, 101) != "pending" {
				t.Fatal("startup toggle did not preserve the native root's completion boundary")
			}
			if explicitOff {
				nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			}
			nativeRPC(t, w, "fixture_research_control_release", nil)
			nativeUntil(t, w, func() bool { return w.research.control != nil })
			lastControl := int64(101)
			if explicitOff {
				waitFixtureRPCTrace(t, trace, "entries_waiting", "")
				nativeInput(t, w, 102, "/autoresearch off", false)
				lastControl = 102
			}
			nativeUntil(t, w, func() bool { return queueState(t, w, lastControl) == "done" })
			researchBarrier(t, w)
			enabled, err := w.client.AutoresearchMode(w.ctx)
			requireStoreOK(t, err)
			toggleState := "done"
			if explicitOff {
				toggleState = "cancelled"
			}
			if enabled || queueState(t, w, 100) != "uncertain" || queueState(t, w, 101) != toggleState ||
				researchTraceCount(trace, "prompt", "/autoresearch") != 0 || researchTraceCount(trace, "prompt", "/autoresearch off") != 1 {
				t.Fatal("startup toggle waited behind or reenabled the autonomous research root")
			}
			nativeInput(t, w, 103, "/followup ordinary work after startup toggle", false)
			nativeUntil(t, w, func() bool { return queueState(t, w, 103) == "done" })
			if researchTraceCount(trace, "prompt", "ordinary work after startup toggle") != 1 {
				t.Fatal("startup toggle did not admit ordinary work after confirmed off")
			}
		})
	}
}

func TestAutoresearchOffCancelsStartupTogglesAndPreservesQueue(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		toggles      int
		agentStarted bool
	}{
		{name: "before-agent-start", toggles: 1},
		{name: "before-agent-start-multiple", toggles: 2},
		{name: "during-toggle-lookup-multiple", toggles: 2, agentStarted: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "agent_start"})
			nativeInput(t, w, 100, "/autoresearch continuous goal", false)
			nativeUntil(t, w, func() bool { return w.research.accepted && !w.rpcOperationActive })
			nativeInput(t, w, 101, "/followup work before startup toggles", false)
			for i := 0; i < scenario.toggles; i++ {
				text := "/autoresearch"
				if i != 0 {
					text += "@fixture_bot"
				}
				nativeInput(t, w, int64(102+i), text, false)
			}
			nativeInput(t, w, 200, "/followup work after startup toggles", false)
			if scenario.agentStarted {
				nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
				nativeRPC(t, w, "fixture_research_control_release", nil)
			}
			send, shutdown := runResearchActor(t, w)
			if scenario.agentStarted {
				waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			}
			send(300, "/autoresearch off")
			waitFor(t, func() bool {
				return queueState(t, w, 300) == "done" && queueState(t, w, 101) == "done" && queueState(t, w, 200) == "done"
			})
			shutdown()
			for i := 0; i < scenario.toggles; i++ {
				if queueState(t, w, int64(102+i)) != "cancelled" {
					t.Fatal("off did not cancel every pending shutdown toggle")
				}
			}
			lastMode := ""
			var prompts []string
			for _, entry := range fixtureRPCTrace(trace) {
				if entry.kind == "autoresearch_mode" {
					lastMode = entry.payload
				}
				if entry.kind == "prompt" && entry.payload != "/session info" {
					prompts = append(prompts, entry.payload)
				}
			}
			if queueState(t, w, 100) != "uncertain" || lastMode != "off" {
				t.Fatal("an old startup toggle reenabled research or off failed to leave native mode disabled")
			}
			if strings.Join(prompts, "\n") != "/autoresearch continuous goal\n/autoresearch off\nwork before startup toggles\nwork after startup toggles" {
				t.Fatalf("off replayed a toggle or changed preserved prompt order: %q", prompts)
			}
			t.Logf("worker.run: toggles=cancelled off=done queued_work=done mode=%s", lastMode)
		})
	}
}

func TestAutoresearchOverlappingReadOnlyOffPreservesOrdinaryTask(t *testing.T) {
	for _, rootFinishes := range []bool{false, true} {
		t.Run(map[bool]string{false: "running-root", true: "completed-root"}[rootFinishes], func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeInput(t, w, 100, "wait", false)
			researchBarrier(t, w)
			client, binding, root, turn := w.client, w.binding, w.rootRequestID, w.turn
			nativeInput(t, w, 101, "/followup ordinary queued work after overlapping off", false)
			nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "unrelated_command"})
			w.commandCatalogUpdated()
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			nativeInput(t, w, 102, "/autoresearch off", false)
			waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			if rootFinishes {
				nativeRPC(t, w, "fixture_finish_root", nil)
				researchEventBarrier(t, w)
				awaitReplyStatus(t, w)
				if queueState(t, w, 100) != "done" {
					t.Fatal("read-only off lost the ordinary root's completion")
				}
			}
			nativeInput(t, w, 103, "/autoresearch off", false)
			if queueState(t, w, 102) != "uncertain" {
				t.Fatal("canceled read-only off was reported complete")
			}
			if w.client != client || !sameBindingIdentity(w.binding, binding) ||
				(!rootFinishes && (w.rootRequestID != root || w.turn != turn || queueState(t, w, 100) != "submitted")) {
				t.Fatal("overlapping read-only off retired or changed the ordinary owner")
			}
			nativeUntil(t, w, func() bool { return len(w.rpcOperations) == 0 && w.rpcOperationActive })
			waitFor(t, func() bool { return researchTraceCount(trace, "entries_waiting", "") == 2 })
			nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
			nativeUntil(t, w, func() bool { return queueState(t, w, 103) == "done" })
			if w.client != client || w.resumeFailed || w.research.disablePending || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
				t.Fatal("overlapping off submitted a native control or retained the queue pause")
			}
			if !rootFinishes {
				nativeRPC(t, w, "fixture_finish_root", nil)
			}
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "root completed" ||
				w.client != client || researchTraceCount(trace, "prompt", "wait") != 1 ||
				researchTraceCount(trace, "prompt", "ordinary queued work after overlapping off") != 1 {
				t.Fatal("overlapping off lost the ordinary reply or replayed work")
			}
		})
	}
}

func TestAutoresearchOffReplacingRoutePreservesOrdinaryTask(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		rootFinishes, staleProof bool
	}{
		{name: "running-root-recorded-off"},
		{name: "running-root-fresh-query", staleProof: true},
		{name: "completed-root-recorded-off", rootFinishes: true},
		{name: "completed-root-fresh-query", rootFinishes: true, staleProof: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeInput(t, w, 100, "wait", false)
			researchBarrier(t, w)
			client, binding, root, turn := w.client, w.binding, w.rootRequestID, w.turn
			nativeInput(t, w, 101, "/followup preserved work after route", false)
			if tc.staleProof {
				nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "unrelated_command"})
				w.commandCatalogUpdated()
			}
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			nativeInput(t, w, 102, "/autoresearch next goal", false)
			waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			if tc.rootFinishes {
				nativeRPC(t, w, "fixture_finish_root", nil)
				researchEventBarrier(t, w)
				awaitReplyStatus(t, w)
				if queueState(t, w, 100) != "done" {
					t.Fatal("route lookup lost the ordinary root's completion")
				}
			}
			nativeInput(t, w, 103, "/autoresearch off", false)
			if queueState(t, w, 102) != "cancelled" || w.client != client || !sameBindingIdentity(w.binding, binding) ||
				(!tc.rootFinishes && (w.rootRequestID != root || w.turn != turn || queueState(t, w, 100) != "submitted")) {
				t.Fatal("off replacing a read-only route changed the ordinary owner or failed to cancel the goal")
			}
			if tc.staleProof || tc.rootFinishes {
				nativeUntil(t, w, func() bool { return len(w.rpcOperations) == 0 && w.rpcOperationActive })
				waitFor(t, func() bool { return researchTraceCount(trace, "entries_waiting", "") == 2 })
			}
			nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
			nativeUntil(t, w, func() bool {
				return queueState(t, w, 103) == "done" && !w.rpcOperationActive && len(w.rpcOperations) == 0
			})
			if w.client != client || w.resumeFailed || w.research.disablePending || queueState(t, w, 102) != "cancelled" ||
				researchTraceCount(trace, "prompt", "/autoresearch next goal") != 0 || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
				t.Fatal("stale route result or replacing off submitted a native control or left the queue paused")
			}
			if !tc.rootFinishes {
				nativeRPC(t, w, "fixture_finish_root", nil)
			}
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "root completed" ||
				w.client != client || researchTraceCount(trace, "prompt", "wait") != 1 ||
				researchTraceCount(trace, "prompt", "preserved work after route") != 1 {
				t.Fatal("off replacing a route lost the ordinary reply or replayed preserved work")
			}
		})
	}
}

func TestAutoresearchSlowControlsRemainPreemptible(t *testing.T) {
	for _, intent := range []string{"off", "clear"} {
		for _, phase := range []string{"get_state", "idle", "get_entries", "prompt", "result", "postmode"} {
			for _, interrupt := range []string{"/stop", "/close"} {
				t.Run(intent+"/"+phase+"/"+interrupt, func(t *testing.T) {
					t.Setenv("OMP_TELEGRAM_FIXTURE_AUTORESEARCH_MODE", "on")
					w, _, trace := researchWorker(t, "autoresearch")
					var clear *telegram.CallbackQuery
					if intent == "clear" {
						clear = researchClearCallback(t, w, "/autoresearch clear --force --keep-tree")
					} else {
						// Admission acquires the exact persisted owner without starting an agent.
						nativeInput(t, w, 100, "/session pin", false)
						nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
					}
					client := w.client
					waitKind, waitPhase := "research_control_waiting", phase
					switch phase {
					case "get_entries":
						nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
						waitKind, waitPhase = "entries_waiting", ""
					case "idle":
						nth := 2
						if intent == "clear" {
							nth = 3
						}
						nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "get_state", "nth": nth})
						waitPhase = "get_state"
					case "postmode":
						nth := 3
						if intent == "clear" {
							nth = 4
						}
						nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "get_state", "nth": nth})
						waitPhase = "get_state"
					default:
						nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": phase})
					}
					if intent == "clear" {
						w.callback(clear)
					} else {
						nativeInput(t, w, 101, "/autoresearch off", false)
					}
					send, shutdown := runResearchActor(t, w)
					waitFixtureRPCTrace(t, trace, waitKind, waitPhase)
					send(102, "/followup do not run after canceled control")
					send(103, interrupt)
					waitFor(t, func() bool { return queueState(t, w, 103) == "done" && queueState(t, w, 102) == "cancelled" })
					select {
					case <-client.Done():
					case <-time.After(time.Second):
						t.Fatal("Stop/close did not retire a runtime with a held research control")
					}
					if intent == "off" && queueState(t, w, 101) != "uncertain" {
						t.Fatal("canceled off was reported complete")
					}
					if researchTraceCount(trace, "prompt", "do not run after canceled control") != 0 {
						t.Fatal("canceled control admitted queued work")
					}
					shutdown()
					if researchTraceCount(trace, "prompt", "/autoresearch off") > 1 || researchTraceCount(trace, "autoresearch_clear", "clear --force --keep-tree") > 1 {
						t.Fatal("Stop/close implicitly replayed the canceled native control")
					}
				})
			}
		}
	}
}

func TestAutoresearchLocalCompletionRequiresAcceptanceAndFencesOldResults(t *testing.T) {
	w, command, trace := researchWorker(t, "autoresearch")
	nativeInput(t, w, 100, "/autoresearch", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
	nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "prompt"})
	nativeInput(t, w, 101, "/autoresearch off", false)
	nativeUntil(t, w, func() bool { return w.research.control != nil && w.research.control.completed })
	old := w.research.control
	command("/close")
	callback := waitOperation(t, w)
	w.operationReturned(callback)
	nativeInput(t, w, 102, "/autoresearch off", false)
	nativeUntil(t, w, func() bool { return !w.research.disablePending && !w.resumeFailed && !w.controlInProgress() })
	command("/close")
	command("/new " + t.TempDir())
	nativeCatalogReady(t, w)
	before := nativeOutputs(t, w)
	w.operationFinished(callback)
	w.event([]byte(`{"type":"prompt_result","id":"` + old.requestID + `","status":"completed","agentInvoked":false,"sessionSettled":true}`))
	if nativeOutputs(t, w) != before || w.research.control != nil || w.research.enabled {
		t.Fatal("retired control callback/result affected the replacement scope")
	}
	if researchTraceCount(trace, "prompt", "/autoresearch off") != 2 {
		t.Fatal("control count differs from the two explicit off requests")
	}
}

func TestAutoresearchScopeUpdatesDuringLocalResultWaitStayInActor(t *testing.T) {
	for _, sessionChange := range []bool{false, true} {
		t.Run(map[bool]string{false: "catalog", true: "session"}[sessionChange], func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_AUTORESEARCH_MODE", "on")
			w, _, trace := researchWorker(t, "autoresearch")
			clear := researchClearCallback(t, w, "/autoresearch clear --force --keep-tree")
			nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "result"})
			w.callback(clear)
			nativeUntil(t, w, func() bool { return w.research.control != nil && w.research.control.phase == "completion" })
			oldID := w.research.control.requestID
			fields := map[string]any{"sourceName": "autoresearch", "source": "unknown"}
			if sessionChange {
				fields = map[string]any{"newSession": true}
			}
			nativeRPC(t, w, "fixture_catalog_update", fields)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if !w.resumeFailed || w.client != nil {
				t.Fatal("scope update was stolen during local result wait or the invalid control retained its runtime")
			}
			before := nativeOutputs(t, w)
			w.event([]byte(`{"type":"prompt_result","id":"` + oldID + `","status":"completed","agentInvoked":false,"sessionSettled":true}`))
			if nativeOutputs(t, w) != before || researchTraceCount(trace, "autoresearch_clear", "clear --force --keep-tree") != 1 {
				t.Fatal("old result released or replayed a scope-invalid clear")
			}
		})
	}
}

func TestAutoresearchResultWaitDispatchesUnrelatedEventsAndMatchesRequest(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_AUTORESEARCH_MODE", "on")
	w, _, trace := researchWorker(t, "autoresearch")
	clear := researchClearCallback(t, w, "/autoresearch clear --force --keep-tree")
	nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "result"})
	w.callback(clear)
	nativeUntil(t, w, func() bool { return w.research.control != nil && w.research.control.phase == "completion" })
	id := w.research.control.requestID
	nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{
		"type": "prompt_result", "id": id + "old", "status": "completed", "agentInvoked": false, "sessionSettled": true,
	}})
	nativeRPC(t, w, "fixture_research_control_event", map[string]any{"event": map[string]any{"type": "auto_retry_start"}})
	nativeUntil(t, w, func() bool { return w.progress.Retrying })
	if w.research.control == nil || w.research.control.completed {
		t.Fatal("an unrelated event or request completed the local control or stole actor event dispatch")
	}
	nativeRPC(t, w, "fixture_research_control_release", nil)
	nativeUntil(t, w, func() bool { return !w.controlInProgress() })
	if w.resumeFailed || researchTraceCount(trace, "autoresearch_clear", "clear --force --keep-tree") != 1 {
		t.Fatal("correlated completed local control failed to confirm clear exactly once")
	}
}

func TestAutoresearchIncompleteLocalResultsRemainUncertain(t *testing.T) {
	for _, fields := range []map[string]any{
		{"status": "aborted"}, {"status": "missing"}, {"agentInvoked": true},
		{"agentInvoked": "missing"}, {"sessionSettled": false}, {"sessionSettled": "missing"},
	} {
		name, err := json.Marshal(fields)
		requireStoreOK(t, err)
		t.Run(string(name), func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_AUTORESEARCH_MODE", "on")
			w, _, trace := researchWorker(t, "autoresearch")
			clear := researchClearCallback(t, w, "/autoresearch clear --force --keep-tree")
			nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "result"})
			w.callback(clear)
			nativeUntil(t, w, func() bool { return w.research.control != nil && w.research.control.phase == "completion" })
			nativeRPC(t, w, "fixture_research_control_release", fields)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			if !w.resumeFailed || !w.research.disablePending || w.client != nil ||
				researchTraceCount(trace, "autoresearch_clear", "clear --force --keep-tree") != 1 {
				t.Fatal("incomplete/nonlocal result claimed success, retained the runtime, or replayed destruction")
			}
		})
	}
}

func TestAutoresearchRoutingLookupCanBeStoppedBeforeConfirmationOrPrompt(t *testing.T) {
	for _, text := range []string{"/autoresearch", "/autoresearch a new goal", "/autoresearch clear --force --keep-tree"} {
		for _, phase := range []string{"get_state", "get_entries"} {
			for _, interrupt := range []string{"/stop", "/close"} {
				t.Run(text+"/"+phase+"/"+interrupt, func(t *testing.T) {
					w, _, trace := researchWorker(t, "autoresearch")
					waitKind, waitPhase := "research_control_waiting", phase
					if phase == "get_entries" {
						nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
						waitKind, waitPhase = "entries_waiting", ""
					} else {
						nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": phase})
					}
					client := w.client
					send, shutdown := runResearchActor(t, w)
					send(100, text)
					waitFixtureRPCTrace(t, trace, waitKind, waitPhase)
					send(101, interrupt)
					waitFor(t, func() bool { return queueState(t, w, 101) == "done" && queueState(t, w, 100) == "cancelled" })
					select {
					case <-client.Done():
					case <-time.After(time.Second):
						t.Fatal("routing lookup blocked Stop/close")
					}
					shutdown()
					if researchTraceCount(trace, "prompt", text) != 0 || len(w.confirms) != 0 {
						t.Fatal("canceled routing lookup submitted a prompt or produced a destructive confirmation")
					}
				})
			}
		}
	}
}

func holdAutoresearchToggleAck(t *testing.T, w *worker) {
	t.Helper()
	nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": "prompt"})
	nativeInput(t, w, 100, "/autoresearch", false)
	// The fixture holds the ACK but emits the correlated local result first.
	// Wait for its arrival, not for replay, which must wait for the ACK.
	nativeUntil(t, w, func() bool {
		p := w.pendingSubmission
		if p == nil || len(p.held) == 0 {
			return false
		}
		var e rpcEvent
		err := json.Unmarshal(p.held[len(p.held)-1], &e)
		requireStoreOK(t, err)
		return e.Type == "prompt_result" && e.ID == w.rootRequestID
	})
}

func TestAutoresearchToggleResultWaitsForAcceptance(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	holdAutoresearchToggleAck(t, w)
	if queueState(t, w, 100) != "submitted" || w.research.accepted || w.research.enabled {
		t.Fatal("local toggle result completed the submission before acceptance")
	}
	nativeRPC(t, w, "fixture_research_control_release", nil)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
	if !w.research.known || !w.research.enabled || w.taskActive() || researchTraceCount(trace, "prompt", "/autoresearch") != 1 {
		t.Fatal("accepted local toggle lost its recorded mode or replayed the command")
	}
}

func TestAutoresearchOffModeFailurePreservesOrdinaryTask(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	nativeInput(t, w, 100, "wait", false)
	researchBarrier(t, w)
	client, root := w.client, w.rootRequestID
	nativeInput(t, w, 101, "/followup work held after failed mode lookup", false)
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "unrelated_command"})
	w.commandCatalogUpdated()
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "error"})
	nativeInput(t, w, 102, "/autoresearch off", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 102) == "uncertain" })
	if w.client != client || w.rootRequestID != root || w.active != 100 || queueState(t, w, 100) != "submitted" {
		t.Fatal("failed read-only mode lookup interrupted the ordinary task")
	}
	if !w.resumeFailed || !w.research.disablePending || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
		t.Fatal("failed mode lookup submitted off or admitted future work")
	}
	nativeRPC(t, w, "fixture_finish_root", nil)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
	if researchBody(t, w, 100) != "root completed" || queueState(t, w, 101) != "pending" ||
		researchTraceCount(trace, "prompt", "work held after failed mode lookup") != 0 {
		t.Fatal("failed off lost the ordinary result or dispatched paused work")
	}
}

func TestAutoresearchOffRetryPreservesOrdinaryTaskAndUnpausesQueue(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	nativeInput(t, w, 100, "wait", false)
	researchBarrier(t, w)
	client, binding, root, turn := w.client, w.binding, w.rootRequestID, w.turn
	nativeInput(t, w, 101, "/followup ordinary work after retry", false)
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "unrelated_command"})
	w.commandCatalogUpdated()
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "error"})
	for _, id := range []int64{102, 103} {
		nativeInput(t, w, id, "/autoresearch off", false)
		nativeUntil(t, w, func() bool { return queueState(t, w, id) == "uncertain" })
		if w.client != client || w.active != 100 || queueState(t, w, 100) != "submitted" ||
			queueState(t, w, 101) != "pending" || !w.resumeFailed || !w.research.disablePending {
			t.Fatal("failed off retry interrupted ordinary work or removed the queue pause")
		}
	}
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": ""})
	nativeInput(t, w, 104, "/autoresearch off", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 104) == "done" })
	if w.client != client || !sameBindingIdentity(w.binding, binding) || w.rootRequestID != root || w.turn != turn ||
		w.active != 100 || queueState(t, w, 100) != "submitted" || queueState(t, w, 101) != "pending" ||
		w.resumeFailed || w.research.disablePending || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
		t.Fatal("confirmed mode-off retry changed the ordinary owner or failed to unpause its queue")
	}
	nativeRPC(t, w, "fixture_finish_root", nil)
	nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
	if queueState(t, w, 100) != "done" || researchBody(t, w, 100) != "root completed" ||
		w.client != client || researchTraceCount(trace, "prompt", "wait") != 1 ||
		researchTraceCount(trace, "prompt", "ordinary work after retry") != 1 {
		t.Fatal("off retry lost the ordinary reply or replayed submitted work")
	}
}

const researchContinuationID = "bbbbbbbb-2222-4222-8222-222222222222"

func researchContinuationFile(t *testing.T, w *worker, scenario string) string {
	t.Helper()
	id, headerID, cwd, parent := researchContinuationID, researchContinuationID, w.binding.Workspace, w.binding.SessionID
	switch scenario {
	case "fork":
		parent = ""
	case "wrong header":
		headerID = "aaaaaaaa-1111-4111-8111-111111111111"
	case "invalid ID":
		id, headerID = "invalid-id", "invalid-id"
	case "wrong workspace":
		cwd = t.TempDir()
	}
	file := filepath.Join(filepath.Dir(w.binding.Session), id+".jsonl")
	header, err := json.Marshal(map[string]string{"type": "session", "id": headerID, "cwd": cwd,
		"parentSession": w.binding.SessionID, "continuationOf": parent})
	requireStoreOK(t, err)
	requireStoreOK(t, os.WriteFile(file, header, 0600))
	t.Setenv("OMP_TELEGRAM_FIXTURE_CONTINUATION", file)
	return file
}

func TestAutoresearchOffContinuation(t *testing.T) {
	for _, scenario := range []string{"success", "Plan reset", "off failure"} {
		t.Run(scenario, func(t *testing.T) {
			w, command, trace := researchWorker(t, "autoresearch")
			command("/close")
			w.b.cfg.AutoSessionName = true
			command("/new " + t.TempDir())
			nativeCatalogReady(t, w)
			before := w.binding
			if !before.AutoSessionNamePending {
				t.Fatal("new session was not eligible for automatic naming")
			}
			if scenario == "Plan reset" && !w.trackPlan(true) {
				t.Fatal("could not track Plan before release")
			}
			w.releaseRuntime(true)
			file := researchContinuationFile(t, w, "")
			if scenario == "off failure" {
				t.Setenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS", "autoresearch-off-error")
			}
			nativeInput(t, w, 100, "/autoresearch off", false)
			const queued = "queued during continuation restore"
			nativeInput(t, w, 101, queued, false)
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			stored, err := w.b.db.Binding(before.Bot, before.Chat, before.Thread)
			requireStoreOK(t, err)
			want := before
			want.Session, want.SessionID, want.AutoSessionNamePending = file, researchContinuationID, false
			if stored != w.binding || !sameBindingIdentity(stored, want) || w.claimedSession != file || w.sessionID != want.SessionID ||
				w.b.sessionInUse(before.SessionID) || !w.b.sessionInUse(want.SessionID) {
				t.Fatal("continuation did not replace the saved binding and claim together")
			}
			if scenario == "off failure" {
				if queueState(t, w, 100) != "uncertain" || w.client != nil || len(w.b.slots) != 0 || !w.resumeFailed || !w.research.disablePending ||
					queueState(t, w, 101) != "pending" || researchTraceCount(trace, "prompt", queued) != 0 {
					t.Fatal("failed off retained a runtime or unpaused queued work")
				}
				return
			}
			if queueState(t, w, 100) != "done" || w.client == nil || w.resumeFailed || w.research.disablePending ||
				researchTraceCount(trace, "prompt", "/autoresearch off") != 1 {
				t.Fatal("off did not complete once on the continuation")
			}
			if scenario == "Plan reset" {
				if !w.plan.reset || strings.Count(nativeOutputs(t, w), w.tr(i18n.Msg.PlanReset)) != 1 ||
					queueState(t, w, 101) != "cancelled" || researchTraceCount(trace, "prompt", queued) != 0 {
					t.Fatal("continuation bypassed the pending Plan choice")
				}
				return
			}
			nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" })
			if researchTraceCount(trace, "prompt", queued) != 1 {
				t.Fatal("confirmed off did not resume queued work exactly once")
			}
		})
	}
}

func TestAutoresearchOffRejectsUnverifiedContinuation(t *testing.T) {
	for _, scenario := range []string{"fork", "wrong header", "invalid ID", "wrong workspace", "reserved", "save failure", "stale epoch", "stale session"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "on")
			w, _, trace := researchWorker(t, "autoresearch")
			before := w.binding
			w.releaseRuntime(true)
			file := researchContinuationFile(t, w, scenario)
			switch scenario {
			case "reserved":
				other := &worker{b: w.b}
				if !other.claimSession(file, researchContinuationID) {
					t.Fatal("could not reserve successor for another topic")
				}
				defer other.releaseSession()
			case "save failure":
				_, err := w.b.db.DB.Exec(`CREATE TRIGGER reject_continuation BEFORE UPDATE OF session ON bindings BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
				requireStoreOK(t, err)
			case "stale session":
				t.Setenv("OMP_TELEGRAM_FIXTURE_CONTINUATION", "")
			}
			nativeInput(t, w, 100, "/autoresearch off", false)
			if scenario == "stale epoch" || scenario == "stale session" {
				result := waitOperation(t, w)
				requireStoreOK(t, result.err)
				if scenario == "stale epoch" {
					w.client.InvalidateCommandCatalog()
					nativeRPC(t, w, "get_state", nil)
				} else {
					// Deliver a valid successor from outside the client's startup scope.
					result.data, result.err = json.Marshal(map[string]string{"ID": researchContinuationID, "File": file, "CWD": before.Workspace})
					requireStoreOK(t, result.err)
				}
				w.operationReturned(result)
			}
			nativeUntil(t, w, func() bool { return !w.controlInProgress() })
			stored, err := w.b.db.Binding(before.Bot, before.Chat, before.Thread)
			requireStoreOK(t, err)
			if !sameBindingIdentity(before, stored) || !sameBindingIdentity(before, w.binding) || w.claimedSession != before.Session ||
				w.sessionID != before.SessionID || !w.b.sessionInUse(before.SessionID) || w.b.sessionInUse(researchContinuationID) != (scenario == "reserved") {
				t.Fatal("rejected continuation replaced the binding, lost its owner or leaked its reservation")
			}
			if queueState(t, w, 100) != "uncertain" || w.client != nil || len(w.b.slots) != 0 || !w.resumeFailed || !w.research.disablePending ||
				researchTraceCount(trace, "prompt", "/autoresearch off") != 0 || strings.Contains(nativeOutputs(t, w), w.tr(i18n.Msg.PlanReset)) {
				t.Fatal("unverified continuation admitted off, consumed Plan or leaked a runtime")
			}
		})
	}
}

func TestAutoresearchOffClosedBindingKeepsPlanForExplicitResume(t *testing.T) {
	for _, outcome := range []string{"success", "identity failure", "continuation", "off failure", "stop"} {
		t.Run(outcome, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "on")
			w, command, trace := researchWorker(t, "autoresearch")
			command("/close")
			closed := w.binding
			if closed.Running || w.client != nil {
				t.Fatal("expected a closed saved session")
			}
			switch outcome {
			case "identity failure":
				t.Setenv("OMP_TELEGRAM_FIXTURE_RESUME_MODEL", "identity")
			case "continuation":
				researchContinuationFile(t, w, "")
			case "off failure":
				t.Setenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS", "autoresearch-off-error")
			}
			nativeInput(t, w, 100, "/autoresearch off", false)
			if !w.researchRestorePending() {
				t.Fatal("off did not attempt to confirm disable on the saved session")
			}
			if outcome == "stop" {
				nativeInput(t, w, 101, "/stop", false)
			} else {
				nativeUntil(t, w, func() bool { return !w.researchRestorePending() })
				if w.plan.supported || w.plan.tracked || w.plan.reset {
					t.Fatal("a temporary off process initialized Plan for a closed binding")
				}
				nativeInput(t, w, 101, "during temporary off", false)
				if len(w.queue) != 0 {
					t.Fatal("a closed binding admitted work on the temporary process")
				}
			}
			nativeUntil(t, w, func() bool { return !w.controlInProgress() && !w.rpcOperationActive })
			want := "uncertain"
			if outcome == "success" {
				want = "done"
				if researchTraceCount(trace, "prompt", "/autoresearch off") != 1 {
					t.Fatal("closed session did not execute off exactly once")
				}
			}
			if queueState(t, w, 100) != want || w.client != nil || len(w.b.slots) != 0 || w.b.sessionInUse(closed.SessionID) || w.sessionID != "" {
				t.Fatal("off reported the wrong outcome or retained a temporary runtime or claim")
			}
			if outcome == "continuation" {
				if w.b.sessionInUse(researchContinuationID) || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
					t.Fatal("closed session followed a continuation on its temporary process")
				}
				t.Setenv("OMP_TELEGRAM_FIXTURE_CONTINUATION", "")
			}
			nativeInput(t, w, 102, "after temporary off", false)
			persisted, err := w.b.db.Binding(closed.Bot, closed.Chat, closed.Thread)
			requireStoreOK(t, err)
			notice := w.tr(i18n.Msg.PlanReset)
			if !sameBindingIdentity(w.binding, closed) || !sameBindingIdentity(persisted, closed) || w.client != nil ||
				strings.Contains(nativeOutputs(t, w), notice) || researchTraceCount(trace, "prompt", "after temporary off") != 0 {
				t.Fatal("off reopened the binding, published its notice or admitted later work")
			}
			t.Setenv("OMP_TELEGRAM_FIXTURE_RESUME_MODEL", "")
			t.Setenv("OMP_TELEGRAM_FIXTURE_NATIVE_COMMANDS", "autoresearch")
			t.Setenv("OMP_TELEGRAM_FIXTURE_PLAN", "off")
			nativeInput(t, w, 103, "/resume "+closed.SessionID, false)
			nativeCatalogReady(t, w)
			if !w.plan.reset || strings.Count(nativeOutputs(t, w), notice) != 1 {
				t.Fatal("explicit resume did not recover the original pending Plan choice exactly once")
			}
		})
	}
}

func TestAutoresearchOffWithoutSessionFileRequiresLiveRuntime(t *testing.T) {
	for _, connected := range []bool{true, false} {
		t.Run(map[bool]string{true: "connected", false: "cold-resume"}[connected], func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeInput(t, w, 100, "/autoresearch", false)
			nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" })
			client, binding := w.client, w.binding
			// The fixture persists eagerly; live native sessions may have no file yet.
			requireStoreOK(t, os.Remove(w.binding.Session))
			if !connected {
				w.releaseRuntimeWithReason(true, "idle")
			}
			nativeInput(t, w, 101, "/autoresearch off", false)
			nativeUntil(t, w, func() bool {
				state := queueState(t, w, 101)
				return state != "pending" && state != "submitted" && !w.controlInProgress()
			})
			if !connected {
				if queueState(t, w, 101) != "uncertain" || !w.resumeFailed || !w.research.disablePending ||
					w.client != nil || researchTraceCount(trace, "prompt", "/autoresearch off") != 0 {
					t.Fatal("missing saved history admitted a cold resume or reported unconfirmed off as done")
				}
				return
			}
			if queueState(t, w, 101) != "done" || w.resumeFailed || w.research.disablePending ||
				w.client != client || !sameBindingIdentity(w.binding, binding) ||
				researchTraceCount(trace, "prompt", "/autoresearch off") != 1 {
				t.Fatal("live off required a session file or failed to confirm disable on its original owner")
			}
			nativeInput(t, w, 102, "ordinary work after local off", false)
			nativeUntil(t, w, func() bool { return queueState(t, w, 102) == "done" })
			if researchTraceCount(trace, "prompt", "ordinary work after local off") != 1 {
				t.Fatal("confirmed live off did not admit subsequent ordinary work exactly once")
			}
		})
	}
}

func TestAutoresearchLocalCompletionKeepsQueuedResearchGoal(t *testing.T) {
	for _, phase := range []string{"prompt", "result"} {
		t.Run(phase, func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeRPC(t, w, "fixture_research_control_hold", map[string]any{"phase": phase})
			nativeInput(t, w, 100, "/autoresearch", false)
			nativeUntil(t, w, func() bool { return w.active == 100 })
			client := w.client
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			nativeInput(t, w, 101, "/autoresearch next goal", false)
			waitFixtureRPCTrace(t, trace, "research_control_waiting", phase)
			if phase == "result" {
				nativeRPC(t, w, "fixture_research_control_release", nil)
			}
			// Consume the local completion before releasing mode metadata. A route
			// lookup for the next goal must not swallow the current root's result.
			researchEventBarrier(t, w)
			if phase == "prompt" {
				nativeRPC(t, w, "fixture_research_control_release", nil)
			}
			nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
			nativeUntil(t, w, func() bool { return w.active == 101 && w.research.roundOpen && !w.rpcOperationActive })
			researchBarrier(t, w)
			if queueState(t, w, 100) != "done" || queueState(t, w, 101) != "submitted" || w.client != client ||
				researchTraceCount(trace, "prompt", "/autoresearch") != 1 || researchTraceCount(trace, "prompt", "/autoresearch next goal") != 1 {
				t.Fatal("local completion lost its owner or blocked/replayed the next research goal")
			}
			researchRound(t, w, "reply from the queued research goal")
			awaitReplyStatus(t, w)
			if researchBody(t, w, 101) != "reply from the queued research goal" {
				t.Fatal("the queued research goal did not retain its durable reply ownership")
			}
		})
	}
}
