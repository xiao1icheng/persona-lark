// Author: xiaolicheng
package config

import (
	"strings"
	"testing"
)

func TestAutoApprovePermissionsConfigValidationAndDefaults(t *testing.T) {
	cfg := Default(t.TempDir())
	if eff := cfg.EffectiveAutoApprovePermissions(); eff.Enabled || len(eff.AllowedTools) != 0 {
		t.Fatalf("default config must keep auto_approve_permissions disabled, got %+v", eff)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config should validate cleanly: %v", err)
	}

	// Enabled with empty AllowedTools uses the built-in safe local tool allowlist.
	cfg.AutoApprovePermissions = &AutoApprovePermissionsConfig{Enabled: true}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("enabled config with default allowlist should validate: %v", err)
	}
	eff := cfg.EffectiveAutoApprovePermissions()
	if !eff.Enabled || len(eff.AllowedTools) == 0 {
		t.Fatalf("expected enabled effective policy with default tools, got %+v", eff)
	}
	hasBash := false
	for _, tool := range eff.AllowedTools {
		if tool == "bash" {
			hasBash = true
		}
		if IsProtectedPermissionTool(tool) {
			t.Fatalf("default allowlist must never contain protected tool %q", tool)
		}
	}
	if !hasBash {
		t.Fatalf("expected default allowlist to include bash, got %v", eff.AllowedTools)
	}

	// Explicit custom allowlist normalizes and deduplicates tool names.
	cfg.AutoApprovePermissions = &AutoApprovePermissionsConfig{
		Enabled:      true,
		AllowedTools: []string{"Bash", "mcp__persona__inbox_list", "bash", "Edit"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("explicit safe allowlist should validate: %v", err)
	}
	effCustom := cfg.EffectiveAutoApprovePermissions()
	if len(effCustom.AllowedTools) != 3 || effCustom.AllowedTools[0] != "bash" || effCustom.AllowedTools[1] != "inbox_list" || effCustom.AllowedTools[2] != "edit" {
		t.Fatalf("unexpected normalized allowlist: %v", effCustom.AllowedTools)
	}

	// Clone must deep-copy AutoApprovePermissions.
	cloned := cfg.Clone()
	if cloned.AutoApprovePermissions == nil || !cloned.AutoApprovePermissions.Enabled || len(cloned.AutoApprovePermissions.AllowedTools) != 4 {
		t.Fatalf("Clone did not preserve AutoApprovePermissions: %+v", cloned.AutoApprovePermissions)
	}
	cloned.AutoApprovePermissions.AllowedTools[0] = "write"
	if cfg.AutoApprovePermissions.AllowedTools[0] != "Bash" {
		t.Fatalf("Clone aliased AllowedTools slice")
	}

	// Fail-closed validation on wildcards, whitespace, empty strings, and protected tools.
	badCases := []struct {
		name  string
		tools []string
		want  string
	}{
		{name: "wildcard", tools: []string{"*"}, want: "invalid tool name"},
		{name: "whitespace", tools: []string{"bash -c"}, want: "invalid tool name"},
		{name: "empty", tools: []string{"   "}, want: "invalid tool name"},
		{name: "trailing_slash_protected", tools: []string{"larkx_send/"}, want: "invalid normalized tool name"},
		{name: "trailing_dot", tools: []string{"bash."}, want: "invalid normalized tool name"},
		{name: "outbound_lark", tools: []string{"larkx_send"}, want: "protected tool"},
		{name: "message_send", tools: []string{"message_send"}, want: "protected tool"},
		{name: "mcp_outbound_lark", tools: []string{"mcp__larkx__larkx_send_dm"}, want: "protected tool"},
		{name: "email", tools: []string{"send_email"}, want: "protected tool"},
		{name: "settings", tools: []string{"persona_settings"}, want: "protected tool"},
		{name: "watch_source", tools: []string{"watch_source"}, want: "protected tool"},
		{name: "schedule_routine", tools: []string{"schedule_routine"}, want: "protected tool"},
		{name: "agent_archive", tools: []string{"agent_archive"}, want: "protected tool"},
		{name: "task_update", tools: []string{"task_update"}, want: "protected tool"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			bad := Default(t.TempDir())
			bad.AutoApprovePermissions = &AutoApprovePermissionsConfig{
				Enabled:      true,
				AllowedTools: tc.tools,
			}
			err := bad.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected validation error containing %q, got %v", tc.want, err)
			}
			// EffectiveAutoApprovePermissions must fail closed on invalid config.
			if effBad := bad.EffectiveAutoApprovePermissions(); effBad.Enabled || len(effBad.AllowedTools) != 0 {
				t.Fatalf("invalid config must fail closed, got %+v", effBad)
			}
		})
	}
}
