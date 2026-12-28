package studio

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/secrets"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func newTestServer(t *testing.T) (*Server, http.Handler, string) {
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
	srv, err := NewServer("v1.0.0-test", cfg, vault, st, "/usr/bin/true", "")
	if err != nil {
		t.Fatal(err)
	}
	return srv, srv.Handler(), tmp
}

func doReq(h http.Handler, method, path, host, origin, token string, body any) *httptest.ResponseRecorder {
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "http://"+host+path, rdr)
	req.Host = host
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if token != "" {
		req.Header.Set("X-Studio-Token", token)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestStudioSecurityGuardsAdversarial(t *testing.T) {
	srv, h, _ := newTestServer(t)

	// 1. Missing or invalid session token -> 401
	if r := doReq(h, "GET", "/api/overview", "127.0.0.1:18770", "", "", nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", r.Code)
	}
	if r := doReq(h, "GET", "/api/overview", "127.0.0.1:18770", "", "wrong-token", nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with bad token, got %d", r.Code)
	}
	// 2. DNS rebinding host -> 403
	if r := doReq(h, "GET", "/api/overview", "evil.example.com:18770", "", srv.SessionToken(), nil); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on non-loopback host, got %d", r.Code)
	}
	// 3. Cross-origin POST -> 403
	if r := doReq(h, "POST", "/api/models/mode", "127.0.0.1:18770", "https://attacker.example", srv.SessionToken(), map[string]any{"mode": "codex", "confirmed": true}); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin POST, got %d", r.Code)
	}
	// 4. Valid loopback + token -> 200
	if r := doReq(h, "GET", "/api/overview", "127.0.0.1:18770", "", srv.SessionToken(), nil); r.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid overview, got %d: %s", r.Code, r.Body.String())
	}
	// 5. Standalone web UI is permanently removed -> 404 JSON on loopback, 403 on non-loopback host
	for _, p := range []string{"/", "/index.html", "/assets/app.js"} {
		r := doReq(h, "GET", p, "127.0.0.1:18770", "", "", nil)
		if r.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for removed web path %s, got %d: %s", p, r.Code, r.Body.String())
		}
		if ct := r.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("expected application/json for %s, got %q", p, ct)
		}
		if strings.Contains(strings.ToLower(r.Body.String()), "<html") {
			t.Fatalf("unexpected HTML response on removed web path %s", p)
		}
	}
	if r := doReq(h, "GET", "/", "127.0.0.1:18770", "", srv.SessionToken(), nil); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on / even with valid token, got %d", r.Code)
	}
	if r := doReq(h, "GET", "/", "evil.example.com:18770", "", "", nil); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on non-loopback /, got %d", r.Code)
	}
}

func TestStudioEndToEndWorkflowsAndNoPlaintextLeak(t *testing.T) {
	srv, h, tmp := newTestServer(t)
	tok := srv.SessionToken()

	// Reject duplicate AppID between Command Bot & Digest Bot
	dupResp := doReq(h, "POST", "/api/bots/save", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"command_bot": map[string]any{"enabled": true, "app_id": "app_same", "profile": "cmd", "domain": "larksuite.com"},
		"digest_bot":  map[string]any{"enabled": true, "app_id": "app_same", "profile": "dig", "domain": "larksuite.com"},
	})
	if dupResp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when command and digest bots share AppID, got %d", dupResp.Code)
	}

	// Save distinct bots with secrets and prove secrets never leak to config.json or API response
	secretSentinel := "SUPER_SECRET_BOT_KEY_XYZ9876"
	saveResp := doReq(h, "POST", "/api/bots/save", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"command_bot":        map[string]any{"enabled": true, "app_id": "app_cmd_01", "profile": "cmd", "domain": "larksuite.com"},
		"digest_bot":         map[string]any{"enabled": true, "app_id": "app_dig_02", "profile": "dig", "domain": "larksuite.com"},
		"command_bot_secret": secretSentinel,
	})
	if saveResp.Code != http.StatusOK {
		t.Fatalf("bot save failed: %d %s", saveResp.Code, saveResp.Body.String())
	}
	if strings.Contains(saveResp.Body.String(), secretSentinel) {
		t.Fatal("secret leaked in HTTP response!")
	}
	cfgRaw, _ := os.ReadFile(filepath.Join(tmp, "config.json"))
	if strings.Contains(string(cfgRaw), secretSentinel) {
		t.Fatal("secret leaked in plaintext config.json!")
	}

	// Model switch requires secondary confirmation
	unconf := doReq(h, "POST", "/api/models/mode", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{"mode": "codex", "confirmed": false})
	if unconf.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without confirmation, got %d", unconf.Code)
	}
	conf := doReq(h, "POST", "/api/models/mode", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{"mode": "codex", "confirmed": true})
	if conf.Code != http.StatusOK {
		t.Fatalf("confirmed mode switch failed: %d %s", conf.Code, conf.Body.String())
	}
	claudeMode := doReq(h, "POST", "/api/models/mode", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{"mode": "claude", "confirmed": true})
	if claudeMode.Code != http.StatusOK || !strings.Contains(claudeMode.Body.String(), `"provider":"claude"`) {
		t.Fatalf("confirmed claude mode switch failed: %d %s", claudeMode.Code, claudeMode.Body.String())
	}

	// Low quota simulation triggers automatic free fallback for second_review
	sim := doReq(h, "POST", "/api/quota/simulate", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{"remaining_pct": 10})
	if sim.Code != http.StatusOK || !strings.Contains(sim.Body.String(), `"second_fallback":true`) {
		t.Fatalf("expected free fallback at 10%% quota: %d %s", sim.Code, sim.Body.String())
	}

	// KB link parse + role toggle
	kbParse := doReq(h, "POST", "/api/kb/parse-link", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"url": "https://example.larksuite.com/wiki/WkTokenDemo123",
	})
	if kbParse.Code != http.StatusOK || !strings.Contains(kbParse.Body.String(), `"wiki_space"`) {
		t.Fatalf("kb parse failed: %d %s", kbParse.Code, kbParse.Body.String())
	}

	// Triage run verifies resolved item filtering (3 -> 2)
	tr := doReq(h, "POST", "/api/triage/run", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{"push_to_chat": false})
	if tr.Code != http.StatusOK || !strings.Contains(tr.Body.String(), `"resolved_count":1`) {
		t.Fatalf("triage run unexpected output: %d %s", tr.Code, tr.Body.String())
	}

	// Built-in schedules endpoint exposes all 5 scheduled tasks
	sc := doReq(h, "GET", "/api/schedules", "127.0.0.1:18770", "", tok, nil)
	if sc.Code != http.StatusOK || !strings.Contains(sc.Body.String(), `"morning_triage"`) || !strings.Contains(sc.Body.String(), `"pg_backup"`) {
		t.Fatalf("schedules endpoint failed: %d %s", sc.Code, sc.Body.String())
	}

	// P0 incident alert webhook endpoint records read-only alert
	al := doReq(h, "POST", "/api/alerts/incident", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{
		"severity": "P0", "title": "Gateway timeout", "scope": "/health", "push_to_lark": false,
	})
	if al.Code != http.StatusOK || !strings.Contains(al.Body.String(), `"ok":true`) {
		t.Fatalf("incident alert endpoint failed: %d %s", al.Code, al.Body.String())
	}

	// Reset quota back to live sampling mode
	rst := doReq(h, "POST", "/api/quota/simulate", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, map[string]any{"reset_live": true})
	if rst.Code != http.StatusOK || !strings.Contains(rst.Body.String(), `"simulated":false`) {
		t.Fatalf("quota reset_live failed: %d %s", rst.Code, rst.Body.String())
	}

	// Disk GC dry-run endpoint works with auth
	gc := doReq(h, "GET", "/api/disk-gc", "127.0.0.1:18770", "http://127.0.0.1:18770", tok, nil)
	if gc.Code != http.StatusOK || !strings.Contains(gc.Body.String(), `"applied":false`) {
		t.Fatalf("disk-gc endpoint failed: %d %s", gc.Code, gc.Body.String())
	}
}

func TestClaudeProjectKeyEscapesDots(t *testing.T) {
	got := claudeProjectKey("/home/demo/.persona/assistant")
	want := "-home-demo--persona-assistant"
	if got != want {
		t.Fatalf("claudeProjectKey mismatch: got %q want %q", got, want)
	}
}

func TestStudioTriageRunPushesViaCommandBot(t *testing.T) {
	srv, h, tmp := newTestServer(t)
	argsLog := filepath.Join(tmp, "lark-args.log")
	fakeLark := filepath.Join(tmp, "fake-lark-cli")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"" + argsLog + "\"\necho '{\"ok\":true,\"data\":{\"message_id\":\"om_studio_triage_1\"}}'\n"
	if err := os.WriteFile(fakeLark, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	srv.cfg.LarkBin = fakeLark
	srv.cfg.OwnerChatID = "oc_owner_cmd"
	srv.cfg.CommandBot.Enabled = true
	srv.cfg.CommandBot.Profile = "persona-cmd"
	srv.cfg.DigestBot.Enabled = true
	srv.cfg.DigestBot.Profile = "persona-dig"
	srv.mu.Unlock()

	rec := doReq(h, "POST", "/api/triage/run", "127.0.0.1:18770", "http://127.0.0.1:18770", srv.SessionToken(), map[string]any{
		"push_to_chat": true,
		"use_persona":  false,
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"card_message_id":"om_studio_triage_1"`) {
		t.Fatalf("studio triage push failed: %d %s", rec.Code, rec.Body.String())
	}
	logged, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "--profile persona-cmd") || strings.Contains(string(logged), "--profile persona-dig") {
		t.Fatalf("expected studio triage push strictly via command_bot (persona-cmd), got args: %s", string(logged))
	}
}
