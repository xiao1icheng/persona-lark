// Author: xiaolicheng
package teamcollab

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

type mockTeamRunner struct {
	runFn   func(args []string) (map[string]any, error)
	sendFn  func(chatID, identity, markdown, idempotencyKey string) error
	calls   [][]string
	sends   []sentFeed
}

type sentFeed struct {
	ChatID         string
	Identity       string
	Markdown       string
	IdempotencyKey string
}

func (m *mockTeamRunner) RunRawJSON(_ context.Context, _ time.Duration, args ...string) (map[string]any, error) {
	cp := append([]string{}, args...)
	m.calls = append(m.calls, cp)
	if m.runFn == nil {
		return map[string]any{}, nil
	}
	return m.runFn(cp)
}

func (m *mockTeamRunner) SendMarkdownIdempotent(_ context.Context, chatID, identity, markdown, idempotencyKey string) error {
	m.sends = append(m.sends, sentFeed{ChatID: chatID, Identity: identity, Markdown: markdown, IdempotencyKey: idempotencyKey})
	if m.sendFn != nil {
		return m.sendFn(chatID, identity, markdown, idempotencyKey)
	}
	return nil
}

func TestFeedChatIDIsolationValidation(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.OwnerChatID = "oc_11111111111111111111111111111111"
	cfg.AllowedGroupIDs = []string{"oc_22222222222222222222222222222222"}

	// Case 1: feed_chat_id conflicts with owner_chat_id
	cfg.TeamCollab = &config.TeamCollabConfig{
		Enabled:    true,
		FeedChatID: cfg.OwnerChatID,
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "feed_chat_id_conflicts_with_command_chat_ids") {
		t.Fatalf("expected feed_chat_id conflict with owner_chat_id, got %v", err)
	}

	// Case 2: feed_chat_id conflicts with allowed_group_ids
	cfg.TeamCollab.FeedChatID = cfg.AllowedGroupIDs[0]
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "feed_chat_id_conflicts_with_command_chat_ids") {
		t.Fatalf("expected feed_chat_id conflict with allowed_group_ids, got %v", err)
	}

	// Case 3: isolated feed_chat_id + valid table IDs passes
	cfg.TeamCollab.FeedChatID = "oc_33333333333333333333333333333333"
	cfg.TeamCollab.BaseAppToken = "BaseAppTokenDemo123"
	cfg.TeamCollab.Tables = config.TeamCollabTables{
		ActiveWork: "tblActiveWork01",
		Pitfalls:   "tblPitfalls0001",
		Releases:   "tblReleases0001",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid isolated team_collab config, got %v", err)
	}
	st := Status(cfg)
	if !st.OK || !st.Configured || !st.Enabled {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Case 4: invalid table ID fails
	cfg.TeamCollab.Tables.ActiveWork = "bad_table"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected invalid table ID to fail validation")
	}
}

func TestAdversarialSanitizeTextNestedAtAndSecrets(t *testing.T) {
	homeDir, _ := os.UserHomeDir()
	raw := "紧急通知 <a<at>t id=all> <AT user_id=\"ou_abc\"> @所有人 @ALL 泄露 t-g104abcd1234567890efgh 和 sk-proj-abcdefghijklmnopqrstuvwxyz123456 路径 " + homeDir + "/private/key.pem"
	clean := SanitizeText(raw, 500)
	if strings.Contains(strings.ToLower(clean), "<at") || strings.Contains(clean, "@所有人") || strings.Contains(strings.ToLower(clean), "@all") {
		t.Fatalf("mention neutralization failed: %s", clean)
	}
	if strings.Contains(clean, "t-g104abcd1234567890efgh") || strings.Contains(clean, "sk-proj-abcdefgh") {
		t.Fatalf("secret redaction failed: %s", clean)
	}
	if homeDir != "" && strings.Contains(clean, homeDir) {
		t.Fatalf("home path redaction failed: %s", clean)
	}
}

func TestExtractRecordsMatrixAndLegacyShapes(t *testing.T) {
	// Shape 1: lark-cli v1.0.100 matrix with fields + data + record_id_list
	matrix1 := map[string]any{
		"data": map[string]any{
			"fields":         []any{"Key", "Member", "Status"},
			"record_id_list": []any{"recA", "recB"},
			"data": []any{
				[]any{"k1", "Alice", []any{"进行中"}},
				[]any{"k2", []any{map[string]any{"text": "Bob"}}, map[string]any{"name": "待审"}},
			},
		},
	}
	recs1 := ExtractRecords(matrix1)
	if len(recs1) != 2 || recs1[0].RecordID != "recA" || CellText(recs1[0].Fields["Status"]) != "进行中" || CellText(recs1[1].Fields["Member"]) != "Bob" || CellText(recs1[1].Fields["Status"]) != "待审" {
		t.Fatalf("matrix record_id_list decode failed: %+v", recs1)
	}

	// Shape 2: legacy rows + record_ids
	matrix2 := map[string]any{
		"fields":     []any{"Key", "Repo"},
		"record_ids": []any{"recLegacy"},
		"rows":       []any{[]any{"k3", "op"}},
	}
	recs2 := ExtractRecords(matrix2)
	if len(recs2) != 1 || recs2[0].RecordID != "recLegacy" || CellText(recs2[0].Fields["Repo"]) != "op" {
		t.Fatalf("legacy record_ids decode failed: %+v", recs2)
	}

	// Shape 3: object records list
	objShape := map[string]any{
		"data": map[string]any{
			"items": []any{
				map[string]any{"record_id": "recObj", "fields": map[string]any{"Key": "k4", "Repo": "ticket"}},
			},
		},
	}
	recs3 := ExtractRecords(objShape)
	if len(recs3) != 1 || recs3[0].RecordID != "recObj" || CellText(recs3[0].Fields["Repo"]) != "ticket" {
		t.Fatalf("object items decode failed: %+v", recs3)
	}
}

func TestAdversarialFailClosedUpsertAndDuplicateKeyAndNotify(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.TeamCollab = &config.TeamCollabConfig{
		Enabled:      true,
		MemberName:   "肖立程",
		HubLabel:     "xiaolicheng-mac",
		Profile:      "user-prof",
		FeedChatID:   "oc_99999999999999999999999999999999",
		BaseAppToken: "BaseTok123456",
		Tables: config.TeamCollabTables{
			ActiveWork: "tblWork123456",
			Pitfalls:   "tblPit1234567",
			Releases:   "tblRel1234567",
		},
		Identity:       "user",
		StaleLockHours: 48,
	}

	// 1. Fail-closed: lookup fails -> MUST NOT call +record-upsert!
	failRunner := &mockTeamRunner{
		runFn: func(args []string) (map[string]any, error) {
			if strings.Contains(strings.Join(args, " "), "+record-list") {
				return nil, errors.New("network timeout")
			}
			return map[string]any{}, nil
		},
	}
	resFail := ClaimWork(context.Background(), cfg, ClaimWorkInput{
		Repo: "op", Branch: "xlc/feature/demo", Status: "进行中", Summary: "测试", Runner: failRunner,
	})
	if resFail.OK || !strings.HasPrefix(resFail.Error, "record_lookup_failed:") {
		t.Fatalf("expected fail-closed lookup error, got %+v", resFail)
	}
	for _, c := range failRunner.calls {
		if strings.Contains(strings.Join(c, " "), "+record-upsert") {
			t.Fatalf("MUST NOT call +record-upsert when lookup failed! calls=%v", failRunner.calls)
		}
	}

	// 2. Duplicate keys exist -> updates newest UpdatedAt record_id & reports DuplicateKeysDetected=2, plus sends sanitized notify
	wantKey := ShortHash("work:肖立程:op:xlc/feature/demo")
	var capturedUpsertArgs []string
	dupRunner := &mockTeamRunner{
		runFn: func(args []string) (map[string]any, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "+record-list") {
				return map[string]any{
					"data": map[string]any{
						"fields":         []any{"Key", "UpdatedAt"},
						"record_id_list": []any{"recOld", "recNew"},
						"values": []any{
							[]any{wantKey, "2026-12-20T01:00:00Z"},
							[]any{wantKey, "2026-12-21T08:00:00Z"},
						},
					},
				}, nil
			}
			if strings.Contains(joined, "+record-upsert") {
				capturedUpsertArgs = append([]string{}, args...)
				return map[string]any{"data": map[string]any{"record_id": "recNew"}}, nil
			}
			return map[string]any{}, nil
		},
	}
	resOK := ClaimWork(context.Background(), cfg, ClaimWorkInput{
		Repo:       "op",
		Branch:     "xlc/feature/demo",
		Module:     "wallet",
		Status:     "进行中",
		Summary:    "重构对账 <at id=all> token=t-g104abcd1234567890efgh",
		NotifyFeed: true,
		Runner:     dupRunner,
	})
	if !resOK.OK || !resOK.Updated || resOK.RecordID != "recNew" || resOK.DuplicateKeysDetected != 1 {
		t.Fatalf("unexpected duplicate-key upsert result: %+v", resOK)
	}
	if !strings.Contains(strings.Join(capturedUpsertArgs, " "), "--record-id recNew") {
		t.Fatalf("expected upsert to target newest recNew, got %v", capturedUpsertArgs)
	}
	// Verify Status was serialized as JSON single-select array ["进行中"] matching v1.3.1 contract
	if !strings.Contains(strings.Join(capturedUpsertArgs, " "), `["进行中"]`) {
		t.Fatalf("expected single-select array for Status, got %v", capturedUpsertArgs)
	}
	if resOK.Feed == nil || !resOK.Feed.OK || len(dupRunner.sends) != 1 {
		t.Fatalf("expected feed broadcast, got feed=%+v sends=%d", resOK.Feed, len(dupRunner.sends))
	}
	if strings.Contains(dupRunner.sends[0].Markdown, "<at") || strings.Contains(dupRunner.sends[0].Markdown, "t-g104abcd1234567890efgh") {
		t.Fatalf("broadcast leaked raw <at> or secret: %s", dupRunner.sends[0].Markdown)
	}
}

func TestInitBaseRetryAndForceGuard(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	pitfallAttempts := 0
	runner := &mockTeamRunner{
		runFn: func(args []string) (map[string]any, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "+base-create") {
				return map[string]any{
					"data": map[string]any{
						"base":  map[string]any{"base_token": "BaseNew001", "url": "https://example.larksuite.com/base/BaseNew001"},
						"table": map[string]any{"table_id": "tblWorkNew01"},
					},
				}, nil
			}
			if strings.Contains(joined, "--name pitfalls") {
				pitfallAttempts++
				if pitfallAttempts == 1 {
					return nil, errors.New("800004135 table creating")
				}
				return map[string]any{"data": map[string]any{"table_id": "tblPitNew001"}}, nil
			}
			if strings.Contains(joined, "--name releases") {
				return map[string]any{"data": map[string]any{"table_id": "tblRelNew001"}}, nil
			}
			return map[string]any{}, nil
		},
	}

	res := InitBase(context.Background(), cfg, InitBaseOptions{
		Name:        "Test Base",
		Profile:     "user-prof",
		WriteConfig: true,
		RetryDelay:  2 * time.Millisecond,
		Runner:      runner,
	})
	if !res.OK || res.BaseAppToken != "BaseNew001" || res.Tables.ActiveWork != "tblWorkNew01" || res.Tables.Pitfalls != "tblPitNew001" || res.Tables.Releases != "tblRelNew001" {
		t.Fatalf("InitBase failed: %+v", res)
	}
	if pitfallAttempts != 2 {
		t.Fatalf("expected 1 retry (2 attempts) on transient pitfalls error, got %d", pitfallAttempts)
	}

	// Second call without --force MUST refuse overwrite
	res2 := InitBase(context.Background(), cfg, InitBaseOptions{Name: "Again", Runner: runner, RetryDelay: 2 * time.Millisecond})
	if res2.OK || res2.Error != "base_already_configured" {
		t.Fatalf("expected base_already_configured without force, got %+v", res2)
	}
}

func TestCheckConflictExcludesSelfStaleAndClosed(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	cfg.TeamCollab = &config.TeamCollabConfig{
		Enabled:      true,
		MemberName:   "肖立程",
		HubLabel:     "xiaolicheng-mac",
		BaseAppToken: "BaseTok123",
		Tables: config.TeamCollabTables{
			ActiveWork: "tblWork123456",
			Pitfalls:   "tblPit1234567",
			Releases:   "tblRel1234567",
		},
		StaleLockHours: 48,
	}

	now := time.Now().UTC()
	freshTS := now.Add(-2 * time.Hour).Format(time.RFC3339)
	staleTS := now.Add(-72 * time.Hour).Format(time.RFC3339)

	runner := &mockTeamRunner{
		runFn: func(args []string) (map[string]any, error) {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "tblWork123456") {
				return map[string]any{
					"data": map[string]any{
						"fields":         []any{"Key", "Member", "Hub", "Repo", "Branch", "Module", "Status", "Summary", "UpdatedAt"},
						"record_id_list": []any{"r1", "r2", "r3", "r4", "r5"},
						"values": []any{
							// Self -> excluded
							[]any{"k1", "肖立程", "xiaolicheng-mac", "op", "xlc/feature/demo", "wallet", []any{"进行中"}, "self work", freshTS},
							// Colleague on exact same branch & module -> MUST flag both
							[]any{"k2", "张三", "zhangsan-mac", "op", "xlc/feature/demo", "wallet-ledger", []any{"进行中"}, "colleague work", freshTS},
							// Colleague stale (>48h) -> excluded
							[]any{"k3", "李四", "lisi-mac", "op", "xlc/feature/demo", "wallet", []any{"进行中"}, "old lock", staleTS},
							// Colleague completed -> excluded
							[]any{"k4", "王五", "wangwu-mac", "op", "xlc/feature/demo", "wallet", []any{"已完成"}, "done", freshTS},
							// Different repo -> excluded
							[]any{"k5", "赵六", "zhaoliu-mac", "ticket", "xlc/feature/demo", "wallet", []any{"进行中"}, "other repo", freshTS},
						},
					},
				}, nil
			}
			return map[string]any{"data": map[string]any{"fields": []any{}, "record_id_list": []any{}, "values": []any{}}}, nil
		},
	}

	res := CheckConflict(context.Background(), cfg, ConflictOptions{
		Repo:    "op",
		Branch:  "xlc/feature/demo",
		Module:  "wallet",
		Refresh: true,
		Runner:  runner,
	})
	if !res.OK || len(res.Conflicts) != 1 {
		b, _ := json.Marshal(res)
		t.Fatalf("expected exactly 1 conflict (张三), got %s", string(b))
	}
	c := res.Conflicts[0]
	if c.Member != "张三" || !c.SameBranch || !c.SameModule {
		t.Fatalf("unexpected conflict item: %+v", c)
	}
	if res.UntrustedDataNotice == "" {
		t.Fatal("expected untrusted_data_notice on conflict result")
	}

	// Subsequent cached read without Refresh=true must hit feed.json cleanly
	resCached := CheckConflict(context.Background(), cfg, ConflictOptions{
		Repo:    "op",
		Branch:  "xlc/feature/demo",
		Refresh: false,
	})
	if !resCached.OK || !resCached.FromCache || len(resCached.Conflicts) != 1 {
		t.Fatalf("expected cached conflict hit, got %+v", resCached)
	}
}
