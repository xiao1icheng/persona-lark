// Author: xiaolicheng
package doctor

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/cliupd"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
	"github.com/xiao1icheng/persona-lark-studio/internal/standalone"
)

func withMockCLIProbes(t *testing.T, aiInstalled []string, larkInstalled bool) {
	t.Helper()
	origProbe := probeStandaloneFn
	origCLIs := checkAllCLIsFn
	t.Cleanup(func() {
		probeStandaloneFn = origProbe
		checkAllCLIsFn = origCLIs
	})

	aiSet := map[string]bool{}
	for _, id := range aiInstalled {
		aiSet[id] = true
	}
	probeStandaloneFn = func() []standalone.ProviderStatus {
		var out []standalone.ProviderStatus
		for _, id := range []string{"codex", "agy", "claude", "codebuddy"} {
			out = append(out, standalone.ProviderStatus{ID: id, Installed: aiSet[id]})
		}
		return out
	}
	checkAllCLIsFn = func(_ context.Context) []cliupd.Status {
		return []cliupd.Status{
			{ID: "agy", Installed: aiSet["agy"]},
			{ID: "codex", Installed: aiSet["codex"]},
			{ID: "claude", Installed: aiSet["claude"]},
			{ID: "codebuddy", Installed: aiSet["codebuddy"]},
			{ID: "lark-cli", Installed: larkInstalled},
			{ID: "agent-browser", Installed: false},
		}
	}
}

func findCheck(t *testing.T, rep Report, id string) CheckItem {
	t.Helper()
	for _, it := range rep.Items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("check %q not found in report: %+v", id, rep.Items)
	return CheckItem{}
}

func TestDoctorPureClaudeStandaloneAndAutoFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	withMockCLIProbes(t, []string{"claude"}, true)

	vault, err := secrets.New(filepath.Join(home, "secrets"), false)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Standalone mode + offline Persona + ONLY claude & lark-cli -> BOTH persona & clis checks are green!
	cfg := config.Default(filepath.Join(home, ".studio"))
	cfg.PersonaHome = filepath.Join(home, ".persona-missing")
	cfg.PersonaURL = "http://127.0.0.1:1"
	cfg.Execution.Mode = "standalone"

	rep := Run(context.Background(), cfg, vault)
	pCheck := findCheck(t, rep, "persona")
	if pCheck.Status != "ok" || !strings.Contains(pCheck.Detail, "claude") {
		t.Fatalf("expected ok standalone check mentioning claude, got %+v", pCheck)
	}
	cCheck := findCheck(t, rep, "clis")
	if cCheck.Status != "ok" || !strings.Contains(cCheck.Detail, "claude") {
		t.Fatalf("expected ok clis check for lark-cli+claude, got %+v", cCheck)
	}

	// 2. auto_fallback mode + offline Persona + claude installed -> persona check is ok (degraded cleanly).
	cfg.Execution.Mode = "auto_fallback"
	repAF := Run(context.Background(), cfg, vault)
	if pAF := findCheck(t, repAF, "persona"); pAF.Status != "ok" || !strings.Contains(pAF.Detail, "claude") {
		t.Fatalf("expected ok auto_fallback check when claude is installed, got %+v", pAF)
	}

	// 3. Strict persona mode + offline Persona -> MUST fail even when claude is installed!
	cfg.Execution.Mode = "persona"
	repStrict := Run(context.Background(), cfg, vault)
	if pStrict := findCheck(t, repStrict, "persona"); pStrict.Status != "fail" {
		t.Fatalf("strict persona mode must fail when Persona Hub is unreachable, got %+v", pStrict)
	}
}

func TestDoctorFailsWhenNoAICLIInStandaloneOrMissingLarkCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	vault, err := secrets.New(filepath.Join(home, "secrets"), false)
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.Default(filepath.Join(home, ".studio"))
	cfg.PersonaHome = filepath.Join(home, ".persona-missing")
	cfg.PersonaURL = "http://127.0.0.1:1"
	cfg.Execution.Mode = "standalone"

	// 1. Only lark-cli (zero AI execution CLIs) -> standalone persona check MUST fail, clis check MUST warn!
	withMockCLIProbes(t, nil, true)
	repNoAI := Run(context.Background(), cfg, vault)
	if p := findCheck(t, repNoAI, "persona"); p.Status != "fail" {
		t.Fatalf("expected fail when zero AI CLI installed in standalone mode, got %+v", p)
	}
	if c := findCheck(t, repNoAI, "clis"); c.Status != "warn" {
		t.Fatalf("expected warn when zero AI CLI installed, got %+v", c)
	}

	// 2. Only claude (missing lark-cli) -> clis check MUST warn about missing lark-cli!
	withMockCLIProbes(t, []string{"claude"}, false)
	repNoLark := Run(context.Background(), cfg, vault)
	if c := findCheck(t, repNoLark, "clis"); c.Status != "warn" || !strings.Contains(c.Detail, "lark-cli") {
		t.Fatalf("expected warn mentioning missing lark-cli, got %+v", c)
	}
}
