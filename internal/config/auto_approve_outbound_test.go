// Author: xiaolicheng
package config

import (
	"strings"
	"testing"
)

func TestAutoApproveOutboundConfigValidationAndDefaults(t *testing.T) {
	// Default config is nil / disabled (fail-closed).
	cfg := Default(t.TempDir())
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}
	if eff := cfg.EffectiveAutoApproveOutbound(); eff.Enabled || len(eff.Rules) != 0 {
		t.Fatalf("default auto_approve_outbound must be disabled, got %+v", eff)
	}

	// Valid production alert group rule (tool_name defaults to larkx_send).
	cfg.AutoApproveOutbound = &AutoApproveOutboundConfig{
		Enabled: true,
		Rules: []AutoApproveOutboundRule{
			{
				ChatID:               "7000000000000000001",
				ChatName:             "生产告警群",
				SessionTitleContains: []string{"生产告警"},
			},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid rule failed Validate: %v", err)
	}
	eff := cfg.EffectiveAutoApproveOutbound()
	if !eff.Enabled || len(eff.Rules) != 1 || eff.Rules[0].ToolName != "larkx_send" || eff.Rules[0].AllowMedia {
		t.Fatalf("unexpected effective rule: %+v", eff)
	}
	cloned := cfg.Clone()
	if cloned.AutoApproveOutbound == nil || !cloned.AutoApproveOutbound.Enabled || len(cloned.AutoApproveOutbound.Rules) != 1 || cloned.AutoApproveOutbound.Rules[0].ChatID != "7000000000000000001" {
		t.Fatalf("Clone did not preserve AutoApproveOutbound: %+v", cloned.AutoApproveOutbound)
	}

	// Adversarial config rejection cases (all must fail closed).
	badCases := []struct {
		name string
		cfg  AutoApproveOutboundConfig
	}{
		{
			name: "wildcard_chat_id",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Rules: []AutoApproveOutboundRule{{ChatID: "*"}}},
		},
		{
			name: "empty_chat_id",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Rules: []AutoApproveOutboundRule{{ChatID: "   "}}},
		},
		{
			name: "chat_id_with_glob",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Rules: []AutoApproveOutboundRule{{ChatID: "70000000000*"}}},
		},
		{
			name: "disallowed_tool_dm",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Rules: []AutoApproveOutboundRule{{ToolName: "larkx_send_dm", ChatID: "7000000000000000001"}}},
		},
		{
			name: "disallowed_tool_wildcard",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Rules: []AutoApproveOutboundRule{{ToolName: "*", ChatID: "7000000000000000001"}}},
		},
		{
			name: "empty_session_title_filter",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Rules: []AutoApproveOutboundRule{{ChatID: "7000000000000000001", SessionTitleContains: []string{"  "}}}},
		},
		{
			name: "too_long_session_title_filter",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Rules: []AutoApproveOutboundRule{{ChatID: "7000000000000000001", SessionTitleContains: []string{strings.Repeat("a", 121)}}}},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			c := Default(t.TempDir())
			ruleCfg := tc.cfg
			c.AutoApproveOutbound = &ruleCfg
			if err := c.Validate(); err == nil {
				t.Fatalf("case %s expected validation error, got nil", tc.name)
			}
			// EffectiveAutoApproveOutbound must also strip any invalid rule defensively.
			if eff := c.EffectiveAutoApproveOutbound(); len(eff.Rules) != 0 {
				t.Fatalf("case %s EffectiveAutoApproveOutbound leaked invalid rule: %+v", tc.name, eff.Rules)
			}
		})
	}
}

func TestAutoApproveOutboundBlocklistConfigValidationAndClone(t *testing.T) {
	cfg := Default(t.TempDir())
	cfg.AutoApproveOutbound = &AutoApproveOutboundConfig{
		Enabled:        true,
		Mode:           AutoApproveOutboundModeBlocklist,
		AllowedTools:   []string{"larkx_send", "larkx_send_dm", "larkx_edit", "larkx_react", "larkx_send"},
		AllowMedia:     true,
		BlockedUserIDs: []string{"7000000000000000101", "7000000000000000102"},
		BlockedChatIDs: []string{"7000000000000000201", "7000000000000000202", "7000000000000000203"},
		BlockedNames:   []string{"Alice", "  Bob ", "alice"},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid blocklist config failed Validate: %v", err)
	}
	eff := cfg.EffectiveAutoApproveOutbound()
	if !eff.Enabled || eff.Mode != AutoApproveOutboundModeBlocklist || !eff.AllowMedia {
		t.Fatalf("unexpected effective blocklist config: %+v", eff)
	}
	if len(eff.AllowedTools) != 4 {
		t.Fatalf("expected 4 deduplicated allowed tools, got %v", eff.AllowedTools)
	}
	if !eff.EffectiveRequireConfirmOnAt() {
		t.Fatalf("expected RequireConfirmOnAt default true")
	}
	if len(eff.BlockedNames) != 2 || eff.BlockedNames[0] != "alice" || eff.BlockedNames[1] != "bob" {
		t.Fatalf("expected normalized deduplicated blocked_names [alice bob], got %v", eff.BlockedNames)
	}

	cloned := cfg.Clone()
	if cloned.AutoApproveOutbound == nil || cloned.AutoApproveOutbound.Mode != AutoApproveOutboundModeBlocklist ||
		len(cloned.AutoApproveOutbound.BlockedUserIDs) != 2 || len(cloned.AutoApproveOutbound.BlockedChatIDs) != 3 {
		t.Fatalf("Clone did not preserve blocklist config: %+v", cloned.AutoApproveOutbound)
	}

	// Adversarial blocklist configs must ALL fail Validate AND fail-closed in EffectiveAutoApproveOutbound.
	badCases := []struct {
		name string
		cfg  AutoApproveOutboundConfig
	}{
		{
			name: "unknown_mode",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "allow_all"},
		},
		{
			name: "empty_allowed_tools",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", BlockedUserIDs: []string{"7000000000000000101"}},
		},
		{
			name: "wildcard_allowed_tool",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", AllowedTools: []string{"*"}, BlockedUserIDs: []string{"7000000000000000101"}},
		},
		{
			name: "mail_send_forbidden",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", AllowedTools: []string{"larkx_send", "mail_send"}, BlockedUserIDs: []string{"7000000000000000101"}},
		},
		{
			name: "mark_read_forbidden",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", AllowedTools: []string{"larkx_mark_read"}, BlockedUserIDs: []string{"7000000000000000101"}},
		},
		{
			name: "empty_blocklist_protection",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", AllowedTools: []string{"larkx_send"}},
		},
		{
			name: "wildcard_blocked_user_id",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", AllowedTools: []string{"larkx_send"}, BlockedUserIDs: []string{"7000*"}},
		},
		{
			name: "wildcard_blocked_chat_id",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", AllowedTools: []string{"larkx_send"}, BlockedChatIDs: []string{"*"}},
		},
		{
			name: "single_char_blocked_name",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", AllowedTools: []string{"larkx_send"}, BlockedNames: []string{"a"}},
		},
		{
			name: "too_long_blocked_name",
			cfg:  AutoApproveOutboundConfig{Enabled: true, Mode: "blocklist", AllowedTools: []string{"larkx_send"}, BlockedNames: []string{strings.Repeat("x", 81)}},
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			c := Default(t.TempDir())
			bc := tc.cfg
			c.AutoApproveOutbound = &bc
			if err := c.Validate(); err == nil {
				t.Fatalf("case %s expected validation error, got nil", tc.name)
			}
			// Blocklist mode MUST fail closed as a whole so a malformed entry cannot weaken protection.
			if eff := c.EffectiveAutoApproveOutbound(); eff.Enabled {
				t.Fatalf("case %s EffectiveAutoApproveOutbound must fail closed (Enabled=false), got %+v", tc.name, eff)
			}
		})
	}
}
