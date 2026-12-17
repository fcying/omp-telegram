package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"omp-telegram/internal/sub2api"
)

func sub2apiTestResponse(data string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(data)), Header: make(http.Header)}
}

func interceptSub2api(t *testing.T, w *worker, handler func(*http.Request) *http.Response) {
	t.Helper()
	transport := http.DefaultTransport
	http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.String(), w.b.cfg.Sub2API.BaseURL+"/") {
			if response := handler(req); response != nil {
				return response, nil
			}
		}
		return transport.RoundTrip(req)
	})
	t.Cleanup(func() {
		w.cancel()
		w.background.Wait()
		http.DefaultTransport = transport
	})
}

const sub2apiEmptyLedger = `{"code":0,"data":{"page":1,"total":0,"items":[]}}`

func TestSub2apiAttributionSurvivesLongStreamAndDelayedLedger(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	var published atomic.Bool
	var lookups, sends atomic.Int32
	var originalMessage atomic.Int64
	var editedOriginal atomic.Pointer[string]
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if req.URL.Path == "/api/v1/admin/usage" {
			lookups.Add(1)
			if !published.Load() {
				return sub2apiTestResponse(sub2apiEmptyLedger)
			}
		}
		return nil
	})
	transport := http.DefaultTransport
	http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/sendMessage"):
			sends.Add(1)
		case strings.HasSuffix(req.URL.Path, "/editMessageText"):
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			defer body.Close()
			var edit struct {
				MessageID int64  `json:"message_id"`
				Text      string `json:"text"`
			}
			err = json.NewDecoder(body).Decode(&edit)
			if err != nil {
				return nil, err
			}
			header, _, _ := strings.Cut(edit.Text, "\n\n")
			if edit.MessageID == originalMessage.Load() && strings.Contains(header, "Plus 1% 16%") {
				editedOriginal.Store(&edit.Text)
			}
		}
		return transport.RoundTrip(req)
	})
	t.Cleanup(func() {
		w.cancel()
		w.background.Wait()
		http.DefaultTransport = transport
	})
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	awaitSub2apiUsage(t, w)
	for range 4 {
		w.refreshSub2apiUsage(time.Now().Add(40 * time.Second))
		awaitSub2apiUsage(t, w)
	}
	if got := lookups.Load(); got != 0 {
		t.Fatalf("streaming request performed attribution HTTP before settlement: %d lookups", got)
	}
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	if queueState(t, w, 2) != "done" {
		t.Fatal("unresolved attribution blocked task completion")
	}
	deliverReplies(t, w)
	var target, message int64
	var body string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT id,message_id,text FROM outbox WHERE inbox_id=2 AND kind='text' AND assistant_body=1 ORDER BY id DESC LIMIT 1").Scan(&target, &message, &body))
	originalMessage.Store(message)
	// A malformed private notification when idle must not poison this backfill.
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, "")
	beforeSends := sends.Load()
	published.Store(true)
	w.refreshSub2apiUsage(w.sub2api.requests[sub2apiTestRequest1].retryNext)
	awaitSub2apiUsage(t, w)
	if got := finalReplyStatus(t, w, 2, "answer"); !strings.Contains(got, "Plus 1% 16%") {
		t.Fatalf("published ledger did not backfill the completed reply: %q", got)
	}
	deliverReplies(t, w)
	if edit := editedOriginal.Load(); edit == nil {
		t.Fatal("quota backfill did not edit the original Telegram message")
	} else if _, body := attachedReplyBody(t, *edit); body != "answer" {
		t.Fatalf("quota backfill changed the original Telegram body: %q", body)
	}
	var afterMessage int64
	var afterBody string
	requireStoreOK(t, w.b.db.DB.QueryRow("SELECT message_id,text FROM outbox WHERE id=?", target).Scan(&afterMessage, &afterBody))
	if message == 0 || afterMessage != message || afterBody != body || sends.Load() != beforeSends {
		t.Fatalf("quota backfill replaced or resent the body: message=%d/%d body=%q/%q sends=%d/%d", message, afterMessage, body, afterBody, beforeSends, sends.Load())
	}
}

func TestSub2apiAttributionRetryWindowIsBounded(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	const id = sub2apiTestRequest1
	finishSub2apiTaskForControlledRefresh(t, w, id)
	w.sub2api.target = 0
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		var lookups []time.Time
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/v1/admin/usage" {
				return nil, errors.New("unexpected sub2api request")
			}
			lookups = append(lookups, time.Now())
			return sub2apiTestResponse(sub2apiEmptyLedger), nil
		})
		start := time.Now()
		deadline := start.Add(10 * time.Second)
		w.sub2api.requests[id] = sub2apiAttribution{}
		refresh := func() {
			w.refreshSub2apiUsage(time.Now())
			awaitSub2apiUsage(t, w)
		}
		refresh()
		if retry := w.sub2api.requests[id]; !retry.retryNext.Equal(start.Add(time.Second)) || !retry.retryUntil.Equal(deadline) {
			t.Fatalf("initial miss did not schedule a one-second retry in a ten-second window: %+v", retry)
		}
		time.Sleep(time.Second - time.Nanosecond)
		refresh()
		if len(lookups) != 1 {
			t.Fatal("attribution retried before its one-second deadline")
		}
		time.Sleep(time.Nanosecond)
		refresh()
		time.Sleep(8 * time.Second)
		refresh()
		time.Sleep(time.Second)
		refresh()
		want := []time.Time{start, start.Add(time.Second), deadline.Add(-time.Second)}
		if !slices.Equal(lookups, want) || !w.sub2api.next.IsZero() {
			t.Fatalf("ledger retry escaped its ten-second window or entered quota cooldown: lookups=%v want=%v next=%v", lookups, want, w.sub2api.next)
		}
	})
}

func TestSub2apiRefreshFailureKeepsConfirmedLastGood(t *testing.T) {
	for _, mode := range []string{"failure", "empty"} {
		t.Run(mode, func(t *testing.T) {
			w, _, _, _ := sub2apiTestWorker(t, nil, nil)
			sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
			finishSub2apiTask(t, w)
			awaitSub2apiUsage(t, w)
			interceptSub2api(t, w, func(req *http.Request) *http.Response {
				if strings.HasSuffix(req.URL.Path, "/quota") {
					if mode == "empty" {
						return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"plus"}}`)
					}
					response := sub2apiTestResponse("unavailable")
					response.StatusCode = http.StatusServiceUnavailable
					return response
				}
				return nil
			})
			for _, elapsed := range []time.Duration{providerUsageInterval, 24 * time.Hour, 365 * 24 * time.Hour} {
				w.b.providerUsage.Lock()
				for key, entry := range w.b.providerUsage.entries {
					entry.next = time.Now().Add(-time.Second)
					w.b.providerUsage.entries[key] = entry
				}
				w.b.providerUsage.Unlock()
				at := time.Now().Add(elapsed)
				w.refreshProviderUsage(at)
				if got := w.providerUsageText("openai-codex", true); !strings.Contains(got, "Plus 1% 16%") {
					t.Fatalf("starting a refresh hid the confirmed quota: %q", got)
				}
				awaitSub2apiUsageAt(t, w, at)
				if got := finalReplyStatus(t, w, 2, "answer"); !strings.Contains(got, "↻ Plus 1% 16%") {
					t.Fatalf("unsuccessful refresh removed or failed to mark cached quota after %v: %q", elapsed, got)
				}
				if got := w.sub2api.sub2apiQuotaSnapshot.text(at); got != "↻ Plus 1% 16%" {
					t.Fatalf("cached quota marker or last-good disappeared with age %v: %q", elapsed, got)
				}
			}
		})
	}
}

func TestSub2apiConfirmedAccountsShareFiveMinuteRefreshClaim(t *testing.T) {
	w, _, _, calls := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	now := time.Now()
	w.b.providerUsage.Lock()
	for key, entry := range w.b.providerUsage.entries {
		entry.next = now.Add(providerUsageInterval)
		w.b.providerUsage.entries[key] = entry
	}
	w.b.providerUsage.Unlock()
	for _, elapsed := range []time.Duration{0, time.Minute, providerUsageInterval - time.Nanosecond} {
		at := now.Add(elapsed)
		w.refreshProviderUsage(at)
		awaitSub2apiUsageAt(t, w, at)
		if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16% · Prolite 7d 100%" {
			t.Fatalf("shared refresh claim hid freshly sampled accounts: %q", got)
		}
		if calls.Load() != 2 {
			t.Fatalf("five-minute account claim allowed duplicate sampling: %d reads", calls.Load())
		}
	}
	w.b.providerUsage.Lock()
	for key, entry := range w.b.providerUsage.entries {
		entry.next = time.Now().Add(-time.Second)
		w.b.providerUsage.entries[key] = entry
	}
	w.b.providerUsage.Unlock()
	w.refreshProviderUsage(now.Add(providerUsageInterval))
	awaitSub2apiUsageAt(t, w, now.Add(providerUsageInterval))
	if calls.Load() != 4 {
		t.Fatalf("accounts did not refresh after five-minute claim: %d reads", calls.Load())
	}
}

func TestSub2apiPartialAttributionIsRetainedWhileLaterIDWaits(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	var firstLookups, laterLookups atomic.Int32
	var laterReady atomic.Bool
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if req.URL.Path == "/api/v1/admin/usage" {
			if req.URL.Query().Get("request_id") == "client:"+sub2apiTestRequest2 {
				laterLookups.Add(1)
				if !laterReady.Load() {
					return sub2apiTestResponse(sub2apiEmptyLedger)
				}
			} else {
				firstLookups.Add(1)
			}
		}
		return nil
	})
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16%" {
		t.Fatalf("unready later request erased a confirmed account: %q", got)
	}
	w.refreshProviderUsage(w.sub2api.requests[sub2apiTestRequest2].retryNext)
	awaitSub2apiUsage(t, w)
	laterReady.Store(true)
	w.refreshProviderUsage(w.sub2api.requests[sub2apiTestRequest2].retryNext)
	awaitSub2apiUsage(t, w)
	if firstLookups.Load() != 1 || laterLookups.Load() != 3 {
		t.Fatalf("partial attribution repeated confirmed IDs or lost pending IDs: first=%d later=%d", firstLookups.Load(), laterLookups.Load())
	}
	if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16% · Prolite 7d 100%" {
		t.Fatalf("published later account did not join the freshly sampled confirmed accounts: %q", got)
	}
}

func TestSub2apiLookupFailureDoesNotBlockAnotherIDsSettlement(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	var phase, healthyLookups, failingLookups atomic.Int32
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if req.URL.Path != "/api/v1/admin/usage" {
			return nil
		}
		id := req.URL.Query().Get("request_id")
		stage := phase.Load()
		if id == "client:"+sub2apiTestRequest2 {
			healthyLookups.Add(1)
			if stage == 2 {
				return nil
			}
		} else {
			failingLookups.Add(1)
			switch stage {
			case 1, 2:
				response := sub2apiTestResponse("unavailable")
				response.StatusCode = http.StatusServiceUnavailable
				return response
			case 3:
				return nil
			}
		}
		return sub2apiTestResponse(sub2apiEmptyLedger)
	})
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	deadline := w.sub2api.requests[sub2apiTestRequest2].retryUntil
	firstRetry := w.sub2api.requests[sub2apiTestRequest2].retryNext
	if failingRetry := w.sub2api.requests[sub2apiTestRequest1].retryNext; failingRetry.After(firstRetry) {
		firstRetry = failingRetry
	}
	phase.Store(1)
	w.refreshProviderUsage(firstRetry)
	awaitSub2apiUsageAt(t, w, firstRetry)
	phase.Store(2)
	secondRetry := firstRetry.Add(sub2apiRetryInterval)
	w.refreshProviderUsage(secondRetry)
	awaitSub2apiUsageAt(t, w, secondRetry)
	header := finalReplyStatus(t, w, 2, "answer")
	if healthyLookups.Load() != 3 || w.sub2api.requests[sub2apiTestRequest2].account != 3 || !strings.Contains(header, "Prolite 7d 100%") {
		t.Fatalf("failed lookup blocked a ready independent ID: lookups=%d header=%q", healthyLookups.Load(), header)
	}
	w.refreshProviderUsage(deadline)
	awaitSub2apiUsageAt(t, w, deadline)
	if failingLookups.Load() != 2 || strings.Contains(header, "Plus") {
		t.Fatal("the failed request retried before its ordinary backoff elapsed")
	}
	phase.Store(3)
	ordinaryRetry := firstRetry.Add(providerUsageInterval)
	w.refreshProviderUsage(ordinaryRetry)
	awaitSub2apiUsageAt(t, w, ordinaryRetry)
	if got := finalReplyStatus(t, w, 2, "answer"); failingLookups.Load() != 3 || healthyLookups.Load() != 3 || !strings.Contains(got, "Plus 1% 16% · Prolite 7d 100%") {
		t.Fatalf("expired ledger window prevented the independent retry: failed=%d healthy=%d header=%q", failingLookups.Load(), healthyLookups.Load(), got)
	}
}

func TestSub2apiBatchTimeoutKeepsAbortedAttributionRetryable(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	const (
		missing   = "44444444-4444-4444-8444-444444444444"
		aborted   = sub2apiTestRequest2
		unvisited = "55555555-5555-4555-8555-555555555555"
	)
	ids := []string{sub2apiTestRequest1, sub2apiTestRequest3, missing, aborted, unvisited}
	for _, id := range ids {
		sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, id)
	}
	s := &w.sub2api
	priorRetry := sub2apiAttribution{retryNext: time.Unix(1, 0)}
	s.requests[aborted] = priorRetry
	var lookups []sub2apiLedgerLookup
	for _, id := range ids {
		lookups = append(lookups, sub2apiLedgerLookup{id: id})
	}
	_, cancel := context.WithCancel(w.ctx)
	defer cancel()
	// Reserve the pending slot so settlement doesn't start another batch.
	r := &sub2apiUsageRequest{epoch: s.epoch, client: s.client, generation: s.generation,
		catalog: s.catalog, sessionID: s.sessionID, turn: s.turn, provider: "openai-codex", cancel: cancel, unresolved: lookups}
	s.pending = r
	finishSub2apiTask(t, w)
	client, scope := w.b.sub2apiHTTP()
	s.target = 0 // This test observes per-ID settlement rather than the final header.
	w.background.Wait()
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		start := time.Now()
		var visited []string
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/quota") {
				return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"plus","rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":12}}}}`), nil
			}
			id := strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
			visited = append(visited, id)
			if len(visited) > 4 {
				switch id {
				case missing:
					return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + id + `","account_id":2}]}}`), nil
				case aborted:
					return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + id + `","account_id":3}]}}`), nil
				case unvisited:
					return sub2apiTestResponse(sub2apiEmptyLedger), nil
				default:
					return nil, errors.New("unexpected follow-up lookup")
				}
			}
			switch id {
			case sub2apiTestRequest1:
				return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + id + `","account_id":2}]}}`), nil
			case sub2apiTestRequest3:
				response := sub2apiTestResponse("unavailable")
				response.StatusCode = http.StatusServiceUnavailable
				return response, nil
			case missing:
				time.Sleep(sub2apiUsageTimeout - time.Second)
				return sub2apiTestResponse(sub2apiEmptyLedger), nil
			case aborted:
				<-req.Context().Done()
				return nil, req.Context().Err()
			default:
				return nil, errors.New("unexpected sub2api request")
			}
		})
		batch, cancel := context.WithTimeout(context.Background(), sub2apiUsageTimeout)
		defer cancel()
		result := w.b.querySub2apiUsage(batch, client, scope, r)
		if !slices.Equal(visited, ids[:4]) || !errors.Is(result.err, context.DeadlineExceeded) {
			t.Fatalf("expected the fourth lookup to exhaust the batch: visited=%v err=%v", visited, result.err)
		}
		if err, failed := result.failed[aborted]; failed {
			t.Fatalf("batch expiry was recorded as an ID-specific failure: %v", err)
		}
		now := time.Now()
		if wantMiss := start.Add(sub2apiUsageTimeout - time.Second); !result.failed[missing].completedAt.Equal(wantMiss) || !now.Equal(start.Add(sub2apiUsageTimeout)) {
			t.Fatalf("unexpected ledger miss or batch settlement time: miss=%v settlement=%v", result.failed[missing].completedAt, now)
		}
		w.sub2apiUsageFinished(result, now)
		if got := s.requests[sub2apiTestRequest1].account; got != 2 {
			t.Fatalf("batch expiry discarded a confirmed attribution: account=%d", got)
		}
		if got := s.requests[missing]; got != (sub2apiAttribution{retryNext: now, retryUntil: now.Add(sub2apiRetryWindow)}) {
			t.Fatalf("batch expiry changed the earlier ledger miss's retry window: %+v", got)
		}
		if got := s.requests[aborted]; got.retryNext != priorRetry.retryNext || got.retryUntil != priorRetry.retryUntil {
			t.Fatalf("truncated lookup changed its retry eligibility: %+v", got)
		}
		if got := s.requests[unvisited]; got != (sub2apiAttribution{}) {
			t.Fatalf("batch expiry changed an unvisited ID's retry state: %+v", got)
		}
		if got := s.requests[sub2apiTestRequest3]; got != (sub2apiAttribution{retryNext: now.Add(providerUsageInterval)}) {
			t.Fatalf("ordinary error did not receive its independent backoff: %+v", got)
		}
		result = takeSub2apiUsageResult(t, w)
		if !slices.Equal(visited[4:], []string{missing}) {
			t.Fatalf("only the short-window retry should run at settlement: %v", visited[4:])
		}
		w.sub2apiUsageFinished(result, time.Now())
		time.Sleep(500 * time.Millisecond) // The next 1.5s worker tick after the 10s batch deadline.
		w.refreshSub2apiUsage(time.Now())
		result = takeSub2apiUsageResult(t, w)
		if !slices.Equal(visited[4:], []string{missing, unvisited, aborted}) {
			t.Fatalf("the next regular refresh did not visit the untried ID before the aborted ID: %v", visited[4:])
		}
		w.sub2apiUsageFinished(result, time.Now())
		if got := s.requests[aborted].account; got != 3 {
			t.Fatalf("aborted ID did not settle on the regular refresh: account=%d", got)
		}
	})
}

func TestSub2apiNeverDispatchedLookupSurvivesEarlierIDsCooldown(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	// The first blockers are due again before the healthy ID gets its turn.
	const blockers = int(providerUsageInterval/sub2apiUsageTimeout) + 2
	const healthy = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	ids := make([]string, 0, blockers+1)
	for i := range blockers {
		ids = append(ids, fmt.Sprintf("%08x-1111-4111-8111-111111111111", i+1))
	}
	ids = append(ids, healthy)
	finishSub2apiTaskForControlledRefresh(t, w, ids...)
	s := &w.sub2api
	s.target = 0 // Keep the fake-clock test scoped to ledger settlement and quota sampling.
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		for _, id := range ids {
			s.requests[id] = sub2apiAttribution{}
		}
		start := time.Now()
		var visited []string
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v1/admin/usage":
				id := strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
				visited = append(visited, id)
				if id == healthy {
					return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + id + `","account_id":3}]}}`), nil
				}
				if time.Since(start) < time.Duration(blockers)*sub2apiUsageTimeout {
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				response := sub2apiTestResponse("unavailable")
				response.StatusCode = http.StatusServiceUnavailable
				return response, nil
			case "/api/v1/admin/openai/accounts/3/quota":
				return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"prolite","rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":100}}}}`), nil
			default:
				return nil, errors.New("unexpected sub2api request")
			}
		})
		for i, id := range ids[:blockers] {
			now := time.Now()
			w.refreshSub2apiUsage(now)
			result := takeSub2apiUsageResult(t, w)
			finished := time.Now()
			if !slices.Equal(visited, ids[:i+1]) || finished.Sub(now) != sub2apiUsageTimeout || !errors.Is(result.failed[id].err, context.DeadlineExceeded) {
				t.Fatalf("batch %d did not spend the full budget on %s: visited=%v elapsed=%v failures=%v", i, id, visited, finished.Sub(now), result.failed)
			}
			w.sub2apiUsageFinished(result, finished)
			if got := s.requests[id].retryNext; !got.Equal(finished.Add(providerUsageInterval)) {
				t.Fatalf("retryNext for %s: got %v, want %v", id, got, finished.Add(providerUsageInterval))
			}
		}
		now := time.Now()
		w.refreshSub2apiUsage(now)
		result := takeSub2apiUsageResult(t, w)
		if got := visited[blockers:]; !slices.Equal(got, []string{healthy, ids[0], ids[1]}) {
			t.Fatalf("expired cooldowns overtook the never-dispatched ID: got %v", got)
		}
		w.sub2apiUsageFinished(result, time.Now())
		if s.requests[healthy].account != 3 || !strings.Contains(w.sub2apiUsageText(s.provider), "Prolite 7d 100%") {
			t.Fatalf("healthy ID did not settle after elapsed %v: attribution=%+v quota=%q", time.Since(start), s.requests[healthy], w.sub2apiUsageText(s.provider))
		}
	})
}

func TestSub2apiTruncatedFirstLookupDoesNotOvertakeUnvisitedOrOlderDue(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	const (
		lead        = sub2apiTestRequest1
		truncated   = sub2apiTestRequest2
		unvisited   = sub2apiTestRequest3
		later       = "44444444-4444-4444-8444-444444444444"
		tiedEarlier = "55555555-5555-4555-8555-555555555555"
		tiedLater   = "66666666-6666-4666-8666-666666666666"
	)
	finishSub2apiTaskForControlledRefresh(t, w, lead, truncated, unvisited, later, tiedEarlier, tiedLater)
	s := &w.sub2api
	s.target = 0
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		start := time.Now()
		s.requests[lead], s.requests[truncated], s.requests[unvisited] = sub2apiAttribution{}, sub2apiAttribution{}, sub2apiAttribution{}
		prior := sub2apiAttribution{retryNext: start.Add(-time.Second)}
		s.requests[later] = sub2apiAttribution{retryNext: start}
		s.requests[tiedEarlier], s.requests[tiedLater] = prior, prior
		var visited []string
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/v1/admin/usage" {
				return nil, errors.New("unexpected sub2api request")
			}
			id := strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
			visited = append(visited, id)
			switch {
			case id == lead:
				time.Sleep(time.Second)
			case id == truncated && time.Since(start) < sub2apiUsageTimeout:
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			response := sub2apiTestResponse("unavailable")
			response.StatusCode = http.StatusServiceUnavailable
			return response, nil
		})
		w.refreshSub2apiUsage(start)
		result := takeSub2apiUsageResult(t, w)
		if !slices.Equal(visited, []string{lead, truncated}) || !errors.Is(result.err, context.DeadlineExceeded) || result.failed[truncated].err != nil {
			t.Fatalf("expected a truncated lookup with no outcome: visited=%v err=%v failures=%v", visited, result.err, result.failed)
		}
		finished := time.Now()
		w.sub2apiUsageFinished(result, finished)
		if got := s.requests[truncated]; !got.retryNext.IsZero() || !got.retryUntil.IsZero() {
			t.Fatalf("truncation changed retry eligibility: %+v", got)
		}
		if s.requests[unvisited] != (sub2apiAttribution{}) || s.requests[tiedEarlier] != prior {
			t.Fatalf("batch expiry changed unvisited tail: %+v", s.requests)
		}
		visited = nil
		w.refreshSub2apiUsage(finished)
		result = takeSub2apiUsageResult(t, w)
		want := []string{unvisited, tiedEarlier, tiedLater, later, truncated}
		if !slices.Equal(visited, want) {
			t.Fatalf("no-cutoff lookup order: got %v, want %v", visited, want)
		}
		w.sub2apiUsageFinished(result, time.Now())
	})
}

func TestSub2apiConfirmedQuotaRefreshSurvivesStalledAttribution(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	client, scope := w.b.sub2apiHTTP()
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		ledgerStarted := make(chan struct{})
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/2/quota") {
				select {
				case <-ledgerStarted:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"plus","rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":12}}}}`), nil
			}
			close(ledgerStarted)
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		batch, cancel := context.WithTimeout(context.Background(), sub2apiUsageTimeout)
		defer cancel()
		request := &sub2apiUsageRequest{accounts: []int64{2}, unresolved: []sub2apiLedgerLookup{{id: sub2apiTestRequest2}}}
		started := time.Now()
		result := w.b.querySub2apiUsage(batch, client, scope, request)
		if elapsed := time.Since(started); elapsed != sub2apiUsageTimeout {
			t.Fatalf("mixed batch used %v, want its shared %v deadline", elapsed, sub2apiUsageTimeout)
		}
		if !errors.Is(result.err, context.DeadlineExceeded) || !errors.Is(result.failed[sub2apiTestRequest2].err, context.DeadlineExceeded) {
			t.Fatalf("expected full ledger timeout with ID backoff: err=%v, failed=%v", result.err, result.failed)
		}
		sample := w.b.providerUsage.load(sub2apiAccountKey(scope, 2)).sample
		if got := sample.text(time.Now()); got != "Plus 5h 12%" {
			t.Fatalf("stalled attribution starved the confirmed account: %q", got)
		}
	})
}

func TestSub2apiUrgentLedgerRetrySurvivesStalledConfirmedQuota(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	finishSub2apiTaskForControlledRefresh(t, w, sub2apiTestRequest1, sub2apiTestRequest2, sub2apiTestRequest3)
	s := &w.sub2api
	s.requests[sub2apiTestRequest1] = sub2apiAttribution{account: 2}
	s.accounts = []int64{2}

	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		quotaStarted := make(chan struct{})
		var visited []string
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v1/admin/openai/accounts/2/quota":
				close(quotaStarted)
				<-req.Context().Done()
				return nil, req.Context().Err()
			case "/api/v1/admin/usage":
				id := strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
				visited = append(visited, id)
				if id == sub2apiTestRequest3 {
					select {
					case <-quotaStarted:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + id + `","account_id":3}]}}`), nil
				}
				return sub2apiTestResponse(sub2apiEmptyLedger), nil
			case "/api/v1/admin/openai/accounts/3/quota":
				return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"prolite","rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":100}}}}`), nil
			default:
				return transport.RoundTrip(req)
			}
		})
		now := time.Now()
		s.requests[sub2apiTestRequest2] = sub2apiAttribution{retryNext: now, retryUntil: now.Add(2 * time.Second)}
		s.requests[sub2apiTestRequest3] = sub2apiAttribution{retryNext: now, retryUntil: now.Add(time.Second)}
		w.refreshSub2apiUsage(now)
		result := takeSub2apiUsageResult(t, w)
		if elapsed := time.Since(now); elapsed != sub2apiUsageTimeout || !errors.Is(result.err, context.DeadlineExceeded) {
			t.Fatalf("confirmed quota did not stop at the wall deadline: elapsed=%v err=%v", elapsed, result.err)
		}
		if !slices.Equal(visited, []string{sub2apiTestRequest3, sub2apiTestRequest2}) || result.resolved[sub2apiTestRequest3] != 3 {
			t.Fatalf("stalled quota blocked the earliest ledger retry: visited=%v resolved=%v", visited, result.resolved)
		}
		w.sub2apiUsageFinished(result, time.Now())
		if got := finalReplyStatus(t, w, 2, "answer"); !strings.Contains(got, "Prolite 7d 100%") {
			t.Fatalf("stalled known quota blocked the newly attributed account's sample: %q", got)
		}
	})
}

func TestSub2apiDueRetryPrecedesUpcomingPeerAtEqualCutoff(t *testing.T) {
	const upcoming, due, earlier = sub2apiTestRequest1, sub2apiTestRequest2, sub2apiTestRequest3
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	finishSub2apiTaskForControlledRefresh(t, w, upcoming, due, earlier)
	s := &w.sub2api
	s.target = 0
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		start := time.Now()
		earliestReady, upcomingReady := start.Add(time.Second), start.Add(2*time.Second)
		cutoff := start.Add(4 * time.Second)
		s.requests[earlier] = sub2apiAttribution{retryNext: earliestReady, retryUntil: start.Add(3 * time.Second)}
		s.requests[upcoming] = sub2apiAttribution{retryNext: upcomingReady, retryUntil: cutoff}
		s.requests[due] = sub2apiAttribution{retryNext: start, retryUntil: cutoff}
		s.rotateSub2apiLookup(due, start)
		type dispatch struct {
			id string
			at time.Time
		}
		var visited []dispatch
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/api/v1/admin/usage" {
				return nil, errors.New("unexpected sub2api request")
			}
			id := strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
			visited = append(visited, dispatch{id, time.Now()})
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		})
		w.refreshSub2apiUsage(start)
		result := takeSub2apiUsageResult(t, w)
		want := []dispatch{{earlier, earliestReady}, {due, earliestReady}, {upcoming, upcomingReady}}
		if !slices.Equal(visited, want) {
			t.Fatalf("ledger dispatches: got %v, want %v", visited, want)
		}
		w.sub2apiUsageFinished(result, time.Now())
	})
}

func TestSub2apiUpcomingLedgerRetrySurvivesBusyBatch(t *testing.T) {
	const slow, upcoming = sub2apiTestRequest1, sub2apiTestRequest2
	for _, mode := range []string{"slow-ledger", "slow-quota"} {
		t.Run(mode, func(t *testing.T) {
			w, _, _, _ := sub2apiTestWorker(t, nil, nil)
			finishSub2apiTaskForControlledRefresh(t, w, slow, upcoming)
			s := &w.sub2api
			synctest.Test(t, func(t *testing.T) {
				transport := http.DefaultTransport
				defer func() { http.DefaultTransport = transport }()
				defer w.background.Wait()
				now := time.Now()
				prior := sub2apiAttribution{retryNext: now.Add(time.Second), retryUntil: now.Add(2 * time.Second)}
				s.requests[upcoming] = prior
				s.requests[slow] = sub2apiAttribution{}
				if mode == "slow-quota" {
					s.requests[slow] = sub2apiAttribution{account: 3}
					s.accounts = []int64{3}
				}
				type dispatch struct {
					id       string
					at       time.Time
					deadline time.Time
				}
				dispatched := make(chan dispatch, 2)
				quotaStarted := make(chan struct{})
				http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
					switch req.URL.Path {
					case "/api/v1/admin/usage":
						id := strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
						deadline, _ := req.Context().Deadline()
						dispatched <- dispatch{id: id, at: time.Now(), deadline: deadline}
						if id == upcoming {
							return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + id + `","account_id":3}]}}`), nil
						}
					case "/api/v1/admin/openai/accounts/3/quota":
						close(quotaStarted)
					default:
						return nil, errors.New("unexpected sub2api request")
					}
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				w.refreshSub2apiUsage(now)
				synctest.Wait()
				if early := len(dispatched); early != 0 {
					t.Fatalf("ledger dispatched %d requests before retryNext", early)
				}
				if mode == "slow-quota" {
					select {
					case <-quotaStarted:
					default:
						t.Fatal("waiting for retryNext delayed the confirmed quota request")
					}
				}
				result := takeSub2apiUsageResult(t, w)
				close(dispatched)
				var ledger []dispatch
				for lookup := range dispatched {
					ledger = append(ledger, lookup)
				}
				batchDeadline := now.Add(sub2apiUsageTimeout)
				if !time.Now().Equal(batchDeadline) || !errors.Is(result.err, context.DeadlineExceeded) {
					t.Fatalf("batch exceeded or failed to use its wall budget: elapsed=%v err=%v", time.Since(now), result.err)
				}
				want := []dispatch{{id: upcoming, at: prior.retryNext, deadline: prior.retryUntil}}
				if mode == "slow-ledger" {
					want = append(want, dispatch{id: slow, at: prior.retryNext, deadline: batchDeadline})
				}
				if !slices.Equal(ledger, want) || result.resolved[upcoming] != 3 || len(result.failed) != 0 {
					t.Fatalf("upcoming retry lost its slot or the tail got backoff: dispatched=%v want=%v resolved=%v failed=%v", ledger, want, result.resolved, result.failed)
				}
				w.sub2apiUsageFinished(result, time.Now())
				if got := s.requests[upcoming].account; got != 3 {
					t.Fatalf("upcoming retry did not settle: account=%d", got)
				}
			})
		})
	}
}

func TestSub2apiLedgerMissKeepsRetryBeforeCutoffAfterSlowBatch(t *testing.T) {
	const retrying, slow, known = sub2apiTestRequest1, sub2apiTestRequest2, sub2apiTestRequest3
	const cooled = "44444444-4444-4444-8444-444444444444"
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	finishSub2apiTaskForControlledRefresh(t, w, retrying, slow, known, cooled)
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		start := time.Now()
		cutoff := start.Add(3 * time.Second)
		w.sub2api.requests[retrying] = sub2apiAttribution{retryNext: start, retryUntil: cutoff}
		w.sub2api.requests[slow] = sub2apiAttribution{}
		w.sub2api.requests[known] = sub2apiAttribution{account: 2}
		w.sub2api.accounts = []int64{2}
		w.sub2api.requests[cooled] = sub2apiAttribution{retryNext: start.Add(2 * time.Second)}
		_, scope := w.b.sub2apiHTTP()
		w.b.providerUsage.claim(sub2apiAccountKey(scope, 2), start.Add(2*time.Second-providerUsageInterval))
		var attempts []time.Time
		var knownQuotaCalls, cooledLookups int
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v1/admin/usage":
				switch req.URL.Query().Get("request_id") {
				case "client:" + slow:
					time.Sleep(2500 * time.Millisecond)
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				case "client:" + cooled:
					cooledLookups++
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				case "client:" + retrying:
					attempts = append(attempts, time.Now())
					if len(attempts) == 1 {
						return sub2apiTestResponse(sub2apiEmptyLedger), nil
					}
				default:
					return nil, errors.New("unexpected ledger lookup")
				}
				return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + retrying + `","account_id":3}]}}`), nil
			case "/api/v1/admin/openai/accounts/2/quota":
				knownQuotaCalls++
				return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"plus","rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":12}}}}`), nil
			case "/api/v1/admin/openai/accounts/3/quota":
				return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"prolite","rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":100}}}}`), nil
			default:
				return nil, errors.New("unexpected sub2api request")
			}
		})
		// The batch starts on a tick. The next tick finds it pending, and
		// the following tick lands exactly at the exclusive cutoff.
		ticks := time.NewTicker(1500 * time.Millisecond)
		defer ticks.Stop()
		w.refreshProviderUsage(start)
		<-ticks.C
		w.refreshProviderUsage(time.Now())
		result := takeSub2apiUsageResult(t, w)
		settledAt := time.Now()
		if settledAt.Sub(start) != 2500*time.Millisecond {
			t.Fatalf("slow batch settled after %v, want 2.5s", settledAt.Sub(start))
		}
		w.sub2apiUsageFinished(result, settledAt)
		if got := w.sub2api.requests[retrying]; !got.retryNext.Equal(start.Add(sub2apiRetryInterval)) || !got.retryUntil.Equal(cutoff) {
			t.Fatalf("miss moved retry eligibility or cutoff: %+v", got)
		}
		select {
		case result = <-w.sub2api.results:
			w.sub2apiUsageFinished(result, time.Now())
		case <-ticks.C:
			t.Fatal("result settlement lost the final retry before the next worker tick")
		}
		if got := finalReplyStatus(t, w, 2, "answer"); !slices.Equal(attempts, []time.Time{start, settledAt}) || !strings.Contains(got, "Prolite 7d 100%") {
			t.Fatalf("ready ledger row lost its final retry: attempts=%v, header=%q", attempts, got)
		}
		if cooledLookups != 0 || knownQuotaCalls != 0 {
			t.Fatalf("result settlement also dispatched ordinary work: ledger=%d quota=%d", cooledLookups, knownQuotaCalls)
		}
		<-ticks.C
		w.refreshProviderUsage(time.Now())
		awaitSub2apiUsage(t, w)
		if cooledLookups != 1 || knownQuotaCalls != 1 || len(attempts) != 2 {
			t.Fatalf("next tick lost ordinary work or repeated the last retry: ledger=%d quota=%d retries=%v", cooledLookups, knownQuotaCalls, attempts)
		}
	})
}

func TestSub2apiLedgerResponseWinsAtDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cutoff   bool
		notReady bool
	}{
		{name: "batch-miss", notReady: true},
		{name: "cutoff-miss", cutoff: true, notReady: true},
		{name: "batch-failure"},
		{name: "cutoff-failure", cutoff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _, _, _ := sub2apiTestWorker(t, nil, nil)
			const id = sub2apiTestRequest1
			finishSub2apiTaskForControlledRefresh(t, w, id)
			synctest.Test(t, func(t *testing.T) {
				transport := http.DefaultTransport
				defer func() { http.DefaultTransport = transport }()
				defer w.background.Wait()
				response := sub2apiTestResponse(sub2apiEmptyLedger)
				if !tc.notReady {
					response.StatusCode = http.StatusServiceUnavailable
				}
				http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/api/v1/admin/usage" {
						return nil, errors.New("unexpected sub2api request")
					}
					// Deliver a complete response as the context expires, not an
					// I/O error caused by interruption.
					<-req.Context().Done()
					return response, nil
				})
				now := time.Now()
				prior := sub2apiAttribution{retryNext: now}
				elapsed := sub2apiUsageTimeout
				if tc.cutoff {
					elapsed = time.Second
					prior.retryUntil = now.Add(elapsed)
				}
				w.sub2api.requests[id] = prior
				w.refreshSub2apiUsage(now)
				result := takeSub2apiUsageResult(t, w)
				if got := time.Since(now); got != elapsed {
					t.Fatalf("lookup finished after %v, want %v", got, elapsed)
				}
				if err := result.failed[id].err; err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sub2api.ErrNotReady) != tc.notReady {
					t.Fatalf("deadline overwrote a completed ledger response: %v", err)
				}
				finished := time.Now()
				w.sub2apiUsageFinished(result, finished)
				want := sub2apiAttribution{retryNext: finished.Add(providerUsageInterval)}
				if tc.notReady {
					want = sub2apiAttribution{retryNext: finished.Add(sub2apiRetryInterval), retryUntil: prior.retryUntil}
					if want.retryUntil.IsZero() {
						want.retryUntil = finished.Add(sub2apiRetryWindow)
					}
				}
				if got := w.sub2api.requests[id]; got != want {
					t.Fatalf("completed response chose the wrong retry policy: got %+v, want %+v", got, want)
				}
			})
		})
	}
}

func TestSub2apiLedgerTimeoutHonorsAttemptBudgetAndCutoff(t *testing.T) {
	for _, mode := range []string{"whole-budget", "retry-window", "stale-tick", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			w, _, _, _ := sub2apiTestWorker(t, nil, nil)
			ids := []string{sub2apiTestRequest1}
			wantElapsed := sub2apiUsageTimeout
			wantDispatches := 1
			switch mode {
			case "retry-window":
				wantElapsed = time.Second
				// This equally urgent ID is selected by the actor but expires while
				// the first lookup is stalled, so it must never reach the transport.
				ids = append(ids, sub2apiTestRequest2)
			case "stale-tick":
				wantElapsed = 0
				wantDispatches = 0
			case "cancelled":
				wantElapsed = 0
			}
			finishSub2apiTaskForControlledRefresh(t, w, ids...)
			synctest.Test(t, func(t *testing.T) {
				transport := http.DefaultTransport
				defer func() { http.DefaultTransport = transport }()
				defer w.background.Wait()
				started := make(chan string, len(ids))
				http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/api/v1/admin/usage" {
						return transport.RoundTrip(req)
					}
					started <- strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
					<-req.Context().Done()
					return nil, req.Context().Err()
				})
				wallNow := time.Now()
				actorNow := wallNow
				prior := sub2apiAttribution{retryNext: actorNow}
				switch mode {
				case "retry-window":
					prior.retryUntil = wallNow.Add(wantElapsed)
				case "stale-tick":
					// The actor's tick timestamp may precede dispatch. It must not
					// move a deadline that already elapsed in wall time.
					actorNow = wallNow.Add(-time.Second)
					prior = sub2apiAttribution{retryNext: actorNow, retryUntil: wallNow}
				}
				for _, id := range ids {
					w.sub2api.requests[id] = prior
				}
				w.refreshSub2apiUsage(actorNow)
				if mode == "cancelled" {
					synctest.Wait()
					if len(started) != 1 {
						t.Fatal("cancellation was not exercised against an in-flight lookup")
					}
					w.sub2api.pending.cancel()
				}
				result := takeSub2apiUsageResult(t, w)
				if elapsed := time.Since(wallNow); elapsed != wantElapsed {
					t.Fatalf("lookup finished after %v, want %v", elapsed, wantElapsed)
				}
				if got := len(started); got != wantDispatches {
					t.Fatalf("dispatched %d lookups, want %d", got, wantDispatches)
				}
				if wantDispatches != 0 {
					if id := <-started; id != sub2apiTestRequest1 {
						t.Fatalf("dispatched unexpected lookup %s", id)
					}
				}
				finished := time.Now()
				w.sub2apiUsageFinished(result, finished)
				want := prior
				if mode == "whole-budget" {
					want.retryNext = finished.Add(providerUsageInterval)
				}
				for _, id := range ids {
					got := w.sub2api.requests[id]
					if mode == "cancelled" {
						// Ordering changes, but an interrupted attempt never changes eligibility.
						got.interruptedAt = time.Time{}
					}
					if got != want {
						t.Fatalf("retry state for %s: got %+v, want %+v", id, got, want)
					}
				}
			})
		})
	}
}

func TestSub2apiNewTaskDiscardsLateAttribution(t *testing.T) {
	w, command, _, _ := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	var result sub2apiUsageResult
	select {
	case result = <-w.sub2api.results:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP result missing")
	}
	before := finalReplyStatus(t, w, 2, "answer")
	command("missing-terminal")
	w.dispatch()
	drainWatchdogEvents(t, w)
	w.sub2apiUsageFinished(result, time.Now())
	if got := w.providerUsageText("openai-codex", true); got != "" {
		t.Fatalf("new task borrowed an unconfirmed account: %q", got)
	}
	if got := finalReplyStatus(t, w, 2, "answer"); got != before {
		t.Fatal("late attribution changed the previous task header after replacement")
	}
}

func TestSub2apiHistoricalSnapshotDoesNotAdoptNextTaskAccount(t *testing.T) {
	w, command, _, _ := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	snapshot := w.sub2api.sub2apiQuotaSnapshot
	before := finalReplyStatus(t, w, 2, "answer")
	command("missing-terminal")
	w.dispatch()
	drainWatchdogEvents(t, w)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	if got := w.providerUsageText("openai-codex", true); got != "Prolite 7d 100%" {
		t.Fatalf("next task did not use its newly refreshed account quota: %q", got)
	}
	if got := snapshot.text(time.Now().Add(365 * 24 * time.Hour)); got != "Plus 1% 16%" {
		t.Fatalf("historical last-good disappeared or adopted another account: %q", got)
	}
	if got := finalReplyStatus(t, w, 2, "answer"); got != before {
		t.Fatalf("next task changed historical final header: %q / %q", got, before)
	}
}

func TestSub2apiMissingQuotaKeepsLastGoodDisplay(t *testing.T) {
	w, command, _, _ := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	command("missing-terminal")
	w.dispatch()
	drainWatchdogEvents(t, w)
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if strings.HasSuffix(req.URL.Path, "/3/quota") {
			return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"prolite"}}`)
		}
		return nil
	})
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	if w.sub2api.requests[sub2apiTestRequest2].account != 3 {
		t.Fatal("new account attribution was not retained for an empty quota response")
	}
	if got := w.providerUsageText("openai-codex", true); got != "↻ Plus 1% 16%" {
		t.Fatalf("empty quota for the new account hid or failed to mark the last-good display: %q", got)
	}
}

func TestSub2apiConcurrentColdCacheCommitBackfillsConsumer(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	w, _, _, calls := sub2apiTestWorker(t, gate, started)
	client, scope := w.b.sub2apiHTTP()
	other := make(chan sub2apiUsageResult, 1)
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		other <- w.b.querySub2apiUsage(w.ctx, client, scope, &sub2apiUsageRequest{accounts: []int64{2}})
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("shared cold-cache quota read did not start")
	}
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	if got := w.providerUsageText("openai-codex", true); got != "" {
		t.Fatalf("a claimed cold cache fabricated a sample: %q", got)
	}
	if queueState(t, w, 2) != "done" {
		t.Fatal("another worker's quota refresh blocked task completion")
	}
	close(gate)
	select {
	case result := <-other:
		if result.err != nil {
			t.Fatalf("shared quota sampling failed: %v", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shared quota sample was not committed")
	}
	// The actor's normal refresh tick must observe the commit during cooldown.
	w.refreshProviderUsage(time.Now())
	if got := finalReplyStatus(t, w, 2, "answer"); !strings.Contains(got, "Plus 1% 16%") {
		t.Fatalf("shared successful sampling did not promptly backfill its consumer: %q", got)
	}
	if calls.Load() != 1 || w.sub2api.pending != nil {
		t.Fatalf("observing a shared commit repeated HTTP quota sampling: calls=%d pending=%t", calls.Load(), w.sub2api.pending != nil)
	}
}

func TestSub2apiQuotaFailureAfterAttributionDoesNotExhaustRefresh(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	var published, quotaReady atomic.Bool
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if req.URL.Path == "/api/v1/admin/usage" && !published.Load() {
			return sub2apiTestResponse(sub2apiEmptyLedger)
		}
		if strings.HasSuffix(req.URL.Path, "/quota") && !quotaReady.Load() {
			response := sub2apiTestResponse("unavailable")
			response.StatusCode = http.StatusServiceUnavailable
			return response
		}
		return nil
	})
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	now := time.Now()
	w.refreshSub2apiUsage(now)
	awaitSub2apiUsageAt(t, w, now)
	published.Store(true)
	now = w.sub2api.requests[sub2apiTestRequest1].retryNext
	w.refreshSub2apiUsage(now)
	awaitSub2apiUsageAt(t, w, now)
	if w.sub2api.requests[sub2apiTestRequest1].account != 2 {
		t.Fatal("ledger publication did not confirm the account")
	}
	quotaReady.Store(true)
	w.b.providerUsage.Lock()
	for key, entry := range w.b.providerUsage.entries {
		entry.next = time.Now().Add(-time.Second)
		w.b.providerUsage.entries[key] = entry
	}
	w.b.providerUsage.Unlock()
	w.refreshSub2apiUsage(now.Add(providerUsageInterval))
	awaitSub2apiUsageAt(t, w, now.Add(providerUsageInterval))
	if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16%" {
		t.Fatalf("finished attribution left quota refresh stuck in its retry window: %q", got)
	}
}

func TestSub2apiOrdinaryContinuationPreservesTaskAccounts(t *testing.T) {
	for _, mode := range []string{"first-account", "second-account", "delayed-ledger"} {
		t.Run(mode, func(t *testing.T) {
			w, _, _, calls := sub2apiTestWorker(t, nil, nil)
			var published atomic.Bool
			published.Store(mode != "delayed-ledger")
			interceptSub2api(t, w, func(req *http.Request) *http.Response {
				if req.URL.Path == "/api/v1/admin/usage" && !published.Load() {
					return sub2apiTestResponse(sub2apiEmptyLedger)
				}
				return nil
			})
			sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
			active, turn := w.active, w.turn
			w.event([]byte(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"first round"}}`))
			w.event([]byte(`{"type":"agent_end","isTerminal":false,"messages":[]}`))
			w.event([]byte(`{"type":"agent_start"}`))
			if w.active != active || w.turn != turn {
				t.Fatal("ordinary continuation replaced its task")
			}
			if mode == "second-account" {
				sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
			}
			w.refreshProviderUsage(time.Now().Add(time.Hour))
			if w.sub2api.pending != nil || calls.Load() != 0 {
				t.Fatal("ordinary continuation started HTTP before terminal settlement")
			}
			finishSub2apiTask(t, w)
			awaitSub2apiUsage(t, w)
			if mode == "delayed-ledger" {
				published.Store(true)
				w.refreshProviderUsage(w.sub2api.requests[sub2apiTestRequest1].retryNext)
				awaitSub2apiUsage(t, w)
			}
			header := finalReplyStatus(t, w, 2, "first round", "answer")
			want := "Plus 1% 16%"
			if mode == "second-account" {
				want += " · Prolite 7d 100%"
			}
			if !strings.Contains(header, want) || queueState(t, w, 2) != "done" {
				t.Fatalf("continuation lost confirmed or pending task accounts: header=%q want=%q", header, want)
			}
		})
	}
}

func TestSub2apiExhaustedAttributionKeepsConfirmedAccountRefreshing(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	finishSub2apiTaskForControlledRefresh(t, w, sub2apiTestRequest1, sub2apiTestRequest2)
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		start := time.Now()
		var missingLookups, quotaCalls []time.Time
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v1/admin/usage":
				id := req.URL.Query().Get("request_id")
				if id == "client:"+sub2apiTestRequest2 {
					missingLookups = append(missingLookups, time.Now())
					return sub2apiTestResponse(sub2apiEmptyLedger), nil
				}
				return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"` + id + `","account_id":2}]}}`), nil
			case "/api/v1/admin/openai/accounts/2/quota":
				quotaCalls = append(quotaCalls, time.Now())
				if time.Since(start) < providerUsageInterval {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				}
				return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"plus","rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":12}}}}`), nil
			default:
				return nil, errors.New("unexpected sub2api request")
			}
		})
		w.sub2api.requests[sub2apiTestRequest1] = sub2apiAttribution{}
		w.sub2api.requests[sub2apiTestRequest2] = sub2apiAttribution{}
		refresh := func() {
			w.refreshProviderUsage(time.Now())
			awaitSub2apiUsage(t, w)
		}
		deadline := start.Add(10 * time.Second)
		for i := range 10 {
			at := start.Add(time.Duration(i) * time.Second)
			time.Sleep(time.Until(at))
			refresh()
			if len(missingLookups) != 1+i || !missingLookups[i].Equal(at) {
				t.Fatalf("retry at %v did not perform its one ledger lookup: %v", at, missingLookups)
			}
			if got := w.sub2api.requests[sub2apiTestRequest2].retryUntil; !got.Equal(deadline) {
				t.Fatalf("retry at %v moved its cutoff: got %v, want %v", at, got, deadline)
			}
		}
		time.Sleep(time.Until(deadline))
		refresh()
		if len(missingLookups) != 10 || !slices.Equal(quotaCalls, []time.Time{start}) {
			t.Fatalf("exact cutoff changed HTTP work: ledger=%v quota=%v", missingLookups, quotaCalls)
		}
		for i := 1; i <= 2; i++ {
			at := start.Add(time.Duration(i) * providerUsageInterval)
			time.Sleep(time.Until(at))
			refresh()
			if got := finalReplyStatus(t, w, 2, "answer"); !strings.Contains(got, "Plus 5h 12%") {
				t.Fatalf("exhausted ledger blocked a confirmed account refresh: %q", got)
			}
			if len(quotaCalls) != i+1 || !quotaCalls[i].Equal(at) || len(missingLookups) != 10 {
				t.Fatalf("quota refresh repeated exhausted attribution or missed its cadence: quota=%v ledger=%v", quotaCalls, missingLookups)
			}
		}
	})
}

func TestSub2apiNewInputCancelsRefreshWithoutLosingConfirmedAccount(t *testing.T) {
	w, command, _, calls := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	started, cancelled := make(chan struct{}, 1), make(chan struct{}, 1)
	interceptSub2api(t, w, func(req *http.Request) *http.Response {
		if strings.HasSuffix(req.URL.Path, "/2/quota") {
			started <- struct{}{}
			<-req.Context().Done()
			cancelled <- struct{}{}
			return sub2apiTestResponse("cancelled")
		}
		return nil
	})
	w.b.providerUsage.Lock()
	for key, entry := range w.b.providerUsage.entries {
		entry.next = time.Now().Add(-time.Second)
		w.b.providerUsage.entries[key] = entry
	}
	w.b.providerUsage.Unlock()
	w.sub2api.next = time.Time{}
	w.refreshProviderUsage(time.Now())
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("quota refresh did not start")
	}
	command("/queue")
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("new input did not cancel in-flight HTTP")
	}
	awaitSub2apiUsage(t, w)
	if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16%" {
		t.Fatalf("read-only input discarded the confirmed current-turn quota: %q", got)
	}
	w.refreshProviderUsage(time.Now())
	awaitSub2apiUsage(t, w)
	if calls.Load() != 1 {
		t.Fatal("cancelled refresh rolled back an already-started quota claim")
	}
}

func TestSub2apiQueueRotatesInterruptedAttribution(t *testing.T) {
	const slow, healthy = sub2apiTestRequest1, sub2apiTestRequest2
	const prefix = "00000000-0000-4000-8000-000000000000"
	for _, tc := range []struct {
		name            string
		interrupted     []string
		completedPrefix bool
	}{
		{"untried", []string{slow}, false},
		{"due-again", []string{slow, healthy, slow}, false},
		{"shared-cutoff", []string{slow, healthy, slow}, false},
		{"completed-prefix", []string{slow}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, command, _, _ := sub2apiTestWorker(t, nil, nil)
			ids := []string{slow, healthy}
			if tc.completedPrefix {
				ids = append(ids, prefix)
			}
			finishSub2apiTaskForControlledRefresh(t, w, ids...)
			s := &w.sub2api
			var slowState, healthyState sub2apiAttribution
			if tc.name == "due-again" {
				now := time.Now()
				slowState.retryNext = now.Add(-2 * time.Second)
				healthyState.retryNext = now.Add(-time.Second)
			} else if tc.name == "shared-cutoff" {
				now := time.Now()
				slowState = sub2apiAttribution{retryNext: now.Add(-time.Second), retryUntil: now.Add(sub2apiRetryWindow)}
				healthyState = slowState
			}
			s.requests[slow], s.requests[healthy] = slowState, healthyState
			if tc.completedPrefix {
				s.requests[prefix] = sub2apiAttribution{}
			}
			visited := make(chan *http.Request, len(ids))
			var settle atomic.Bool
			interceptSub2api(t, w, func(req *http.Request) *http.Response {
				if req.URL.Path != "/api/v1/admin/usage" {
					return nil
				}
				id := strings.TrimPrefix(req.URL.Query().Get("request_id"), "client:")
				visited <- req
				if id != prefix && !settle.Load() {
					<-req.Context().Done()
					// A response can win the transport race after cancellation.
					return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"client:` + id + `","account_id":2}]}}`)
				}
				if id == healthy {
					return nil
				}
				response := sub2apiTestResponse("unavailable")
				response.StatusCode = http.StatusServiceUnavailable
				return response
			})
			nextDispatch := func(want string) context.Context {
				t.Helper()
				select {
				case req := <-visited:
					if got := req.URL.Query().Get("request_id"); got != "client:"+want {
						t.Fatalf("next idle batch started with %s, want %s", got, want)
					}
					return req.Context()
				case <-time.After(3 * time.Second):
					t.Fatal("idle batch did not dispatch a ledger lookup")
				}
				return nil
			}
			startBatch := func(want string) context.Context {
				w.refreshProviderUsage(time.Now())
				if tc.completedPrefix {
					// The earlier, completed lookup is not the one to move.
					nextDispatch(prefix)
				}
				return nextDispatch(want)
			}
			epoch := s.epoch
			for _, want := range tc.interrupted {
				attempt := startBatch(want)
				command("/queue")
				if !errors.Is(attempt.Err(), context.Canceled) || s.pending != nil || s.epoch != epoch {
					t.Fatal("/queue did not cancel the batch while preserving the task")
				}
				select {
				case result := <-s.results:
					if result.resolved[want] != 2 {
						t.Fatalf("cancelled ledger request did not return the intended late response: %+v", result.resolved)
					}
					w.sub2apiUsageFinished(result, time.Now())
				case <-time.After(3 * time.Second):
					t.Fatal("cancelled batch did not return before its deadline")
				}
				for id, prior := range map[string]sub2apiAttribution{slow: slowState, healthy: healthyState} {
					if got := s.requests[id]; got.retryNext != prior.retryNext || got.retryUntil != prior.retryUntil || got.account != 0 {
						t.Fatalf("cancelled lookup changed eligibility or attribution for %s: %+v", id, got)
					}
				}
			}
			settle.Store(true)
			startBatch(healthy)
			awaitSub2apiUsage(t, w)
			if got := finalReplyStatus(t, w, 2, "answer"); s.requests[healthy].account != 3 || !strings.Contains(got, "Prolite 7d 100%") {
				t.Fatalf("healthy lookup did not settle and backfill on the next idle batch: attribution=%+v header=%q", s.requests[healthy], got)
			}
		})
	}
}

func TestSub2apiPeriodicRefreshRequiresSharedIdleGate(t *testing.T) {
	w, _, _, calls := sub2apiTestWorker(t, nil, nil)
	sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest1)
	finishSub2apiTask(t, w)
	awaitSub2apiUsage(t, w)
	for _, tc := range []struct {
		name string
		busy *bool
	}{
		{"continuation", &w.awaitingContinuation},
		{"steer", &w.steerFence.active},
		{"research", &w.research.enabled},
		{"research-disable", &w.research.disablePending},
		{"restore", &w.restoring},
		{"resume", &w.runtimeResuming},
		{"rpc", &w.rpcOperationActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.b.providerUsage.Lock()
			for key, entry := range w.b.providerUsage.entries {
				entry.next = time.Now().Add(-time.Second)
				w.b.providerUsage.entries[key] = entry
			}
			w.b.providerUsage.Unlock()
			w.sub2api.next = time.Time{}
			before := calls.Load()
			*tc.busy = true
			w.refreshProviderUsage(time.Now())
			if w.sub2api.pending != nil || calls.Load() != before {
				t.Fatal("periodic quota HTTP bypassed the shared idle gate")
			}
			if got := w.providerUsageText("openai-codex", true); got != "Plus 1% 16%" {
				t.Fatalf("busy gate hid freshly sampled quota: %q", got)
			}
			*tc.busy = false
			w.refreshProviderUsage(time.Now())
			awaitSub2apiUsage(t, w)
			if calls.Load() != before+1 {
				t.Fatal("returning to idle did not resume quota refresh")
			}
		})
	}
}

func TestSub2apiCancelledBatchKeepsUnqueriedAccountRefreshable(t *testing.T) {
	for _, mode := range []string{"cancelled", "expired"} {
		t.Run(mode, func(t *testing.T) {
			w, _, _, calls := sub2apiTestWorker(t, nil, nil)
			ctx, cancel := context.WithCancel(w.ctx)
			wantErr := context.Canceled
			if mode == "expired" {
				cancel()
				ctx, cancel = context.WithDeadline(w.ctx, time.Now().Add(-time.Second))
				wantErr = context.DeadlineExceeded
			}
			t.Cleanup(cancel)
			interceptSub2api(t, w, func(req *http.Request) *http.Response {
				if strings.HasSuffix(req.URL.Path, "/2/quota") {
					cancel()
				}
				return nil
			})
			client, scope := w.b.sub2apiHTTP()
			result := w.b.querySub2apiUsage(ctx, client, scope, &sub2apiUsageRequest{accounts: []int64{2, 3}})
			if !errors.Is(result.err, wantErr) {
				t.Fatalf("cancelled batch returned %v, want %v", result.err, wantErr)
			}
			sub2apiTestNotify(t, w, "openai-codex", w.binding.SessionID, sub2apiTestRequest2)
			awaitSub2apiUsage(t, w)
			finishSub2apiTask(t, w)
			awaitSub2apiUsage(t, w)
			header := finalReplyStatus(t, w, 2, "answer")
			if !strings.Contains(header, "Prolite 7d 100%") || calls.Load() != 1 {
				t.Fatalf("cancelled batch blocked a fresh account query: header=%q quota_calls=%d", header, calls.Load())
			}
		})
	}
}

func TestSub2apiBatchTimeoutKeepsUnqueriedAccountRefreshable(t *testing.T) {
	w, _, _, _ := sub2apiTestWorker(t, nil, nil)
	ids := []string{sub2apiTestRequest1, sub2apiTestRequest2}
	finishSub2apiTaskForControlledRefresh(t, w, ids...)
	synctest.Test(t, func(t *testing.T) {
		transport := http.DefaultTransport
		defer func() { http.DefaultTransport = transport }()
		defer w.background.Wait()
		var quotaCalls []string
		http.DefaultTransport = logTestTransport(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v1/admin/usage":
				id := req.URL.Query().Get("request_id")
				account := "2"
				if id == "client:"+sub2apiTestRequest2 {
					account = "3"
				}
				return sub2apiTestResponse(`{"code":0,"data":{"page":1,"total":1,"items":[{"request_id":"` + id + `","account_id":` + account + `}]}}`), nil
			case "/api/v1/admin/openai/accounts/2/quota":
				quotaCalls = append(quotaCalls, "2")
				<-req.Context().Done()
				return nil, req.Context().Err()
			case "/api/v1/admin/openai/accounts/3/quota":
				quotaCalls = append(quotaCalls, "3")
				return sub2apiTestResponse(`{"code":0,"data":{"plan_type":"prolite","rate_limit":{"primary_window":{"limit_window_seconds":604800,"used_percent":100}}}}`), nil
			default:
				return transport.RoundTrip(req)
			}
		})
		now := time.Now()
		for _, id := range ids {
			w.sub2api.requests[id] = sub2apiAttribution{}
		}
		w.refreshSub2apiUsage(now)
		result := takeSub2apiUsageResult(t, w)
		if !errors.Is(result.err, context.DeadlineExceeded) || len(result.resolved) != 2 || !slices.Equal(quotaCalls, []string{"2"}) {
			t.Fatalf("first quota read did not exhaust the batch: resolved=%v calls=%v err=%v", result.resolved, quotaCalls, result.err)
		}
		w.sub2apiUsageFinished(result, time.Now())
		time.Sleep(1500 * time.Millisecond)
		w.refreshProviderUsage(time.Now())
		awaitSub2apiUsage(t, w)
		header := finalReplyStatus(t, w, 2, "answer")
		if !slices.Equal(quotaCalls, []string{"2", "3"}) || !strings.Contains(header, "Prolite 7d 100%") {
			t.Fatalf("batch timeout blocked an unqueried account: calls=%v header=%q", quotaCalls, header)
		}
	})
}
