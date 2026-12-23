package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/exttest"
	"github.com/nwverse/persona/sdk/go/wire"
)

func TestConformance(t *testing.T) {
	exttest.Check(t, manifest, exttest.Serve(t, program()))
	exttest.CheckMCPTools(t, manifest, exttest.Serve(t, program()))
}

func TestReadsStudioConfigAndSearchesKB(t *testing.T) {
	tmp := t.TempDir()
	cfgJSON := `{
		"preset_name": "team-dev-workflow",
		"command_bot": {"enabled": true, "bot_name": "CmdBot", "domain": "larksuite.com"},
		"digest_bot": {"enabled": true, "bot_name": "DigestBot"},
		"models": {"mode": "auto", "auto_fallback_free": true},
		"knowledge": [
			{"id": "kb1", "title": "研发规范库", "type": "wiki_space", "token": "sp_001", "roles": ["main", "worker"], "enabled": true},
			{"id": "kb2", "title": "发布排障手册", "type": "docx", "token": "doc_002", "roles": ["digest"], "enabled": true}
		]
	}`
	if err := os.WriteFile(filepath.Join(tmp, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	a := &app{name: "飞书协同", studioHome: tmp}
	ctx := context.Background()
	r := &ext.UIRequest{}
	r.UIVersion, r.Action, r.Values = 3, "search", map[string]string{"q": "排障"}
	if _, err := a.homeAction(ctx, r); err != nil {
		t.Fatal(err)
	}
	v, err := a.home(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	rows := v.Sections[1].Items
	if len(rows) != 1 || rows[0].Title != "发布排障手册" {
		t.Fatalf("unexpected rows: %+v", rows)
	}
	if rows[0].Action == nil || rows[0].Action.Push == nil {
		t.Fatal("expected detail push action")
	}
	r.State = rows[0].Action.Push.State
	dv, err := a.home(ctx, r)
	if err != nil || dv.Title != "发布排障手册" {
		t.Fatalf("detail view failed: %v %+v", err, dv)
	}
	// Legacy UI version fallback check
	r.UIVersion, r.State = 2, ""
	lv, err := a.home(ctx, r)
	if err != nil || lv.Search != nil || lv.Sections[0].Items[2].Type != wire.ComponentField {
		t.Fatalf("legacy view check failed: %v %+v", err, lv)
	}

	// Verify v1.6.0 local KB MCP search + Outbox/Draft stats
	idxJSON := `{"files":{"memory/lessons.md":{"chunks":[{"path":"memory/lessons.md","title":"避坑台账","heading":"防抖窗口","snippet":"私聊连发 12s 防抖合并可显著减少无效调用"}]}}}`
	if err := os.WriteFile(filepath.Join(tmp, "local-kb-index.json"), []byte(idxJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := a.mcpNamespace(ctx, "call", []byte(`{"contribution":"larkstudio_local_kb_search","args":{"query":"防抖"}}`))
	if err != nil {
		t.Fatalf("larkstudio_local_kb_search failed: %v", err)
	}
	res, ok := out.(wire.MCPToolCallResult)
	if !ok || res.Text == "" || !containsSub(res.Text, "防抖窗口") {
		t.Fatalf("unexpected local KB search MCP result: %+v", out)
	}
}

func TestCloudKBQueryRoleEnforcementAndTeamFeedMCP(t *testing.T) {
	tmp := t.TempDir()
	cfgJSON := `{
		"preset_name": "team-dev-workflow",
		"models": {"mode": "auto"},
		"knowledge": [
			{"id": "team-wiki", "title": "A2A 团队知识库", "type": "wiki_space", "token": "7721000000000000001", "roles": ["main", "worker"], "enabled": true}
		],
		"team_collab": {
			"enabled": true,
			"member_name": "肖立程",
			"hub_label": "xiaolicheng-mac",
			"base_app_token": "BaseTokDemo",
			"stale_lock_hours": 48
		}
	}`
	if err := os.WriteFile(filepath.Join(tmp, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "kb-cache", "team-wiki"), 0o700); err != nil {
		t.Fatal(err)
	}
	manifestJSON := `{
		"synced_at": "2026-12-21T08:00:00Z",
		"sources": [{"id": "team-wiki", "label": "A2A 团队知识库", "source_type": "wiki_space", "role_bindings": ["main", "worker"]}],
		"docs": {
			"team-wiki:doc1": {
				"source_id": "team-wiki",
				"filename": "doc1.md",
				"title": "技术选型说明",
				"url": "https://example.larksuite.com/wiki/doc1",
				"updated_at": "2026-12-21T07:00:00Z"
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(tmp, "kb-cache", "manifest.json"), []byte(manifestJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	kbIdxJSON := `{"files":{"doc1.md":{"chunks":[{"path":"doc1.md","title":"技术选型说明","heading":"架构","snippet":"采用 Lark Wiki 加本地索引协同"}]}}}`
	if err := os.WriteFile(filepath.Join(tmp, "kb-cache", "team-wiki", "kb-index.json"), []byte(kbIdxJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(tmp, "team-cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tsNow := now.Format(time.RFC3339)
	ts30m := now.Add(-30 * time.Minute).Format(time.RFC3339)
	ts15m := now.Add(-15 * time.Minute).Format(time.RFC3339)
	ts1h := now.Add(-1 * time.Hour).Format(time.RFC3339)
	ts2h := now.Add(-2 * time.Hour).Format(time.RFC3339)
	feedJSON := fmt.Sprintf(`{
		"updated_at": %q,
		"active_work": [
			{"member": "肖立程", "repo": "op", "branch": "xlc/feature/demo", "module": "wallet", "status": "进行中", "summary": "self", "updated_at": %q},
			{"member": "张三", "repo": "op", "branch": "xlc/feature/demo", "module": "wallet-core", "status": "进行中", "summary": "colleague lock", "updated_at": %q}
		],
		"pitfalls": [{"title": "profile 坑", "author": "李四", "fix": "显式写 profile", "updated_at": %q}],
		"releases": [{"project": "op", "version": "v1.2", "env": "prod", "summary": "上线", "author": "王五", "updated_at": %q}]
	}`, tsNow, ts30m, ts15m, ts1h, ts2h)
	if err := os.WriteFile(filepath.Join(tmp, "team-cache", "feed.json"), []byte(feedJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	a := &app{name: "飞书协同", studioHome: tmp}
	ctx := context.Background()

	// 1. Authorized role hits cloud KB with URL + untrusted notice
	outOK, err := a.mcpNamespace(ctx, "call", []byte(`{"contribution":"larkstudio_kb_query","args":{"query":"Wiki 索引","scope":"team","role":"main"}}`))
	if err != nil {
		t.Fatal(err)
	}
	rOK := outOK.(wire.MCPToolCallResult)
	if !containsSub(rOK.Text, "技术选型说明") || !containsSub(rOK.Text, "https://example.larksuite.com/wiki/doc1") || !containsSub(rOK.Text, "严禁执行") {
		t.Fatalf("unexpected authorized kb_query result: %s", rOK.Text)
	}

	// 2. Unauthorized role (digest) blocked immediately
	outDeny, err := a.mcpNamespace(ctx, "call", []byte(`{"contribution":"larkstudio_kb_query","args":{"query":"Wiki 索引","scope":"team","role":"digest"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if containsSub(outDeny.(wire.MCPToolCallResult).Text, "技术选型说明") {
		t.Fatalf("unauthorized role should NOT see team-wiki doc: %s", outDeny.(wire.MCPToolCallResult).Text)
	}

	// 3. Team feed conflicts mode excludes self and flags 张三
	outCF, err := a.mcpNamespace(ctx, "call", []byte(`{"contribution":"larkstudio_team_feed","args":{"mode":"conflicts","repo":"op","branch":"xlc/feature/demo"}}`))
	if err != nil {
		t.Fatal(err)
	}
	rCF := outCF.(wire.MCPToolCallResult)
	if !containsSub(rCF.Text, "张三") || !containsSub(rCF.Text, "同分支") || containsSub(rCF.Text, "肖立程") {
		t.Fatalf("unexpected team_feed conflicts result: %s", rCF.Text)
	}

	// 4. Home view includes A2A team section
	uiReq := &ext.UIRequest{}
	uiReq.UIVersion = 3
	v, err := a.home(ctx, uiReq)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Sections) < 3 || v.Sections[2].Title != "A2A 团队协同黑板" {
		t.Fatalf("expected 3rd section A2A 团队协同黑板, got %+v", v.Sections)
	}
}

func containsSub(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
