package localkb

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestLocalKBCJKBigramAndIncrementalCache(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache", "kb-index.json")

	doc1 := filepath.Join(dir, "lessons.md")
	doc2 := filepath.Join(dir, "ledger.md")
	_ = os.WriteFile(doc1, []byte("# 私聊防抖与自学习经验\n\n## 连发防抖合并\n同事连续发消息时启用 12 秒静默窗口，显著降低作废草稿率。\n"), 0o600)
	_ = os.WriteFile(doc2, []byte("# 账务统一入口规范\n\n## OrderLedgerService 统一记账\n所有资金与账务变动必须统一走 OrderLedgerService，禁止绕过直写底层表。\n"), 0o600)

	// 1. Mixed Chinese + ASCII identifier query hits doc2 first
	hits, total, err := Search([]string{dir}, cache, "OrderLedgerService 账务", 5)
	if err != nil || total < 2 || len(hits) == 0 {
		t.Fatalf("search failed: hits=%+v total=%d err=%v", hits, total, err)
	}
	if filepath.Base(hits[0].Path) != "ledger.md" {
		t.Fatalf("expected ledger.md ranked #1, got %+v", hits)
	}

	// Verify 0600 cache file created
	info, err := os.Stat(cache)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 index cache, err=%v info=%v", err, info)
	}

	// 2. Concurrent searches against shared cache must be race-free
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, _, err := Search([]string{dir}, cache, "连发防抖 静默窗口", 5)
			if err != nil || len(h) == 0 || filepath.Base(h[0].Path) != "lessons.md" {
				t.Errorf("concurrent search mismatch: hits=%+v err=%v", h, err)
			}
		}()
	}
	wg.Wait()

	// 3. Delete doc1 -> incremental cache prunes it cleanly
	_ = os.Remove(doc1)
	hits3, _, err := Search([]string{dir}, cache, "连发防抖 静默窗口", 5)
	if err != nil || len(hits3) != 0 {
		t.Fatalf("expected deleted doc pruned from index, got %+v", hits3)
	}
}
