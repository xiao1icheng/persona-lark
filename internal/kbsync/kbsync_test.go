// Author: xiaolicheng
package kbsync

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

type fakeRunner struct {
	fn    func(args []string) (map[string]any, error)
	calls [][]string
}

func (f *fakeRunner) RunRawJSON(_ context.Context, _ time.Duration, args ...string) (map[string]any, error) {
	cp := append([]string{}, args...)
	f.calls = append(f.calls, cp)
	return f.fn(cp)
}

func countCalls(calls [][]string, sub string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(strings.Join(c, " "), sub) {
			n++
		}
	}
	return n
}

func TestWikiSyncBackfillsURLRedactsAndSkipsUnchanged(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.Knowledge = []config.KnowledgeSource{
		{
			ID:      "team-wiki",
			Title:   "团队研发知识库",
			Type:    "wiki_space",
			Token:   "7721000000000000001",
			Roles:   []string{"main", "worker"},
			Enabled: true,
		},
	}

	homeDir, _ := os.UserHomeDir()
	runner := &fakeRunner{
		fn: func(args []string) (map[string]any, error) {
			cmd := strings.Join(args, " ")
			switch {
			case strings.Contains(cmd, "wiki +node-list"):
				return map[string]any{
					"data": map[string]any{
						"has_more": false,
						"items": []any{
							map[string]any{
								"node_token":    "wknode001",
								"obj_token":     "docobj001",
								"obj_type":      "docx",
								"title":         "技术选型说明",
								"obj_edit_time": "1760000000",
								"has_child":     false,
							},
						},
					},
				}, nil
			case strings.Contains(cmd, "docs +fetch"):
				return map[string]any{
					"data": map[string]any{
						"title":       "技术选型说明",
						"markdown":    "本文解释本地 FTS5 与 PG16 协同架构。泄露测试 token=t-g104abcd1234567890efgh 与本机路径 " + homeDir + "/secret/file.txt",
						"revision_id": "rev-1",
					},
				}, nil
			case strings.Contains(cmd, "wiki +node-get"):
				return map[string]any{
					"data": map[string]any{
						"node": map[string]any{
							"url": "https://example.larksuite.com/wiki/wknode001",
						},
					},
				}, nil
			default:
				return nil, errors.New("unexpected command: " + cmd)
			}
		},
	}

	// First sync: fetches doc, backfills URL via wiki +node-get, redacts secrets & home path.
	res1 := Sync(context.Background(), cfg, SyncOptions{Runner: runner})
	if !res1.OK || res1.Fetched != 1 || res1.Unchanged != 0 || res1.Redactions < 2 {
		t.Fatalf("unexpected first sync result: %+v", res1)
	}
	if countCalls(runner.calls, "wiki +node-get") != 1 {
		t.Fatalf("expected exactly 1 wiki +node-get backfill call, got %d", countCalls(runner.calls, "wiki +node-get"))
	}

	cachedRaw, err := os.ReadFile(filepath.Join(tmp, "kb-cache", "team-wiki", "docobj001.md"))
	if err != nil {
		t.Fatalf("cached markdown missing: %v", err)
	}
	cachedStr := string(cachedRaw)
	if strings.Contains(cachedStr, "t-g104abcd1234567890efgh") {
		t.Fatalf("Lark token leaked into cached doc: %s", cachedStr)
	}
	if homeDir != "" && strings.Contains(cachedStr, homeDir) {
		t.Fatalf("user home path leaked into cached doc: %s", cachedStr)
	}
	if !strings.Contains(cachedStr, "https://example.larksuite.com/wiki/wknode001") {
		t.Fatalf("expected clickable backfilled wiki URL in cached doc: %s", cachedStr)
	}

	// Second sync with identical obj_edit_time: skips fetch & node-get completely!
	runner.calls = nil
	res2 := Sync(context.Background(), cfg, SyncOptions{Runner: runner})
	if !res2.OK || res2.Fetched != 0 || res2.Unchanged != 1 {
		t.Fatalf("expected incremental skip on second sync, got %+v", res2)
	}
	if countCalls(runner.calls, "docs +fetch") != 0 || countCalls(runner.calls, "wiki +node-get") != 0 {
		t.Fatalf("expected zero fetch/node-get calls on unchanged doc, calls=%v", runner.calls)
	}

	// Query verifies clickable URL & untrusted_data_notice.
	qRes := Query(cfg, QueryOptions{Query: "FTS5 协同", Scope: "team", Role: "main", TopK: 5})
	if !qRes.OK || len(qRes.Hits) != 1 {
		t.Fatalf("expected 1 hit, got %+v", qRes)
	}
	if qRes.Hits[0].URL != "https://example.larksuite.com/wiki/wknode001" {
		t.Fatalf("expected backfilled URL in query hit, got %q", qRes.Hits[0].URL)
	}
	if qRes.UntrustedDataNotice == "" {
		t.Fatal("expected non-empty untrusted_data_notice")
	}
}

func TestAdversarialConservativePruneOnTruncationOrFailure(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.Knowledge = []config.KnowledgeSource{
		{ID: "wiki1", Title: "Wiki1", Type: "wiki_space", Token: "7721000000000000002", Roles: []string{"main"}, Enabled: true},
	}

	phase := 1
	runner := &fakeRunner{
		fn: func(args []string) (map[string]any, error) {
			cmd := strings.Join(args, " ")
			if strings.Contains(cmd, "wiki +node-list") {
				switch phase {
				case 1:
					return map[string]any{"data": map[string]any{
						"has_more": false,
						"items": []any{
							map[string]any{"node_token": "n1", "obj_token": "doc1", "obj_type": "docx", "title": "Doc One", "obj_edit_time": "1760000100"},
							map[string]any{"node_token": "n2", "obj_token": "doc2", "obj_type": "docx", "title": "Doc Two", "obj_edit_time": "1760000100"},
						},
					}}, nil
				case 2:
					// Truncated (has_more=true with empty page_token stops pagination as incomplete/truncated)
					return map[string]any{"data": map[string]any{
						"has_more": true,
						"items": []any{
							map[string]any{"node_token": "n1", "obj_token": "doc1", "obj_type": "docx", "title": "Doc One", "obj_edit_time": "1760000100"},
						},
					}}, nil
				case 3:
					// Complete listing with both, but doc2 fails during fetch
					return map[string]any{"data": map[string]any{
						"has_more": false,
						"items": []any{
							map[string]any{"node_token": "n1", "obj_token": "doc1", "obj_type": "docx", "title": "Doc One", "obj_edit_time": "1760000100"},
							map[string]any{"node_token": "n2", "obj_token": "doc2", "obj_type": "docx", "title": "Doc Two", "obj_edit_time": "1760000200"},
						},
					}}, nil
				case 4:
					// Clean complete listing where doc2 was genuinely deleted remotely
					return map[string]any{"data": map[string]any{
						"has_more": false,
						"items": []any{
							map[string]any{"node_token": "n1", "obj_token": "doc1", "obj_type": "docx", "title": "Doc One", "obj_edit_time": "1760000100"},
						},
					}}, nil
				}
			}
			if strings.Contains(cmd, "docs +fetch") {
				if phase == 3 && strings.Contains(cmd, "doc2") {
					return nil, errors.New("transient 502 error")
				}
				return map[string]any{"data": map[string]any{
					"title":    "Title",
					"markdown": "Content body for document.",
					"url":      "https://example.larksuite.com/wiki/x",
				}}, nil
			}
			return map[string]any{}, nil
		},
	}

	// Phase 1: seed doc1 + doc2
	if r := Sync(context.Background(), cfg, SyncOptions{Runner: runner}); !r.OK || r.Fetched != 2 {
		t.Fatalf("phase 1 failed: %+v", r)
	}
	doc2Path := filepath.Join(tmp, "kb-cache", "wiki1", "doc2.md")
	if _, err := os.Stat(doc2Path); err != nil {
		t.Fatalf("doc2 missing after phase 1: %v", err)
	}

	// Phase 2 (Adversarial): truncated listing MUST NOT prune doc2
	phase = 2
	r2 := Sync(context.Background(), cfg, SyncOptions{Runner: runner})
	if len(r2.Sources) != 1 || r2.Sources[0].Removed != 0 {
		t.Fatalf("expected 0 removed on truncated sync, got %+v", r2.Sources)
	}
	if _, err := os.Stat(doc2Path); err != nil {
		t.Fatalf("doc2 was wrongly pruned during truncated sync!")
	}

	// Phase 3 (Adversarial): failed node fetch MUST NOT prune doc2
	phase = 3
	r3 := Sync(context.Background(), cfg, SyncOptions{Runner: runner})
	if r3.OK || r3.Sources[0].FailedNodes != 1 || r3.Sources[0].Removed != 0 {
		t.Fatalf("expected failed node without prune, got %+v", r3.Sources)
	}
	if _, err := os.Stat(doc2Path); err != nil {
		t.Fatalf("doc2 was wrongly pruned during partial failure!")
	}

	// Phase 4: clean complete untruncated listing with 0 failures MUST prune doc2
	phase = 4
	r4 := Sync(context.Background(), cfg, SyncOptions{Runner: runner})
	if !r4.OK || r4.Sources[0].Removed != 1 {
		t.Fatalf("expected clean prune of doc2 in phase 4, got %+v", r4.Sources)
	}
	if _, err := os.Stat(doc2Path); !os.IsNotExist(err) {
		t.Fatalf("doc2 should have been pruned in clean phase 4")
	}
}

func TestAdversarialLiveRoleRevocationStaleAndSymlinkGuards(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.Knowledge = []config.KnowledgeSource{
		{ID: "sec-doc", Title: "安全规范", Type: "docx", Token: "docsec01", Roles: []string{"main", "worker"}, Enabled: true},
	}

	oldDate := time.Now().UTC().AddDate(0, 0, -120).Format(time.RFC3339)
	runner := &fakeRunner{
		fn: func(args []string) (map[string]any, error) {
			return map[string]any{"data": map[string]any{
				"title":      "生产发布红线",
				"markdown":   "发布生产环境前必须核验双 SOP 与回滚方案。",
				"url":        "https://example.larksuite.com/docx/docsec01",
				"updated_at": oldDate,
			}}, nil
		},
	}

	if r := Sync(context.Background(), cfg, SyncOptions{Runner: runner}); !r.OK {
		t.Fatalf("sync failed: %+v", r)
	}

	// Both main and worker can query initially; stale_warning must be true (>90d)
	resWorker := Query(cfg, QueryOptions{Query: "回滚方案", Scope: "team", Role: "worker"})
	if !resWorker.OK || len(resWorker.Hits) != 1 || !resWorker.Hits[0].StaleWarning {
		t.Fatalf("expected 1 stale hit for worker, got %+v", resWorker)
	}

	// Adversarial: revoke worker role in live config WITHOUT re-syncing
	cfg.Knowledge[0].Roles = []string{"main"}
	resRevoked := Query(cfg, QueryOptions{Query: "回滚方案", Scope: "team", Role: "worker"})
	if !resRevoked.OK || len(resRevoked.Hits) != 0 {
		t.Fatalf("revoked role MUST immediately receive 0 hits, got %+v", resRevoked.Hits)
	}
	resMain := Query(cfg, QueryOptions{Query: "回滚方案", Scope: "team", Role: "main"})
	if len(resMain.Hits) != 1 {
		t.Fatalf("main role should still hit, got %+v", resMain.Hits)
	}

	// Adversarial: disable source in live config WITHOUT re-syncing
	cfg.Knowledge[0].Enabled = false
	resDisabled := Query(cfg, QueryOptions{Query: "回滚方案", Scope: "team", Role: "main"})
	if len(resDisabled.Hits) != 0 {
		t.Fatalf("disabled source MUST immediately return 0 hits, got %+v", resDisabled.Hits)
	}

	// Adversarial: reserved / traversal source IDs rejected
	tmp2 := t.TempDir()
	cfg2 := config.Default(tmp2)
	cfg2.Knowledge = []config.KnowledgeSource{
		{ID: "con", Title: "Bad1", Type: "docx", Token: "tok1", Roles: []string{"main"}, Enabled: true},
		{ID: "../escape", Title: "Bad2", Type: "docx", Token: "tok2", Roles: []string{"main"}, Enabled: true},
		{ID: "runtime", Title: "Bad3", Type: "docx", Token: "tok3", Roles: []string{"main"}, Enabled: true},
	}
	rBad := Sync(context.Background(), cfg2, SyncOptions{Runner: runner})
	if rBad.OK {
		t.Fatalf("expected invalid/reserved source IDs to fail, got %+v", rBad)
	}
	for _, sr := range rBad.Sources {
		if sr.OK || sr.Error != "invalid_or_reserved_source_id" {
			t.Fatalf("expected invalid_or_reserved_source_id for %s, got %+v", sr.ID, sr)
		}
	}

	// Adversarial: symlink kb-cache rejected
	tmp3 := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(tmp3, "kb-cache")); err != nil {
		t.Skip("symlink unavailable on this platform")
	}
	cfg3 := config.Default(tmp3)
	cfg3.Knowledge = []config.KnowledgeSource{
		{ID: "ok1", Title: "OK", Type: "docx", Token: "tok1", Roles: []string{"main"}, Enabled: true},
	}
	rSym := Sync(context.Background(), cfg3, SyncOptions{Runner: runner})
	if rSym.OK || rSym.Error != "kb_cache_is_symlink" {
		t.Fatalf("expected kb_cache_is_symlink, got %+v", rSym)
	}
}

func TestLocalMDInPlaceScopeIsolation(t *testing.T) {
	tmp := t.TempDir()
	notesDir := filepath.Join(tmp, "my-notes")
	if err := os.MkdirAll(notesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notesDir, "runbook.md"), []byte("# 排障手册\n遇到 Outbox 卡死先查 leader 租约。\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default(tmp)
	cfg.Knowledge = []config.KnowledgeSource{
		{ID: "local-notes", Title: "本地排障笔记", Type: "local_md", Token: notesDir, Roles: []string{"main"}, Enabled: true},
	}

	r := Sync(context.Background(), cfg, SyncOptions{})
	if !r.OK || len(r.Sources) != 1 || r.Sources[0].Index == nil || r.Sources[0].Index.Files != 1 {
		raw, _ := json.Marshal(r)
		t.Fatalf("local_md sync failed: %s", string(raw))
	}
	// scope=team must NOT return local_md
	teamRes := Query(cfg, QueryOptions{Query: "leader 租约", Scope: "team", Role: "main"})
	if len(teamRes.Hits) != 0 {
		t.Fatalf("scope=team should exclude local_md, got %+v", teamRes.Hits)
	}
	// scope=local MUST return local_md with empty URL
	localRes := Query(cfg, QueryOptions{Query: "leader 租约", Scope: "local", Role: "main"})
	if len(localRes.Hits) != 1 || localRes.Hits[0].URL != "" || localRes.Hits[0].Scope != "local" {
		t.Fatalf("unexpected local_md query result: %+v", localRes)
	}
}
