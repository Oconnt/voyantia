package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"voyantia/state"
)

const (
	jobTimeout = 90 * time.Second
	jobLease   = 2 * time.Minute
)

type investigateFunc func(context.Context, state.Alert) (json.RawMessage, string, error)

func Work(ctx context.Context, store state.Backend, investigate investigateFunc, logger *slog.Logger) {
	work(ctx, store, investigate, logger, store.Claim)
}

func WorkFor(ctx context.Context, id string, store state.Backend, investigate investigateFunc, logger *slog.Logger) {
	claim := store.Claim
	if routed, ok := store.(state.RoutedBackend); ok {
		claim = func(ctx context.Context, now time.Time, lease time.Duration) (state.Incident, error) {
			return routed.ClaimFor(ctx, id, now, lease)
		}
	}
	work(ctx, store, investigate, logger, claim)
}

func work(ctx context.Context, store state.Backend, investigate investigateFunc, logger *slog.Logger, claim func(context.Context, time.Time, time.Duration) (state.Incident, error)) {
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for ctx.Err() == nil {
		claimCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		job, err := claim(claimCtx, time.Now(), jobLease)
		cancel()
		if err == nil {
			Process(ctx, store, job, investigate, logger)
			continue
		}
		if !errors.Is(err, state.ErrNotFound) && ctx.Err() == nil {
			logger.Error("incident claim failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func Process(ctx context.Context, store state.Backend, job state.Incident, investigate investigateFunc, logger *slog.Logger) {
	start := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, jobTimeout)
	evidence, report, err := investigate(runCtx, job.Alert)
	cancel()
	persistCtx, persistCancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer persistCancel()
	if ctx.Err() != nil && err != nil {
		if err := store.Release(persistCtx, job, time.Now()); err != nil {
			logger.Error("incident release failed", "id", job.ID, "error", err)
		}
		return
	}
	failure := ""
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			failure = "investigation timed out"
		case errors.Is(err, errInvalidReport):
			failure = errInvalidReport.Error()
		case errors.Is(err, errServiceUnconfigured):
			failure = errServiceUnconfigured.Error()
		default:
			failure = "investigation failed before valid model output"
		}
		logger.Warn("investigation failed", "id", job.ID, "attempt", job.Attempts, "reason", failure, "duration_ms", time.Since(start).Milliseconds())
	}
	if err := store.Finish(persistCtx, job, time.Now(), evidence, report, failure); err != nil {
		logger.Error("incident completion write failed", "id", job.ID, "error", err)
	} else if failure == "" {
		logger.Info("incident report completed", "id", job.ID, "service", job.Service, "duration_ms", time.Since(start).Milliseconds())
	}
}

func Maintain(ctx context.Context, store state.Backend, retention time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		pruneCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err := store.Prune(pruneCtx, time.Now().Add(-retention))
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Error("retention cleanup failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
