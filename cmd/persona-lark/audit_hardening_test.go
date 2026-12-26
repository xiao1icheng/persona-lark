// Author: xiaolicheng
package main

import (
	"context"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

// Regression for AV-01: default config with nil KnowledgeSync & TeamCollab must never panic.
func TestAuditAV01_CollectPersonalUnreadAtMe_NoNilPanic(t *testing.T) {
	t.Setenv("STUDIO_INBOX_PROFILE", "")
	cfg := config.Default(t.TempDir())
	if cfg.KnowledgeSync != nil || cfg.TeamCollab != nil {
		t.Fatalf("expected nil KnowledgeSync and TeamCollab in config.Default")
	}
	items := collectPersonalUnreadAtMe(context.Background(), cfg)
	if len(items) != 0 {
		t.Fatalf("expected 0 items when no profile is configured, got %d", len(items))
	}
}
