package studio

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/inbox"
)

func TestInboxPrefsAndChatsHTTPFlow(t *testing.T) {
	srv, h, home := newTestServer(t)
	t.Setenv("PATH", home+":/usr/bin:/bin")
	script := `#!/bin/sh
case "$*" in
 *"auth status"*) echo '{"identities":{"user":{"status":"ready","openId":"ou_owner"}}}' ;;
 *"+chat-list"*) echo '{"ok":true,"identity":"user","data":{"chats":[{"chat_id":"oc_g1","name":"核心项目群"},{"chat_id":"oc_g2","name":"日常闲聊群"}]}}' ;;
 *) echo '{"ok":true,"identity":"user","data":{"messages":[]}}' ;;
esac`
	if err := os.WriteFile(filepath.Join(home, "lark-cli"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	mon, err := inbox.Open(t.Context(), home, "test")
	if err != nil {
		t.Fatal(err)
	}
	srv.Inbox = mon
	tok := srv.SessionToken()

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, "http://127.0.0.1:18770"+path, rdr)
		req.Host = "127.0.0.1:18770"
		req.Header.Set("X-Studio-Token", tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Toggle all new preferences via HTTP API
	for _, payload := range []map[string]any{
		{"action": "group_at_me", "enabled": true},
		{"action": "group_skip_at_all", "enabled": true},
		{"action": "group_focus_mode", "enabled": true},
		{"action": "group_ack_mode", "mode": "reply"},
		{"action": "focus_chat", "chat_id": "oc_g1", "name": "核心项目群"},
		{"action": "auto_reply", "enabled": true},
		{"action": "auto_reply_notice", "enabled": true},
		{"action": "always_review_sender", "sender_id": "ou_boss1", "name": "Boss One"},
	} {
		rec := doReq(http.MethodPost, "/api/inbox/prefs", payload)
		if rec.Code != 200 {
			t.Fatalf("prefs %v returned %d: %s", payload, rec.Code, rec.Body.String())
		}
	}

	// Verify /api/inbox snapshot reflects every saved preference
	snapRec := doReq(http.MethodGet, "/api/inbox", nil)
	if snapRec.Code != 200 {
		t.Fatalf("/api/inbox returned %d", snapRec.Code)
	}
	var snap map[string]any
	if err := json.Unmarshal(snapRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap["group_at_me"] != true || snap["group_focus_mode"] != true || snap["group_ack_mode"] != "reply" || snap["auto_reply"] != true || snap["auto_reply_notice"] != true {
		t.Fatalf("unexpected inbox snapshot: %+v", snap)
	}
	// Adversarial: invalid group_ack_mode returns 400
	badRec := doReq(http.MethodPost, "/api/inbox/prefs", map[string]any{"action": "group_ack_mode", "mode": "yolo"})
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid group_ack_mode, got %d: %s", badRec.Code, badRec.Body.String())
	}
	ar, _ := snap["always_review_senders"].(map[string]any)
	if ar["ou_boss1"] != "Boss One" {
		t.Fatalf("expected always_review_senders persisted, got %+v", ar)
	}

	// Verify /api/inbox/chats returns Lark groups
	chatsRec := doReq(http.MethodGet, "/api/inbox/chats", nil)
	if chatsRec.Code != 200 {
		t.Fatalf("/api/inbox/chats returned %d: %s", chatsRec.Code, chatsRec.Body.String())
	}
	var chatsBody struct {
		OK    bool `json:"ok"`
		Chats []struct {
			ChatID string `json:"chat_id"`
			Name   string `json:"name"`
		} `json:"chats"`
	}
	if err := json.Unmarshal(chatsRec.Body.Bytes(), &chatsBody); err != nil || !chatsBody.OK || len(chatsBody.Chats) != 2 {
		t.Fatalf("unexpected /api/inbox/chats body: %s", chatsRec.Body.String())
	}

	// Verify Bridge LocalRuntimeClient IPC reads & toggles group_at_me and auto_reply cleanly
	ts := httptest.NewServer(h)
	defer ts.Close()
	if err := WriteRuntimeInfo(home, ts.URL, tok); err != nil {
		t.Fatal(err)
	}
	cli := NewLocalRuntimeClient(home)
	v, ok := cli.InboxStatus(t.Context())
	if !ok || !v.GroupAtMe || !v.AutoReply || !v.GroupFocusMode || v.GroupAckMode != "reply" || v.FocusChatsCount != 1 || v.AlwaysReviewCount != 1 {
		t.Fatalf("LocalRuntimeClient InboxStatus mismatch: ok=%v view=%+v", ok, v)
	}
	if err := cli.SetInboxGroupAckMode(t.Context(), "react"); err != nil {
		t.Fatal(err)
	}
	if vAck, ok := cli.InboxStatus(t.Context()); !ok || vAck.GroupAckMode != "react" {
		t.Fatalf("expected GroupAckMode=react via IPC, got ok=%v view=%+v", ok, vAck)
	}
	if err := cli.SetInboxAuto(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if err := cli.SetInboxGroup(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	v2, ok := cli.InboxStatus(t.Context())
	if !ok || v2.GroupAtMe || v2.AutoReply {
		t.Fatalf("expected SetInboxGroup/SetInboxAuto off, got %+v", v2)
	}

	// Verify VIP radar preferences HTTP flow, validation, and IPC toggle.
	for _, payload := range []map[string]any{
		{"action": "vip_watch_enabled", "enabled": true},
		{"action": "vip_urgent_after_min", "minutes": 15},
		{"action": "vip_alert_bot_profile", "profile": "vip-bot"},
		{"action": "vip_focus_topics", "topics": "checkout, billing"},
		{"action": "mute_vip_chat", "chat_id": "oc_g2", "name": "日常闲聊群"},
	} {
		rec := doReq(http.MethodPost, "/api/inbox/prefs", payload)
		if rec.Code != 200 {
			t.Fatalf("vip prefs %v returned %d: %s", payload, rec.Code, rec.Body.String())
		}
	}
	if badMin := doReq(http.MethodPost, "/api/inbox/prefs", map[string]any{"action": "vip_urgent_after_min", "minutes": 999}); badMin.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid vip_urgent_after_min, got %d", badMin.Code)
	}
	if badProf := doReq(http.MethodPost, "/api/inbox/prefs", map[string]any{"action": "vip_alert_bot_profile", "profile": "bad/profile"}); badProf.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid vip_alert_bot_profile, got %d", badProf.Code)
	}
	vVip, ok := cli.InboxStatus(t.Context())
	if !ok || !vVip.VipWatchEnabled || vVip.VipWatchCount != 1 || vVip.VipUrgentAfterMin != 15 {
		t.Fatalf("expected VIP status via IPC (auto-seeded from always_review), got ok=%v view=%+v", ok, vVip)
	}
	if err := cli.SetInboxVip(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if vVipOff, ok := cli.InboxStatus(t.Context()); !ok || vVipOff.VipWatchEnabled {
		t.Fatalf("expected SetInboxVip(false) via IPC, got ok=%v view=%+v", ok, vVipOff)
	}
}
