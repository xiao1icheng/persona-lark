// Author: xiaolicheng
package envcheck

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

func TestEnvCheckStandalonePersonaOptionalAndSupportedNative(t *testing.T) {
	cfg := config.Default(t.TempDir())
	cfg.Execution.Mode = "standalone"
	rep := Run(context.Background(), cfg)
	if !rep.SupportedNative {
		t.Fatalf("expected SupportedNative=true on %s", rep.OS)
	}
	foundPersona := false
	for _, it := range rep.Items {
		if it.ID == "persona" {
			foundPersona = true
			if it.Required {
				t.Fatalf("persona must be optional in standalone mode, got %+v", it)
			}
		}
	}
	if !foundPersona {
		t.Fatal("expected persona entry in envcheck report")
	}
}

func TestEnvCheckAutoFallbackWithClaudeMarksPersonaOptional(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\necho 2.0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":/usr/bin:/bin")

	cfg := config.Default(filepath.Join(dir, ".studio"))
	cfg.PersonaHome = filepath.Join(dir, ".persona-missing")
	cfg.Execution.Mode = "auto_fallback"
	rep := Run(context.Background(), cfg)
	for _, it := range rep.Items {
		if it.ID == "persona" {
			if it.Required {
				t.Fatalf("expected persona optional when local claude CLI is installed in auto_fallback, got %+v", it)
			}
			if !strings.Contains(it.Note, "claude") {
				t.Fatalf("expected note mentioning detected claude CLI, got %q", it.Note)
			}
			return
		}
	}
	t.Fatal("persona item not found")
}
