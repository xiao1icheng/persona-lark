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

func TestDetectInstallSourceChoosesRealChannel(t *testing.T) {
	specs := DefaultSpecs()
	var codexSpec, larkSpec Spec
	for _, s := range specs {
		if s.ID == "codex" {
			codexSpec = s
		}
		if s.ID == "lark-cli" {
			larkSpec = s
		}
	}
	src, cmd := DetectInstallSource(codexSpec, "/opt/homebrew/Caskroom/codex/0.177.4/bin/codex")
	if src != "homebrew-cask" || len(cmd) < 4 || cmd[0] != "brew" || cmd[3] != "codex" {
		t.Fatalf("expected brew cask upgrade, got src=%s cmd=%v", src, cmd)
	}
	src2, cmd2 := DetectInstallSource(larkSpec, "/usr/local/lib/node_modules/@larksuite/cli/scripts/run.js")
	if src2 != "npm" || len(cmd2) < 4 || cmd2[3] != "@larksuite/cli@latest" {
		t.Fatalf("expected @larksuite/cli@latest npm upgrade, got src=%s cmd=%v", src2, cmd2)
	}
}
