// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

func TestAccountPoolPersonaPageFlows(t *testing.T) {
	var mu sync.Mutex
	var lastPoolPost map[string]any
	var lastOAuthPost map[string]any
	var latestJob *studioOAuthJob
	backupEnabled := true

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != "tok-test-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/api/account-pool":
			if r.Method == http.MethodPost {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				lastPoolPost = body
				if body["action"] == "set_enabled" {
					if v, ok := body["enabled"].(bool); ok {
						backupEnabled = v
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "操作成功"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"pools": map[string]any{
					"total": 4, "healthy": 3, "cooling": 1, "disabled": 0,
					"providers": map[string]any{
						"gemini": map[string]any{
							"provider": "gemini", "display_name": "Gemini (AGY)", "strategy": "priority",
							"total": 2, "healthy": 2,
							"accounts": []map[string]any{
								{"provider": "gemini", "id": "gemini-primary", "label": "Gemini 主号", "launcher": "agy", "display_source": "~/.gemini", "enabled": true, "auto_discovered": true, "healthy": true, "successes": 5},
								{"provider": "gemini", "id": "gemini-backup1", "label": "Gemini 备号 1", "launcher": "agy@backup1", "display_source": "~/.persona/agy-profiles/backup1/home", "enabled": backupEnabled, "auto_discovered": true, "healthy": backupEnabled, "successes": 2},
							},
						},
						"codex": map[string]any{
							"provider": "codex", "display_name": "Codex", "strategy": "priority",
							"total": 1, "healthy": 0, "cooling": 1,
							"accounts": []map[string]any{
								{"provider": "codex", "id": "codex-primary", "label": "Codex 主号", "display_source": "~/.codex", "enabled": true, "auto_discovered": true, "healthy": false, "cooldown_remain_s": 600, "last_error_kind": "quota", "failures": 1},
							},
						},
						"claude": map[string]any{"provider": "claude", "display_name": "Claude", "strategy": "priority", "total": 0, "healthy": 0},
						"glm": map[string]any{
							"provider": "glm", "display_name": "智谱 GLM", "strategy": "priority",
							"total": 1, "healthy": 1,
							"accounts": []map[string]any{
								{"provider": "glm", "id": "glm-key2", "label": "GLM 备号2", "display_source": "vault:pool_glm_key2", "enabled": true, "auto_discovered": false, "healthy": true},
							},
						},
					},
				},
			})

		case "/api/account-pool/oauth":
			if r.Method == http.MethodPost {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				lastOAuthPost = body
				if body["action"] == "cancel" {
					latestJob = &studioOAuthJob{Status: "cancelled", Message: "已取消登录"}
				} else {
					latestJob = &studioOAuthJob{
						ID:       "oauth-1",
						Provider: "gemini",
						Alias:    "backup2",
						Label:    "Gemini 备号 2",
						Status:   "running",
						Message:  "已拉起浏览器登录",
						AuthURL:  "https://accounts.google.com/o/oauth2/auth?demo=1",
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "job": latestJob, "message": latestJob.Message})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "latest": latestJob})
		}
	}))
	defer srv.Close()

	a := &app{name: "Lark Studio 中枢", studioURL: srv.URL, studioToken: "tok-test-123"}
	ctx := context.Background()

	// 1. Render main view & verify viewcheck compliance
	req := &ext.UIRequest{}
	req.UIVersion = 3
	v, err := a.accountPoolView(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.CheckView(v); err != nil {
		t.Fatalf("main view failed wire.CheckView: %v", err)
	}
	if len(v.Sections) != 3 {
		t.Fatalf("expected 3 sections, got %d", len(v.Sections))
	}

	// 2. Quick-add GLM API key: sends api_key to Studio, never echoes key in view/toast
	req.Action = "quick_add"
	req.Values = map[string]string{
		"add_mode":    "glm_key",
		"add_label":   "智谱备号 3",
		"add_api_key": "super-secret-glm-key-99999",
	}
	res, err := a.accountPoolAction(ctx, req)
	if err != nil || res == nil || res.View == nil {
		t.Fatalf("glm quick_add failed: res=%+v err=%v", res, err)
	}
	if err := wire.CheckView(res.View); err != nil {
		t.Fatalf("post-glm view failed CheckView: %v", err)
	}
	rawView, _ := json.Marshal(res)
	if strings.Contains(string(rawView), "super-secret-glm-key-99999") {
		t.Fatalf("secret key leaked into ActionResult/View!")
	}
	mu.Lock()
	if lastPoolPost["provider"] != "glm" || lastPoolPost["api_key"] != "super-secret-glm-key-99999" {
		t.Fatalf("unexpected Studio POST for glm: %+v", lastPoolPost)
	}
	mu.Unlock()

	// 3. Quick-add Gemini OAuth: returns OpenURL & renders running status + https Link + Cancel button
	req.Action = "quick_add"
	req.Values = map[string]string{"add_mode": "gemini_oauth", "add_label": "Gemini 备号 2"}
	res, err = a.accountPoolAction(ctx, req)
	if err != nil || res == nil || res.OpenURL != "https://accounts.google.com/o/oauth2/auth?demo=1" {
		t.Fatalf("expected OpenURL for gemini oauth, got res=%+v err=%v", res, err)
	}
	if err := wire.CheckView(res.View); err != nil {
		t.Fatalf("oauth running view failed CheckView: %v", err)
	}

	// 4. Cancel active OAuth job
	req.Action = "oauth_cancel"
	req.Values = nil
	res, err = a.accountPoolAction(ctx, req)
	if err != nil || res == nil {
		t.Fatalf("oauth_cancel failed: %v", err)
	}
	mu.Lock()
	if lastOAuthPost["action"] != "cancel" {
		t.Fatalf("expected cancel POST, got %+v", lastOAuthPost)
	}
	mu.Unlock()

	// 5. Open Persona agy@backup1 detail sub-page and toggle enabled
	req.State = ext.EncodeState(accountPoolState{Tab: "gemini", OpenKey: "gemini:gemini-backup1"})
	dv, err := a.accountPoolView(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.CheckView(dv); err != nil {
		t.Fatalf("detail view failed CheckView: %v", err)
	}
	req.Action = "toggle_one"
	res, err = a.accountPoolAction(ctx, req)
	if err != nil || res == nil {
		t.Fatalf("toggle_one failed: %v", err)
	}
	mu.Lock()
	if lastPoolPost["action"] != "set_enabled" || lastPoolPost["enabled"] != false {
		t.Fatalf("expected set_enabled=false for backup1, got %+v", lastPoolPost)
	}
	mu.Unlock()

	// 6. Offline Studio graceful degradation must still pass wire.CheckView
	offline := &app{name: "Lark Studio 中枢", studioHome: t.TempDir()}
	ov, err := offline.accountPoolView(ctx, &ext.UIRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.CheckView(ov); err != nil {
		t.Fatalf("offline view failed CheckView: %v", err)
	}
}
