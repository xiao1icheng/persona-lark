// Author: xiaolicheng
package config

import (
	"testing"
)

func TestAutoApproveTaskPlans_DefaultAndPersistence(t *testing.T) {
	home := t.TempDir()
	cfg := Default(home)
	if cfg.EffectiveAutoApproveTaskPlans().Enabled {
		t.Fatalf("auto_approve_task_plans must be disabled by default")
	}

	cfg.AutoApproveTaskPlans = &AutoApproveTaskPlansConfig{Enabled: false}
	if cfg.EffectiveAutoApproveTaskPlans().Enabled {
		t.Fatalf("explicit enabled=false must remain disabled")
	}

	cfg.AutoApproveTaskPlans = &AutoApproveTaskPlansConfig{Enabled: true}
	if !cfg.EffectiveAutoApproveTaskPlans().Enabled {
		t.Fatalf("expected enabled=true")
	}
	cloned := cfg.Clone()
	cloned.AutoApproveTaskPlans.Enabled = false
	if !cfg.AutoApproveTaskPlans.Enabled {
		t.Fatalf("Clone must deep-copy AutoApproveTaskPlans")
	}

	if _, err := Save(cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded, err := Load(home)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !loaded.EffectiveAutoApproveTaskPlans().Enabled {
		t.Fatalf("loaded config did not preserve auto_approve_task_plans.enabled=true")
	}
}
