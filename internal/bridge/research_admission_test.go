package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestResearchAdmissionReadDeadline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second time.Duration
		attempts      int
		wantErr       error
	}{
		{"slow-first-check", 6 * time.Second, 0, 1, nil},
		{"fast-recovery", time.Minute, time.Millisecond, 2, nil},
		{"retry-reads-fresh-mode", 11 * time.Second, 12 * time.Second, 2, nil},
		{"bounded", time.Minute, time.Minute, 2, context.DeadlineExceeded},
		{"stop-during-read", time.Minute, 0, 1, context.Canceled},
		{"stop-during-retry", time.Minute, time.Minute, 2, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.wantErr == context.Canceled {
					time.AfterFunc(time.Second+time.Duration(tc.attempts-1)*10*time.Second, cancel)
				}
				attempts := 0
				var logs bytes.Buffer
				logger := slog.New(slog.NewJSONHandler(&logs, nil))
				enabled, err := readAdmissionMode(ctx, func(probe context.Context) (bool, error) {
					attempts++
					delay := tc.first
					if attempts > 1 {
						delay = tc.second
					}
					select {
					case <-probe.Done():
						return false, probe.Err()
					case <-time.After(delay):
						return true, nil
					}
				}, logger, 45, 101)
				if !errors.Is(err, tc.wantErr) || attempts != tc.attempts || enabled != (tc.wantErr == nil) {
					t.Fatalf("enabled=%t err=%v reads=%d", enabled, err, attempts)
				}
				if attempts == 1 {
					if logs.Len() != 0 {
						t.Fatalf("reported a retry without making one: %s", logs.String())
					}
					return
				}
				text := logs.String()
				for _, field := range []string{`"event":"research_admission_retry"`, `"event":"research_admission_retry_result"`, `"client_id":45`, `"inbox_id":101`, `"first_ms":10000`} {
					if !strings.Contains(text, field) {
						t.Fatalf("missing %s: %s", field, text)
					}
				}
				switch tc.wantErr {
				case nil:
					if !strings.Contains(text, `"result":"success"`) || !strings.Contains(text, `"enabled":true`) {
						t.Fatalf("successful recovery missing from default logs: %s", text)
					}
				case context.DeadlineExceeded:
					if !strings.Contains(text, `"result":"failed"`) || !strings.Contains(text, `"duration_ms":25000`) || strings.Contains(text, `"enabled"`) {
						t.Fatalf("timeout should not imply mode: %s", text)
					}
				case context.Canceled:
					if !strings.Contains(text, `"result":"cancelled"`) || strings.Contains(text, `"failed"`) {
						t.Fatalf("stop reported as failure: %s", text)
					}
				}
			})
		})
	}
}

func TestResearchAdmissionRetryDoesNotLogNativeError(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	attempts := 0
	rejected := errors.New("PRIVATE_NATIVE_DIAGNOSTIC")
	_, err := readAdmissionMode(t.Context(), func(context.Context) (bool, error) {
		attempts++
		if attempts == 1 {
			return false, context.DeadlineExceeded
		}
		return false, rejected
	}, logger, 45, 101)
	text := logs.String()
	if !errors.Is(err, rejected) || !strings.Contains(text, "result=failed") || !strings.Contains(text, "error_kind=unknown") ||
		strings.Contains(text, rejected.Error()) || strings.Contains(text, "enabled=") {
		t.Fatal("retry failure lost its classification, inferred mode or exposed a native error")
	}
}

func TestResearchAdmissionRejectedReadDoesNotRetry(t *testing.T) {
	rejected := errors.New("rejected")
	attempts := 0
	_, err := readAdmissionMode(t.Context(), func(context.Context) (bool, error) {
		attempts++
		return false, rejected
	}, slog.New(slog.DiscardHandler), 45, 101)
	if !errors.Is(err, rejected) || attempts != 1 {
		t.Fatalf("rejected read retried or suppressed: %v, attempts=%d", err, attempts)
	}
}

func TestResearchAdmissionConsecutiveOrdinaryInputs(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	nativeInput(t, w, 100, "first ordinary input", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" && !w.rpcOperationActive })
	nativeInput(t, w, 101, "second ordinary input", false)
	nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" && !w.rpcOperationActive })
	if w.resumeFailed || w.research.root || researchTraceCount(trace, "prompt", "first ordinary input") != 1 ||
		researchTraceCount(trace, "prompt", "second ordinary input") != 1 {
		t.Fatal("consecutive ordinary inputs were dropped, replayed or routed to research")
	}
}

func TestResearchAdmissionSubprocessRetry(t *testing.T) {
	for _, scenario := range []string{"queue", "stop-before-result"} {
		t.Run(scenario, func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			const first, next = "original before timeout", "next after timeout"
			start := len(fixtureRPCTrace(trace)) // Exclude runtime setup, including /session info.
			nativeInput(t, w, 100, first, false)
			waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			nativeInput(t, w, 101, "/followup "+next, false)

			// The first get_entries must expire on the production deadline. Neither
			// response is available until the subprocess observes the second read.
			waitForTimeout(t, 20*time.Second, func() bool {
				return researchTraceCount(trace, "entries_waiting", "") == 2
			})
			if queueState(t, w, 100) != "pending" || queueState(t, w, 101) != "pending" ||
				researchTraceCount(trace, "prompt", first) != 0 || researchTraceCount(trace, "prompt", next) != 0 {
				t.Fatal("work escaped the queue before admission was confirmed")
			}
			nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
			if scenario == "stop-before-result" {
				// Let Stop win the actor turn even though a successful retry result
				// is already in flight. Deliver that exact result after cancellation.
				var late operationResult
				select {
				case late = <-w.operations:
				case <-time.After(5 * time.Second):
					t.Fatal("retry did not return an admission result")
				}
				if late.kind != "research_admission" || late.err != nil || string(late.data) != "false" {
					t.Fatalf("expected successful off-mode retry, got %s: %v", late.kind, late.err)
				}
				nativeInput(t, w, 102, "/stop", false)
				w.operationReturned(late)
				w.dispatch()
				nativeUntil(t, w, func() bool { return w.research.control == nil && !w.rpcOperationActive })
				const fresh = "fresh input after stop"
				nativeInput(t, w, 103, fresh, false)
				nativeUntil(t, w, func() bool { return queueState(t, w, 103) == "done" && !w.rpcOperationActive })
				if queueState(t, w, 100) != "cancelled" || queueState(t, w, 101) != "cancelled" || queueState(t, w, 102) != "done" ||
					researchTraceCount(trace, "prompt", first) != 0 || researchTraceCount(trace, "prompt", next) != 0 || researchTraceCount(trace, "prompt", fresh) != 1 {
					t.Fatal("late retry result revived stopped work or blocked the next input")
				}
				return
			}
			nativeUntil(t, w, func() bool {
				return queueState(t, w, 100) == "done" && queueState(t, w, 101) == "done" && !w.rpcOperationActive
			})
			var prompts []string
			for _, entry := range fixtureRPCTrace(trace)[start:] {
				if entry.kind == "prompt" {
					prompts = append(prompts, entry.payload)
				}
			}
			if len(prompts) != 2 || prompts[0] != first || prompts[1] != next {
				t.Fatalf("expected each queued prompt once in order, got %q", prompts)
			}
		})
	}
}

func TestResearchAdmissionControlsCancelBeforeQueryReturns(t *testing.T) {
	for _, scenario := range []struct {
		control, mode string
		retry         bool
	}{{"/stop", "off", false}, {"/stop", "on", false}, {"/close", "on", false}, {"/stop", "off", true}} {
		name := scenario.control + "/" + scenario.mode
		if scenario.retry {
			name += "/retry"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_FIXTURE_AUTORESEARCH_MODE", scenario.mode)
			w, _, trace := researchWorker(t, "autoresearch")
			nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
			client := w.client
			w.input = make(chan incoming, 16)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				w.run()
			}()
			t.Cleanup(func() {
				w.cancel()
				select {
				case <-stopped:
				case <-time.After(5 * time.Second):
					t.Fatal("worker did not stop")
				}
			})
			send := func(id int64, text string) {
				u := update(id, 11, text)
				raw, err := json.Marshal(u)
				requireStoreOK(t, err)
				requireStoreOK(t, w.b.db.Accept(id, raw))
				w.input <- incoming{id: id, msg: u.Message}
			}
			send(100, "work canceled before admission")
			if scenario.retry {
				waitForTimeout(t, 20*time.Second, func() bool { return researchTraceCount(trace, "entries_waiting", "") == 2 })
			} else {
				waitFixtureRPCTrace(t, trace, "entries_waiting", "")
			}
			send(101, scenario.control)
			waitFor(t, func() bool {
				return queueState(t, w, 101) == "done" && queueState(t, w, 100) == "cancelled"
			})
			if researchTraceCount(trace, "prompt", "work canceled before admission") != 0 {
				t.Fatal("control allowed the pending prompt to execute before canceling it")
			}
			select {
			case <-client.Done():
			default:
				t.Fatal("control retained the runtime with unconfirmed mode")
			}
			if scenario.control == "/stop" {
				waitFor(t, func() bool {
					return researchTraceCount(trace, "prompt", "/autoresearch off") == 1 && researchTraceCount(trace, "autoresearch_mode", "off") == 1
				})
				send(102, "work after canceled admission")
				waitFor(t, func() bool { return queueState(t, w, 102) == "done" })
				if researchTraceCount(trace, "prompt", "work after canceled admission") != 1 || researchTraceCount(trace, "prompt", "work canceled before admission") != 0 {
					t.Fatal("late metadata response replayed canceled work or lost the next prompt")
				}
			}
		})
	}
}

func TestResearchAdmissionCanceledHeadDoesNotPoisonReplacement(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
	nativeInput(t, w, 100, "removed queue head", false)
	waitFor(t, func() bool { return researchTraceCount(trace, "entries_waiting", "") == 1 })
	if !w.cancelQueuedTask(100) {
		t.Fatal("pending head could not be canceled")
	}
	nativeInput(t, w, 101, "replacement queue head", false)
	nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
	nativeUntil(t, w, func() bool { return queueState(t, w, 101) == "done" && !w.rpcOperationActive })
	if queueState(t, w, 100) != "cancelled" || researchTraceCount(trace, "prompt", "removed queue head") != 0 || researchTraceCount(trace, "prompt", "replacement queue head") != 1 || w.resumeFailed {
		t.Fatal("canceled admission result poisoned or replayed a different queue head")
	}
}

func TestResearchAdmissionSessionChangeCancelsOriginalQueueHead(t *testing.T) {
	for _, nth := range []int{1, 2} {
		t.Run(map[int]string{1: "before-mode-snapshot", 2: "after-mode-snapshot"}[nth], func(t *testing.T) {
			w, _, trace := researchWorker(t, "autoresearch")
			nativeRPC(t, w, "fixture_get_state_update", map[string]any{"nth": nth, "newSession": true})
			nativeInput(t, w, 100, "work for original native session", false)
			nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "cancelled" && !w.rpcOperationActive })
			if researchTraceCount(trace, "prompt", "work for original native session") != 0 || !w.resumeFailed {
				t.Fatal("session change admitted pending work using a different native identity")
			}
		})
	}
}

func TestResearchAdmissionCatalogUpdateRequiresFreshMode(t *testing.T) {
	w, _, trace := researchWorker(t, "autoresearch")
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"entriesMode": "hold"})
	nativeInput(t, w, 100, "root after mode changed", false)
	waitFor(t, func() bool { return researchTraceCount(trace, "entries_waiting", "") == 1 })
	// The held snapshot says off. Native mode and the catalog change before it returns.
	nativeRPC(t, w, "fixture_autoresearch_metadata", map[string]any{"mode": "on"})
	nativeRPC(t, w, "fixture_catalog_update", map[string]any{"addName": "new_file_command"})
	nativeRPC(t, w, "fixture_autoresearch_release_entries", nil)
	nativeUntil(t, w, func() bool { return w.research.roundOpen && !w.rpcOperationActive })
	if queueState(t, w, 100) != "submitted" || w.active != 100 || !w.research.root || researchTraceCount(trace, "prompt", "root after mode changed") != 1 {
		t.Fatal("stale disabled snapshot lost research root ownership")
	}
}

func TestResearchAdmissionReadyModeCannotSurviveOff(t *testing.T) {
	t.Setenv("OMP_TELEGRAM_FIXTURE_AUTORESEARCH_MODE", "on")
	w, _, trace := researchWorker(t, "autoresearch")
	nativeInput(t, w, 100, "ordinary work after explicit off", false)
	// Finish lookup without dispatching the queue head, then change native mode.
	select {
	case result := <-w.operations:
		w.operationReturned(result)
	case <-time.After(5 * time.Second):
		t.Fatal("mode admission did not finish")
	}
	nativeInput(t, w, 101, "/autoresearch off", false)
	nativeUntil(t, w, func() bool { return w.active == 100 })
	if queueState(t, w, 101) != "done" || w.research.root || w.research.enabled {
		t.Fatal("cached on mode re-established research state after confirmed off")
	}
	nativeUntil(t, w, func() bool { return queueState(t, w, 100) == "done" && !w.rpcOperationActive })
	if researchTraceCount(trace, "prompt", "/autoresearch off") != 1 || researchTraceCount(trace, "prompt", "ordinary work after explicit off") != 1 {
		t.Fatal("mode change replayed control or lost the queued ordinary prompt")
	}
}
