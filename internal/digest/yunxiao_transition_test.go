// Author: xiaolicheng
package digest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractWorkitemSerialsFiltersTechnicalNoise(t *testing.T) {
	got := ExtractWorkitemSerials(
		"处理 PROJ-101 结算改动（UTF-8 / SHA-256 / HTTP-200 / P0-1 / EVT-05）",
		"关联 APP-22 和 PROJ-101 以及 OPS-300 和 EXTRA-400",
	)
	want := []string{"PROJ-101", "APP-22", "OPS-300"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ExtractWorkitemSerials mismatch: got %v, want %v", got, want)
	}
}

func TestMarkReqInProgressHappyPathAndAdversarialGuards(t *testing.T) {
	var putBody map[string]string
	putCalls := 0
	wfCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-yunxiao-token") != "tok-demo" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/PROJ-101":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "wi_101",
				"serialNumber":  "PROJ-101",
				"categoryId":    "Req",
				"logicalStatus": "NORMAL",
				"status":        map[string]any{"displayName": "待处理", "name": "待处理"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/wi_101/workflow":
			wfCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statuses": []map[string]any{
					{"id": "st_todo", "displayName": "待处理"},
					{"id": "st_prog", "displayName": "处理中"},
					{"id": "st_dev", "displayName": "开发中"},
				},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/wi_101":
			putCalls++
			_ = json.NewDecoder(r.Body).Decode(&putBody)
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/PROJ-102":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "wi_102",
				"serialNumber":  "PROJ-102",
				"categoryId":    "Req",
				"logicalStatus": "NORMAL",
				"status":        map[string]any{"displayName": "待开发"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/wi_102/workflow":
			wfCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statuses": []map[string]any{
					{"id": "st_todo", "displayName": "待开发"},
					{"id": "st_dev", "displayName": "开发中"},
				},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/wi_102":
			putCalls++
			_ = json.NewDecoder(r.Body).Decode(&putBody)
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/PROJ-103":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "wi_103",
				"serialNumber":  "PROJ-103",
				"categoryId":    "Req",
				"logicalStatus": "NORMAL",
				"status":        map[string]any{"displayName": "待处理"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/wi_103/workflow":
			wfCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"statuses": []map[string]any{
					{"id": "st_test", "displayName": "测试中", "statusStageId": 2},
					{"id": "st_custom_mid", "displayName": "方案实施中", "statusStageId": 2},
				},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/wi_103":
			putCalls++
			_ = json.NewDecoder(r.Body).Decode(&putBody)
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/BUG-9":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "wi_bug",
				"serialNumber":  "BUG-9",
				"categoryId":    "Bug",
				"logicalStatus": "NORMAL",
				"status":        map[string]any{"displayName": "待处理"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/PROJ-DONE":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "wi_done",
				"serialNumber":  "PROJ-DONE",
				"categoryId":    "Req",
				"logicalStatus": "NORMAL",
				"status":        map[string]any{"displayName": "测试中"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/PROJ-ARCH":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            "wi_arch",
				"serialNumber":  "PROJ-ARCH",
				"categoryId":    "Req",
				"logicalStatus": "ARCHIVED",
				"status":        map[string]any{"displayName": "待处理"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/oapi/v1/projex/organizations/org1/workitems/PROJ-REDIR":
			http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := YunxiaoConfig{APIBase: srv.URL, OrgID: "org1", Token: "tok-demo", HTTPClient: srv.Client()}

	// 1. Happy path: Req 待处理 -> 处理中
	tr, err := MarkReqInProgress(context.Background(), cfg, "PROJ-101")
	if err != nil || !tr.Updated || tr.FromStatus != "待处理" || tr.ToStatus != "处理中" || putBody["status"] != "st_prog" {
		t.Fatalf("expected PROJ-101 moved to 处理中, got tr=%+v put=%v err=%v", tr, putBody, err)
	}

	// 2. Fallback to 开发中 when workflow has no 处理中
	tr2, err := MarkReqInProgress(context.Background(), cfg, "PROJ-102")
	if err != nil || !tr2.Updated || tr2.ToStatus != "开发中" || putBody["status"] != "st_dev" {
		t.Fatalf("expected PROJ-102 fallback to 开发中, got tr=%+v put=%v err=%v", tr2, putBody, err)
	}

	// 2b. Fallback to stage-2 custom mid-status (never picking 测试中)
	tr3, err := MarkReqInProgress(context.Background(), cfg, "PROJ-103")
	if err != nil || !tr3.Updated || tr3.ToStatus != "方案实施中" || putBody["status"] != "st_custom_mid" {
		t.Fatalf("expected PROJ-103 stage-2 fallback to 方案实施中, got tr=%+v put=%v err=%v", tr3, putBody, err)
	}

	// 3. Adversarial: Bug, already-testing Req, and archived Req MUST NOT call workflow or PUT
	prevPut, prevWF := putCalls, wfCalls
	for _, tc := range []struct {
		sn     string
		reason string
	}{
		{"BUG-9", "not_req"},
		{"PROJ-DONE", "already_started_or_later"},
		{"PROJ-ARCH", "not_normal_status"},
	} {
		got, err := MarkReqInProgress(context.Background(), cfg, tc.sn)
		if err != nil || !got.Skipped || got.Updated || got.Reason != tc.reason {
			t.Fatalf("case %s expected skipped=%s, got %+v err=%v", tc.sn, tc.reason, got, err)
		}
	}
	if putCalls != prevPut || wfCalls != prevWF {
		t.Fatalf("adversarial cases must make 0 workflow/PUT calls (wf=%d->%d put=%d->%d)", prevWF, wfCalls, prevPut, putCalls)
	}

	// 4. Adversarial: redirect must NOT be followed (token exfiltration guard)
	if _, err := MarkReqInProgress(context.Background(), cfg, "PROJ-REDIR"); err == nil {
		t.Fatal("redirect response must return error without following")
	}
}
