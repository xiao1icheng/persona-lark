package studio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func newTestStudioServer(t *testing.T) (*Server, *store.Store, string) {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.Default(tmp)
	vault, err := secrets.New(filepath.Join(tmp, "secrets"), false)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer("v1.6.0-test", cfg, vault, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return srv, st, tmp
}

func TestLogsEndpointRedactsSecretsAndBlocksTraversal(t *testing.T) {
	srv, _, tmp := newTestStudioServer(t)
	logContent := "2026-12-21 line1 normal\n2026-12-21 secret=ghp_123456789012345678901234567890123456 ok\n"
	if err := os.WriteFile(filepath.Join(tmp, "inbox.log"), []byte(logContent), 0o600); err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// Valid request redacts token
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18770/api/logs?source=inbox&lines=50", nil)
	req.Host = "127.0.0.1:18770"
	req.Header.Set("X-Studio-Token", srv.SessionToken())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ghp_123456") {
		t.Fatalf("secret leaked in /api/logs: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "line1 normal") {
		t.Fatalf("expected log line missing: %s", rec.Body.String())
	}

	// Adversarial path traversal source must be rejected with 400
	badReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18770/api/logs?source=../../etc/passwd", nil)
	badReq.Host = "127.0.0.1:18770"
	badReq.Header.Set("X-Studio-Token", srv.SessionToken())
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid log source, got %d", badRec.Code)
	}
}

func TestOutboxActionRetryAndDiscardAPI(t *testing.T) {
	srv, st, _ := newTestStudioServer(t)
	_, _, _ = st.EnqueueOutbox(store.OutboxItem{
		ID: "ob_api_1", IdempotencyKey: "k_api_1", Lane: "command", Op: "send_text", TargetID: "oc_1", Text: "hi", MaxAttempts: 1,
	})
	_ = st.MarkOutboxFailed("ob_api_1", "timeout", time.Hour)

	h := srv.Handler()
	post := func(body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18770/api/outbox/action", bytes.NewReader(b))
		req.Host = "127.0.0.1:18770"
		req.Header.Set("X-Studio-Token", srv.SessionToken())
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	r1 := post(map[string]string{"id": "ob_api_1", "action": "retry"})
	if r1.Code != http.StatusOK || st.PendingOutboxCount() != 1 {
		t.Fatalf("retry failed: code=%d pending=%d body=%s", r1.Code, st.PendingOutboxCount(), r1.Body.String())
	}
	r2 := post(map[string]string{"id": "ob_api_1", "action": "discard"})
	if r2.Code != http.StatusOK || len(st.ListOutbox(10)) != 0 {
		t.Fatalf("discard failed: code=%d body=%s", r2.Code, r2.Body.String())
	}
}

func TestSSEEventsAuthAndReadyFrame(t *testing.T) {
	srv, _, _ := newTestStudioServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Unauthenticated must get 401
	respUnauth, err := http.Get(ts.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", respUnauth.StatusCode)
	}

	// Authenticated SSE receives event: ready immediately
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	req.Header.Set("X-Studio-Token", srv.SessionToken())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE headers: code=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	sc := bufio.NewScanner(resp.Body)
	gotReady := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ready") {
			gotReady = true
			break
		}
	}
	if !gotReady {
		t.Fatal("expected initial SSE event: ready frame")
	}
}
