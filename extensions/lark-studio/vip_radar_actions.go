// Author: xiaolicheng
package main

import (
	"context"
	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

func (a *app) vipRadarAction(ctx context.Context, r *ext.UIRequest) (*wire.ActionResult, error) {
	var s vipRadarState
	_ = r.DecodeState(&s)
	s.Tab = normalizeRadarTab(s.Tab)
	s.Filter = normalizeRadarFilter(s.Filter)

	renderToast := func(toast string) (*wire.ActionResult, error) {
		r.State = ext.EncodeState(s)
		v, err := a.vipRadarView(ctx, r)
		if err != nil {
			return nil, err
		}
		return &wire.ActionResult{Toast: toast, View: v}, nil
	}
	popWithToast := func(toast string) (*wire.ActionResult, error) {
		s.OpenDraft, s.OpenSender, s.OpenChat = "", "", ""
		r.State = ext.EncodeState(s)
		if r.UIVersion >= 3 {
			return &wire.ActionResult{Toast: toast, Pop: true}, nil
		}
		return renderToast(toast)
	}
	postPref := func(payload map[string]any) (string, error) {
		var resp struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/prefs", payload, &resp)
		if err != nil {
			return "", err
		}
		return nonEmpty(resp.Status, "已保存"), nil
	}
	postDecision := func(key, choice, text string) (string, error) {
		var resp struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		body := map[string]any{"key": key, "choice": choice}
		if text != "" {
			body["text"] = text
		}
		err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox", body, &resp)
		if err != nil {
			return "", err
		}
		return nonEmpty(resp.Status, "已处理"), nil
	}
	loadLive := func() (studioInboxResponse, error) {
		var inb studioInboxResponse
		err := a.callStudioAPI(ctx, http.MethodGet, "/api/inbox", nil, &inb)
		return inb, err
	}

	switch {
	case r.Action == "start_studio":
		msg, err := a.startLocalStudioBackend(ctx)
		if err != nil {
			return renderToast(err.Error())
		}
		return renderToast(msg)

	case r.Action == "refresh":
		r.State = ext.EncodeState(s)
		return nil, nil

	case r.Action == "back":
		s.OpenDraft, s.OpenSender, s.OpenChat = "", "", ""
		r.State = ext.EncodeState(s)
		return nil, nil

	case r.Action == "switch_tab":
		s.Tab = normalizeRadarTab(r.Values["radar_tab"])
		s.OpenDraft, s.OpenSender, s.OpenChat = "", "", ""
		r.State = ext.EncodeState(s)
		return nil, nil

	case r.Action == "switch_filter":
		s.Filter = normalizeRadarFilter(r.Values["inbox_filter"])
		r.State = ext.EncodeState(s)
		return nil, nil

	case r.Action == "search":
		s.Q = strings.TrimSpace(r.Values["q"])
		r.State = ext.EncodeState(s)
		return nil, nil

	case strings.HasPrefix(r.Action, "open_draft:"):
		s.OpenDraft = strings.TrimPrefix(r.Action, "open_draft:")
		r.State = ext.EncodeState(s)
		return nil, nil

	case strings.HasPrefix(r.Action, "open_sender:"):
		s.OpenSender = strings.TrimPrefix(r.Action, "open_sender:")
		r.State = ext.EncodeState(s)
		return nil, nil

	case strings.HasPrefix(r.Action, "open_chat:"):
		s.OpenChat = strings.TrimPrefix(r.Action, "open_chat:")
		r.State = ext.EncodeState(s)
		return nil, nil

	case strings.HasPrefix(r.Action, "quick_send:"):
		key := strings.TrimPrefix(r.Action, "quick_send:")
		msg, err := postDecision(key, "send", "")
		if err != nil {
			return renderToast("发送失败：" + err.Error())
		}
		return renderToast(msg)

	case strings.HasPrefix(r.Action, "quick_skip:"):
		key := strings.TrimPrefix(r.Action, "quick_skip:")
		msg, err := postDecision(key, "skip", "")
		if err != nil {
			return renderToast("忽略失败：" + err.Error())
		}
		return renderToast(msg)

	case strings.HasPrefix(r.Action, "complete_todo:"):
		tid := strings.TrimPrefix(r.Action, "complete_todo:")
		var resp struct {
			Status string `json:"status"`
		}
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/todos", map[string]any{"action": "complete", "id": tid, "source": "local"}, &resp); err != nil {
			return renderToast("完成待办失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "待办已完成"))

	case r.Action == "draft_send":
		text := strings.TrimSpace(r.Values["reply_text"])
		if text == "" {
			return renderToast("回复内容不能为空")
		}
		inb, err := loadLive()
		if err != nil {
			return renderToast("读取草稿失败：" + err.Error())
		}
		choice := "send_edited"
		for _, d := range inb.Drafts {
			if d.Key == s.OpenDraft && strings.TrimSpace(d.Reply) == text && text != "" {
				choice = "send"
				break
			}
		}
		msg, err := postDecision(s.OpenDraft, choice, text)
		if err != nil {
			return renderToast("发送失败：" + err.Error())
		}
		return popWithToast(msg)

	case strings.HasPrefix(r.Action, "draft_choice:"):
		choice := strings.TrimPrefix(r.Action, "draft_choice:")
		msg, err := postDecision(s.OpenDraft, choice, "")
		if err != nil {
			return renderToast("操作失败：" + err.Error())
		}
		if choice == "skip" || choice == "snooze_30m" || choice == "mute_vip_chat" {
			return popWithToast(msg)
		}
		return renderToast(msg)

	case r.Action == "detail_toggle_vip", r.Action == "detail_toggle_ar", r.Action == "detail_save_tone",
		r.Action == "detail_toggle_vip_mute", r.Action == "detail_toggle_focus":
		inb, err := loadLive()
		if err != nil {
			return renderToast("读取状态失败：" + err.Error())
		}
		var target *studioDraft
		for i := range inb.Drafts {
			if inb.Drafts[i].Key == s.OpenDraft {
				cp := inb.Drafts[i]
				target = &cp
				break
			}
		}
		if target == nil {
			return popWithToast("消息已不存在")
		}
		cleanName := cleanSenderLabel(target.Name)
		var msg string
		switch r.Action {
		case "detail_toggle_vip":
			_, isVip := inb.VipWatchSenders[target.SenderID]
			want := switchTarget(r.Values, "detail_vip", !isVip)
			act := "vip_watch_sender"
			if !want {
				act = "remove_vip_watch_sender"
			}
			msg, err = postPref(map[string]any{"action": act, "sender_id": target.SenderID, "name": cleanName})
		case "detail_toggle_ar":
			_, isAR := inb.AlwaysReviewSenders[target.SenderID]
			want := switchTarget(r.Values, "detail_ar", !isAR)
			act := "always_review_sender"
			if !want {
				act = "remove_always_review_sender"
			}
			msg, err = postPref(map[string]any{"action": act, "sender_id": target.SenderID, "name": cleanName})
		case "detail_save_tone":
			msg, err = postPref(map[string]any{"action": "peer_tone", "sender_id": target.SenderID, "name": cleanName, "preset": strings.TrimSpace(r.Values["peer_tone"])})
		case "detail_toggle_vip_mute":
			_, isMuted := inb.VipWatchMutedChats[target.Chat]
			want := switchTarget(r.Values, "detail_vip_mute", !isMuted)
			act := "mute_vip_chat"
			if !want {
				act = "unmute_vip_chat"
			}
			msg, err = postPref(map[string]any{"action": act, "chat_id": target.Chat, "name": nonEmpty(target.ChatName, target.Name)})
		case "detail_toggle_focus":
			_, isFocus := inb.FocusChats[target.Chat]
			want := switchTarget(r.Values, "detail_focus", !isFocus)
			act := "focus_chat"
			if !want {
				act = "unfocus_chat"
			}
			msg, err = postPref(map[string]any{"action": act, "chat_id": target.Chat, "name": nonEmpty(target.ChatName, target.Name)})
		}
		if err != nil {
			return renderToast("更新失败：" + err.Error())
		}
		return renderToast(msg)

	case r.Action == "toggle_vip_enabled":
		inb, err := loadLive()
		if err != nil {
			return renderToast("读取状态失败：" + err.Error())
		}
		want := switchTarget(r.Values, "vip_enabled", !inb.VipWatchEnabled)
		msg, err := postPref(map[string]any{"action": "vip_watch_enabled", "enabled": want})
		if err != nil {
			return renderToast("切换失败：" + err.Error())
		}
		return renderToast(msg)

	case r.Action == "save_vip_strategy":
		mins, _ := strconv.Atoi(strings.TrimSpace(r.Values["vip_urgent_min"]))
		if _, err := postPref(map[string]any{"action": "vip_urgent_after_min", "minutes": mins}); err != nil {
			return renderToast("保存加急时间失败：" + err.Error())
		}
		if _, err := postPref(map[string]any{"action": "vip_focus_topics", "topics": strings.TrimSpace(r.Values["vip_topics"])}); err != nil {
			return renderToast("保存关键词失败：" + err.Error())
		}
		if _, err := postPref(map[string]any{"action": "vip_alert_bot_profile", "profile": strings.TrimSpace(r.Values["vip_bot_profile"])}); err != nil {
			return renderToast("保存提醒通道失败：" + err.Error())
		}
		return renderToast("已保存老板雷达策略")

	case r.Action == "add_vip_sender":
		val := strings.TrimSpace(r.Values["new_vip_sender"])
		if val == "" {
			return renderToast("请先输入 open_id 或已知联系人姓名")
		}
		msg, err := postPref(map[string]any{"action": "vip_watch_sender", "sender_id": val, "name": val})
		if err != nil {
			return renderToast(err.Error())
		}
		return renderToast(msg)

	case r.Action == "sync_vip_always_review":
		msg, err := postPref(map[string]any{"action": "vip_sync_always_review"})
		if err != nil {
			return renderToast("同步失败：" + err.Error())
		}
		return renderToast(msg)

	case strings.HasPrefix(r.Action, "remove_vip_sender:"):
		sid := strings.TrimPrefix(r.Action, "remove_vip_sender:")
		msg, err := postPref(map[string]any{"action": "remove_vip_watch_sender", "sender_id": sid})
		if err != nil {
			return renderToast("移除失败：" + err.Error())
		}
		if s.OpenSender != "" {
			return popWithToast(msg)
		}
		return renderToast(msg)

	case r.Action == "mute_vip_chat_pick":
		cid, cname, ok := parsePickedChat(r.Values["pick_mute_vip_chat"])
		if !ok {
			return renderToast("请先选择要屏蔽的群聊")
		}
		msg, err := postPref(map[string]any{"action": "mute_vip_chat", "chat_id": cid, "name": cname})
		if err != nil {
			return renderToast("屏蔽失败：" + err.Error())
		}
		return renderToast(msg)

	case strings.HasPrefix(r.Action, "unmute_vip_chat:"):
		cid := strings.TrimPrefix(r.Action, "unmute_vip_chat:")
		msg, err := postPref(map[string]any{"action": "unmute_vip_chat", "chat_id": cid})
		if err != nil {
			return renderToast("恢复失败：" + err.Error())
		}
		if s.OpenChat != "" {
			return popWithToast(msg)
		}
		return renderToast(msg)

	case r.Action == "toggle_running":
		inb, err := loadLive()
		if err != nil {
			return renderToast("读取状态失败：" + err.Error())
		}
		wantRunning := switchTarget(r.Values, "rule_running", inb.Paused)
		choice := "pause"
		if wantRunning {
			choice = "resume"
		}
		msg, err := postDecision("", choice, "")
		if err != nil {
			return renderToast("切换失败：" + err.Error())
		}
		return renderToast(msg)

	case r.Action == "toggle_group_at", r.Action == "toggle_skip_all", r.Action == "toggle_focus_mode",
		r.Action == "toggle_auto_reply", r.Action == "toggle_auto_notice":
		inb, err := loadLive()
		if err != nil {
			return renderToast("读取状态失败：" + err.Error())
		}
		var payload map[string]any
		switch r.Action {
		case "toggle_group_at":
			payload = map[string]any{"action": "group_at_me", "enabled": switchTarget(r.Values, "rule_group_at", !inb.GroupAtMe)}
		case "toggle_skip_all":
			cur := inb.GroupSkipAtAll == nil || *inb.GroupSkipAtAll
			payload = map[string]any{"action": "group_skip_at_all", "enabled": switchTarget(r.Values, "rule_skip_all", !cur)}
		case "toggle_focus_mode":
			payload = map[string]any{"action": "group_focus_mode", "enabled": switchTarget(r.Values, "rule_focus_mode", !inb.GroupFocusMode)}
		case "toggle_auto_reply":
			payload = map[string]any{"action": "auto_reply", "enabled": switchTarget(r.Values, "rule_auto_reply", !inb.AutoReply)}
		case "toggle_auto_notice":
			cur := inb.AutoReplyNotice == nil || *inb.AutoReplyNotice
			payload = map[string]any{"action": "auto_reply_notice", "enabled": switchTarget(r.Values, "rule_auto_notice", !cur)}
		}
		msg, err := postPref(payload)
		if err != nil {
			return renderToast("切换失败：" + err.Error())
		}
		return renderToast(msg)

	case r.Action == "save_ack_mode":
		msg, err := postPref(map[string]any{"action": "group_ack_mode", "mode": strings.TrimSpace(r.Values["group_ack_mode"])})
		if err != nil {
			return renderToast("保存失败：" + err.Error())
		}
		return renderToast(msg)

	case r.Action == "pick_focus_chat", r.Action == "pick_mute_chat":
		cid, cname, ok := parsePickedChat(r.Values["pick_group_chat"])
		if !ok {
			return renderToast("请先选择一个群聊")
		}
		act := "focus_chat"
		if r.Action == "pick_mute_chat" {
			act = "mute_chat"
		}
		msg, err := postPref(map[string]any{"action": act, "chat_id": cid, "name": cname})
		if err != nil {
			return renderToast("保存失败：" + err.Error())
		}
		return renderToast(msg)

	case strings.HasPrefix(r.Action, "unfocus_chat:"):
		cid := strings.TrimPrefix(r.Action, "unfocus_chat:")
		msg, err := postPref(map[string]any{"action": "unfocus_chat", "chat_id": cid})
		if err != nil {
			return renderToast("操作失败：" + err.Error())
		}
		if s.OpenChat != "" {
			return popWithToast(msg)
		}
		return renderToast(msg)

	case strings.HasPrefix(r.Action, "unmute_chat:"):
		cid := strings.TrimPrefix(r.Action, "unmute_chat:")
		msg, err := postPref(map[string]any{"action": "unmute_chat", "chat_id": cid})
		if err != nil {
			return renderToast("操作失败：" + err.Error())
		}
		if s.OpenChat != "" {
			return popWithToast(msg)
		}
		return renderToast(msg)

	case r.Action == "add_ar_sender":
		val := strings.TrimSpace(r.Values["new_ar_sender"])
		if val == "" {
			return renderToast("请先输入联系人姓名或 open_id")
		}
		msg, err := postPref(map[string]any{"action": "always_review_sender", "sender_id": val, "name": val})
		if err != nil {
			return renderToast("添加失败：" + err.Error())
		}
		return renderToast(msg)

	case r.Action == "draft_dispatch_persona":
		var resp struct {
			OK        bool   `json:"ok"`
			SessionID string `json:"session_id"`
			Status    string `json:"status"`
			Error     string `json:"error"`
		}
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/dispatch", map[string]any{"key": s.OpenDraft}, &resp); err != nil {
			return renderToast("转交总管失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已转交 Persona 总管开工排查"))

	case r.Action == "draft_enqueue_task":
		var resp struct {
			OK     bool   `json:"ok"`
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/dispatch", map[string]any{"key": s.OpenDraft, "mode": "queue"}, &resp); err != nil {
			return renderToast("加入任务队列失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已加入待执行任务队列"))

	case r.Action == "search_vip_contact":
		q := strings.TrimSpace(r.Values["new_vip_sender"])
		if q == "" {
			return renderToast("请先输入要搜索的联系人姓名或邮箱")
		}
		s.ContactQ = q
		return renderToast("正在展示「" + q + "」的通讯录候选")

	case strings.HasPrefix(r.Action, "pick_vip_sender:"):
		raw := strings.TrimPrefix(r.Action, "pick_vip_sender:")
		sid, sname, _ := strings.Cut(raw, "|")
		msg, err := postPref(map[string]any{"action": "vip_watch_sender", "sender_id": strings.TrimSpace(sid), "name": strings.TrimSpace(sname)})
		if err != nil {
			return renderToast("加入盯梢失败：" + err.Error())
		}
		s.ContactQ = ""
		return renderToast(msg)

	case r.Action == "search_ar_contact":
		q := strings.TrimSpace(r.Values["new_ar_sender"])
		if q == "" {
			return renderToast("请先输入要搜索的联系人姓名或邮箱")
		}
		s.ARContactQ = q
		return renderToast("正在展示「" + q + "」的通讯录候选")

	case strings.HasPrefix(r.Action, "pick_ar_sender:"):
		raw := strings.TrimPrefix(r.Action, "pick_ar_sender:")
		sid, sname, _ := strings.Cut(raw, "|")
		msg, err := postPref(map[string]any{"action": "always_review_sender", "sender_id": strings.TrimSpace(sid), "name": strings.TrimSpace(sname)})
		if err != nil {
			return renderToast("加入必审失败：" + err.Error())
		}
		s.ARContactQ = ""
		return renderToast(msg)

	case r.Action == "toggle_quiet_enabled", r.Action == "toggle_quiet_weekends", r.Action == "save_quiet_hours":
		inb, err := loadLive()
		if err != nil {
			return renderToast("读取免打扰状态失败：" + err.Error())
		}
		enabled := inb.QuietHoursEnabled
		weekends := inb.QuietWeekends
		startStr := nonEmpty(inb.QuietStart, "22:30")
		endStr := nonEmpty(inb.QuietEnd, "08:30")
		switch r.Action {
		case "toggle_quiet_enabled":
			enabled = switchTarget(r.Values, "quiet_enabled", !inb.QuietHoursEnabled)
		case "toggle_quiet_weekends":
			weekends = switchTarget(r.Values, "quiet_weekends", !inb.QuietWeekends)
		case "save_quiet_hours":
			if v := strings.TrimSpace(r.Values["quiet_start"]); v != "" {
				startStr = v
			}
			if v := strings.TrimSpace(r.Values["quiet_end"]); v != "" {
				endStr = v
			}
		}
		msg, err := postPref(map[string]any{
			"action":   "quiet_hours",
			"enabled":  enabled,
			"start":    startStr,
			"end":      endStr,
			"weekends": weekends,
		})
		if err != nil {
			return renderToast("保存免打扰失败：" + err.Error())
		}
		return renderToast(msg)

	case strings.HasPrefix(r.Action, "delete_style_example:"):
		sid := strings.TrimPrefix(r.Action, "delete_style_example:")
		var resp struct {
			Status string `json:"status"`
		}
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/styles", map[string]any{"action": "delete_example", "source_id": sid}, &resp); err != nil {
			return renderToast("删除样本失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已删除风格样本"))

	case r.Action == "clear_style_examples":
		var resp struct {
			Status string `json:"status"`
		}
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/styles", map[string]any{"action": "clear_examples"}, &resp); err != nil {
			return renderToast("清空样本失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已清空全部学习样本"))

	case r.Action == "add_style_rule":
		rule := strings.TrimSpace(r.Values["new_style_rule"])
		if rule == "" {
			return renderToast("请输入自定义风格规则")
		}
		var resp struct {
			Status string `json:"status"`
		}
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/styles", map[string]any{"action": "add_rule", "rule": rule}, &resp); err != nil {
			return renderToast("添加规则失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已添加自定义风格规则"))

	case strings.HasPrefix(r.Action, "delete_style_rule:"):
		idx, _ := strconv.Atoi(strings.TrimPrefix(r.Action, "delete_style_rule:"))
		var resp struct {
			Status string `json:"status"`
		}
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/styles", map[string]any{"action": "delete_rule", "index": idx}, &resp); err != nil {
			return renderToast("删除规则失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已删除风格规则"))

	case strings.HasPrefix(r.Action, "remove_ar_sender:"):
		sid := strings.TrimPrefix(r.Action, "remove_ar_sender:")
		msg, err := postPref(map[string]any{"action": "remove_always_review_sender", "sender_id": sid})
		if err != nil {
			return renderToast("移出失败：" + err.Error())
		}
		if s.OpenSender != "" {
			return popWithToast(msg)
		}
		return renderToast(msg)
	}

	r.State = ext.EncodeState(s)
	return nil, nil
}

func switchTarget(values map[string]string, name string, fallback bool) bool {
	if values == nil {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(values[name])) {
	case "true", "1":
		return true
	case "false", "0":
		return false
	default:
		return fallback
	}
}

func parsePickedChat(raw string) (chatID, chatName string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false
	}
	cid, cname, _ := strings.Cut(raw, "|")
	cid = strings.TrimSpace(cid)
	if !strings.HasPrefix(cid, "oc_") {
		return "", "", false
	}
	return cid, nonEmpty(strings.TrimSpace(cname), cid), true
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] < m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys
}

func maskOpenID(id string) string {
	s := strings.TrimSpace(id)
	if utf8.RuneCountInString(s) <= 12 {
		return s
	}
	r := []rune(s)
	return string(r[:6]) + "…" + string(r[len(r)-4:])
}

func boolLabel(b bool, yes, no string) string {
	if b {
		return yes
	}
	return no
}
