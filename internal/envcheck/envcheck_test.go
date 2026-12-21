// Author: xiaolicheng
package envcheck

import (
	"context"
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
