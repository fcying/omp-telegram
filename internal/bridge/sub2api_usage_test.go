package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"omp-telegram/internal/config"
)

const sub2apiTestRequest1 = "11111111-1111-4111-8111-111111111111"
const sub2apiTestRequest2 = "22222222-2222-4222-8222-222222222222"
const sub2apiTestRequest3 = "33333333-3333-4333-8333-333333333333"

func sub2apiTestWorker(t *testing.T, gate <-chan struct{}, started chan<- struct{}) (*worker, func(string), string, *atomic.Int32) {
	t.Helper()
	var quotaCalls atomic.Int32
	var signaled sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.Header.Get("x-api-key") != "PRIVATE_SUB2API_KEY" {
			rw.WriteHeader(http.StatusForbidden)
			return
		}
		rw.Header().Set("Content-Type", "application/json")
		var data any
		switch req.URL.Path {
		case "/api/v1/admin/usage":
			id := req.URL.Query().Get("request_id")
			account := int64(2)
			if id == "client:"+sub2apiTestRequest2 {
				account = 3
			}
			if id != "client:"+sub2apiTestRequest1 && id != "client:"+sub2apiTestRequest2 && id != "client:"+sub2apiTestRequest3 {
				data = map[string]any{"total": 0, "items": []any{}, "page": 1}
			} else {
				data = map[string]any{"total": 1, "items": []any{map[string]any{"request_id": id, "account_id": account}}, "page": 1}
			}
		case "/api/v1/admin/openai/accounts/2/quota", "/api/v1/admin/openai/accounts/3/quota":
			quotaCalls.Add(1)
			if started != nil {
				signaled.Do(func() { started <- struct{}{} })
			}
			if gate != nil {
				select {
				case <-gate:
				case <-req.Context().Done():
					return
				}
			}
			if strings.Contains(req.URL.Path, "/3/") {
				data = map[string]any{"plan_type": "prolite", "rate_limit": map[string]any{"primary_window": map[string]any{"limit_window_seconds": 604800, "used_percent": 100}}}
			} else {
				data = map[string]any{"plan_type": "plus", "rate_limit": map[string]any{"primary_window": map[string]any{"limit_window_seconds": 18000, "used_percent": 1}, "secondary_window": map[string]any{"limit_window_seconds": 604800, "used_percent": 16}}}
			}
		default:
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"code": 0, "data": data})
	}))
	t.Cleanup(server.Close)
	realTransport := http.DefaultTransport
	w, command, trace := replyUsageWorker(t, "normal")
	fakeTransport := http.DefaultTransport
	http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), server.URL+"/") {
			return realTransport.RoundTrip(req)
		}
		return fakeTransport.RoundTrip(req)
	})
	t.Cleanup(func() {
		w.cancel()
		w.background.Wait()
		http.DefaultTransport = fakeTransport
	})
	w.b.cfg.Sub2API = config.Sub2API{BaseURL: server.URL, APIKey: "PRIVATE_SUB2API_KEY", Providers: []string{"openai-codex"}}
	return w, command, trace, &quotaCalls
}

func sub2apiTestFrame(t *testing.T, provider, session, id string) []byte {
	t.Helper()
	metadata, err := json.Marshal(map[string]string{"sessionId": session, "provider": provider, "clientRequestId": id})
	requireStoreOK(t, err)
	raw, err := json.Marshal(map[string]any{"type": "extension_ui_request", "method": "notify", "message": "omp-telegram.sub2api.v1 " + string(metadata)})
	requireStoreOK(t, err)
	return raw
}

func sub2apiTestNotify(t *testing.T, w *worker, provider, session, id string) {
	t.Helper()
	w.event(sub2apiTestFrame(t, provider, session, id))
}

func TestSub2apiExternalTurnCannotAttributeOrInvalidateRoot(t *testing.T) {
	w, _, _, calls := sub2apiTestWorker(t, nil, nil)
	const provider = "openai-codex"
	session := w.binding.SessionID
	w.processEvent(sub2apiTestFrame(t, provider, session, sub2apiTestRequest2), true)
	w.processEvent([]byte(`{"type":"agent_start"}`), true)
	sub2apiTestNotify(t, w, provider, session, sub2apiTestRequest3)
	sub2apiTestNotify(t, w, provider, session, "")
	w.event([]byte(`{"type":"agent_end","isTerminal":true,"messages":[]}`))
	w.event([]byte(`{"type":"agent_start"}`))
	sub2apiTestNotify(t, w, provider, session, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	header := finalReplyStatus(t, w, 2, "answer")
	if !strings.Contains(header, "Plus 1% 16%") || calls.Load() != 1 || len(w.sub2api.requests) != 1 {
		t.Fatalf("foreign quota affected root: header=%q quota calls=%d requests=%d", header, calls.Load(), len(w.sub2api.requests))
	}
	if strings.Contains(nativeOutputs(t, w), "omp-telegram.sub2api") {
		t.Fatal("private metadata reached the conversation")
	}
}

func finishSub2apiTask(t *testing.T, w *worker) {
	t.Helper()
	endUsageReply(w)
	awaitReplyStatus(t, w)
	if w.taskActive() {
		t.Fatal("terminal reply did not settle the task")
	}
	w.refreshProviderUsage(time.Now())
}

func awaitSub2apiUsage(t *testing.T, w *worker) {
	t.Helper()
	awaitSub2apiUsageAt(t, w, time.Now())
}

func awaitSub2apiUsageAt(t *testing.T, w *worker, now time.Time) {
	t.Helper()
	timer := time.NewTimer(sub2apiUsageTimeout + time.Second)
	defer timer.Stop()
	for w.sub2api.pending != nil {
		select {
		case result := <-w.sub2api.results:
			w.sub2apiUsageFinished(result, now)
		case result := <-w.operations:
			w.operationReturned(result)
		case <-timer.C:
			t.Fatal("bounded sub2api read did not finish")
		}
	}
}

func finishSub2apiTaskForControlledRefresh(t *testing.T, w *worker, ids ...string) {
	t.Helper()
	held := time.Now().Add(time.Hour)
	for _, id := range ids {
		sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, id)
		w.sub2api.requests[id] = sub2apiAttribution{retryNext: held}
	}
	finishSub2apiTask(t, w)
	// The next refresh runs inside synctest. Drain real-time work before
	// sharing the worker's WaitGroup with that bubble.
	w.background.Wait()
}

func takeSub2apiUsageResult(t *testing.T, w *worker) sub2apiUsageResult {
	t.Helper()
	if w.sub2api.pending == nil {
		t.Fatal("no sub2api batch was dispatched")
	}
	timer := time.NewTimer(sub2apiUsageTimeout + time.Second)
	defer timer.Stop()
	select {
	case result := <-w.sub2api.results:
		return result
	case <-timer.C:
		t.Fatal("sub2api batch exceeded its shared deadline")
		return sub2apiUsageResult{}
	}
}

func TestSub2apiFinalHeaderBackfillDoesNotBlockTask(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(gate) }) })
	w, _, trace, _ := sub2apiTestWorker(t, gate, started)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("quota read not started")
	}
	if queueState(t, w, 2) != "done" {
		t.Fatal("HTTP quota read blocked task settlement")
	}
	// A healthy upstream response may take longer than the native RPC budget.
	time.Sleep(3500 * time.Millisecond)
	release.Do(func() { close(gate) })
	awaitSub2apiUsage(t, w)
	header := finalReplyStatus(t, w, 2, "answer")
	if !strings.Contains(header, "Plus 1% 16%") {
		t.Fatalf("actual account quota missing from final header: %q", header)
	}
	if researchTraceCount(trace, "prompt", "/usage") != 0 {
		t.Fatal("mapped provider fell back to native OAuth usage")
	}
	var leaked int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT count(*) FROM outbox WHERE text LIKE '%PRIVATE_SUB2API%' OR text LIKE '%omp-telegram.sub2api%' OR text LIKE ? OR header LIKE '%PRIVATE_SUB2API%'", "%"+sub2apiTestRequest1+"%").Scan(&leaked))
	if leaked != 0 {
		t.Fatal("private correlation metadata escaped to Telegram persistence")
	}
}

func TestSub2apiMultipleActualAccountsAndNextTaskIsolation(t *testing.T) {
	w, command, _, calls := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	command("/queue")
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest3)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	if calls.Load() != 0 || w.sub2api.pending != nil {
		t.Fatal("capturing task request IDs started HTTP before settlement")
	}
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16% · Prolite 7d 100%" {
		t.Fatalf("multi-account quota = %q", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("same-account request IDs were not deduplicated: %d quota reads", calls.Load())
	}
	command("/queue")
	if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16% · Prolite 7d 100%" {
		t.Fatalf("read-only queue input discarded confirmed accounts: %q", got)
	}
	command("missing-terminal")
	w.dispatch()
	drainWatchdogEvents(t, w)
	if got := w.providerUsageText("openai-codex", true); got != "↻ Plus 1% 16% · Prolite 7d 100%" {
		t.Fatalf("new task did not mark its cached last-good quota before attribution: %q", got)
	}
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest3)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	if got := w.providerUsageText("openai-codex", true); got != "↻ Plus 1% 16%" {
		t.Fatalf("shared cached quota was not marked or used the previous task account: %q", got)
	}
	if calls.Load() != 2 {
		t.Fatalf("account quota cache did not share confirmed accounts: %d reads", calls.Load())
	}
}

func TestSub2apiLastGoodQuotaDisplaysUntilSuccessfulRefresh(t *testing.T) {
	w, command, _, _ := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)

	command("missing-terminal")
	w.dispatch()
	drainWatchdogEvents(t, w)
	taskID := w.active
	if taskID == 0 {
		t.Fatal("second task did not start")
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if req.URL.Path != "/api/v1/admin/openai/accounts/3/quota" {
			return nil
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-req.Context().Done():
		}
		return nil
	})
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
	if w.sub2api.inbox != taskID || len(w.sub2api.requests) != 1 {
		t.Fatalf("request attribution was not scoped to the second task: active=%d inbox=%d requests=%v", taskID, w.sub2api.inbox, w.sub2api.requests)
	}
	finishSub2apiTask(t, w)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("current account refresh did not start: active=%d busy=%t provider=%q session=%q inbox=%d requests=%v pending=%t ready=%t next=%v", w.active, w.busy, w.sub2api.provider, w.sub2api.sessionID, w.sub2api.inbox, w.sub2api.requests, w.sub2api.pending != nil, w.providerUsageRefreshReady(), w.sub2api.next)
	}
	if got := finalReplyStatus(t, w, taskID, "answer"); !strings.Contains(got, "↻ Plus 1% 16%") {
		t.Fatalf("cached last-good quota was not marked while the current account refresh was pending: %q", got)
	}
	releaseOnce.Do(func() { close(release) })
	awaitSub2apiUsage(t, w)
	if got := finalReplyStatus(t, w, taskID, "answer"); !strings.Contains(got, "Prolite 7d 100%") || strings.Contains(got, "Plus 1%") || strings.Contains(got, "↻") {
		t.Fatalf("successful current quota did not replace last-good with an unmarked sample: %q", got)
	}
}

func TestSub2apiRefreshLogsSuccessAndFailureWithoutSensitiveData(t *testing.T) {
	w, command, _, _ := sub2apiTestWorker(t, nil, nil)
	var output bytes.Buffer
	w.b.storeLog = slog.New(slog.NewTextHandler(&output, nil))

	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	successLog := output.String()
	for _, field := range []string{"event=sub2api_quota_refresh", "result=success", "quota_attempted=1", "quota_refreshed=1", "quota_source=fresh"} {
		if !strings.Contains(successLog, field) {
			t.Fatalf("successful quota read log omitted %q: %s", field, successLog)
		}
	}
	w.refreshProviderUsage(time.Now())
	if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16%" {
		t.Fatalf("a fresh current-turn quota was incorrectly marked as cached: %q", got)
	}

	output.Reset()
	command("missing-terminal")
	w.dispatch()
	drainWatchdogEvents(t, w)
	taskID := w.active
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if strings.HasSuffix(req.URL.Path, "/quota") {
			response := sub2apiTestResponse("unavailable")
			response.StatusCode = http.StatusServiceUnavailable
			return response
		}
		return nil
	})
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	failureLog := output.String()
	for _, field := range []string{"level=WARN", "event=sub2api_quota_refresh", "result=failed", "quota_failed=1", "quota_error_kind=http_status", "quota_http_status=503", "quota_source=last_good"} {
		if !strings.Contains(failureLog, field) {
			t.Fatalf("failed quota read log omitted %q: %s", field, failureLog)
		}
	}
	if got := finalReplyStatus(t, w, taskID, "answer"); !strings.Contains(got, "↻ Plus 1% 16%") {
		t.Fatalf("failed refresh did not mark the cached last-good quota: %q", got)
	}
	for _, forbidden := range []string{"PRIVATE_SUB2API_KEY", sub2apiTestRequest1, sub2apiTestRequest2, "account_id", "16%", "/2/quota", "/3/quota"} {
		if strings.Contains(successLog+failureLog, forbidden) {
			t.Fatalf("quota logs exposed sensitive data %q", forbidden)
		}
	}
}

func TestSub2apiAttributionNotReadyLogsAsPending(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	var output bytes.Buffer
	w.b.storeLog = slog.New(slog.NewTextHandler(&output, nil))
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if req.URL.Path == "/api/v1/admin/usage" {
			return sub2apiTestResponse(`{"code":0,"data":{"total":0,"items":[],"page":1}}`)
		}
		return nil
	})

	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	log := output.String()
	for _, field := range []string{"level=INFO", "event=sub2api_quota_refresh", "result=pending", "attribution_failed=0", "attribution_pending=1", "quota_failed=0"} {
		if !strings.Contains(log, field) {
			t.Fatalf("not-ready attribution log omitted %q: %s", field, log)
		}
	}
	if strings.Contains(log, "attribution_error_kind=") {
		t.Fatalf("transient attribution wait was logged as an error: %s", log)
	}
}

func TestSub2apiAttributionFailureLogsSafeHTTPStatus(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	var output bytes.Buffer
	w.b.storeLog = slog.New(slog.NewTextHandler(&output, nil))
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if req.URL.Path == "/api/v1/admin/usage" {
			response := sub2apiTestResponse("service unavailable")
			response.StatusCode = http.StatusBadGateway
			return response
		}
		return nil
	})

	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	log := output.String()
	for _, field := range []string{"level=WARN", "event=sub2api_quota_refresh", "result=failed", "attribution_failed=1", "attribution_error_kind=http_status", "attribution_http_status=502", "quota_attempted=0"} {
		if !strings.Contains(log, field) {
			t.Fatalf("attribution failure log omitted %q: %s", field, log)
		}
	}
	for _, forbidden := range []string{"PRIVATE_SUB2API_KEY", sub2apiTestRequest1, "account_id", "service unavailable", "/api/v1/admin/usage"} {
		if strings.Contains(log, forbidden) {
			t.Fatalf("attribution log exposed sensitive data %q", forbidden)
		}
	}
}

func TestSub2apiLateResultCannotAffectReplacement(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	var result sub2apiUsageResult
	select {
	case result = <-w.sub2api.results:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP result missing")
	}
	before := finalReplyStatus(t, w, 2, "answer")
	w.binding.Generation++
	w.sub2apiUsageFinished(result, time.Now())
	if after := finalReplyStatus(t, w, 2, "answer"); after != before {
		t.Fatal("old generation result changed the finalized header")
	}
}

func TestSub2apiQueueBeforeBatchSettlementRotatesOnlyTruncatedLookup(t *testing.T) {
	const prefix, blocked, peer = sub2apiTestRequest1, sub2apiTestRequest2, sub2apiTestRequest3
	for _, tc := range []struct {
		name      string
		truncated bool
	}{
		{"truncated-tail", true},
		{"whole-budget-failure", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, command, _, _ := sub2apiTestWorker(t, nil, nil)
			ids := []string{blocked, peer}
			wantVisited := []string{blocked}
			if tc.truncated {
				ids = []string{prefix, blocked, peer}
				wantVisited = []string{prefix, blocked}
			}
			finishSub2apiTaskForControlledRefresh(t, w, ids...)
			s := &w.sub2api
			// The actor consumes the buffered result after the timed batch returns.
			s.results = make(chan sub2apiUsageResult, 1)
			var prior sub2apiAttribution
			synctest.Test(t, func(t *testing.T) {
				transport := http.DefaultTransport
				defer func() { http.DefaultTransport = transport }()
				start := time.Now()
				prior = sub2apiAttribution{retryNext: start.Add(-time.Second)}
				for _, id := range ids {
					s.requests[id] = prior
				}
				var visited []string
				http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/api/v1/admin/usage" {
						return nil, errors.New("unexpected sub2api request")
					}
					id := strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
					visited = append(visited, id)
					if id == blocked {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + id + `","account_id":2}]}}`), nil
				})
				w.refreshSub2apiUsage(start)
				// Let the batch finish without letting the actor consume its result.
				w.background.Wait()
				if !slices.Equal(visited, wantVisited) || len(s.results) != 1 {
					t.Fatalf("expected a pending result after dispatches %v, visited %v", wantVisited, visited)
				}
			})
			epoch := s.epoch
			command("/queue")
			if s.pending != nil || s.epoch != epoch {
				t.Fatal("/queue did not detach the batch while preserving the task")
			}
			rotation := s.lastInterruptedAt
			if rotated := !rotation.IsZero(); rotated != tc.truncated {
				t.Fatalf("lookup rotation = %v, truncated = %t", rotation, tc.truncated)
			}
			result := <-s.results
			if !errors.Is(result.err, context.DeadlineExceeded) {
				t.Fatalf("batch did not reach its deadline: %v", result.err)
			}
			if tc.truncated && result.resolved[prefix] != 2 {
				t.Fatalf("expected completed attribution in the detached batch: %v", result.resolved)
			}
			if !tc.truncated && !errors.Is(result.failed[blocked].err, context.DeadlineExceeded) {
				t.Fatalf("full-budget lookup did not record an ordinary failure: %v", result.failed)
			}
			w.sub2apiUsageFinished(result, time.Now())
			for _, id := range ids {
				want := prior
				if id == blocked {
					want.interruptedAt = rotation
				}
				if got := s.requests[id]; got != want {
					t.Fatalf("unexpected attribution or retry state for %s after stale result: got %+v, want %+v", id, got, want)
				}
			}
		})
	}
}

func TestSub2apiUnmatchedMetadataIsPrivateAndDoesNotQuery(t *testing.T) {
	w, _, _, calls := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "other-provider", w.binding.SessionID, sub2apiTestRequest1)
	sub2apiTestNotify(t, w, "openai-codex", "other-session", sub2apiTestRequest1)
	setProviderUsageFields(w, false)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	if len(w.sub2api.requests) != 0 || w.sub2api.pending != nil || calls.Load() != 0 {
		t.Fatal("unmatched or disabled metadata entered attribution")
	}
	var leaked int
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT count(*) FROM outbox WHERE text LIKE '%omp-telegram.sub2api%' OR text LIKE ?", "%"+sub2apiTestRequest1+"%").Scan(&leaked))
	if leaked != 0 {
		t.Fatal("ignored private metadata escaped to conversation")
	}
}

func TestSub2apiResearchFinalHeaderKeepsBodyAccount(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		name := "ready"
		if delayed {
			name = "delayed-ledger"
		}
		t.Run(name, func(t *testing.T) {
			w, _, _, calls := sub2apiTestWorker(t, nil, nil)
			w.b.cfg.Sub2API.Providers = []string{"openai-codex", "other-provider"}
			var lookups atomic.Int32
			var published atomic.Bool
			published.Store(!delayed)
			interceptSub2api(t, w, func(req *http.Request) *http.Response {
				if req.URL.Path == "/api/v1/admin/usage" {
					lookups.Add(1)
					id := req.URL.Query().Get("request_id")
					if id != "client:"+sub2apiTestRequest1 && id != "client:"+sub2apiTestRequest3 {
						t.Error("research queried an ID from a later empty round")
					}
					if !published.Load() {
						return sub2apiTestResponse(sub2apiEmptyLedger)
					}
				}
				return nil
			})
			w.research.root, w.research.enabled, w.research.roundOpen = true, true, true
			sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
			sub2apiTestNotify(t, w, "other-provider", w.binding.SessionID, sub2apiTestRequest3)
			w.event([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","model":"safe","provider":"other-provider","content":[{"type":"text","text":"round A"}]}}`))
			w.prepareReplyStatus(true, compactStatusFields{}, true)
			if !w.commitResearchRound() {
				t.Fatal("first research body not committed")
			}
			target := w.replyStatus.roundStatusOutboxID
			w.event([]byte(`{"type":"agent_start"}`))
			sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
			w.refreshProviderUsage(time.Now().Add(time.Hour))
			if !w.commitResearchRound() {
				t.Fatal("empty research round not committed")
			}
			if lookups.Load() != 0 || calls.Load() != 0 || w.sub2api.pending != nil {
				t.Fatal("research sampled quota before final task settlement")
			}
			w.research.enabled = false
			w.prepareReplyStatus(false, compactStatusFields{}, true)
			w.finishResult(false)
			if w.taskActive() || queueState(t, w, 2) != "done" {
				t.Fatal("research task did not finish before quota sampling")
			}
			w.refreshProviderUsage(time.Now())
			awaitSub2apiUsage(t, w)
			if delayed {
				published.Store(true)
				w.refreshProviderUsage(w.sub2api.requests[sub2apiTestRequest1].retryNext)
				awaitSub2apiUsage(t, w)
			}
			wantLookups := int32(2)
			if delayed {
				wantLookups = 4
			}
			if lookups.Load() != wantLookups {
				t.Fatalf("research did not retain all body-round request IDs: lookups=%d want=%d", lookups.Load(), wantLookups)
			}
			var header, body string
			requireStoreOK(t, w.b.db.DB.QueryRow("SELECT header,text FROM outbox WHERE id=?", target).Scan(&header, &body))
			if body != "round A" || !strings.Contains(header, "Plus 1% 16%") || strings.Contains(header, "Prolite") || calls.Load() != 1 {
				t.Fatalf("empty round replaced body account: header=%q body=%q quota_calls=%d", header, body, calls.Load())
			}
		})
	}
}

func TestSub2apiResearchFinalHeaderFallsBackToLastGood(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	w.research.root = true
	w.replyStatus.roundMetrics.provider = "openai-codex"
	w.sub2api.lastGoodProvider = "openai-codex"
	w.sub2api.lastGoodSessionID = w.binding.SessionID
	w.sub2api.lastGoodSnapshot = sub2apiQuotaSnapshot{samples: []quotaSample{{
		label:   "Plus",
		windows: [2]quotaWindow{{present: true, used: 1}, {present: true, used: 16}},
	}}}
	w.replyStatus.roundSub2apiUsage = sub2apiUsageState{}

	w.prepareReplyStatus(false, compactStatusFields{}, true)
	if !strings.Contains(w.replyStatus.header, "Plus 1% 16%") {
		t.Fatalf("AutoResearch final omitted last-good quota when the body round had no sample: %q", w.replyStatus.header)
	}
}

func TestSub2apiTaskCollectsConfiguredProviders(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reverse  bool
		provider string
	}{
		{"first-provider-body", false, "openai-codex"},
		{"reverse-notifications", true, "openai-codex"},
		{"second-provider-body", false, "other-provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _, _, calls := sub2apiTestWorker(t, nil, nil)
			w.b.cfg.Sub2API.Providers = []string{"openai-codex", "other-provider"}
			var lookups atomic.Int32
			interceptSub2api(t, w, func(req *http.Request) *http.Response {
				if req.URL.Path == "/api/v1/admin/usage" {
					lookups.Add(1)
				}
				return nil
			})
			if tc.reverse {
				sub2apiTestNotify(t, w, "other-provider", w.binding.SessionID, sub2apiTestRequest2)
				sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
			} else {
				sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
				sub2apiTestNotify(t, w, "other-provider", w.binding.SessionID, sub2apiTestRequest2)
			}
			sub2apiTestNotify(t, w, "other-provider", w.binding.SessionID, sub2apiTestRequest3)
			raw, err := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
				"role": "assistant", "stopReason": "stop", "model": "safe", "provider": tc.provider,
				"content": []any{map[string]any{"type": "text", "text": "answer"}},
			}})
			requireStoreOK(t, err)
			w.event(raw)
			w.event([]byte(`{"type":"agent_end","messages":[]}`))
			awaitReplyStatus(t, w)
			w.refreshProviderUsage(time.Now())
			awaitSub2apiUsage(t, w)
			header := finalReplyStatus(t, w, 2, "answer")
			if !strings.Contains(header, "Plus 1% 16% · Prolite 7d 100%") || lookups.Load() != 3 || calls.Load() != 2 {
				t.Fatalf("task lost provider requests or repeated an account read: lookups=%d calls=%d header=%q", lookups.Load(), calls.Load(), header)
			}
			if w.providerUsage.targetProvider != tc.provider {
				t.Fatal("quota changed the actual body provider")
			}
		})
	}
}

func TestSub2apiStatusProjectionPreservesActualResponse(t *testing.T) {
	w, _, _, calls := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	nativeRPC(t, w, "set_model", map[string]any{"provider": "display-provider", "modelId": "display-model"})
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	header := finalReplyStatus(t, w, 2, "answer")
	if !strings.Contains(header, "Plus 1% 16%") || calls.Load() != 1 || w.sub2api.requests[sub2apiTestRequest1].account != 2 {
		t.Fatalf("status projection discarded the actual response: calls=%d header=%q", calls.Load(), header)
	}
	if w.providerUsage.targetProvider != "openai-codex" || queueState(t, w, 2) != "done" {
		t.Fatal("status projection changed the reply owner or prevented completion")
	}
}
