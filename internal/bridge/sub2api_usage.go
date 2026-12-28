package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"omp-telegram/internal/omp"
	"omp-telegram/internal/sub2api"
)

const (
	maxSub2apiRequests   = 64
	sub2apiUsageTimeout  = 10 * time.Second
	sub2apiRetryInterval = time.Second
	sub2apiRetryWindow   = 10 * time.Second
)

type sub2apiBridge struct {
	once   sync.Once
	client *sub2api.Client
	scope  [32]byte
}

type sub2apiQuotaSnapshot struct {
	samples []quotaSample
	cached  bool
}

func (s sub2apiQuotaSnapshot) text(now time.Time) string {
	var result strings.Builder
	for i := range s.samples {
		if !s.samples[i].available() {
			continue
		}
		if result.Len() > 0 {
			result.WriteString(" · ")
		}
		s.samples[i].appendTo(&result, now)
	}
	text := result.String()
	if s.cached && text != "" {
		return "↻ " + text
	}
	return text
}

func (s sub2apiQuotaSnapshot) cachedText(now time.Time) string {
	s.cached = true
	return s.text(now)
}

func (b *Bridge) sub2apiHTTP() (*sub2api.Client, [32]byte) {
	b.sub2api.once.Do(func() {
		c := b.cfg.Sub2API
		b.sub2api.client = sub2api.New(c.BaseURL, c.APIKey)
		b.sub2api.scope = sha256.Sum256([]byte(c.BaseURL + "\x00" + c.APIKey))
	})
	return b.sub2api.client, b.sub2api.scope
}

type sub2apiUsageState struct {
	epoch             uint64
	client            *omp.Client
	generation        int64
	catalog           uint64
	sessionID         string
	turn              uint64
	inbox             int64
	target            int64
	provider          string // Actual body provider, bound when its header is committed.
	requests          map[string]sub2apiAttribution
	lastInterruptedAt time.Time
	accounts          []int64
	invalid           bool
	lastGoodProvider  string
	lastGoodSessionID string
	lastGoodSnapshot  sub2apiQuotaSnapshot
	freshSamples      map[int64]quotaSample
	sub2apiQuotaSnapshot
	next    time.Time
	pending *sub2apiUsageRequest
	results chan sub2apiUsageResult
}

type sub2apiAttribution struct {
	account       int64
	retryNext     time.Time
	retryUntil    time.Time // Set only while waiting for a ledger row.
	interruptedAt time.Time // Scheduling only; does not change eligibility.
}

func (a sub2apiAttribution) due(now time.Time) bool {
	return a.account == 0 && !now.Before(a.retryNext) && (a.retryUntil.IsZero() || now.Before(a.retryUntil))
}

func (a sub2apiAttribution) dueSince() time.Time {
	if a.interruptedAt.After(a.retryNext) {
		return a.interruptedAt
	}
	return a.retryNext
}

type sub2apiLedgerLookup struct {
	id      string
	readyAt time.Time // Zero for a lookup already due at the scheduling tick.
	cutoff  time.Time // Absolute retry deadline; zero for a lookup outside the short retry window.
}

type sub2apiUsageRequest struct {
	epoch      uint64
	client     *omp.Client
	generation int64
	catalog    uint64
	sessionID  string
	turn       uint64
	provider   string
	cancel     context.CancelFunc
	retryOnly  bool // Result-driven batch: only short-window ledger retries and newly discovered quotas.
	unresolved []sub2apiLedgerLookup
	accounts   []int64

	dispatchMu  sync.Mutex // Orders ledger dispatch and completion against actor cancellation.
	inFlight    string
	interrupted string // Completed truncated lookup, retained until the actor settles or detaches the batch.
}

func (r *sub2apiUsageRequest) beginLookup(ctx context.Context, id string) error {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.inFlight = id
	return nil
}

func (r *sub2apiUsageRequest) cancelLookup() string {
	r.dispatchMu.Lock()
	defer r.dispatchMu.Unlock()
	r.cancel()
	if r.inFlight != "" {
		return r.inFlight
	}
	return r.interrupted
}

type sub2apiFailureSummary struct {
	count      int
	kind       string
	httpStatus int
}

func (s *sub2apiFailureSummary) add(err error) {
	kind, status := sub2api.FailureDetails(err)
	if s.count == 0 {
		s.kind, s.httpStatus = kind, status
	} else if s.kind != kind || s.httpStatus != status {
		s.kind, s.httpStatus = "multiple", 0
	}
	s.count++
}

func (s *sub2apiFailureSummary) merge(other sub2apiFailureSummary) {
	if other.count == 0 {
		return
	}
	if s.count == 0 {
		s.kind, s.httpStatus = other.kind, other.httpStatus
	} else if s.kind != other.kind || s.httpStatus != other.httpStatus {
		s.kind, s.httpStatus = "multiple", 0
	}
	s.count += other.count
}

type sub2apiQuotaRead struct {
	next        time.Time
	refreshed   map[int64]quotaSample
	stale       map[int64]struct{}
	attempted   int
	cached      int
	cacheMisses int
	empty       int
	failures    sub2apiFailureSummary
	err         error
}

type sub2apiUsageResult struct {
	request     *sub2apiUsageRequest
	resolved    map[string]int64
	failed      map[string]sub2apiLookupFailure
	interrupted string // A dispatched ledger lookup truncated by the batch context.
	quota       sub2apiQuotaRead
	next        time.Time
	err         error
	batchErr    error
}

type sub2apiLookupFailure struct {
	err         error
	completedAt time.Time
}

func (w *worker) resetSub2apiUsage() {
	s := &w.sub2api
	lastGoodProvider := s.lastGoodProvider
	lastGoodSessionID := s.lastGoodSessionID
	lastGoodSnapshot := sub2apiQuotaSnapshot{samples: slices.Clone(s.lastGoodSnapshot.samples), cached: s.lastGoodSnapshot.cached}
	if current := s.sub2apiQuotaSnapshot; s.provider != "" && s.sessionID != "" && current.text(time.Now()) != "" {
		lastGoodProvider, lastGoodSessionID = s.provider, s.sessionID
		lastGoodSnapshot = sub2apiQuotaSnapshot{samples: slices.Clone(current.samples), cached: current.cached}
	}
	if s.pending != nil {
		s.pending.cancel()
	}
	w.sub2api = sub2apiUsageState{
		epoch: s.epoch + 1, results: s.results,
		lastGoodProvider: lastGoodProvider, lastGoodSessionID: lastGoodSessionID, lastGoodSnapshot: lastGoodSnapshot,
	}
}

func (w *worker) cancelSub2apiUsage() {
	s := &w.sub2api
	if r := s.pending; r != nil {
		// Keep only scheduling progress; the detached batch cannot apply results.
		if id := r.cancelLookup(); id != "" {
			s.rotateSub2apiLookup(id, time.Now())
		}
		s.pending = nil
	}
}

func (s *sub2apiUsageState) rotateSub2apiLookup(id string, now time.Time) {
	// Move behind peers already due, even across multiple interruptions in
	// the same tick. Keep the eligibility clock independent of this ordering.
	if now.Before(s.lastInterruptedAt) {
		now = s.lastInterruptedAt
	}
	s.lastInterruptedAt = now.Add(time.Nanosecond)
	state := s.requests[id]
	state.interruptedAt = s.lastInterruptedAt
	s.requests[id] = state
}

func (w *worker) restoreResearchSub2apiUsage() {
	state := w.replyStatus.roundSub2apiUsage
	w.resetSub2apiUsage()
	state.epoch = w.sub2api.epoch
	state.results = w.sub2api.results
	w.sub2api = state
}

// The notification is private metadata, even when disabled or malformed.
func (w *worker) captureSub2apiRequest(e rpcEvent, external bool) bool {
	if e.Type != "extension_ui_request" {
		return false
	}
	var text string
	if json.Unmarshal(e.Message, &text) != nil {
		return false
	}
	trace, recognized := omp.ParseSub2apiNotification(e.Method, text)
	if !recognized {
		return false
	}
	// Consume private notifications even when their turn has no Telegram
	// owner. Neither valid nor malformed metadata may affect the next root.
	if external || !w.providerUsageEnabled() || !w.b.cfg.Sub2API.Enabled() || w.migrationLocked() || !w.taskActive() {
		return true
	}
	s := &w.sub2api
	if trace.ClientRequestID == "" {
		s.invalid, s.samples = true, nil
		return true
	}
	if !w.b.cfg.Sub2API.HasProvider(trace.Provider) || w.client == nil ||
		trace.SessionID != w.binding.SessionID || w.client.CommandCatalog().SessionID != trace.SessionID {
		return true
	}
	if s.requests == nil {
		s.client, s.generation = w.client, w.binding.Generation
		s.catalog, s.sessionID = w.client.CommandCatalog().Epoch, trace.SessionID
		s.turn, s.inbox = w.turn, w.active
		s.requests = make(map[string]sub2apiAttribution)
	}
	if !w.sub2apiUsageMatches(s.client, s.generation, s.catalog, s.sessionID, s.turn) {
		return true
	}
	if _, exists := s.requests[trace.ClientRequestID]; exists {
		return true
	}
	if len(s.requests) == maxSub2apiRequests {
		s.invalid, s.samples = true, nil
		return true
	}
	s.requests[trace.ClientRequestID] = sub2apiAttribution{}
	s.next = time.Time{}
	return true
}

func (w *worker) sub2apiUsageMatches(client *omp.Client, generation int64, epoch uint64, sessionID string, turn uint64) bool {
	return client != nil && !client.Stopping() && w.turn == turn && w.providerUsageMatches(client, generation, epoch, sessionID)
}

func (w *worker) sub2apiUsageText(provider string) string {
	s := &w.sub2api
	now := time.Now()
	if !s.invalid && s.provider == provider && w.sub2apiUsageMatches(s.client, s.generation, s.catalog, s.sessionID, s.turn) {
		if text := s.sub2apiQuotaSnapshot.text(now); text != "" {
			return text
		}
	}
	if s.lastGoodProvider != provider || s.lastGoodSessionID == "" || s.lastGoodSessionID != w.binding.SessionID {
		return ""
	}
	return s.lastGoodSnapshot.cachedText(now)
}

func (w *worker) refreshSub2apiUsage(now time.Time) {
	w.scheduleSub2apiUsage(now, false)
}

func (w *worker) scheduleSub2apiUsage(now time.Time, retryOnly bool) {
	s := &w.sub2api
	if !w.providerUsageEnabled() || s.invalid || s.provider == "" ||
		!w.b.cfg.Sub2API.HasProvider(s.provider) || !w.sub2apiUsageMatches(s.client, s.generation, s.catalog, s.sessionID, s.turn) {
		return
	}
	if !retryOnly && w.syncSub2apiQuota(nil, nil) {
		w.publishSub2apiQuota(now)
	}
	if s.pending != nil || !w.providerUsageRefreshReady() {
		return
	}
	if retryOnly || len(s.accounts) == 0 || now.Before(s.next) {
		due := false
		for _, request := range s.requests {
			if (!retryOnly || !request.retryUntil.IsZero()) && request.due(now) {
				due = true
				break
			}
		}
		if !due {
			return
		}
	}
	// Once a batch is needed, reserve time for short-window retries that
	// will become due during it. A slow quota or no-cutoff lookup could
	// otherwise keep the next batch from starting before their cutoff.
	deadline := time.Now().Add(sub2apiUsageTimeout)
	if parentDeadline, ok := w.ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	var unresolved []sub2apiLedgerLookup
	for id, request := range s.requests {
		if retryOnly && request.retryUntil.IsZero() {
			continue
		}
		lookup := sub2apiLedgerLookup{id: id, cutoff: request.retryUntil}
		if !request.due(now) {
			if request.account != 0 || request.retryUntil.IsZero() || !now.Before(request.retryNext) ||
				!request.retryNext.Before(request.retryUntil) || !request.retryNext.Before(deadline) {
				continue
			}
			lookup.readyAt = request.retryNext
		}
		unresolved = append(unresolved, lookup)
	}
	// Visit retries before their windows close, ahead of IDs with no cutoff.
	// Among no-cutoff lookups, visit untried IDs first, then the oldest due.
	slices.SortFunc(unresolved, func(a, b sub2apiLedgerLookup) int {
		if a.cutoff.IsZero() != b.cutoff.IsZero() {
			if a.cutoff.IsZero() {
				return 1
			}
			return -1
		}
		whenA, whenB := a.cutoff, b.cutoff
		if whenA.IsZero() {
			whenA, whenB = s.requests[a.id].dueSince(), s.requests[b.id].dueSince()
		}
		if order := whenA.Compare(whenB); order != 0 {
			return order
		}
		if !a.cutoff.IsZero() {
			// Do not wait for a later eligibility time ahead of a due peer
			// with the same deadline, even if that peer has been rotated.
			if a.readyAt.IsZero() != b.readyAt.IsZero() {
				if a.readyAt.IsZero() {
					return -1
				}
				return 1
			}
			// Rotation only breaks deadline ties; it cannot extend a retry window.
			if order := s.requests[a.id].interruptedAt.Compare(s.requests[b.id].interruptedAt); order != 0 {
				return order
			}
		}
		return strings.Compare(a.id, b.id)
	})
	ctx, cancel := context.WithDeadline(w.ctx, deadline)
	r := &sub2apiUsageRequest{epoch: s.epoch, client: s.client, generation: s.generation,
		catalog: s.catalog, sessionID: s.sessionID, turn: s.turn, provider: s.provider, cancel: cancel,
		retryOnly: retryOnly, accounts: slices.Clone(s.accounts), unresolved: unresolved}
	if s.results == nil {
		s.results = make(chan sub2apiUsageResult, 1)
	}
	s.pending = r
	results := s.results
	client, scope := w.b.sub2apiHTTP()
	w.background.Add(1)
	go func() {
		defer w.background.Done()
		defer cancel()
		result := w.b.querySub2apiUsage(ctx, client, scope, r)
		select {
		case results <- result:
		case <-w.ctx.Done():
		}
	}()
}

func (b *Bridge) querySub2apiUsage(ctx context.Context, client *sub2api.Client, scope [32]byte, r *sub2apiUsageRequest) sub2apiUsageResult {
	result := sub2apiUsageResult{request: r, resolved: make(map[string]int64)}
	// Each lane starts with access to the same wall deadline; neither can
	// consume the other's opportunity to dispatch. Merge only after both end.
	var quota sync.WaitGroup
	var knownQuota sub2apiQuotaRead
	refreshKnown := func() {
		knownQuota = b.querySub2apiAccountQuotas(ctx, client, scope, r.accounts, !r.retryOnly)
	}
	if !r.retryOnly && len(r.accounts) > 0 && len(r.unresolved) > 0 {
		quota.Go(refreshKnown)
	} else {
		refreshKnown()
	}
	var newAccounts []int64
	batchDeadline, _ := ctx.Deadline()
	// Waiting for eligibility spends ledger budget just like a prior lookup.
	usedLedgerBudget := false
	for _, lookup := range r.unresolved {
		if !lookup.readyAt.IsZero() {
			if delay := time.Until(lookup.readyAt); delay > 0 {
				usedLedgerBudget = true
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
				case <-timer.C:
				}
				timer.Stop()
			}
		}
		if err := ctx.Err(); err != nil {
			result.err = err
			result.batchErr = err
			break
		}
		if !lookup.cutoff.IsZero() && !time.Now().Before(lookup.cutoff) {
			continue
		}
		attempt := ctx
		var cancel context.CancelFunc
		retryBound := !lookup.cutoff.IsZero() && (batchDeadline.IsZero() || !batchDeadline.Before(lookup.cutoff))
		if retryBound {
			attempt, cancel = context.WithDeadline(ctx, lookup.cutoff)
		}
		if err := r.beginLookup(attempt, lookup.id); err != nil {
			if cancel != nil {
				cancel()
			}
			if batchErr := ctx.Err(); batchErr != nil {
				result.err = batchErr
				result.batchErr = batchErr
				break
			}
			continue
		}
		fullBudget := !usedLedgerBudget
		usedLedgerBudget = true
		account, err := client.Resolve(attempt, lookup.id)
		completedAt := time.Now()
		// A completed response keeps its meaning even if the context has
		// since expired. When the batch does truncate a lookup, publish its
		// ID before retiring inFlight so actor cancellation cannot lose it.
		r.dispatchMu.Lock()
		attemptErr := attempt.Err()
		aborted := attemptErr != nil && errors.Is(err, attemptErr)
		var batchErr error
		if aborted {
			batchErr = ctx.Err()
			// An ordinary first lookup that spends the full budget still
			// gets its own failure backoff, not an interruption rotation.
			if batchErr != nil && (batchErr != context.DeadlineExceeded || retryBound || !fullBudget) {
				r.interrupted = lookup.id
				result.interrupted = lookup.id
			}
		}
		r.inFlight = ""
		r.dispatchMu.Unlock()
		if cancel != nil {
			cancel()
		}
		if aborted {
			if batchErr == nil {
				continue
			}
			result.err = batchErr
			result.batchErr = batchErr
			if result.interrupted != "" {
				break
			}
		}
		if err != nil {
			if result.failed == nil {
				result.failed = make(map[string]sub2apiLookupFailure)
			}
			result.failed[lookup.id] = sub2apiLookupFailure{err: err, completedAt: completedAt}
			continue
		}
		result.resolved[lookup.id] = account
		if !slices.Contains(r.accounts, account) && !slices.Contains(newAccounts, account) {
			newAccounts = append(newAccounts, account)
		}
	}
	newQuota := b.querySub2apiAccountQuotas(ctx, client, scope, newAccounts, true)
	quota.Wait()
	result.quota = mergeSub2apiQuotaReads(knownQuota, newQuota)
	result.next = newQuota.next
	if len(r.accounts) > 0 && (len(newAccounts) == 0 || knownQuota.next.Before(newQuota.next)) {
		result.next = knownQuota.next
	}
	if result.err == nil {
		result.err = knownQuota.err
		if result.err == nil {
			result.err = newQuota.err
		}
	}
	return result
}

func (b *Bridge) querySub2apiAccountQuotas(ctx context.Context, client *sub2api.Client, scope [32]byte, accounts []int64, refresh bool) sub2apiQuotaRead {
	var read sub2apiQuotaRead
	for i, account := range accounts {
		key := sub2apiAccountKey(scope, account)
		if refresh {
			err := ctx.Err()
			if err == nil {
				if b.providerUsage.claim(key, time.Now()) {
					read.attempted++
					quota, queryErr := client.Quota(ctx, account)
					err = queryErr
					if queryErr == nil {
						sample := sub2apiQuotaSample(quota)
						if sample.available() {
							b.providerUsage.save(key, sample)
							if read.refreshed == nil {
								read.refreshed = make(map[int64]quotaSample)
							}
							read.refreshed[account] = sample
						} else {
							read.empty++
							if read.stale == nil {
								read.stale = make(map[int64]struct{})
							}
							read.stale[account] = struct{}{}
							if entry := b.providerUsage.load(key); entry.sample.available() {
								read.cached++
							}
						}
					}
				} else {
					entry := b.providerUsage.load(key)
					if entry.sample.available() {
						read.cached++
					} else {
						read.cacheMisses++
					}
				}
			}
			if err != nil {
				read.failures.add(err)
				if read.stale == nil {
					read.stale = make(map[int64]struct{})
				}
				read.stale[account] = struct{}{}
				if read.err == nil {
					read.err = err
				}
				if entry := b.providerUsage.load(key); entry.sample.available() {
					read.cached++
				}
			}
		} else {
			entry := b.providerUsage.load(key)
			if entry.sample.available() {
				read.cached++
			} else {
				read.cacheMisses++
			}
		}
		// Include unvisited accounts when computing the next refresh deadline.
		entry := b.providerUsage.load(key)
		if i == 0 || entry.next.Before(read.next) {
			read.next = entry.next
		}
	}
	return read
}

func mergeSub2apiQuotaReads(known, discovered sub2apiQuotaRead) sub2apiQuotaRead {
	merged := known
	for account := range discovered.stale {
		if merged.stale == nil {
			merged.stale = make(map[int64]struct{})
		}
		merged.stale[account] = struct{}{}
	}
	if merged.refreshed == nil && len(discovered.refreshed) > 0 {
		merged.refreshed = make(map[int64]quotaSample, len(discovered.refreshed))
	}
	for account, sample := range discovered.refreshed {
		merged.refreshed[account] = sample
		delete(merged.stale, account)
	}
	merged.attempted += discovered.attempted
	merged.cached += discovered.cached
	merged.cacheMisses += discovered.cacheMisses
	merged.empty += discovered.empty
	merged.failures.merge(discovered.failures)
	if merged.err == nil {
		merged.err = discovered.err
	}
	return merged
}

func sub2apiAccountKey(scope [32]byte, account int64) providerUsageKey {
	var identity [40]byte
	copy(identity[:32], scope[:])
	binary.BigEndian.PutUint64(identity[32:], uint64(account))
	return providerUsageKey{provider: "sub2api", account: sha256.Sum256(identity[:])}
}

// Observe shared commits even during cooldown or another worker's refresh.
func (w *worker) syncSub2apiQuota(refreshed map[int64]quotaSample, stale map[int64]struct{}) bool {
	s := &w.sub2api
	if len(s.accounts) == 0 {
		return false
	}
	for account := range stale {
		delete(s.freshSamples, account)
	}
	if len(refreshed) > 0 && s.freshSamples == nil {
		s.freshSamples = make(map[int64]quotaSample, len(refreshed))
	}
	for account, sample := range refreshed {
		s.freshSamples[account] = sample
	}
	_, scope := w.b.sub2apiHTTP()
	var samples [maxSub2apiRequests]quotaSample
	n := 0
	cached := false
	for _, account := range s.accounts {
		entry := w.b.providerUsage.load(sub2apiAccountKey(scope, account))
		if entry.sample.available() {
			samples[n] = entry.sample
			n++
			freshSample, ok := s.freshSamples[account]
			if !ok || freshSample != entry.sample {
				cached = true
				delete(s.freshSamples, account)
			}
		}
	}
	unchanged := n == len(s.samples) && cached == s.cached
	for i := 0; unchanged && i < n; i++ {
		unchanged = samples[i] == s.samples[i]
	}
	if unchanged {
		return false
	}
	s.samples = append([]quotaSample(nil), samples[:n]...)
	s.cached = cached
	return true
}

func sub2apiQuotaSample(q sub2api.Quota) quotaSample {
	var sample quotaSample
	if q.Plan != "" {
		sample.label = strings.ToUpper(q.Plan[:1]) + q.Plan[1:]
	} else {
		sample.label = "#" + strconv.FormatInt(q.AccountID, 10)
	}
	if q.FiveHour != nil {
		sample.windows[0] = quotaWindow{present: true, used: *q.FiveHour,
			resetAt: q.FiveHourResetAt, approximate: q.FiveHourResetApproximate}
	}
	if q.SevenDay != nil {
		sample.windows[1] = quotaWindow{present: true, used: *q.SevenDay,
			resetAt: q.SevenDayResetAt, approximate: q.SevenDayResetApproximate}
	}
	return sample
}

func (w *worker) sub2apiQuotaSource(provider string) string {
	s := &w.sub2api
	if !s.invalid && s.provider == provider && len(s.samples) > 0 {
		if s.cached {
			return "cache"
		}
		return "fresh"
	}
	if s.lastGoodProvider == provider && s.lastGoodSessionID == w.binding.SessionID && len(s.lastGoodSnapshot.samples) > 0 {
		return "last_good"
	}
	return "none"
}

func (w *worker) logSub2apiUsageResult(result sub2apiUsageResult) {
	r := result.request
	if r == nil {
		return
	}
	var attributionFailures sub2apiFailureSummary
	for _, failure := range result.failed {
		if errors.Is(failure.err, sub2api.ErrNotReady) {
			continue
		}
		attributionFailures.add(failure.err)
	}
	pending := len(r.unresolved) - len(result.resolved) - attributionFailures.count
	if result.interrupted != "" {
		pending--
	}
	if pending < 0 {
		pending = 0
	}

	quota := result.quota
	refreshed := len(quota.refreshed)
	failed := attributionFailures.count + quota.failures.count + quota.empty
	outcome := "success"
	if failed > 0 || result.batchErr != nil {
		if refreshed+quota.cached > 0 {
			outcome = "partial"
		} else {
			outcome = "failed"
		}
	} else if pending > 0 {
		outcome = "pending"
	} else if refreshed == 0 && quota.cached > 0 {
		outcome = "cached"
	} else if refreshed == 0 && len(result.resolved) == 0 {
		outcome = "no_data"
	}

	attrs := []any{
		"event", "sub2api_quota_refresh",
		"provider", r.provider,
		"result", outcome,
		"attribution_resolved", len(result.resolved),
		"attribution_failed", attributionFailures.count,
		"attribution_pending", pending,
		"quota_attempted", quota.attempted,
		"quota_refreshed", refreshed,
		"quota_cached", quota.cached,
		"quota_cache_misses", quota.cacheMisses,
		"quota_empty", quota.empty,
		"quota_failed", quota.failures.count,
		"quota_source", w.sub2apiQuotaSource(r.provider),
	}
	if attributionFailures.count > 0 {
		attrs = append(attrs, "attribution_error_kind", attributionFailures.kind)
		if attributionFailures.httpStatus > 0 {
			attrs = append(attrs, "attribution_http_status", attributionFailures.httpStatus)
		}
	}
	if quota.failures.count > 0 {
		attrs = append(attrs, "quota_error_kind", quota.failures.kind)
		if quota.failures.httpStatus > 0 {
			attrs = append(attrs, "quota_http_status", quota.failures.httpStatus)
		}
	} else if quota.empty > 0 {
		attrs = append(attrs, "quota_error_kind", "empty_or_unsupported_response")
	}
	if result.batchErr != nil {
		kind, _ := sub2api.FailureDetails(result.batchErr)
		attrs = append(attrs, "batch_error_kind", kind)
	}

	kind, _ := sub2api.FailureDetails(result.batchErr)
	if failed > 0 || result.batchErr != nil {
		if kind == "canceled" {
			w.b.storeLog.Info("Sub2API quota refresh completed", attrs...)
			return
		}
		w.b.storeLog.Warn("Sub2API quota refresh completed", attrs...)
		return
	}
	w.b.storeLog.Info("Sub2API quota refresh completed", attrs...)
}

func (w *worker) sub2apiUsageFinished(result sub2apiUsageResult, now time.Time) {
	s := &w.sub2api
	r := result.request
	if r == nil || s.pending != r {
		return
	}
	r.cancel()
	s.pending = nil
	if s.invalid || s.epoch != r.epoch || s.provider != r.provider ||
		!w.sub2apiUsageMatches(r.client, r.generation, r.catalog, r.sessionID, r.turn) {
		return
	}
	for id, account := range result.resolved {
		if _, exists := s.requests[id]; exists {
			s.requests[id] = sub2apiAttribution{account: account}
			if !slices.Contains(s.accounts, account) {
				s.accounts = append(s.accounts, account)
			}
		}
	}
	// Stable account order keeps a multi-account header from changing between reads.
	slices.Sort(s.accounts)
	w.syncSub2apiQuota(result.quota.refreshed, result.quota.stale)
	s.next = result.next
	if id := result.interrupted; id != "" {
		s.rotateSub2apiLookup(id, now)
	}
	for id, failure := range result.failed {
		if errors.Is(failure.err, sub2api.ErrNotReady) {
			state := s.requests[id]
			if state.retryUntil.IsZero() {
				state.retryUntil = now.Add(sub2apiRetryWindow)
			}
			state.retryNext = failure.completedAt.Add(sub2apiRetryInterval)
			s.requests[id] = state
		} else {
			s.requests[id] = sub2apiAttribution{retryNext: now.Add(providerUsageInterval)}
		}
	}
	w.logSub2apiUsageResult(result)
	// A short-window retry can be due now but expire before the next tick.
	// Leave ordinary ledger and known-quota refreshes on the tick path.
	w.scheduleSub2apiUsage(time.Now(), true)
	w.publishSub2apiQuota(now)
}

func (w *worker) publishSub2apiQuota(now time.Time) {
	s := &w.sub2api
	if w.b.cfg.StatusBar.Has("final", "quota") && s.target != 0 && w.providerUsage.target == s.target && w.providerUsage.targetProvider == s.provider {
		fields := w.providerUsage.baseFields
		fields.quota = w.sub2apiUsageText(s.provider)
		header := w.renderStatusBar("final", fields)
		if err := w.b.db.SetAssistantHeader(w.ctx, s.target, header); err != nil && w.ctx.Err() == nil {
			w.b.storeLog.Error("provider usage header update failed", "event", "assistant_header_update_failed", "error_kind", "persistence")
		}
	}
	w.progress.NativeStatus = ""
}
