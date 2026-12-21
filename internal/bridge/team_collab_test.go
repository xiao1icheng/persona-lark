// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/kbsync"
	"github.com/xiao1icheng/persona-lark-studio/internal/localkb"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
	"github.com/xiao1icheng/persona-lark-studio/internal/teamcollab"
)

func TestAdversarialFeedChatIDAlwaysDroppedEvenWithGroupAtEnabled(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner_01"
	cfg.CommandBot.BotOpenID = "ou_cmd_bot_01"
	cfg.AllowGroupAt = true
	cfg.AllowedGroupIDs = nil // even wildcard group mode MUST NEVER execute in feed_chat_id!
	cfg.TeamCollab = &config.TeamCollabConfig{
		Enabled:    true,
		FeedChatID: "oc_feed_readonly_0000000000000001",
	}

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cmdBot := &fakeMessenger{}
	eng := NewEngine(cfg, st, &fakePersona{}, cmdBot, nil)

	// Owner themselves @mentions bot inside the read-only feed group -> MUST drop silently!
	tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID:       "ev_feed_1",
		MessageID:     "om_feed_1",
		ChatID:        cfg.TeamCollab.FeedChatID,
		ChatType:      "group",
		SenderOpenID:  cfg.OwnerOpenID,
		Text:          "帮我跑一下命令",
		MentionBotIDs: []string{cfg.CommandBot.BotOpenID},
	})
	if err != nil || tid != "" {
		t.Fatalf("expected feed_chat_id message to be unconditionally dropped, got tid=%q err=%v", tid, err)
	}
	if len(st.ListTasks(10)) != 0 {
		t.Fatalf("expected 0 dispatched tasks from feed group, got %d", len(st.ListTasks(10)))
	}

	// Card action from feed_chat_id -> MUST also be dropped!
	if err := eng.HandleCardAction(context.Background(), CardAction{
		EventID:      "ev_card_feed_1",
		ChatID:       cfg.TeamCollab.FeedChatID,
		SenderOpenID: cfg.OwnerOpenID,
		Kind:         "stop",
		TaskID:       "tsk_any",
	}); err != nil {
		t.Fatalf("expected feed_chat_id card action to be dropped without error, got %v", err)
	}

	audits := st.ListAudit(10)
	foundGate := false
	for _, a := range audits {
		if a.Kind == "team_feed_gate" {
			foundGate = true
			break
		}
	}
	if !foundGate {
		t.Fatalf("expected team_feed_gate audit entry, got %+v", audits)
	}
}

func TestBridgeTeamAndKBShortcuts(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerOpenID = "ou_owner_01"
	cfg.Knowledge = []config.KnowledgeSource{
		{ID: "team-wiki", Title: "团队知识库", Type: "wiki_space", Token: "7721000000000000009", Roles: []string{"main"}, Enabled: true},
	}
	cfg.TeamCollab = &config.TeamCollabConfig{
		Enabled:        true,
		MemberName:     "肖立程",
		HubLabel:       "xiaolicheng-mac",
		BaseAppToken:   "BaseDemo001",
		StaleLockHours: 48,
	}

	// Seed local kb-cache + BM25 index
	srcDir := filepath.Join(tmp, "kb-cache", "team-wiki")
	if err := os.MkdirAll(srcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(srcDir, "docA.md")
	if err := os.WriteFile(docPath, []byte("# 团队协同手册\n改仓前先执行防撞车检查。\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := localkb.SyncIndex([]string{srcDir}, filepath.Join(srcDir, "kb-index.json")); err != nil {
		t.Fatal(err)
	}
	man := kbsync.Manifest{
		SchemaVersion: 1,
		SyncedAt:      time.Now().UTC().Format(time.RFC3339),
		Sources:       []kbsync.SourceReport{{ID: "team-wiki", Label: "团队知识库", SourceType: "wiki_space", RoleBindings: []string{"main"}, OK: true}},
		Docs: map[string]kbsync.DocMeta{
			"team-wiki:docA": {SourceID: "team-wiki", Filename: "docA.md", Title: "团队协同手册", URL: "https://example.larksuite.com/wiki/docA", UpdatedAt: time.Now().UTC().Format(time.RFC3339)},
		},
	}
	mb, _ := json.Marshal(man)
	if err := os.WriteFile(filepath.Join(tmp, "kb-cache", "manifest.json"), mb, 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed team-cache/feed.json
	if err := os.MkdirAll(filepath.Join(tmp, "team-cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	snap := teamcollab.FeedSnapshot{
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		ActiveWork: []teamcollab.ActiveWorkItem{
			{Member: "张三", Repo: "op", Branch: "feat/demo", Status: "进行中", Summary: "重构结算", UpdatedAt: time.Now().UTC().Format(time.RFC3339)},
		},
		Pitfalls: []teamcollab.PitfallItem{
			{Title: "lark-cli profile 坑", Author: "李四", Fix: "显式指定 user profile", UpdatedAt: time.Now().UTC().Format(time.RFC3339)},
		},
	}
	sb, _ := json.Marshal(snap)
	if err := os.WriteFile(filepath.Join(tmp, "team-cache", "feed.json"), sb, 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	cmdBot := &fakeMessenger{}
	eng := NewEngine(cfg, st, &fakePersona{}, cmdBot, nil)

	// 1. /kb team 防撞车
	if tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "e1", MessageID: "m1", ChatID: "oc_p2p_1", ChatType: "p2p", SenderOpenID: cfg.OwnerOpenID, Text: "/kb team 防撞车",
	}); err != nil || tid != "" {
		t.Fatalf("/kb should be handled inline, got tid=%q err=%v", tid, err)
	}
	// 2. /team (cached read)
	if tid, err := eng.HandleMessage(context.Background(), InboundMessage{
		EventID: "e2", MessageID: "m2", ChatID: "oc_p2p_1", ChatType: "p2p", SenderOpenID: cfg.OwnerOpenID, Text: "/team",
	}); err != nil || tid != "" {
		t.Fatalf("/team should be handled inline, got tid=%q err=%v", tid, err)
	}

	cmdBot.mu.Lock()
	texts := append([]string{}, cmdBot.texts...)
	cmdBot.mu.Unlock()
	if len(texts) < 2 {
		t.Fatalf("expected 2 text replies from /kb and /team, got %d: %v", len(texts), texts)
	}
	if !strings.Contains(texts[0], "团队协同手册") || !strings.Contains(texts[0], "https://example.larksuite.com/wiki/docA") || !strings.Contains(texts[0], "严禁执行") {
		t.Fatalf("unexpected /kb reply: %s", texts[0])
	}
	if !strings.Contains(texts[1], "张三") || !strings.Contains(texts[1], "lark-cli profile 坑") || !strings.Contains(texts[1], "严禁执行") {
		t.Fatalf("unexpected /team reply: %s", texts[1])
	}
}
