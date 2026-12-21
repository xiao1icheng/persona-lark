// Author: xiaolicheng
package studio

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func TestV19WriteGateAndJournalEndpoints(t *testing.T) {
	home := t.TempDir()
	cfg := config.Default(home)
	vault, err := secrets.New(filepath.Join(home, "vault"), false)
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	st, err := store.Open(filepath.Join(home, "state.json"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _, _ = st.AcquireOrRenewLease("studio-test-bridge", 999, 60*time.Second, time.Now().UTC())
	_, _, _ = st.EnqueueOutbox(store.OutboxItem{
		ID:             "ob-api-1",
		IdempotencyKey: "k-api-1",
		Lane:           "digest",
		Op:             "send_text",
		TargetID:       "oc_test_api",
		Text:           "hello wal api",
	})

	srv, err := NewServer("v1.9.0", cfg, vault, st, "", "")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()
	tok := srv.SessionToken()

	doReq := func(method, target string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://127.0.0.1:18770"+target, rdr)
		req.Host = "127.0.0.1:18770"
		req.Header.Set("X-Studio-Token", tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}

	// 1. Overview exposes write_gate, leader_lease, and outbox_metrics.
	rr := doReq(http.MethodGet, "/api/overview", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("overview status=%d body=%s", rr.Code, rr.Body.String())
	}
	var ov map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &ov); err != nil {
		t.Fatalf("unmarshal overview: %v", err)
	}
	if ov["write_gate"] == nil || ov["leader_lease"] == nil || ov["outbox_metrics"] == nil {
		t.Fatalf("overview missing v1.9 reliability fields: %v", ov)
	}

	// 2. Toggle emergency write-gate closed.
	rr2 := doReq(http.MethodPost, "/api/outbox/write-gate", map[string]any{
		"open":   false,
		"reason": "e2e_freeze",
	})
	if rr2.Code != http.StatusOK {
		t.Fatalf("write-gate close status=%d body=%s", rr2.Code, rr2.Body.String())
	}
	if st.WriteGateStatus().Open {
		t.Fatal("expected write gate closed in store")
	}

	// 3. Re-open write-gate.
	rr3 := doReq(http.MethodPost, "/api/outbox/write-gate", map[string]any{
		"open":   true,
		"reason": "e2e_resume",
	})
	if rr3.Code != http.StatusOK || !st.WriteGateStatus().Open {
		t.Fatalf("write-gate reopen failed: code=%d open=%v", rr3.Code, st.WriteGateStatus().Open)
	}

	// 4. Query WAL with SHA-256 chain verification.
	rr4 := doReq(http.MethodGet, "/api/outbox/journal?verify=1&limit=20", nil)
	if rr4.Code != http.StatusOK {
		t.Fatalf("journal status=%d body=%s", rr4.Code, rr4.Body.String())
	}
	var jResp struct {
		OK      bool                      `json:"ok"`
		Count   int                       `json:"count"`
		Records []store.JournalRecord     `json:"records"`
		Verify  store.JournalVerifyReport `json:"verify"`
	}
	if err := json.Unmarshal(rr4.Body.Bytes(), &jResp); err != nil {
		t.Fatalf("unmarshal journal: %v", err)
	}
	if !jResp.OK || !jResp.Verify.Intact || jResp.Count < 4 {
		t.Fatalf("expected intact WAL with >=4 records (lease+enqueue+2 gate changes), got %+v", jResp)
	}
}
