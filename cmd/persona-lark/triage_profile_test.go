// Author: xiaolicheng
package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

func TestResolvePersonalLarkProfile_NeverFallsBackToBotProfiles(t *testing.T) {
	t.Setenv("STUDIO_INBOX_PROFILE", "")

	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.CommandBot.Profile = "persona-cmd"
	cfg.DigestBot.Profile = "persona-dig"
	cfg.KnowledgeSync = &config.KnowledgeSyncConfig{}
	cfg.TeamCollab = &config.TeamCollabConfig{}

	// 1. With no personal profile configured, MUST return empty (never bot-only persona-cmd/persona-dig).
	if got := resolvePersonalLarkProfile(cfg); got != "" {
		t.Fatalf("expected empty when no user profile configured, got %q", got)
	}

	// 2. Falls back to team_collab -> knowledge_sync -> inbox.json -> STUDIO_INBOX_PROFILE in priority order.
	cfg.TeamCollab.Profile = "cli_team"
	if got := resolvePersonalLarkProfile(cfg); got != "cli_team" {
		t.Fatalf("expected cli_team, got %q", got)
	}
	cfg.KnowledgeSync.Profile = "cli_kb"
	if got := resolvePersonalLarkProfile(cfg); got != "cli_kb" {
		t.Fatalf("expected cli_kb, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(tmp, "inbox.json"), []byte(`{"Profile":"cli_inbox"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolvePersonalLarkProfile(cfg); got != "cli_inbox" {
		t.Fatalf("expected cli_inbox, got %q", got)
	}
	t.Setenv("STUDIO_INBOX_PROFILE", "cli_env")
	if got := resolvePersonalLarkProfile(cfg); got != "cli_env" {
		t.Fatalf("expected cli_env, got %q", got)
	}
}
