package cliupd

import (
	"context"
	"sync/atomic"
	"testing"
)

func TestBusyCLIUpdateDeferredSafely(t *testing.T) {
	var invoked atomic.Int32
	mgr := &Manager{
		Specs: []Spec{
			{ID: "codex", Name: "Codex", Binary: "codex", ProcessMatch: "codex", UpdateCmd: []string{"echo", "upgrade"}},
		},
		BusyChecker: func(_ context.Context, _ string) bool { return true },
		ExecUpdate: func(_ context.Context, _ []string) (string, error) {
			invoked.Add(1)
			return "ok", nil
		},
	}
	out := mgr.UpdateOne(context.Background(), "codex", false)
	if out.Status != "deferred_busy" {
		t.Fatalf("expected deferred_busy when CLI active, got %+v", out)
	}
	if invoked.Load() != 0 {
		t.Fatal("ExecUpdate must never run while CLI is busy")
	}

	// Idle case must execute update
	mgr.BusyChecker = func(_ context.Context, _ string) bool { return false }
	out2 := mgr.UpdateOne(context.Background(), "codex", false)
	if out2.Status != "updated" || invoked.Load() != 1 {
		t.Fatalf("expected updated when idle, got %+v invoked=%d", out2, invoked.Load())
	}
}
