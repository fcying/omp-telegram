package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"omp-telegram/internal/omp"
)

// Admission evidence belongs to one queue head, not to the session's next task.
// RPC metadata lookup runs off the actor so controls can cancel pending work.
type researchAdmission struct {
	client                *omp.Client
	generation, inbox     int64
	turn, epoch, revision uint64
	sessionID             string
	cancel                context.CancelFunc
	ready, enabled        bool
}

func (w *worker) invalidateResearchAdmission() {
	if probe := w.research.admission; probe != nil {
		probe.cancel()
		w.research.admission = nil
	}
}

// Retry only a timed-out read, before any prompt has been submitted. Both
// attempts fit in the ordinary RPC operation deadline and share cancellation.
func readAdmissionMode(ctx context.Context, read func(context.Context) (bool, error), log *slog.Logger, clientID uint64, inbox int64) (bool, error) {
	started := time.Now()
	first, cancel := context.WithTimeout(ctx, 10*time.Second)
	enabled, err := read(first)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return enabled, err
	}
	const retryLimit = 15 * time.Second
	log = log.With("client_id", clientID, "inbox_id", inbox, "attempt", 2)
	log.Info("retrying autoresearch mode check", "event", "research_admission_retry", "reason", "timeout",
		"first_ms", time.Since(started).Milliseconds(), "timeout_ms", retryLimit.Milliseconds())
	retry, cancel := context.WithTimeout(ctx, retryLimit)
	defer cancel()
	retryStarted := time.Now()
	enabled, err = read(retry)
	// This describes only the read. The actor still validates the queue head and session.
	elapsed := time.Since(started)
	retryElapsed := time.Since(retryStarted)
	if err == nil {
		log.Info("autoresearch mode retry completed", "event", "research_admission_retry_result", "result", "success",
			"enabled", enabled, "retry_ms", retryElapsed.Milliseconds(), "duration_ms", elapsed.Milliseconds())
	} else {
		result := "failed"
		if errors.Is(err, context.Canceled) {
			result = "cancelled"
		}
		log.Info("autoresearch mode retry ended", "event", "research_admission_retry_result", "result", result,
			"error_kind", omp.ClassifyError(err), "retry_ms", retryElapsed.Milliseconds(), "duration_ms", elapsed.Milliseconds())
	}
	return enabled, err
}

func (w *worker) rejectResearchAdmission(probe *researchAdmission, reason string) {
	w.research.known = false
	w.rejectQueuedCommand(probe.inbox)
	w.researchModeFailure(probe.inbox, reason)
}

func (w *worker) researchAdmissionReady(client *omp.Client) bool {
	probe := w.research.admission
	if probe != nil && (probe.client != client || probe.generation != w.binding.Generation || probe.turn != w.turn || probe.inbox != w.queue[0].id) {
		w.invalidateResearchAdmission()
		probe = nil
	}
	catalog := client.CommandCatalog()
	if probe != nil && probe.ready {
		if catalog.Epoch != probe.epoch || probe.sessionID != "" && catalog.SessionID != probe.sessionID {
			w.rejectResearchAdmission(probe, "session_changed")
			return false
		}
		if catalog.Revision != probe.revision {
			w.invalidateResearchAdmission()
			probe = nil
		}
	}
	if probe == nil {
		ctx, cancel := context.WithCancel(w.ctx)
		probe = &researchAdmission{
			client: client, generation: w.binding.Generation, inbox: w.queue[0].id,
			turn: w.turn, epoch: catalog.Epoch, revision: catalog.Revision,
			sessionID: catalog.SessionID, cancel: cancel,
		}
		w.research.admission = probe
		log := w.log
		w.startOperation("research_admission", client, func(operationCtx context.Context) (json.RawMessage, error) {
			stop := context.AfterFunc(operationCtx, cancel)
			defer stop()
			enabled, err := readAdmissionMode(ctx, client.AutoresearchMode, log, client.ID(), probe.inbox)
			if err != nil {
				return nil, err
			}
			return json.Marshal(enabled)
		}, 0, "", probe)
		return false
	}
	if !probe.ready {
		return false
	}
	w.rememberResearchMode(client, probe.enabled)
	return true
}

func (w *worker) researchAdmissionFinished(result operationResult) {
	probe, ok := result.meta.(*researchAdmission)
	if !ok || w.research.admission != probe {
		return
	}
	probe.cancel()
	if w.client != probe.client || w.binding.Generation != probe.generation || w.turn != probe.turn || len(w.queue) == 0 || w.queue[0].id != probe.inbox {
		w.invalidateResearchAdmission()
		return
	}
	catalog := probe.client.CommandCatalog()
	if catalog.Epoch != probe.epoch || probe.sessionID != "" && catalog.SessionID != probe.sessionID {
		w.rejectResearchAdmission(probe, "session_changed")
		return
	}
	if result.err == nil && catalog.Revision != probe.revision {
		w.invalidateResearchAdmission()
		return
	}
	if result.err == nil {
		result.err = json.Unmarshal(result.data, &probe.enabled)
	}
	if result.err != nil {
		w.rejectResearchAdmission(probe, omp.ClassifyError(result.err))
		return
	}
	probe.ready = true
}
