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

func newMockVipInboxServer(t *testing.T) (*httptest.Server, *[]map[string]any, *[]map[string]any, *[]map[string]any, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var inboxPosts []map[string]any
	var prefPosts []map[string]any
	var todoPosts []map[string]any

	skipAll := true
	autoNotice := true
	longReply := strings.Repeat("收到，我立刻核对这个问题并给您同步结论。", 140) // > 2000 runes to test clipping

	state := studioInboxResponse{
		Cursor:            "2026/12/22 21:40:00",
		Paused:            false,
		GroupAtMe:         true,
		GroupSkipAtAll:    &skipAll,
		GroupFocusMode:    false,
		GroupAckMode:      "react",
		AutoReply:         false,
		AutoReplyNotice:   &autoNotice,
		Warning:           "示例提醒：请保持本机网络连接稳定",
		VipWatchEnabled:   true,
		VipUrgentAfterMin: 10,
		VipFocusTopics:    "OP, Odoo, Ticket",
		VipAlertBotProfile: "",
		VipWatchSenders: map[string]string{
			"ou_demo_boss1": "Boss Alpha",
			"ou_demo_boss2": "Boss Beta",
		},
		AlwaysReviewSenders: map[string]string{
			"ou_demo_boss1": "Boss Alpha",
		},
		VipWatchMutedChats: map[string]string{
			"oc_demo_casual": "茶水间闲聊群",
		},
		FocusChats: map[string]string{
			"oc_demo_core": "核心研发群",
		},
		MutedChats: map[string]string{
			"oc_demo_noisy": "全员通知群",
		},
		PeerTones: map[string]studioPeerTone{
			"ou_demo_boss1": {Preset: "concise"},
		},
		VipFoldedRecent: []studioVipFolded{
			{
				MessageID:  "om_fold_1",
				ChatID:     "oc_demo_core",
				ChatName:   "核心研发群",
				SenderID:   "ou_demo_boss1",
				SenderName: "Boss Alpha",
				Preview:    "收到 ok",
				Reason:     "pure_ack",
				FoldedAt:   "2026-12-22T21:10:00+08:00",
			},
		},
		Todos: []studioTodoItem{
			{ID: "td_1", Summary: "跟进账务对账脚本", Due: "今天 22:00"},
		},
		Drafts: []studioDraft{
			{
				Key:         "d_vip_p0",
				Chat:        "oc_demo_core",
				Source:      "vip_group",
				Name:        "[核心研发群] Boss Alpha",
				Preview:     "<at user_id=\"ou_demo_self\">@me</at> 这个报表交互太难用了 http://localhost:3000/demo 明天必须改好",
				Reply:       longReply,
				Status:      "pending",
				Evidence:    "关联模块：OP 财务报表；需核对 <tag> 边界",
				SenderID:    "ou_demo_boss1",
				ChatType:    "group",
				ChatName:    "核心研发群",
				Attachments: []string{"图片"},
				IsVipRadar:  true,
				VipPriority: "P0",
				VipSummary:  "老板对报表页面交互不满，要求次日整改",
				VipCategory: "dissatisfaction",
				UrgentDueAt: "2026-12-22T21:50:00+08:00",
				Created:     "2026-12-22T21:40:00+08:00",
			},
			{
				Key:         "d_vip_p1",
				Chat:        "oc_demo_core",
				Name:        "[核心研发群] Boss Beta",
				Preview:     "下周顺便看看这个导出速度能不能优化下",
				Reply:       "好的，已记入下周优化项。",
				Status:      "pending",
				SenderID:    "ou_demo_boss2",
				ChatType:    "group",
				ChatName:    "核心研发群",
				IsVipRadar:  true,
				VipPriority: "P1",
				VipSummary:  "建议优化导出速度",
				Created:     "2026-12-22T21:30:00+08:00",
			},
			{
				Key:      "d_group_at",
				Chat:     "oc_demo_ops",
				Name:     "[运维群] 同事甲",
				Preview:  "@Alice 这个流水线帮忙看一下",
				Reply:    "收到，我看一下流水线日志。",
				Status:   "pending",
				SenderID: "ou_demo_peer1",
				ChatType: "group",
				ChatName: "运维群",
				Created:  "2026-12-22T21:20:00+08:00",
			},
			{
				Key:      "d_p2p",
				Chat:     "oc_demo_p2p",
				Name:     "同事乙",
				Preview:  "明天开会吗？",
				Reply:    "开的，上午十点。",
				Status:   "pending",
				SenderID: "ou_demo_peer2",
				ChatType: "p2p",
				Created:  "2026-12-22T21:15:00+08:00",
			},
			{
				Key:      "d_snoozed",
				Chat:     "oc_demo_p2p2",
				Name:     "同事丙",
				Preview:  "稍后发你文档",
				Reply:    "好，等会看。",
				Status:   "snoozed",
				SenderID: "ou_demo_peer3",
				ChatType: "p2p",
				Created:  "2026-12-22T20:50:00+08:00",
			},
			{
				Key:      "d_done",
				Chat:     "oc_demo_p2p3",
				Name:     "同事丁",
				Preview:  "搞定了吗",
				Reply:    "已搞定。",
				Status:   "sent",
				SenderID: "ou_demo_peer4",
				ChatType: "p2p",
				Created:  "2026-12-22T19:00:00+08:00",
			},
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != "tok-vip-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/api/inbox":
			if r.Method == http.MethodPost {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				inboxPosts = append(inboxPosts, body)
				if body["choice"] == "pause" {
					state.Paused = true
				} else if body["choice"] == "resume" {
					state.Paused = false
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "已处理：" + strVal(body["choice"])})
				return
			}
			_ = json.NewEncoder(w).Encode(state)

		case "/api/inbox/prefs":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			prefPosts = append(prefPosts, body)
			switch strVal(body["action"]) {
			case "vip_watch_enabled":
				if b, ok := body["enabled"].(bool); ok {
					state.VipWatchEnabled = b
				}
			case "vip_urgent_after_min":
				if f, ok := body["minutes"].(float64); ok {
					state.VipUrgentAfterMin = int(f)
				}
			case "vip_focus_topics":
				state.VipFocusTopics = strVal(body["topics"])
			case "vip_alert_bot_profile":
				state.VipAlertBotProfile = strVal(body["profile"])
			case "vip_watch_sender":
				state.VipWatchSenders[strVal(body["sender_id"])] = strVal(body["name"])
			case "remove_vip_watch_sender":
				delete(state.VipWatchSenders, strVal(body["sender_id"]))
			case "mute_vip_chat":
				state.VipWatchMutedChats[strVal(body["chat_id"])] = strVal(body["name"])
			case "unmute_vip_chat":
				delete(state.VipWatchMutedChats, strVal(body["chat_id"]))
			case "focus_chat":
				state.FocusChats[strVal(body["chat_id"])] = strVal(body["name"])
			case "unfocus_chat":
				delete(state.FocusChats, strVal(body["chat_id"]))
			case "mute_chat":
				state.MutedChats[strVal(body["chat_id"])] = strVal(body["name"])
			case "unmute_chat":
				delete(state.MutedChats, strVal(body["chat_id"]))
			case "always_review_sender":
				state.AlwaysReviewSenders[strVal(body["sender_id"])] = strVal(body["name"])
			case "remove_always_review_sender":
				delete(state.AlwaysReviewSenders, strVal(body["sender_id"]))
			case "group_at_me":
				if b, ok := body["enabled"].(bool); ok {
					state.GroupAtMe = b
				}
			case "group_skip_at_all":
				if b, ok := body["enabled"].(bool); ok {
					v := b
					state.GroupSkipAtAll = &v
				}
			case "group_focus_mode":
				if b, ok := body["enabled"].(bool); ok {
					state.GroupFocusMode = b
				}
			case "auto_reply":
				if b, ok := body["enabled"].(bool); ok {
					state.AutoReply = b
				}
			case "auto_reply_notice":
				if b, ok := body["enabled"].(bool); ok {
					v := b
					state.AutoReplyNotice = &v
				}
			case "group_ack_mode":
				state.GroupAckMode = strVal(body["mode"])
			case "peer_tone":
				state.PeerTones[strVal(body["sender_id"])] = studioPeerTone{Preset: strVal(body["preset"])}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "已保存：" + strVal(body["action"])})

		case "/api/inbox/chats":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"chats": []map[string]any{
					{"chat_id": "oc_demo_core", "name": "核心研发群"},
					{"chat_id": "oc_demo_ops", "name": "运维群"},
					{"chat_id": "oc_demo_casual", "name": "茶水间闲聊群"},
					{"chat_id": "oc_demo_new", "name": "新品讨论群"},
				},
			})

		case "/api/todos":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			todoPosts = append(todoPosts, body)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "待办已完成"})
		}
	}))
	return srv, &inboxPosts, &prefPosts, &todoPosts, &mu
}

func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func TestVipRadarPersonaPageAllViewsAndVersions(t *testing.T) {
	srv, _, _, _, _ := newMockVipInboxServer(t)
	defer srv.Close()

	a := &app{name: "飞书协同", studioHome: t.TempDir(), studioURL: srv.URL, studioToken: "tok-vip-test"}
	ctx := context.Background()

	versions := []int{2, 4, 6, 8, 18}
	for _, ver := range versions {
		// 1. Inbox tab with all filters & search
		for _, flt := range []string{"all", "vip", "group", "p2p", "done"} {
			req := &ext.UIRequest{}
			req.UIVersion = ver
			req.State = ext.EncodeState(vipRadarState{Tab: "inbox", Filter: flt})
			v, err := a.vipRadarView(ctx, req)
			if err != nil {
				t.Fatalf("v=%d filter=%s render err: %v", ver, flt, err)
			}
			if err := wire.CheckView(v); err != nil {
				t.Fatalf("v=%d filter=%s failed CheckView: %v", ver, flt, err)
			}
			if ver >= 3 && (v.Tabs == nil || len(v.Tabs.Items) != 3) {
				t.Fatalf("v=%d expected 3 native tabs, got %+v", ver, v.Tabs)
			}
			if ver < 3 && v.Tabs != nil {
				t.Fatalf("v=%d legacy should not emit v.Tabs", ver)
			}
		}

		// Search empty result path
		reqSearch := &ext.UIRequest{}
		reqSearch.UIVersion = ver
		reqSearch.State = ext.EncodeState(vipRadarState{Tab: "inbox", Q: "不存在的关键词xyz"})
		vs, err := a.vipRadarView(ctx, reqSearch)
		if err != nil || wire.CheckView(vs) != nil {
			t.Fatalf("v=%d search view err=%v check=%v", ver, err, wire.CheckView(vs))
		}

		// 2. VIP tab
		reqVip := &ext.UIRequest{}
		reqVip.UIVersion = ver
		reqVip.State = ext.EncodeState(vipRadarState{Tab: "vip"})
		vv, err := a.vipRadarView(ctx, reqVip)
		if err != nil {
			t.Fatalf("v=%d vip tab err: %v", ver, err)
		}
		if err := wire.CheckView(vv); err != nil {
			t.Fatalf("v=%d vip tab CheckView: %v", ver, err)
		}
		if ver >= 18 {
			last := vv.Sections[len(vv.Sections)-1]
			if last.Collapsible != wire.SectionFoldFlagTrue || last.Collapsed != wire.SectionFoldFlagTrue {
				t.Fatalf("v=18 expected folded audit section collapsible+collapsed, got %+v", last)
			}
		}

		// 3. Rules tab
		reqRules := &ext.UIRequest{}
		reqRules.UIVersion = ver
		reqRules.State = ext.EncodeState(vipRadarState{Tab: "rules"})
		vr, err := a.vipRadarView(ctx, reqRules)
		if err != nil {
			t.Fatalf("v=%d rules tab err: %v", ver, err)
		}
		if err := wire.CheckView(vr); err != nil {
			t.Fatalf("v=%d rules tab CheckView: %v", ver, err)
		}
		if ver >= 8 && vr.Sections[0].Columns != 2 {
			t.Fatalf("v=%d expected 2 columns on switches section, got %d", ver, vr.Sections[0].Columns)
		}

		// 4. Draft detail views (P0 with HTML/long reply, snoozed, missing)
		for _, dk := range []string{"d_vip_p0", "d_snoozed", "d_done", "d_missing"} {
			reqD := &ext.UIRequest{}
			reqD.UIVersion = ver
			reqD.State = ext.EncodeState(vipRadarState{Tab: "inbox", OpenDraft: dk})
			vd, err := a.vipRadarView(ctx, reqD)
			if err != nil {
				t.Fatalf("v=%d draft=%s err: %v", ver, dk, err)
			}
			if err := wire.CheckView(vd); err != nil {
				t.Fatalf("v=%d draft=%s CheckView: %v", ver, dk, err)
			}
			if dk == "d_vip_p0" && ver >= 4 {
				foundComposer := false
				for _, sec := range vd.Sections {
					for _, it := range sec.Items {
						if it.Type == wire.ComponentComposer {
							foundComposer = true
							if len(it.Buttons) != 4 || it.Buttons[0].Title != "发送回复" {
								t.Fatalf("v=%d unexpected composer buttons: %+v", ver, it.Buttons)
							}
						}
					}
				}
				if !foundComposer {
					t.Fatalf("v=%d expected ComponentComposer in draft detail", ver)
				}
			}
		}

		// 5. Sender & Chat detail views
		for _, sk := range []string{"ou_demo_boss1", "ar:ou_demo_boss1"} {
			reqS := &ext.UIRequest{}
			reqS.UIVersion = ver
			reqS.State = ext.EncodeState(vipRadarState{Tab: "vip", OpenSender: sk})
			vsend, err := a.vipRadarView(ctx, reqS)
			if err != nil || wire.CheckView(vsend) != nil {
				t.Fatalf("v=%d sender=%s err=%v check=%v", ver, sk, err, wire.CheckView(vsend))
			}
		}
		for _, ck := range []string{"vip_muted:oc_demo_casual", "focus:oc_demo_core", "muted:oc_demo_noisy"} {
			reqC := &ext.UIRequest{}
			reqC.UIVersion = ver
			reqC.State = ext.EncodeState(vipRadarState{Tab: "rules", OpenChat: ck})
			vc, err := a.vipRadarView(ctx, reqC)
			if err != nil || wire.CheckView(vc) != nil {
				t.Fatalf("v=%d chat=%s err=%v check=%v", ver, ck, err, wire.CheckView(vc))
			}
		}
	}

	// 6. Offline Studio graceful degradation
	offline := &app{name: "飞书协同", studioHome: t.TempDir()}
	ov, err := offline.vipRadarView(ctx, &ext.UIRequest{})
	if err != nil || wire.CheckView(ov) != nil {
		t.Fatalf("offline vipRadarView err=%v check=%v", err, wire.CheckView(ov))
	}
}

func TestVipRadarPersonaPageActions(t *testing.T) {
	srv, inboxPosts, prefPosts, todoPosts, mu := newMockVipInboxServer(t)
	defer srv.Close()

	a := &app{name: "飞书协同", studioHome: t.TempDir(), studioURL: srv.URL, studioToken: "tok-vip-test"}
	ctx := context.Background()

	// 1. Merged single send button: unmodified reply -> choice "send", edited -> "send_edited", empty -> rejected
	req := &ext.UIRequest{}
	req.UIVersion = 18
	req.State = ext.EncodeState(vipRadarState{Tab: "inbox", OpenDraft: "d_p2p"})
	req.Action = "draft_send"
	req.Values = map[string]string{"reply_text": "   "}
	res, err := a.vipRadarAction(ctx, req)
	if err != nil || res == nil || !strings.Contains(res.Toast, "不能为空") {
		t.Fatalf("empty reply should reject cleanly, got res=%+v err=%v", res, err)
	}
	mu.Lock()
	if len(*inboxPosts) != 0 {
		t.Fatalf("empty reply must not call POST /api/inbox, got %+v", *inboxPosts)
	}
	mu.Unlock()

	// Exact match -> "send"
	req.Values = map[string]string{"reply_text": "开的，上午十点。"}
	res, err = a.vipRadarAction(ctx, req)
	if err != nil || res == nil || !res.Pop {
		t.Fatalf("unmodified draft_send should pop on v18, got res=%+v err=%v", res, err)
	}
	mu.Lock()
	if len(*inboxPosts) != 1 || (*inboxPosts)[0]["choice"] != "send" {
		t.Fatalf("expected choice=send, got %+v", *inboxPosts)
	}
	mu.Unlock()

	// Edited text -> "send_edited"
	req.State = ext.EncodeState(vipRadarState{Tab: "inbox", OpenDraft: "d_p2p"})
	req.Values = map[string]string{"reply_text": "开的，十点半会议室见。"}
	res, err = a.vipRadarAction(ctx, req)
	if err != nil || res == nil || !res.Pop {
		t.Fatalf("edited draft_send failed: res=%+v err=%v", res, err)
	}
	mu.Lock()
	if len(*inboxPosts) != 2 || (*inboxPosts)[1]["choice"] != "send_edited" || (*inboxPosts)[1]["text"] != "开的，十点半会议室见。" {
		t.Fatalf("expected choice=send_edited, got %+v", *inboxPosts)
	}
	mu.Unlock()

	// 2. Draft secondary choices, quick swipe actions & todo completion
	for _, act := range []string{"draft_choice:redraft_short", "draft_choice:investigate", "draft_choice:todo", "draft_choice:snooze_30m", "draft_choice:skip"} {
		req.State = ext.EncodeState(vipRadarState{Tab: "inbox", OpenDraft: "d_group_at"})
		req.Action = act
		req.Values = nil
		res, err = a.vipRadarAction(ctx, req)
		if err != nil || res == nil {
			t.Fatalf("action %s failed: res=%+v err=%v", act, res, err)
		}
		if res.View != nil {
			if err := wire.CheckView(res.View); err != nil {
				t.Fatalf("action %s view failed CheckView: %v", act, err)
			}
		}
	}
	for _, act := range []string{"quick_send:d_p2p", "quick_skip:d_p2p"} {
		req.State = ext.EncodeState(vipRadarState{Tab: "inbox"})
		req.Action = act
		res, err = a.vipRadarAction(ctx, req)
		if err != nil || res == nil || res.View == nil || wire.CheckView(res.View) != nil {
			t.Fatalf("quick action %s failed: err=%v", act, err)
		}
	}
	req.Action = "complete_todo:td_1"
	if _, err := a.vipRadarAction(ctx, req); err != nil {
		t.Fatalf("complete_todo err: %v", err)
	}
	mu.Lock()
	if len(*todoPosts) != 1 || (*todoPosts)[0]["id"] != "td_1" {
		t.Fatalf("unexpected todo posts: %+v", *todoPosts)
	}
	mu.Unlock()

	// 3. Detail toggles (VIP, AR, Tone, Group VIP Mute, Focus)
	for _, tc := range []struct {
		act  string
		vals map[string]string
	}{
		{"detail_toggle_vip", nil},
		{"detail_toggle_ar", nil},
		{"detail_save_tone", map[string]string{"peer_tone": "formal"}},
		{"detail_toggle_vip_mute", nil},
		{"detail_toggle_focus", nil},
	} {
		req.State = ext.EncodeState(vipRadarState{Tab: "inbox", OpenDraft: "d_vip_p0"})
		req.Action = tc.act
		req.Values = tc.vals
		res, err := a.vipRadarAction(ctx, req)
		if err != nil || res == nil || res.View == nil || wire.CheckView(res.View) != nil {
			t.Fatalf("detail action %s failed: err=%v", tc.act, err)
		}
	}

	// 4. VIP config actions (master switch with explicit RowControl value + idempotent repeat, strategy save, add/sync/remove sender, mute/unmute chat)
	req.State = ext.EncodeState(vipRadarState{Tab: "vip"})
	req.Action = "toggle_vip_enabled"
	req.Values = map[string]string{"vip_enabled": "false"}
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("toggle_vip_enabled(false) failed: %v", err)
	}
	// Idempotent repeat: sending "false" again must NOT flip back to true
	req.Values = map[string]string{"vip_enabled": "false"}
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("idempotent toggle_vip_enabled(false) failed: %v", err)
	}
	mu.Lock()
	lastP := (*prefPosts)[len(*prefPosts)-1]
	if lastP["action"] != "vip_watch_enabled" || lastP["enabled"] != false {
		t.Fatalf("expected idempotent enabled=false, got %+v", lastP)
	}
	mu.Unlock()
	req.Action = "save_vip_strategy"
	req.Values = map[string]string{"vip_urgent_min": "5", "vip_topics": "OP, 财务", "vip_bot_profile": "vip-bot"}
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("save_vip_strategy failed: %v", err)
	}
	req.Action = "add_vip_sender"
	req.Values = map[string]string{"new_vip_sender": "ou_demo_boss3"}
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("add_vip_sender failed: %v", err)
	}
	req.Action = "sync_vip_always_review"
	req.Values = nil
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("sync_vip_always_review failed: %v", err)
	}
	req.Action = "remove_vip_sender:ou_demo_boss3"
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("remove_vip_sender failed: %v", err)
	}
	req.Action = "mute_vip_chat_pick"
	req.Values = map[string]string{"pick_mute_vip_chat": "oc_demo_new|新品讨论群"}
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("mute_vip_chat_pick failed: %v", err)
	}
	req.Action = "unmute_vip_chat:oc_demo_new"
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("unmute_vip_chat failed: %v", err)
	}

	// 5. Rules tab actions (all switches, ack mode, group picker, AR add/remove)
	req.State = ext.EncodeState(vipRadarState{Tab: "rules"})
	for _, act := range []string{"toggle_running", "toggle_group_at", "toggle_skip_all", "toggle_focus_mode", "toggle_auto_reply", "toggle_auto_notice"} {
		req.Action = act
		req.Values = nil
		if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
			t.Fatalf("rule switch %s failed: %v", act, err)
		}
	}
	req.Action = "save_ack_mode"
	req.Values = map[string]string{"group_ack_mode": "reply"}
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("save_ack_mode failed: %v", err)
	}
	for _, act := range []string{"pick_focus_chat", "pick_mute_chat"} {
		req.Action = act
		req.Values = map[string]string{"pick_group_chat": "oc_demo_new|新品讨论群"}
		if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
			t.Fatalf("%s failed: %v", act, err)
		}
	}
	for _, act := range []string{"unfocus_chat:oc_demo_new", "unmute_chat:oc_demo_new"} {
		req.Action = act
		req.Values = nil
		if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
			t.Fatalf("%s failed: %v", act, err)
		}
	}
	req.Action = "add_ar_sender"
	req.Values = map[string]string{"new_ar_sender": "ou_demo_boss2"}
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("add_ar_sender failed: %v", err)
	}
	req.Action = "remove_ar_sender:ou_demo_boss2"
	req.Values = nil
	if res, err = a.vipRadarAction(ctx, req); err != nil || res == nil || wire.CheckView(res.View) != nil {
		t.Fatalf("remove_ar_sender failed: %v", err)
	}

	mu.Lock()
	if len(*prefPosts) < 18 {
		t.Fatalf("expected >= 18 pref POSTs across all actions, got %d", len(*prefPosts))
	}
	mu.Unlock()
}

func TestTodayOverviewCardReflectsVipRadar(t *testing.T) {
	tmp := t.TempDir()
	inboxJSON := `{
		"GroupAtMe": true,
		"VipWatchEnabled": true,
		"VipWatchSenders": {"ou_demo_boss1": "Boss A", "ou_demo_boss2": "Boss B"},
		"Drafts": {
			"d1": {"Status": "pending", "IsVipRadar": true},
			"d2": {"Status": "pending", "IsVipRadar": false},
			"d3": {"Status": "sent", "IsVipRadar": true}
		}
	}`
	if err := os.WriteFile(filepath.Join(tmp, "inbox.json"), []byte(inboxJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{name: "飞书协同", studioHome: tmp}
	v, err := a.today(context.Background(), &ext.UIRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := wire.CheckView(v); err != nil {
		t.Fatalf("today overview card failed CheckView: %v", err)
	}
	stats := v.Sections[0].Items[0].Stats
	if len(stats) != 4 || stats[0].Value != "1" || stats[0].Tone != wire.ToneDanger || stats[1].Value != "2" || stats[2].Value != "盯 2 人" || stats[2].Tone != wire.TonePositive {
		t.Fatalf("unexpected today overview stats: %+v", stats)
	}
}

func TestV22NewExtensionFeaturesAllVersions(t *testing.T) {
	var mu sync.Mutex
	var hitPaths []string
	wgOpen := true
	quietOn := true

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Studio-Token") != "tok-v22" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		hitPaths = append(hitPaths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/api/inbox":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"quiet_hours_enabled":   quietOn,
				"quiet_start":           "22:30",
				"quiet_end":             "08:30",
				"quiet_weekends":        true,
				"quiet_active_now":      quietOn,
				"quiet_deferred_count":  2,
				"vip_watch_enabled":     true,
				"vip_watch_senders":     map[string]string{"ou_demo_boss1": "Boss Alpha"},
				"always_review_senders": map[string]string{"ou_demo_boss1": "Boss Alpha"},
				"drafts": []map[string]any{
					{
						"Key": "d_p0", "Chat": "oc_grp1", "ChatType": "group", "ChatName": "核心群",
						"Source": "om_1", "SenderID": "ou_demo_boss1", "Name": "[群·核心群] Boss Alpha",
						"Preview": "按钮交互需要调整", "Reply": "收到，今晚改顺。", "Status": "pending",
						"IsVipRadar": true, "VipPriority": "P0", "VipSummary": "按钮交互反馈",
						"QuietDeferred": true, "DispatchedSession": "sess-101",
					},
				},
			})
		case "/api/inbox/prefs":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["action"] == "quiet_hours" {
				if b, ok := body["enabled"].(bool); ok {
					quietOn = b
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": "已保存：" + strVal(body["action"])})
		case "/api/inbox/contacts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"users": []map[string]any{
					{"open_id": "ou_demo_new1", "name": "Alice Product", "department": "Product", "has_chatted": true},
					{"open_id": "ou_demo_new2", "name": "Alice Ops", "enterprise_email": "alice@example.com", "has_chatted": false},
				},
			})
		case "/api/inbox/dispatch":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "session_id": "sess-202", "status": "已转交 Persona 总管排查（会话 sess-202）"})
		case "/api/inbox/styles":
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "status": "已更新风格记忆"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":           true,
				"custom_rules": []string{"回复不超过两句话"},
				"examples": []map[string]any{
					{"source_id": "om_ex1", "incoming": "明天上线吗", "ai_draft": "您好，明天会按计划上线", "owner_reply": "是的，明早发", "outcome": "sent_edited"},
				},
				"summary": map[string]any{"examples_count": 1, "adoption_rate_pct": 68.5},
			})
		case "/api/inbox/chats":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "chats": []any{}})
		case "/api/outbox/write-gate":
			if r.Method == http.MethodPost {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if b, ok := body["open"].(bool); ok {
					wgOpen = b
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "message": "已切换写闸门"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":             true,
				"write_gate":     map[string]any{"open": wgOpen, "reason": "manual"},
				"outbox_metrics": map[string]any{"pending": 1, "unknown": 0, "dead": 0},
			})
		case "/api/kb/sync":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "synced": 12, "message": "云端知识库同步完成（12 篇）"})
		case "/api/outbox/journal":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "verify": map[string]any{"valid": true, "checked": 42, "files": 1}})
		case "/api/doctor":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "checks": []map[string]any{{"status": "ok"}, {"status": "warn"}}})
		case "/api/digest":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"title": "每日早报", "summary": "一切正常，1 条待办"}})
		}
	}))
	defer srv.Close()

	a := &app{name: "飞书协同", studioHome: t.TempDir(), studioURL: srv.URL, studioToken: "tok-v22"}
	ctx := context.Background()

	// 1. Validate all views across UIVersion 2, 6, 18 (with active Quiet banner, Contact search results, Style samples, Ops panel)
	for _, ver := range []int{2, 6, 18} {
		for _, st := range []vipRadarState{
			{Tab: "inbox", Filter: "all"},
			{Tab: "inbox", OpenDraft: "d_p0"},
			{Tab: "vip", ContactQ: "Alice"},
			{Tab: "rules", ARContactQ: "Alice"},
		} {
			req := &ext.UIRequest{}
			req.UIVersion = ver
			req.State = ext.EncodeState(st)
			v, err := a.vipRadarView(ctx, req)
			if err != nil {
				t.Fatalf("v=%d st=%+v err=%v", ver, st, err)
			}
			if err := wire.CheckView(v); err != nil {
				t.Fatalf("v=%d st=%+v CheckView err=%v", ver, st, err)
			}
		}
		// Bridge & KB page with Ops Self-Rescue panel
		reqHome := &ext.UIRequest{}
		reqHome.UIVersion = ver
		hv, err := a.home(ctx, reqHome)
		if err != nil || wire.CheckView(hv) != nil {
			t.Fatalf("v=%d home() err=%v check=%v", ver, err, wire.CheckView(hv))
		}
	}

	// 2. Exercise every new v2.2 action
	req := &ext.UIRequest{}
	req.UIVersion = 18
	req.State = ext.EncodeState(vipRadarState{Tab: "inbox", OpenDraft: "d_p0"})
	req.Action = "draft_dispatch_persona"
	res, err := a.vipRadarAction(ctx, req)
	if err != nil || res == nil || !strings.Contains(res.Toast, "sess-202") || wire.CheckView(res.View) != nil {
		t.Fatalf("draft_dispatch_persona failed: res=%+v err=%v", res, err)
	}

	for _, tc := range []struct {
		st   vipRadarState
		act  string
		vals map[string]string
	}{
		{vipRadarState{Tab: "vip"}, "search_vip_contact", map[string]string{"new_vip_sender": "Alice"}},
		{vipRadarState{Tab: "vip", ContactQ: "Alice"}, "pick_vip_sender:ou_demo_new1|Alice Product", nil},
		{vipRadarState{Tab: "rules"}, "search_ar_contact", map[string]string{"new_ar_sender": "Alice"}},
		{vipRadarState{Tab: "rules", ARContactQ: "Alice"}, "pick_ar_sender:ou_demo_new2|Alice Ops", nil},
		{vipRadarState{Tab: "rules"}, "toggle_quiet_enabled", map[string]string{"quiet_enabled": "false"}},
		{vipRadarState{Tab: "rules"}, "toggle_quiet_weekends", map[string]string{"quiet_weekends": "true"}},
		{vipRadarState{Tab: "rules"}, "save_quiet_hours", map[string]string{"quiet_start": "23:00", "quiet_end": "08:00"}},
		{vipRadarState{Tab: "rules"}, "delete_style_example:om_ex1", nil},
		{vipRadarState{Tab: "rules"}, "add_style_rule", map[string]string{"new_style_rule": "直接给结论"}},
		{vipRadarState{Tab: "rules"}, "delete_style_rule:0", nil},
		{vipRadarState{Tab: "rules"}, "clear_style_examples", nil},
	} {
		req.State = ext.EncodeState(tc.st)
		req.Action = tc.act
		req.Values = tc.vals
		r2, err := a.vipRadarAction(ctx, req)
		if err != nil || r2 == nil || r2.View == nil || wire.CheckView(r2.View) != nil {
			t.Fatalf("v22 action %s failed: err=%v res=%+v", tc.act, err, r2)
		}
	}

	// 3. Exercise every new Ops Self-Rescue action in homeAction()
	for _, tc := range []struct {
		act  string
		vals map[string]string
		want string
	}{
		{"ops_toggle_write_gate", map[string]string{"ops_write_gate": "false"}, "写闸门"},
		{"ops_kb_sync", nil, "同步完成"},
		{"ops_wal_verify", nil, "完整有效"},
		{"ops_doctor", nil, "通过 1"},
		{"ops_digest_preview", nil, "一切正常"},
	} {
		hreq := &ext.UIRequest{}
		hreq.UIVersion = 18
		hreq.Action = tc.act
		hreq.Values = tc.vals
		r3, err := a.homeAction(ctx, hreq)
		if err != nil || r3 == nil || !strings.Contains(r3.Toast, tc.want) || wire.CheckView(r3.View) != nil {
			t.Fatalf("ops action %s failed: err=%v res=%+v", tc.act, err, r3)
		}
	}
}

func TestVipRadarLiveReadOnlyCheckView(t *testing.T) {
	if os.Getenv("STUDIO_LIVE_VERIFY") != "1" {
		t.Skip("set STUDIO_LIVE_VERIFY=1 to run read-only live CheckView audit against local Studio")
	}
	a := &app{name: "飞书协同", studioHome: "~/.persona-lark-studio"}
	ctx := context.Background()

	// 1. Overview card
	tv, err := a.today(ctx, &ext.UIRequest{})
	if err != nil {
		t.Fatalf("live today() err: %v", err)
	}
	if err := wire.CheckView(tv); err != nil {
		t.Fatalf("live today() failed CheckView: %v", err)
	}
	t.Logf("live today stats: %+v", tv.Sections[0].Items[0].Stats)

	// 2. All 3 tabs & all inbox filters
	for _, st := range []vipRadarState{
		{Tab: "inbox", Filter: "all"},
		{Tab: "inbox", Filter: "vip"},
		{Tab: "inbox", Filter: "group"},
		{Tab: "inbox", Filter: "p2p"},
		{Tab: "inbox", Filter: "done"},
		{Tab: "vip"},
		{Tab: "rules"},
	} {
		req := &ext.UIRequest{}
		req.UIVersion = 18
		req.State = ext.EncodeState(st)
		v, err := a.vipRadarView(ctx, req)
		if err != nil {
			t.Fatalf("live tab=%s filter=%s err: %v", st.Tab, st.Filter, err)
		}
		if err := wire.CheckView(v); err != nil {
			t.Fatalf("live tab=%s filter=%s failed CheckView: %v", st.Tab, st.Filter, err)
		}
		t.Logf("PASS live tab=%s filter=%s sections=%d", st.Tab, st.Filter, len(v.Sections))
	}

	// 3. Every single live draft detail view against wire.CheckView
	var inb studioInboxResponse
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/inbox", nil, &inb); err != nil {
		t.Fatalf("live GET /api/inbox err: %v", err)
	}
	for _, d := range inb.Drafts {
		req := &ext.UIRequest{}
		req.UIVersion = 18
		req.State = ext.EncodeState(vipRadarState{Tab: "inbox", OpenDraft: d.Key})
		vd, err := a.vipRadarView(ctx, req)
		if err != nil {
			t.Fatalf("live draft %s render err: %v", d.Key, err)
		}
		if err := wire.CheckView(vd); err != nil {
			t.Fatalf("live draft %s failed CheckView: %v", d.Key, err)
		}
	}
	t.Logf("PASS live CheckView across all %d real drafts!", len(inb.Drafts))
}
