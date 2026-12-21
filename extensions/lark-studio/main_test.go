package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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

	a := &app{name: "Lark Studio 中枢", studioHome: tmp}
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
