// Author: xiaolicheng
package studio

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/secrets"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

func newOAuthTestServer(t *testing.T, fakeHome string) *Server {
	t.Helper()
	studioHome := filepath.Join(fakeHome, ".persona-lark-studio")
	cfg := config.Default(studioHome)
	if _, err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	vault, err := secrets.New(filepath.Join(studioHome, "secrets"), false)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(studioHome, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer("test", cfg, vault, st, "", "")
	if err != nil {
		t.Fatal(err)
	}
	srv.oauthMgr.userHome = fakeHome
	return srv
}

func doStudioJSON(t *testing.T, h http.Handler, token, method, path string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "http://127.0.0.1"+path, &buf)
	req.Host = "127.0.0.1:18770"
	req.Header.Set("X-Studio-Token", token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestOAuthAliasSanitizationAndAutoNumbering(t *testing.T) {
	fakeHome := t.TempDir()
	_ = os.MkdirAll(filepath.Join(fakeHome, ".persona", "agy-profiles", "backup1"), 0o700)
	_ = os.MkdirAll(filepath.Join(fakeHome, ".codex-backup1"), 0o700)

	mgr := newOAuthLoginManager()
	mgr.userHome = fakeHome

	a, lbl := mgr.nextAvailableAlias("gemini", fakeHome)
	if a != "backup2" || !strings.Contains(lbl, "2") {
		t.Fatalf("expected backup2, got %q / %q", a, lbl)
	}
	a2, _ := mgr.nextAvailableAlias("codex", fakeHome)
	if a2 != "backup2" {
		t.Fatalf("expected codex backup2, got %q", a2)
	}
	a3, _ := mgr.nextAvailableAlias("claude", fakeHome)
	if a3 != "backup1" {
		t.Fatalf("expected claude backup1, got %q", a3)
	}

	for _, bad := range []string{"default", "native", "primary", "all", "///", ".."} {
		if got, err := sanitizeOAuthAlias(bad); err == nil {
			t.Fatalf("expected error for invalid alias %q, got %q", bad, got)
		}
	}
	if got, err := sanitizeOAuthAlias("Work.02"); err != nil || got != "work-02" {
		t.Fatalf("expected work-02, got %q err=%v", got, err)
	}
}

func TestAccountPoolOAuthLifecycleAndAdversarialCases(t *testing.T) {
	fakeHome := t.TempDir()
	srv := newOAuthTestServer(t, fakeHome)
	defer srv.oauthMgr.Close()
	h := srv.Handler()

	// 1. Reject GLM for OAuth flow cleanly
	rec, out := doStudioJSON(t, h, srv.SessionToken(), http.MethodPost, "/api/account-pool/oauth", map[string]any{
		"action":   "start",
		"provider": "glm",
	})
	if rec.Code != http.StatusBadRequest || out["ok"] != false {
		t.Fatalf("expected 400 for glm oauth, got code=%d body=%v", rec.Code, out)
	}

	// 2. Happy path: immediate auth_url captured inside sync grace window, then completes -> done
	srv.oauthMgr.syncGrace = 2 * time.Second
	srv.oauthMgr.cmdFactory = func(ctx context.Context, req oauthStartRequest, alias, label, userHome string) (*oauthCommandSpec, error) {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `echo "Open https://accounts.google.com/o/oauth2/auth?state=ok123 and code ABCD-EFGH"; sleep 0.2; echo "Signed in"`)
		return &oauthCommandSpec{
			cmd:         cmd,
			displayHome: "~/.persona/agy-profiles/" + alias + "/home",
			launcher:    "agy@" + alias,
			commandHint: "personad node agy-profile login " + alias,
		}, nil
	}
	rec, out = doStudioJSON(t, h, srv.SessionToken(), http.MethodPost, "/api/account-pool/oauth", map[string]any{
		"action":   "start",
		"provider": "gemini",
		"label":    "Gemini 备号 2",
	})
	if rec.Code != http.StatusOK || out["ok"] != true {
		t.Fatalf("oauth start failed: code=%d body=%v", rec.Code, out)
	}
	job, _ := out["job"].(map[string]any)
	if job["auth_url"] != "https://accounts.google.com/o/oauth2/auth?state=ok123" {
		t.Fatalf("expected captured auth_url immediately, got %+v", job)
	}
	// Wait for completion
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, st := doStudioJSON(t, h, srv.SessionToken(), http.MethodGet, "/api/account-pool/oauth", nil)
		latest, _ := st["latest"].(map[string]any)
		if latest != nil && latest["status"] == "done" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, st := doStudioJSON(t, h, srv.SessionToken(), http.MethodGet, "/api/account-pool/oauth", nil)
	latest, _ := st["latest"].(map[string]any)
	if latest == nil || latest["status"] != "done" || latest["launcher"] != "agy@backup1" {
		t.Fatalf("expected done job with launcher agy@backup1, got %+v", latest)
	}

	// 3. Adversarial: hanging process cancelled via action=cancel must terminate cleanly
	srv.oauthMgr.syncGrace = 50 * time.Millisecond
	srv.oauthMgr.cmdFactory = func(ctx context.Context, req oauthStartRequest, alias, label, userHome string) (*oauthCommandSpec, error) {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `echo "Waiting..."; sleep 30`)
		return &oauthCommandSpec{cmd: cmd, displayHome: "~/.codex-" + alias}, nil
	}
	rec, out = doStudioJSON(t, h, srv.SessionToken(), http.MethodPost, "/api/account-pool/oauth", map[string]any{
		"action":   "start",
		"provider": "codex",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("codex oauth start failed: %v", out)
	}
	rec, out = doStudioJSON(t, h, srv.SessionToken(), http.MethodPost, "/api/account-pool/oauth", map[string]any{
		"action":   "cancel",
		"provider": "codex",
	})
	if rec.Code != http.StatusOK || out["ok"] != true {
		t.Fatalf("codex cancel failed: %v", out)
	}
	_, st = doStudioJSON(t, h, srv.SessionToken(), http.MethodGet, "/api/account-pool/oauth", nil)
	latest, _ = st["latest"].(map[string]any)
	if latest == nil || latest["status"] != "cancelled" {
		t.Fatalf("expected cancelled status, got %+v", latest)
	}

	// 4. Adversarial: timeout kills hanging CLI and reports timeout error
	srv.oauthMgr.timeout = 200 * time.Millisecond
	srv.oauthMgr.syncGrace = 30 * time.Millisecond
	rec, _ = doStudioJSON(t, h, srv.SessionToken(), http.MethodPost, "/api/account-pool/oauth", map[string]any{
		"action":   "start",
		"provider": "claude",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("claude start failed: %d", rec.Code)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, st = doStudioJSON(t, h, srv.SessionToken(), http.MethodGet, "/api/account-pool/oauth", nil)
		latest, _ = st["latest"].(map[string]any)
		if latest != nil && latest["status"] == "error" {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if latest == nil || latest["status"] != "error" || !strings.Contains(latest["message"].(string), "超时") {
		t.Fatalf("expected timeout error status, got %+v", latest)
	}

	// 5. Adversarial: immediate CLI error with secret token must redact secret from message
	srv.oauthMgr.timeout = 5 * time.Second
	srv.oauthMgr.syncGrace = 1 * time.Second
	srv.oauthMgr.cmdFactory = func(ctx context.Context, req oauthStartRequest, alias, label, userHome string) (*oauthCommandSpec, error) {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `echo "fatal auth error sk-secret-abcdef12345678901234567890" >&2; exit 1`)
		return &oauthCommandSpec{cmd: cmd}, nil
	}
	rec, out = doStudioJSON(t, h, srv.SessionToken(), http.MethodPost, "/api/account-pool/oauth", map[string]any{
		"action":   "start",
		"provider": "codex",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected code: %d %v", rec.Code, out)
	}
	job, _ = out["job"].(map[string]any)
	msg, _ := job["message"].(string)
	if job["status"] != "error" || strings.Contains(msg, "sk-secret-abcdef") {
		t.Fatalf("expected redacted error message, got %+v", job)
	}
}
