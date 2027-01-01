// Author: xiaolicheng
package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func validHookConfig(t *testing.T) GroupCommandHookConfig {
	t.Helper()
	return GroupCommandHookConfig{
		ID:             "demo-group-pack",
		Enabled:        true,
		BotProfile:     "helper-bot",
		BotOpenID:      "ou_bot_helper_001",
		AllowedChatIDs: []string{"oc_group_allow_001"},
		Command:        filepath.Join(t.TempDir(), "handler.py"),
		Args:           []string{"--stdin-event"},
		WorkDir:        t.TempDir(),
		Env:            map[string]string{"APP_MODE": "strict"},
		TimeoutS:       900,
		MaxConcurrent:  2,
		ReactionEmoji:  "OK",
		NotifyOwner:    true,
		SkipOlderThanS: 300,
	}
}

func TestValidateGroupCommandHooks_ValidAndDefaults(t *testing.T) {
	cfg := Default(t.TempDir())
	h := validHookConfig(t)
	h.TimeoutS = 0
	h.MaxConcurrent = 0
	h.SkipOlderThanS = 0
	h.AllowedChatIDs = []string{"oc_group_allow_001", "oc_group_allow_001"}
	cfg.GroupCommandHooks = []GroupCommandHookConfig{h}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
	eff := cfg.EffectiveGroupCommandHooks()
	if len(eff) != 1 {
		t.Fatalf("expected 1 effective hook, got %d", len(eff))
	}
	if eff[0].TimeoutS != 1800 || eff[0].MaxConcurrent != 4 || eff[0].SkipOlderThanS != 600 {
		t.Fatalf("unexpected defaults: %+v", eff[0])
	}
	if len(eff[0].AllowedChatIDs) != 1 {
		t.Fatalf("expected deduplicated chat allowlist, got %v", eff[0].AllowedChatIDs)
	}

	// Ensure Clone preserves GroupCommandHooks deeply.
	cloned := cfg.Clone()
	cloned.GroupCommandHooks[0].AllowedChatIDs[0] = "oc_mutated_999"
	if cfg.GroupCommandHooks[0].AllowedChatIDs[0] != "oc_group_allow_001" {
		t.Fatalf("Clone did not deep copy GroupCommandHooks")
	}
}

func TestValidateGroupCommandHooks_FailClosedCases(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(c *Config, h *GroupCommandHookConfig)
		wantErr string
	}{
		{
			name:    "invalid_id",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.ID = "../bad" },
			wantErr: "id invalid",
		},
		{
			name:    "empty_profile",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.BotProfile = "" },
			wantErr: "bot_profile invalid",
		},
		{
			name:    "flag_like_profile",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.BotProfile = "--evil" },
			wantErr: "bot_profile invalid",
		},
		{
			name: "profile_conflicts_with_command_bot",
			mutate: func(c *Config, h *GroupCommandHookConfig) {
				c.CommandBot.Enabled = true
				c.CommandBot.Profile = "command-bot"
				h.BotProfile = "command-bot"
			},
			wantErr: "conflicts with command_bot.profile",
		},
		{
			name:    "invalid_bot_open_id",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.BotOpenID = "bad_id" },
			wantErr: "bot_open_id invalid",
		},
		{
			name:    "empty_chat_allowlist",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.AllowedChatIDs = nil },
			wantErr: "allowed_chat_ids must be non-empty",
		},
		{
			name:    "invalid_chat_id",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.AllowedChatIDs = []string{"ou_not_a_chat"} },
			wantErr: "invalid chat_id",
		},
		{
			name: "conflicts_with_team_feed_chat",
			mutate: func(c *Config, h *GroupCommandHookConfig) {
				c.TeamCollab = &TeamCollabConfig{FeedChatID: "oc_teamfeed123456"}
				h.AllowedChatIDs = []string{"oc_teamfeed123456"}
			},
			wantErr: "conflicts with team_collab.feed_chat_id",
		},
		{
			name:    "relative_command",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.Command = "scripts/run.sh" },
			wantErr: "must be an absolute path",
		},
		{
			name:    "relative_workdir",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.WorkDir = "./work" },
			wantErr: "work_dir must be an absolute path",
		},
		{
			name:    "invalid_env_key",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.Env = map[string]string{"BAD-KEY": "1"} },
			wantErr: "env key invalid",
		},
		{
			name:    "timeout_out_of_range",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.TimeoutS = 5 },
			wantErr: "timeout_s must be between",
		},
		{
			name:    "max_concurrent_out_of_range",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.MaxConcurrent = 99 },
			wantErr: "max_concurrent must be between",
		},
		{
			name:    "skip_older_out_of_range",
			mutate:  func(_ *Config, h *GroupCommandHookConfig) { h.SkipOlderThanS = 10 },
			wantErr: "skip_older_than_s must be between",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default(t.TempDir())
			h := validHookConfig(t)
			tc.mutate(cfg, &h)
			cfg.GroupCommandHooks = []GroupCommandHookConfig{h}
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if eff := cfg.EffectiveGroupCommandHooks(); len(eff) != 0 {
				t.Fatalf("expected fail-closed empty effective hooks, got %+v", eff)
			}
		})
	}
}

func TestValidateGroupCommandHooks_DuplicateIDAndDisabledSkip(t *testing.T) {
	cfg := Default(t.TempDir())
	h1 := validHookConfig(t)
	h2 := validHookConfig(t)
	cfg.GroupCommandHooks = []GroupCommandHookConfig{h1, h2}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("expected duplicated id error, got %v", err)
	}

	cfg2 := Default(t.TempDir())
	cfg2.GroupCommandHooks = []GroupCommandHookConfig{
		{ID: "disabled-hook", Enabled: false},
	}
	if err := cfg2.Validate(); err != nil {
		t.Fatalf("disabled hook should be accepted, got %v", err)
	}
	if eff := cfg2.EffectiveGroupCommandHooks(); len(eff) != 0 {
		t.Fatalf("disabled hook should not be effective, got %+v", eff)
	}
}
