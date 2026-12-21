// Author: xiaolicheng
package studio

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/kbsync"
	"github.com/xiao1icheng/persona-lark-studio/internal/localkb"
	"github.com/xiao1icheng/persona-lark-studio/internal/teamcollab"
)

func TestTeamCollabAndKBEndpointsAndAdversarialGuards(t *testing.T) {
	srv, h, tmp := newTestServer(t)
	tok := srv.SessionToken()

	// Seed owner_chat_id and allowed_group_ids
	srv.mu.Lock()
	srv.cfg.OwnerChatID = "oc_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	srv.cfg.AllowedGroupIDs = []string{"oc_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	srv.mu.Unlock()

	// 1. Adversarial: saving feed_chat_id equal to owner_chat_id MUST fail with 400
	bad1 := doReq(h, "POST", "/api/team/save", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"enabled":      true,
		"feed_chat_id": "oc_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	})
	if bad1.Code != http.StatusBadRequest || !strings.Contains(bad1.Body.String(), "feed_chat_id_conflicts_with_command_chat_ids") {
		t.Fatalf("expected 400 on feed_chat_id == owner_chat_id, got %d %s", bad1.Code, bad1.Body.String())
	}

	// 2. Adversarial: saving feed_chat_id inside allowed_group_ids MUST fail with 400
	bad2 := doReq(h, "POST", "/api/team/save", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"enabled":      true,
		"feed_chat_id": "oc_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	})
	if bad2.Code != http.StatusBadRequest || !strings.Contains(bad2.Body.String(), "feed_chat_id_conflicts_with_command_chat_ids") {
		t.Fatalf("expected 400 on feed_chat_id in allowed_group_ids, got %d %s", bad2.Code, bad2.Body.String())
	}

	// 3. Valid isolated team_collab save -> 200
	good := doReq(h, "POST", "/api/team/save", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"enabled":        true,
		"member_name":    "肖立程",
		"hub_label":      "xiaolicheng-mac",
		"profile":        "user-prof",
		"feed_chat_id":   "oc_cccccccccccccccccccccccccccccccc",
		"base_app_token": "BaseTokenDemo01",
		"tables": map[string]string{
			"active_work": "tblWork00001",
			"pitfalls":    "tblPit000001",
			"releases":    "tblRel000001",
		},
		"stale_lock_hours": 48,
	})
	if good.Code != http.StatusOK || !strings.Contains(good.Body.String(), `"ok":true`) {
		t.Fatalf("expected 200 on valid team save, got %d %s", good.Code, good.Body.String())
	}

	// 4. Adversarial: later trying to add feed_chat_id into allowed_group_ids via /api/config MUST also fail!
	badCfg := doReq(h, "POST", "/api/config", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"allowed_group_ids": []string{"oc_cccccccccccccccccccccccccccccccc"},
	})
	if badCfg.Code != http.StatusBadRequest || !strings.Contains(badCfg.Body.String(), "feed_chat_id_conflicts_with_command_chat_ids") {
		t.Fatalf("expected 400 when adding feed_chat_id to allowed_group_ids via /api/config, got %d %s", badCfg.Code, badCfg.Body.String())
	}

	// 5. Seed team-cache/feed.json and verify /api/team/feed & /api/team/conflicts
	if err := os.MkdirAll(filepath.Join(tmp, "team-cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	nowTS := time.Now().UTC().Format(time.RFC3339)
	snap := teamcollab.FeedSnapshot{
		UpdatedAt: nowTS,
		ActiveWork: []teamcollab.ActiveWorkItem{
			{Member: "张三", Repo: "op", Branch: "feat/pay", Status: "进行中", Summary: "支付改造", UpdatedAt: nowTS},
		},
	}
	sb, _ := json.Marshal(snap)
	if err := os.WriteFile(filepath.Join(tmp, "team-cache", "feed.json"), sb, 0o600); err != nil {
		t.Fatal(err)
	}
	feedResp := doReq(h, "GET", "/api/team/feed?hours=24", "127.0.0.1:18770", "", tok, nil)
	if feedResp.Code != http.StatusOK || !strings.Contains(feedResp.Body.String(), "张三") {
		t.Fatalf("unexpected /api/team/feed response: %d %s", feedResp.Code, feedResp.Body.String())
	}
	cfResp := doReq(h, "POST", "/api/team/conflicts", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"repo": "op", "branch": "feat/pay", "refresh": false,
	})
	if cfResp.Code != http.StatusOK || !strings.Contains(cfResp.Body.String(), `"same_branch":true`) {
		t.Fatalf("unexpected /api/team/conflicts response: %d %s", cfResp.Code, cfResp.Body.String())
	}

	// 6. KB profile save, status, and live-role-filtered query
	profResp := doReq(h, "POST", "/api/kb/profile", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"enabled": true, "profile": "user-prof", "stale_days": 60,
	})
	if profResp.Code != http.StatusOK {
		t.Fatalf("kb profile save failed: %d %s", profResp.Code, profResp.Body.String())
	}

	// Seed kb-cache for main-only source
	srv.mu.Lock()
	srv.cfg.Knowledge = []config.KnowledgeSource{
		{ID: "kb-main", Title: "主脑专属库", Type: "wiki_space", Token: "7721000000000000099", Roles: []string{"main"}, Enabled: true},
	}
	srv.mu.Unlock()
	srcDir := filepath.Join(tmp, "kb-cache", "kb-main")
	_ = os.MkdirAll(srcDir, 0o700)
	_ = os.WriteFile(filepath.Join(srcDir, "guide.md"), []byte("# 架构决策\n采用零依赖 Go BM25 索引。\n"), 0o600)
	_, _, _ = localkb.SyncIndex([]string{srcDir}, filepath.Join(srcDir, "kb-index.json"))
	man := kbsync.Manifest{
		SchemaVersion: 1,
		SyncedAt:      nowTS,
		Sources:       []kbsync.SourceReport{{ID: "kb-main", Label: "主脑专属库", SourceType: "wiki_space", RoleBindings: []string{"main"}, OK: true}},
		Docs: map[string]kbsync.DocMeta{
			"kb-main:guide": {SourceID: "kb-main", Filename: "guide.md", Title: "架构决策", URL: "https://example.larksuite.com/wiki/guide", UpdatedAt: nowTS},
		},
	}
	mb, _ := json.Marshal(man)
	_ = os.WriteFile(filepath.Join(tmp, "kb-cache", "manifest.json"), mb, 0o600)

	qMain := doReq(h, "POST", "/api/kb/query", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"query": "BM25", "scope": "team", "role": "main",
	})
	if qMain.Code != http.StatusOK || !strings.Contains(qMain.Body.String(), "架构决策") {
		t.Fatalf("expected main role hit: %d %s", qMain.Code, qMain.Body.String())
	}
	qDigest := doReq(h, "POST", "/api/kb/query", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"query": "BM25", "scope": "team", "role": "digest",
	})
	if qDigest.Code != http.StatusOK || strings.Contains(qDigest.Body.String(), "架构决策") {
		t.Fatalf("unauthorized digest role MUST NOT see main-only doc: %d %s", qDigest.Code, qDigest.Body.String())
	}

	// 7. Single-flight lock returns 409 kb_sync_busy while sync lock is held
	srv.kbSyncMu.Lock()
	busyResp := doReq(h, "POST", "/api/kb/sync", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{})
	srv.kbSyncMu.Unlock()
	if busyResp.Code != http.StatusConflict || !strings.Contains(busyResp.Body.String(), "kb_sync_busy") {
		t.Fatalf("expected 409 kb_sync_busy under concurrent lock, got %d %s", busyResp.Code, busyResp.Body.String())
	}

	// 8. Doctor includes team_collab check (#8)
	docResp := doReq(h, "GET", "/api/doctor", "127.0.0.1:18770", "", tok, nil)
	if docResp.Code != http.StatusOK || !strings.Contains(docResp.Body.String(), `"team_collab"`) {
		t.Fatalf("expected team_collab check in /api/doctor: %d %s", docResp.Code, docResp.Body.String())
	}
}
