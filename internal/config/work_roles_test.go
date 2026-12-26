// Author: xiaolicheng
package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkRolesScalePresetsAndAdversarialValidation(t *testing.T) {
	cfg := Default(t.TempDir())

	// 1. Default roster has 9 roles (4 devs, 1 pm, 1 design, 2 reviews, 1 fast)
	roles := cfg.EffectiveWorkRoles()
	if len(roles) != 9 {
		t.Fatalf("expected 9 default roles, got %d", len(roles))
	}

	// 2. One-click +1 scaling on dev alternates heterogeneous providers (dev5 -> agy, dev6 -> codex)
	dev5 := cfg.NextScaledWorkRole("dev")
	if dev5.ID != "dev5" || dev5.Provider != "agy" || !dev5.Worktree || dev5.ReadOnly {
		t.Fatalf("unexpected dev5 scaled role: %+v", dev5)
	}
	if err := cfg.UpsertWorkRole(dev5); err != nil {
		t.Fatalf("upsert dev5 failed: %v", err)
	}
	dev6 := cfg.NextScaledWorkRole("dev")
	if dev6.ID != "dev6" || dev6.Provider != "codex" || !dev6.Worktree || dev6.ReadOnly {
		t.Fatalf("unexpected dev6 scaled role (should alternate to codex): %+v", dev6)
	}

	// 3. One-click +1 scaling on review produces readonly review3
	rev3 := cfg.NextScaledWorkRole("review")
	if rev3.ID != "review3" || !rev3.ReadOnly || rev3.Worktree {
		t.Fatalf("unexpected review3 scaled role: %+v", rev3)
	}

	// 4. Presets: minimal=2, standard=9, high=13
	minRoles, err := WorkRolePreset("minimal")
	if err != nil || len(minRoles) != 2 {
		t.Fatalf("minimal preset failed: len=%d err=%v", len(minRoles), err)
	}
	highRoles, err := WorkRolePreset("high")
	if err != nil || len(highRoles) != 13 {
		t.Fatalf("high preset failed: len=%d err=%v", len(highRoles), err)
	}

	// 4b. Specialty templates include qa/dba/ops/doc/office/oncall and all pass validation
	tpls := WorkRoleTemplates()
	wantTpls := map[string]bool{"qa": false, "dba": true, "ops": true, "doc": false, "office": false, "oncall": true}
	if len(tpls) != len(wantTpls) {
		t.Fatalf("expected %d specialty templates, got %d", len(wantTpls), len(tpls))
	}
	seenTpls := map[string]bool{}
	for _, tpl := range tpls {
		if err := ValidateWorkRole(tpl); err != nil {
			t.Fatalf("template %q failed validation: %v", tpl.ID, err)
		}
		wantRO, ok := wantTpls[tpl.ID]
		if !ok {
			t.Fatalf("unexpected template id %q", tpl.ID)
		}
		if tpl.ReadOnly != wantRO {
			t.Fatalf("template %q ReadOnly=%v, want %v", tpl.ID, tpl.ReadOnly, wantRO)
		}
		seenTpls[tpl.ID] = true
	}
	for id := range wantTpls {
		if !seenTpls[id] {
			t.Fatalf("missing template %q", id)
		}
	}
	if NormalizeWorkRoleGroup("office") != "custom" || NormalizeWorkRoleGroup("oncall") != "custom" {
		t.Fatalf("office/oncall aliases should normalize to custom group")
	}

	// 5. Adversarial: reserved slash command names, invalid IDs, flag-injection models, protected deletes
	badRoles := []WorkRole{
		{ID: "help", Group: "custom", Provider: "agy", Enabled: true},
		{ID: "queue", Group: "custom", Provider: "agy", Enabled: true},
		{ID: "main", Group: "custom", Provider: "agy", Enabled: true},
		{ID: "supervise", Group: "custom", Provider: "agy", Enabled: true},
		{ID: "DevUpper", Group: "dev", Provider: "agy", Enabled: true},
		{ID: "123bad", Group: "dev", Provider: "agy", Enabled: true},
		{ID: "qa", Group: "invalid-group", Provider: "agy", Enabled: true},
		{ID: "qa", Group: "custom", Provider: "unknown-llm", Enabled: true},
		{ID: "qa", Group: "custom", Provider: "codex", Model: "--evil-flag", Enabled: true},
		{ID: "qa", Group: "custom", Provider: "codex", Launcher: "-bad", Enabled: true},
	}
	for _, br := range badRoles {
		if err := ValidateWorkRole(br); err == nil {
			t.Fatalf("expected validation error for adversarial role %+v, got nil", br)
		}
	}

	// 6. Adversarial: duplicate role IDs caught by ValidateWorkRoles
	cfg.WorkRoles = append(DefaultWorkRoles(), WorkRole{ID: "dev1", Group: "dev", Provider: "codex", Enabled: true})
	if err := cfg.ValidateWorkRoles(); err == nil {
		t.Fatal("expected duplicate role error, got nil")
	}

	// 7. Adversarial: deleting protected main/supervise or last remaining role must fail
	cfg.WorkRoles = DefaultWorkRoles()
	if err := cfg.DeleteWorkRole("main"); err == nil {
		t.Fatal("expected error deleting main")
	}
	if err := cfg.DeleteWorkRole("supervise"); err == nil {
		t.Fatal("expected error deleting supervise")
	}
	cfg.WorkRoles = []WorkRole{{ID: "only1", DisplayName: "Only", Group: "dev", Provider: "codex", Enabled: true}}
	if err := cfg.DeleteWorkRole("only1"); err == nil {
		t.Fatal("expected error deleting last remaining role")
	}
}

func TestDefaultHomeSmoothLegacyCompatibility(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("PERSONA_LARK_HOME", "")
	t.Setenv("PERSONA_LARK_STUDIO_HOME", "")

	// Fresh user -> ~/.persona-lark
	if got := DefaultHome(); got != filepath.Join(fakeHome, ".persona-lark") {
		t.Fatalf("fresh user should default to .persona-lark, got %q", got)
	}

	// Existing legacy user with config.json -> seamlessly keep ~/.persona-lark-studio
	legacyDir := filepath.Join(fakeHome, ".persona-lark-studio")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DefaultHome(); got != legacyDir {
		t.Fatalf("legacy user should smoothly reuse .persona-lark-studio, got %q", got)
	}

	// Canonical PERSONA_LARK_HOME overrides everything
	customDir := filepath.Join(fakeHome, "custom-lark-home")
	t.Setenv("PERSONA_LARK_HOME", customDir)
	if got := DefaultHome(); !strings.EqualFold(got, customDir) {
		t.Fatalf("PERSONA_LARK_HOME override failed, got %q", got)
	}
}
