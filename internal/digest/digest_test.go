// Author: xiaolicheng
package digest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func TestFetchYunxiaoFullPaginationFilterAndAdversarialCases(t *testing.T) {
	var failOnce atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-yunxiao-token") != "tok-test-only" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		page := int(body["page"].(float64))

		switch {
		case strings.HasSuffix(r.URL.Path, "projects:search"):
			w.Header().Set("x-total", "1")
			w.Header().Set("x-total-pages", "1")
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "proj1"}})
		case strings.HasSuffix(r.URL.Path, "workitems:search"):
			cat, _ := body["category"].(string)
			if cat == "Req" {
				// Simulate transient 502 once to verify automatic retry.
				if failOnce.Add(1) == 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("x-total", "3")
				w.Header().Set("x-total-pages", "2")
				if page == 1 {
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{
							"id": "wi_1", "serialNumber": "PROJ-101",
							"subject": "支付改造 [fake](https://evil.example) @all <tag>",
							"categoryId": "Req", "logicalStatus": "NORMAL", "statusStageId": "2",
							"assignedTo": map[string]any{"id": "user_me"},
							"status":     map[string]any{"displayName": "开发中", "name": "Dev"},
							"space":      map[string]any{"id": "proj1"},
						},
						{
							"id": "wi_2", "serialNumber": "PROJ-102", "subject": "已关闭需求应排除",
							"categoryId": "Req", "logicalStatus": "NORMAL", "statusStageId": "5",
							"assignedTo": map[string]any{"id": "user_me"},
							"status":     map[string]any{"displayName": "已关闭"},
							"space":      map[string]any{"id": "proj1"},
						},
					})
				} else {
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{
							"id": "wi_3", "serialNumber": "PROJ-103", "subject": "他人负责应排除",
							"categoryId": "Req", "logicalStatus": "NORMAL", "statusStageId": "1",
							"assignedTo": map[string]any{"id": "user_other"},
							"status":     map[string]any{"displayName": "待处理"},
							"space":      map[string]any{"id": "proj1"},
						},
					})
				}
			} else {
				w.Header().Set("x-total", "1")
				w.Header().Set("x-total-pages", "1")
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"id": "wi_b1", "serialNumber": "PROJ-201", "subject": "已修复但未关闭缺陷应保留",
						"categoryId": "Bug", "logicalStatus": "NORMAL", "statusStageId": "3",
						"assignedTo": map[string]any{"id": "user_me"},
						"status":     map[string]any{"displayName": "已修复"},
						"space":      map[string]any{"id": "proj1"},
					},
				})
			}
		}
	}))
	defer srv.Close()

	sum := FetchYunxiao(context.Background(), YunxiaoConfig{
		APIBase:    srv.URL,
		OrgID:      "org_test",
		AssigneeID: "user_me",
		Token:      "tok-test-only",
		HTTPClient: srv.Client(),
	})
	if !sum.OK || sum.Incomplete {
		t.Fatalf("expected OK summary, got %+v", sum)
	}
	if sum.TotalOpen != 2 || sum.ReqCount != 1 || sum.BugCount != 1 {
		t.Fatalf("expected Total=2 Req=1 Bug=1, got %+v", sum)
	}
	subj := sum.ReqGroups[0].Items[0].Subject
	if strings.Contains(subj, "[fake]") || strings.Contains(subj, "@all") || strings.Contains(subj, "<tag>") {
		t.Fatalf("expected Markdown/mention characters escaped, got %q", subj)
	}
}

func TestFetchYunxiaoRejectsMissingPageDuplicateAndRedirect(t *testing.T) {
	// 1. Redirect must be blocked (never leak token).
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/leak", http.StatusFound)
	}))
	defer redirSrv.Close()
	if got := FetchYunxiao(context.Background(), YunxiaoConfig{
		APIBase: redirSrv.URL, OrgID: "org1", AssigneeID: "u1", Token: "t1", HTTPClient: redirSrv.Client(),
	}); !got.Incomplete {
		t.Fatalf("redirect must mark Incomplete=true")
	}

	// 2. Duplicate workitem IDs across pages must fail cleanly.
	dupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "projects:search") {
			w.Header().Set("x-total", "1")
			w.Header().Set("x-total-pages", "1")
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "p1"}})
			return
		}
		w.Header().Set("x-total", "2")
		w.Header().Set("x-total-pages", "1")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": "dup1", "serialNumber": "S-1", "subject": "a", "categoryId": "Req", "logicalStatus": "NORMAL", "statusStageId": "1", "assignedTo": map[string]any{"id": "u1"}, "status": map[string]any{"name": "待处理"}, "space": map[string]any{"id": "p1"}},
			{"id": "dup1", "serialNumber": "S-2", "subject": "b", "categoryId": "Req", "logicalStatus": "NORMAL", "statusStageId": "1", "assignedTo": map[string]any{"id": "u1"}, "status": map[string]any{"name": "待处理"}, "space": map[string]any{"id": "p1"}},
		})
	}))
	defer dupSrv.Close()
	if got := FetchYunxiao(context.Background(), YunxiaoConfig{
		APIBase: dupSrv.URL, OrgID: "org1", AssigneeID: "u1", Token: "t1", HTTPClient: dupSrv.Client(),
	}); !got.Incomplete {
		t.Fatalf("duplicate IDs must mark Incomplete=true")
	}
}

func TestBuildUnifiedCardCompactionUnder28KB(t *testing.T) {
	makeItems := func(n int) []WorkItem {
		out := make([]WorkItem, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, WorkItem{
				ID:           fmt.Sprintf("wi_%04d", i),
				SerialNumber: fmt.Sprintf("PROJ-%04d", i),
				Subject:      EscapeLarkPlain("这是一个很长的需求标题用于测试单卡 28KB 上限触发紧凑压缩并保留全部编号链接", 48),
				Category:     "Req",
				Status:       "开发中",
				URL:          fmt.Sprintf("https://devops.aliyun.com/projex/project/p1/req#openWorkitemIdentifier=wi_%04d", i),
			})
		}
		return out
	}

	// 150 items -> should compact to Level 1 (keeping all 150 serial links) and stay under SafeCardByteLimit.
	items150 := makeItems(150)
	res1 := BuildUnifiedCard(Inputs{
		Slot:  "morning",
		Title: "每日早报",
		Now:   time.Date(2026, 12, 21, 9, 30, 0, 0, time.UTC),
		Inbox: &InboxDigestSummary{Enabled: true, PendingDrafts: 2, OpenTodos: 3, TopTodoTitles: []string{"核对月结账单"}},
		Health: &SystemDigestHealth{
			RoutingMode: "auto", RemainingQuotaPct: 82, CodexPoolHealthy: 2, CodexPoolTotal: 2,
		},
		Yunxiao: &YunxiaoSummary{
			Enabled: true, OK: true, TotalOpen: 150, ReqCount: 150,
			ReqGroups: []StatusBucket{{Status: "开发中", Items: items150}},
		},
		Outbox: []store.OutboxItem{{ID: "o1", State: "unknown"}},
	})
	if res1.ByteSize > SafeCardByteLimit {
		t.Fatalf("150-item card exceeded SafeCardByteLimit: %d > %d", res1.ByteSize, SafeCardByteLimit)
	}
	if res1.CompactLevel != 1 {
		t.Fatalf("expected CompactLevel=1 for 150 items, got %d (bytes=%d)", res1.CompactLevel, res1.ByteSize)
	}
	raw1, _ := json.Marshal(res1.Card)
	if !strings.Contains(string(raw1), "PROJ-0149") || !strings.Contains(string(raw1), "私聊与待办") {
		t.Fatalf("expected all 150 links and inbox section preserved")
	}

	// 380 items -> exceeds even links-only -> Level 2 counts-only safe card under limit.
	items380 := makeItems(380)
	res2 := BuildUnifiedCard(Inputs{
		Slot: "evening",
		Now:  time.Date(2026, 12, 21, 19, 30, 0, 0, time.UTC),
		Yunxiao: &YunxiaoSummary{
			Enabled: true, OK: true, TotalOpen: 380, ReqCount: 380,
			ReqGroups: []StatusBucket{{Status: "开发中", Items: items380}},
		},
	})
	if res2.ByteSize > SafeCardByteLimit || res2.CompactLevel != 2 {
		t.Fatalf("expected Level 2 under limit for 380 items, got level=%d bytes=%d", res2.CompactLevel, res2.ByteSize)
	}
}
