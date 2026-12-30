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
