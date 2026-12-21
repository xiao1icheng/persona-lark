// Author: xiaolicheng
package archive

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/localkb"
)

type stubFetcher struct {
	batches [][]map[string]any
	calls   int
}

func (f *stubFetcher) ListChatMessages(_ context.Context, _ string, _ time.Time) ([]map[string]any, error) {
	idx := f.calls
	f.calls++
	if idx >= len(f.batches) {
		return nil, nil
	}
	return f.batches[idx], nil
}

func TestArchiverIncrementalDedupRevisionAndLocalKBSearch(t *testing.T) {
	studioHome := t.TempDir()
	arch := Open(studioHome)
	ts := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC).Format(time.RFC3339)

	fetcher := &stubFetcher{
		batches: [][]map[string]any{
			{
				{"message_id": "m1", "sender_id": "alice", "content": `{"text":"账务流水统一走 BillingLedgerService"}`, "create_time": ts},
				{"message_id": "m2", "sender_id": "bob", "content": "明天上午发版前检查 DDL 脚本", "create_time": ts},
			},
			{
				// Same m1 unchanged, m2 edited, m3 added!
				{"message_id": "m1", "sender_id": "alice", "content": `{"text":"账务流水统一走 BillingLedgerService"}`, "create_time": ts},
				{"message_id": "m2", "sender_id": "bob", "content": "明天上午发版前检查 DDL 脚本（已补充回滚段）", "create_time": ts},
				{"message_id": "m3", "sender_id": "carol", "content": "已确认审批通过", "create_time": ts},
			},
		},
	}

	r1, err := arch.SyncChat(context.Background(), fetcher, "chat_group_demo", 24*time.Hour)
	if err != nil {
		t.Fatalf("first sync failed: %v", err)
	}
	if r1.Added != 2 || r1.Revised != 0 || r1.DaysWritten != 1 {
		t.Fatalf("unexpected first sync result: %+v", r1)
	}

	r2, err := arch.SyncChat(context.Background(), fetcher, "chat_group_demo", 24*time.Hour)
	if err != nil {
		t.Fatalf("second sync failed: %v", err)
	}
	if r2.Added != 1 || r2.Revised != 1 || len(r2.NewOrRevised) != 2 {
		t.Fatalf("expected 1 added + 1 revised on second sync, got %+v", r2)
	}

	stats := arch.Stats()
	if stats.ChatCount != 1 || stats.MessageCount != 3 || stats.RevisionCount != 1 {
		t.Fatalf("unexpected archive stats: %+v", stats)
	}

	// Verify Markdown projection is immediately searchable via localkb BM25!
	hits, totalChunks, err := localkb.Search(
		[]string{arch.MarkdownDir()},
		filepath.Join(studioHome, "kb-test.json"),
		"BillingLedgerService",
		5,
	)
	if err != nil || totalChunks == 0 || len(hits) == 0 {
		t.Fatalf("expected archived group message searchable in localkb, hits=%d chunks=%d err=%v", len(hits), totalChunks, err)
	}
	if !strings.Contains(hits[0].Snippet, "BillingLedgerService") {
		t.Fatalf("unexpected snippet: %q", hits[0].Snippet)
	}
}
