// Author: xiaolicheng
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

func hasButtonAction(v *wire.View, actionID string) bool {
	if v == nil {
		return false
	}
	for _, sec := range v.Sections {
		for _, it := range sec.Items {
			if it.Action != nil && it.Action.ID == actionID {
				return true
			}
		}
	}
	return false
}

func hasSectionTitle(v *wire.View, want string) bool {
	if v == nil {
		return false
	}
	for _, sec := range v.Sections {
		if sec.Title == want {
			return true
		}
	}
	return false
}

func newTestUIReq(uiVersion int, action string, state string, values map[string]string) *ext.UIRequest {
	r := &ext.UIRequest{}
	r.UIVersion = uiVersion
	r.Action = action
	r.State = state
	r.Values = values
	return r
}

func TestOfflineOneClickStartAcrossAllFourPages(t *testing.T) {
	tmp := t.TempDir()
	started := 0
	a := &app{
		name:        "飞书协同",
		studioHome:  tmp,
		studioURL:   "http://127.0.0.1:1", // unreachable -> offline state
		studioToken: "tok",
		startBackendFn: func(ctx context.Context) (string, error) {
			started++
			return "本地飞书协同后台已启动并连接就绪（test）", nil
		},
	}
	ctx := context.Background()
	req := newTestUIReq(6, "", "", nil)

	// All four sidebar pages must expose the one-click "start_studio" button when offline
	views := []struct {
		name string
		fn   func(context.Context, *ext.UIRequest) (*wire.View, error)
		act  func(context.Context, *ext.UIRequest) (*wire.ActionResult, error)
	}{
		{"home", a.home, a.homeAction},
		{"vip-radar", a.vipRadarView, a.vipRadarAction},
		{"task-queue", a.taskQueueView, a.taskQueueAction},
		{"account-pool", a.accountPoolView, a.accountPoolAction},
	}
	for _, tc := range views {
		v, err := tc.fn(ctx, req)
		if err != nil {
			t.Fatalf("%s offline render failed: %v", tc.name, err)
		}
		if !hasButtonAction(v, "start_studio") {
			t.Fatalf("%s offline view missing start_studio one-click launch button", tc.name)
		}
		res, err := tc.act(ctx, newTestUIReq(6, "start_studio", "", nil))
		if err != nil {
			t.Fatalf("%s start_studio action failed: %v", tc.name, err)
		}
		if res == nil || !strings.Contains(res.Toast, "已启动") {
			t.Fatalf("%s start_studio unexpected toast: %+v", tc.name, res)
		}
	}
	if started != 4 {
		t.Fatalf("expected startBackendFn called 4 times, got %d", started)
	}
}

func TestThreeStepOnboardingKBAndModelSwitchEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	var mu sync.Mutex
	verifyCalls := 0
	saveCalls := 0
	installCalls := 0
	testCardCalls := 0
	modelMode := "auto"
	kbItems := []kbEntry{}
	verifyShouldFail := false

	const tok = "test-onboarding-token-01"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != tok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.URL.Path == "/api/overview":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/outbox/write-gate":
			_, _ = w.Write([]byte(`{"ok":true,"write_gate":{"open":true}}`))
		case r.URL.Path == "/api/env":
			_, _ = w.Write([]byte(`{"ok":true,"report":{"items":[{"name":"lark-cli","required":true,"ok":true,"version":"v0.2.0"},{"name":"claude","required":false,"ok":true,"version":"ready"}]}}`))
		case r.URL.Path == "/api/lark/profiles":
			_, _ = w.Write([]byte(`{"ok":true,"recommended_user_profile":"me_profile","profiles":[{"name":"me_profile","has_user_login":true,"active":true}]}`))
		case r.URL.Path == "/api/bots/verify":
			verifyCalls++
			if verifyShouldFail {
				_, _ = w.Write([]byte(`{"ok":false,"error":"invalid app_secret"}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"bot_name":"Tiger 指挥官","bot_open_id":"ou_bot_01"}`))
		case r.URL.Path == "/api/bots/save":
			saveCalls++
			var req struct {
				CommandBot struct {
					Enabled bool   `json:"enabled"`
					AppID   string `json:"app_id"`
					Profile string `json:"profile"`
					Domain  string `json:"domain"`
					BotName string `json:"bot_name"`
				} `json:"command_bot"`
				DigestBot struct {
					Enabled bool   `json:"enabled"`
					AppID   string `json:"app_id"`
				} `json:"digest_bot"`
				OwnerOpenID string `json:"owner_open_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.DigestBot.Enabled {
				t.Errorf("single-bot save expected digest_bot.enabled=false")
			}
			// Simulate backend writing sanitized config.json (no secret)
			cfgData, _ := json.Marshal(map[string]any{
				"owner_open_id": req.OwnerOpenID,
				"command_bot":   req.CommandBot,
				"digest_bot":    req.DigestBot,
				"models":        map[string]any{"mode": modelMode},
				"knowledge":     kbItems,
			})
			_ = os.WriteFile(filepath.Join(tmp, "config.json"), cfgData, 0o600)
			_, _ = w.Write([]byte(`{"ok":true,"cli_sync_notes":["已写入 lark-cli profile: command-bot"]}`))
		case r.URL.Path == "/api/service/install":
			installCalls++
			_, _ = w.Write([]byte(`{"ok":true,"unit_path":"/tmp/bridge.plist","studio_unit_path":"/tmp/studio.plist"}`))
		case r.URL.Path == "/api/doctor/test-card":
			testCardCalls++
			_, _ = w.Write([]byte(`{"ok":true,"message_id":"om_test_card_01"}`))
		case r.URL.Path == "/api/kb/parse-link":
			var req struct {
				URL   string   `json:"url"`
				Title string   `json:"title"`
				Roles []string `json:"roles"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !strings.Contains(req.URL, "wiki/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error":"invalid lark url"}`))
				return
			}
			src := kbEntry{ID: "kb_01", Title: nonEmpty(req.Title, "研发规范"), Type: "wiki_space", Token: "WkDemo01", URL: req.URL, Roles: req.Roles, Enabled: true}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "source": src})
		case r.URL.Path == "/api/kb":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": kbItems})
		case r.URL.Path == "/api/kb/save":
			var req struct {
				Items []kbEntry `json:"items"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			kbItems = req.Items
			cfgData, _ := json.Marshal(map[string]any{
				"owner_open_id": "ou_owner_01",
				"command_bot":   map[string]any{"enabled": true, "app_id": "cli_cmd_01", "bot_name": "Tiger 指挥官", "domain": "larksuite.com"},
				"models":        map[string]any{"mode": modelMode},
				"knowledge":     kbItems,
			})
			_ = os.WriteFile(filepath.Join(tmp, "config.json"), cfgData, 0o600)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/kb/toggle-role":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/api/models/mode":
			var req struct {
				Mode      string `json:"mode"`
				Confirmed bool   `json:"confirmed"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !req.Confirmed {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error":"need confirm"}`))
				return
			}
			modelMode = req.Mode
			_, _ = w.Write([]byte(`{"ok":true,"persona_synced":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	a := &app{name: "飞书协同", studioHome: tmp, studioURL: ts.URL, studioToken: tok}
	ctx := context.Background()

	// 1. Fresh user (no config.json) -> onboarding guide automatically expands
	v0, err := a.home(ctx, newTestUIReq(6, "", "", nil))
	if err != nil {
		t.Fatal(err)
	}
	if !hasSectionTitle(v0, "快速上手 · 3 步接入飞书") {
		t.Fatalf("fresh user should see auto-expanded 3-step onboarding section, got sections: %+v", v0.Sections)
	}

	// 2. Adversarial: invalid credentials fail verification and do NOT save
	mu.Lock()
	verifyShouldFail = true
	mu.Unlock()
	secretSentinel := "APP_SECRET_MUST_NOT_LEAK_XYZ"
	failRes, err := a.homeAction(ctx, newTestUIReq(6, "setup_save_bots", "", map[string]string{
		"setup_domain":     "larksuite.com",
		"setup_cmd_app_id": "cli_cmd_01",
		"setup_cmd_secret": secretSentinel,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(failRes.Toast, "校验未通过") {
		t.Fatalf("expected verify failure toast, got %q", failRes.Toast)
	}
	if strings.Contains(failRes.Toast, secretSentinel) || strings.Contains(string(failRes.View.State), secretSentinel) {
		t.Fatal("secret leaked into toast or view state!")
	}
	if saveCalls != 0 {
		t.Fatalf("should not call /api/bots/save when verify fails, got %d", saveCalls)
	}

	// 3. Adversarial: duplicate Command & Digest App ID rejected before API call
	dupRes, err := a.homeAction(ctx, newTestUIReq(6, "setup_save_bots", "", map[string]string{
		"setup_cmd_app_id": "cli_same",
		"setup_dig_app_id": "cli_same",
	}))
	if err != nil || !strings.Contains(dupRes.Toast, "不能共用同一个 App ID") {
		t.Fatalf("expected duplicate AppID rejection, got err=%v res=%+v", err, dupRes)
	}

	// 4. Happy path: single-bot save verifies -> saves -> auto-collapses onboarding on next render
	mu.Lock()
	verifyShouldFail = false
	mu.Unlock()
	okRes, err := a.homeAction(ctx, newTestUIReq(6, "setup_save_bots", "", map[string]string{
		"setup_domain":        "larksuite.com",
		"setup_cmd_app_id":    "cli_cmd_01",
		"setup_cmd_secret":    secretSentinel,
		"setup_owner_open_id": "ou_owner_01",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(okRes.Toast, "单 Bot 模式") {
		t.Fatalf("unexpected save toast: %q", okRes.Toast)
	}
	if strings.Contains(okRes.Toast, secretSentinel) || strings.Contains(string(okRes.View.State), secretSentinel) {
		t.Fatal("secret leaked on success path!")
	}
	if hasSectionTitle(okRes.View, "快速上手 · 3 步接入飞书") {
		t.Fatal("onboarding guide should auto-collapse once command bot is configured")
	}

	// 5. Step 3 actions: install service + send test card
	svcRes, err := a.homeAction(ctx, newTestUIReq(6, "setup_install_service", "", nil))
	if err != nil || !strings.Contains(svcRes.Toast, "已注册开机常驻后台服务") || installCalls != 1 {
		t.Fatalf("setup_install_service failed: err=%v toast=%q calls=%d", err, svcRes.Toast, installCalls)
	}
	cardRes, err := a.homeAction(ctx, newTestUIReq(6, "setup_send_test_card", "", nil))
	if err != nil || !strings.Contains(cardRes.Toast, "验收测试卡") || testCardCalls != 1 {
		t.Fatalf("setup_send_test_card failed: err=%v toast=%q calls=%d", err, cardRes.Toast, testCardCalls)
	}

	// 6. KB add + detail role toggle + delete
	addKB, err := a.homeAction(ctx, newTestUIReq(6, "kb_add_source", "", map[string]string{
		"kb_add_url":   "https://example.larksuite.com/wiki/WkDemo01",
		"kb_add_title": "研发规范",
		"kb_add_roles": "dev",
	}))
	if err != nil || !strings.Contains(addKB.Toast, "已添加知识源") {
		t.Fatalf("kb_add_source failed: err=%v toast=%q", err, addKB.Toast)
	}
	delKB, err := a.homeAction(ctx, newTestUIReq(6, "kb_delete_source", ext.EncodeState(page{Open: "kb_01"}), nil))
	if err != nil || !strings.Contains(delKB.Toast, "已移除知识源") {
		t.Fatalf("kb_delete_source failed: err=%v toast=%q", err, delKB.Toast)
	}

	// 7. Model routing switch sends confirmed=true
	modRes, err := a.homeAction(ctx, newTestUIReq(6, "ops_switch_model_mode", "", map[string]string{"model_mode": "claude"}))
	if err != nil || !strings.Contains(modRes.Toast, "已切换模型路由为 claude") || modelMode != "claude" {
		t.Fatalf("ops_switch_model_mode failed: err=%v toast=%q mode=%q", err, modRes.Toast, modelMode)
	}
	if verifyCalls != 2 || saveCalls != 1 {
		t.Fatalf("unexpected call counts: verify=%d save=%d", verifyCalls, saveCalls)
	}
}
