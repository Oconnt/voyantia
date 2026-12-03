package state

import (
	"context"
	"testing"
	"time"
)

func TestMemoryAndCustomBackend(t *testing.T) {
	// A custom factory may configure a supported driver or return its own Backend.
	const name = "test-tenant-storage"
	factory := func(ctx context.Context, dsn string) (Backend, error) {
		if dsn != "tenant" {
			t.Fatalf("unexpected DSN %q", dsn)
		}
		return Open(ctx, "memory", "")
	}
	if err := Register(name, factory); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { registryMu.Lock(); defer registryMu.Unlock(); delete(factories, name) })
	if err := Register(name, factory); err == nil {
		t.Fatal("duplicate factory replaced")
	}
	backend, err := Open(t.Context(), name, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	if err := backend.Enqueue(t.Context(), []Alert{{ID: "incident", Service: "checkout"}}, time.Now(), 10); err != nil {
		t.Fatal(err)
	}
	got, err := backend.Get(t.Context(), "incident")
	if err != nil || got.Service != "checkout" {
		t.Fatalf("custom backend read: %v %v", got, err)
	}
}
