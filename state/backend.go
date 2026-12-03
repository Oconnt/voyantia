package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

var ErrNotFound = sql.ErrNoRows

type Backend interface {
	Ready(context.Context) error
	Close() error
	Enqueue(ctx context.Context, alerts []Alert, now time.Time, capacity int) error
	Get(ctx context.Context, id string) (Incident, error)
	List(ctx context.Context, service string, after int64, afterID string, limit int) ([]Incident, error)
	Claim(ctx context.Context, now time.Time, lease time.Duration) (Incident, error)
	Finish(ctx context.Context, job Incident, now time.Time, evidence json.RawMessage, report, failure string) error
	RecordChange(ctx context.Context, c Change) (bool, error)
	RecentChanges(ctx context.Context, service string, from, to time.Time) ([]Change, error)
	Counts(ctx context.Context) (map[string]int, error)
	Prune(ctx context.Context, cutoff time.Time) error
	Release(ctx context.Context, job Incident, now time.Time) error
	Retry(ctx context.Context, id string, now time.Time, capacity int) error
}

// RoutedBackend supports durable per-agent queues alongside legacy unassigned alerts.
type RoutedBackend interface {
	Backend
	ClaimFor(context.Context, string, time.Time, time.Duration) (Incident, error)
	AgentBusy(context.Context, string) (bool, error)
}
type Factory func(context.Context, string) (Backend, error)

var factories = map[string]Factory{
	"sqlite": func(ctx context.Context, path string) (Backend, error) { return OpenStore(ctx, path) },
	"memory": func(ctx context.Context, _ string) (Backend, error) { return openSQLite(ctx, ":memory:") },
}
var registryMu sync.RWMutex

func Register(name string, factory Factory) error {
	registryMu.Lock()
	defer registryMu.Unlock()
	if name == "" || factory == nil || factories[name] != nil {
		return fmt.Errorf("invalid or duplicate state backend %q", name)
	}
	factories[name] = factory
	return nil
}
func Open(ctx context.Context, name, dsn string) (Backend, error) {
	registryMu.RLock()
	f := factories[name]
	registryMu.RUnlock()
	if f == nil {
		return nil, fmt.Errorf("unknown state backend %q", name)
	}
	return f(ctx, dsn)
}

func Backends() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return slices.Sorted(maps.Keys(factories))
}
