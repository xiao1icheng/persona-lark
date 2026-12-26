// Author: xiaolicheng
package main

import (
	"context"
	"fmt"
	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (a *app) buildVipConfigSections(ctx context.Context, r *ext.UIRequest, s vipRadarState, inb studioInboxResponse) []wire.Section {
	var sections []wire.Section

	// 1. Master switch + strategy form
	ctrlItems := []wire.Component{}
	if r.UIVersion >= 6 {
		ctrlItems = append(ctrlItems, wire.Component{
			Type:     wire.ComponentRow,
			Key:      "sw_vip_enabled",
			Title:    "开启老板全群需求与不满雷达",
			Subtitle: "每 20 秒静默扫描全群（无需拉 Bot 进群、未 @你 也能捕获）",
			Icon:     "bell",
			Control: &wire.RowControl{
				Kind:   wire.RowControlKindSwitch,
				Name:   "vip_enabled",
				On:     inb.VipWatchEnabled,
				Action: wire.Action{ID: "toggle_vip_enabled"},
			},
		})
	} else {
		lbl := "开启老板全群雷达"
		if inb.VipWatchEnabled {
			lbl = "关闭老板全群雷达"
		}
		ctrlItems = append(ctrlItems, wire.Component{Type: wire.ComponentButton, Title: lbl, Action: &wire.Action{ID: "toggle_vip_enabled"}})
	}

	urgVal := strconv.Itoa(inb.VipUrgentAfterMin)
	urgChoices := []wire.Choice{
		{Value: "0", Title: "关闭自动加急"},
		{Value: "5", Title: "超时 5 分钟应用内加急"},
		{Value: "10", Title: "超时 10 分钟应用内加急（推荐）"},
		{Value: "15", Title: "超时 15 分钟应用内加急"},
		{Value: "30", Title: "超时 30 分钟应用内加急"},
	}
	switch urgVal {
	case "0", "5", "10", "15", "30":
	default:
		if inb.VipUrgentAfterMin > 0 {
			urgChoices = append(urgChoices, wire.Choice{Value: urgVal, Title: fmt.Sprintf("超时 %d 分钟应用内加急", inb.VipUrgentAfterMin)})
		} else {
			urgVal = "10"
		}
	}
	ctrlItems = append(ctrlItems,
		wire.Component{
			Type:    wire.ComponentField,
			Name:    "vip_urgent_min",
			Label:   "P0 未回复自动加急 DING",
			Kind:    wire.FieldKindChoice,
			Value:   urgVal,
			Choices: urgChoices,
		},
		wire.Component{
			Type:        wire.ComponentField,
			Name:        "vip_topics",
			Label:       "重点关注业务关键词（逗号分隔，提升 P0 命中准确度）",
			Kind:        wire.FieldKindText,
			Value:       clipRunes(inb.VipFocusTopics, 1950),
			Placeholder: "例如：OP, Odoo, Ticket, 财务, 资产",
		},
		wire.Component{
			Type:        wire.ComponentField,
			Name:        "vip_bot_profile",
			Label:       "独立提醒 Bot Profile（可选，留空复用默认提醒通道）",
			Kind:        wire.FieldKindText,
			Value:       clipRunes(inb.VipAlertBotProfile, 200),
			Placeholder: "留空即复用默认提醒通道",
		},
		wire.Component{
			Type:   wire.ComponentButton,
			Title:  "保存雷达策略",
			Action: &wire.Action{ID: "save_vip_strategy", Submit: true},
		},
	)
	sections = append(sections, wire.Section{Title: "雷达开关与策略", Icon: sectionIcon(r, "bell"), Items: ctrlItems})

	// 2. Watched VIP senders
	senderKeys := sortedKeys(inb.VipWatchSenders)
	senderItems := make([]wire.Component, 0, len(senderKeys)+3)
	for _, sid := range senderKeys {
		sname := nonEmpty(inb.VipWatchSenders[sid], maskOpenID(sid))
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "vip_sender:" + sid,
			Title:    sname,
			Subtitle: maskOpenID(sid),
			Avatar:   initialsAvatar(sname),
			Badge:    &wire.Badge{Text: "盯梢中", Tone: wire.ToneDanger},
			Action:   ext.Open("open_sender:"+sid, "", vipRadarState{Tab: s.Tab, OpenSender: sid}, sname),
		}
		if r.UIVersion >= 6 {
			row.Actions = []wire.RowAction{{
				Title:  "移出雷达",
				Role:   wire.ButtonRoleDestructive,
				Swipe:  true,
				Action: wire.Action{ID: "remove_vip_sender:" + sid, Confirm: "确认将 " + sname + " 移出老板全群雷达？"},
			}}
		}
		senderItems = append(senderItems, row)
	}
	if len(senderKeys) == 0 {
		senderItems = append(senderItems, wire.Component{Type: wire.ComponentEmpty, Title: "尚未添加重点盯梢人", Subtitle: "可下方直接输入 open_id 或点击「从必审名单同步」。", Icon: "person"})
	}
	senderItems = append(senderItems,
		wire.Component{
			Type:        wire.ComponentField,
			Name:        "new_vip_sender",
			Label:       "新增重点关注人（按姓名/邮箱搜通讯录，或直填 ou_...）",
			Kind:        wire.FieldKindText,
			Value:       clipRunes(s.ContactQ, 80),
			Placeholder: "输入姓名/邮箱后点「搜通讯录」，或填 ou_... 点「直接添加」",
		},
		wire.Component{Type: wire.ComponentButton, Title: "搜通讯录选人", Action: &wire.Action{ID: "search_vip_contact", Submit: true}},
		wire.Component{Type: wire.ComponentButton, Title: "直接添加盯梢", Action: &wire.Action{ID: "add_vip_sender", Submit: true}},
		wire.Component{Type: wire.ComponentButton, Title: "从必审名单一键同步", Action: &wire.Action{ID: "sync_vip_always_review"}},
	)
	if strings.TrimSpace(s.ContactQ) != "" {
		var cResp studioContactsResponse
		_ = a.callStudioAPI(ctx, http.MethodGet, "/api/inbox/contacts?q="+url.QueryEscape(s.ContactQ), nil, &cResp)
		addedCand := 0
		for i, u := range cResp.Users {
			if i >= 8 || !strings.HasPrefix(u.OpenID, "ou_") {
				continue
			}
			if _, exists := inb.VipWatchSenders[u.OpenID]; exists {
				continue
			}
			addedCand++
			subParts := []string{maskOpenID(u.OpenID)}
			if u.Department != "" {
				subParts = append(subParts, clipRunes(u.Department, 32))
			} else if u.EnterpriseEmail != "" {
				subParts = append(subParts, clipRunes(u.EnterpriseEmail, 36))
			}
			badge := &wire.Badge{Text: "点击加入", Tone: wire.TonePositive}
			if u.HasChatted {
				badge = &wire.Badge{Text: "聊过 · 加入", Tone: wire.TonePositive}
			}
			uname := nonEmpty(u.Name, maskOpenID(u.OpenID))
			senderItems = append(senderItems, wire.Component{
				Type:     wire.ComponentRow,
				Key:      "vip_pick:" + u.OpenID,
				Title:    uname,
				Subtitle: strings.Join(subParts, " · "),
				Avatar:   initialsAvatar(uname),
				Badge:    badge,
				Action:   &wire.Action{ID: "pick_vip_sender:" + u.OpenID + "|" + clipRunes(uname, 40)},
			})
		}
		if addedCand == 0 {
			senderItems = append(senderItems, wire.Component{
				Type:  wire.ComponentText,
				Style: wire.TextStyleSecondary,
				Text:  fmt.Sprintf("未找到可添加的「%s」候选人（或已在盯梢名单中）。", s.ContactQ),
			})
		}
	}
	sections = append(sections, wire.Section{Title: fmt.Sprintf("重点盯梢名单（%d 人）", len(senderKeys)), Icon: sectionIcon(r, "person"), Items: senderItems})

	// 3. Excluded group chats (with live Lark group picker!)
	mutedKeys := sortedKeys(inb.VipWatchMutedChats)
	chatItems := make([]wire.Component, 0, len(mutedKeys)+3)
	for _, cid := range mutedKeys {
		cname := nonEmpty(inb.VipWatchMutedChats[cid], cid)
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "vip_muted:" + cid,
			Title:    cname,
			Subtitle: "已排除老板雷达（常规 @我 仍生效）",
			Icon:     "pause",
			Badge:    &wire.Badge{Text: "已屏蔽", Tone: wire.ToneNeutral},
			Action:   ext.Open("open_chat:vip_muted:"+cid, "", vipRadarState{Tab: s.Tab, OpenChat: "vip_muted:" + cid}, cname),
		}
		if r.UIVersion >= 6 {
			row.Actions = []wire.RowAction{{
				Title:  "恢复监控",
				Swipe:  true,
				Action: wire.Action{ID: "unmute_vip_chat:" + cid},
			}}
		}
		chatItems = append(chatItems, row)
	}
	var chatsResp studioChatsResponse
	_ = a.callStudioAPI(ctx, http.MethodGet, "/api/inbox/chats", nil, &chatsResp)
	var chatChoices []wire.Choice
	chatChoices = append(chatChoices, wire.Choice{Value: "", Title: "请选择要屏蔽的群聊…"})
	for _, ch := range chatsResp.Chats {
		if _, already := inb.VipWatchMutedChats[ch.ChatID]; already {
			continue
		}
		lbl := nonEmpty(strings.TrimSpace(ch.Name), ch.ChatID)
		chatChoices = append(chatChoices, wire.Choice{Value: ch.ChatID + "|" + lbl, Title: lbl})
	}
	if len(chatChoices) > 1 {
		chatItems = append(chatItems,
			wire.Component{
				Type:    wire.ComponentField,
				Name:    "pick_mute_vip_chat",
				Label:   "屏蔽指定群聊（默认盯你在的全部群）",
				Kind:    wire.FieldKindChoice,
				Value:   "",
				Choices: chatChoices,
			},
			wire.Component{Type: wire.ComponentButton, Title: "屏蔽所选群雷达", Action: &wire.Action{ID: "mute_vip_chat_pick", Submit: true}},
		)
	} else if len(mutedKeys) == 0 {
		chatItems = append(chatItems, wire.Component{
			Type:  wire.ComponentText,
			Style: wire.TextStyleSecondary,
			Text:  "当前默认覆盖你所在的所有群聊；如需排除某个纯闲聊群，可在下拉选择或收到该群消息后一键屏蔽。",
		})
	}
	sections = append(sections, wire.Section{
		Title:  "群聊范围（默认全群覆盖）",
		Icon:   sectionIcon(r, "chat"),
		Footer: "只用排除纯闲聊或大公告群；其他你所在的群都会自动纳入扫描。",
		Items:  chatItems,
	})

	// 4. Recent 48h P2 folded audit list
	foldedItems := make([]wire.Component, 0, 10)
	for i, f := range inb.VipFoldedRecent {
		if i >= 10 {
			break
		}
		title := nonEmpty(f.ChatName, nonEmpty(f.ChatID, "群聊")) + " · " + nonEmpty(f.SenderName, "联系人")
		sub := clipRunes(nonEmpty(f.Preview, "（无文本）"), 64)
		if t := shortClock(f.FoldedAt); t != "" {
			sub += " · " + t
		}
		foldedItems = append(foldedItems, wire.Component{
			Type:     wire.ComponentRow,
			Key:      "folded:" + nonEmpty(f.MessageID, strconv.Itoa(i)),
			Title:    title,
			Subtitle: sub,
			Icon:     "check",
			Badge:    &wire.Badge{Text: "P2 折叠", Tone: wire.ToneNeutral},
		})
	}
	if len(foldedItems) == 0 {
		foldedItems = append(foldedItems, wire.Component{Type: wire.ComponentEmpty, Title: "近 48 小时暂无静默折叠记录", Icon: "check"})
	}
	foldedSec := wire.Section{
		Title: fmt.Sprintf("近 48 小时已折叠闲聊/确认（%d 条）", len(inb.VipFoldedRecent)),
		Icon:  sectionIcon(r, "list"),
		Items: foldedItems,
	}
	if r.UIVersion >= 18 {
		foldedSec.Collapsible = wire.SectionFoldFlagTrue
		foldedSec.Collapsed = wire.SectionFoldFlagTrue
	}
	sections = append(sections, foldedSec)

	return sections
}

func (a *app) buildRulesSections(ctx context.Context, r *ext.UIRequest, s vipRadarState, inb studioInboxResponse) []wire.Section {
	skipAtAll := inb.GroupSkipAtAll == nil || *inb.GroupSkipAtAll
	autoNotice := inb.AutoReplyNotice == nil || *inb.AutoReplyNotice

	var swItems []wire.Component
	addSwitch := func(key, name, title, sub, icon, actID string, on bool) {
		if r.UIVersion >= 6 {
			swItems = append(swItems, wire.Component{
				Type:     wire.ComponentRow,
				Key:      key,
				Title:    title,
				Subtitle: sub,
				Icon:     icon,
				Control: &wire.RowControl{
					Kind:   wire.RowControlKindSwitch,
					Name:   name,
					On:     on,
					Action: wire.Action{ID: actID},
				},
			})
		} else {
			prefix := "开启"
			if on {
				prefix = "关闭"
			}
			swItems = append(swItems, wire.Component{Type: wire.ComponentButton, Title: prefix + "：" + title, Action: &wire.Action{ID: actID}})
		}
	}
	addSwitch("sw_running", "rule_running", "消息监控总开关", "关闭后暂停私聊、群 @我 与老板雷达扫描", "power", "toggle_running", !inb.Paused)
	addSwitch("sw_group_at", "rule_group_at", "群聊 @我 实时拟稿", "有人在群里 @你 时自动生成确认草稿", "chat", "toggle_group_at", inb.GroupAtMe)
	addSwitch("sw_skip_all", "rule_skip_all", "过滤 @所有人 群广播", "忽略全员公告，避免无效打扰", "bell", "toggle_skip_all", skipAtAll)
	addSwitch("sw_focus_mode", "rule_focus_mode", "群聊 @我 仅核心群实时弹卡", "非核心群改走早晚间定时汇总", "star", "toggle_focus_mode", inb.GroupFocusMode)
	addSwitch("sw_auto_reply", "rule_auto_reply", "私聊低风险智能直回", "仅限低风险日常私聊；群聊与必审联系人绝不直回", "bolt", "toggle_auto_reply", inb.AutoReply)
	addSwitch("sw_auto_notice", "rule_auto_notice", "直回后发飞书极简回执", "自动直回完成后给你发一条留痕提示", "mail", "toggle_auto_notice", autoNotice)

	ackMode := inb.GroupAckMode
	if ackMode == "" {
		if inb.AutoReply {
			ackMode = "react"
		} else {
			ackMode = "manual"
		}
	}
	ackItems := []wire.Component{
		{
			Type:  wire.ComponentField,
			Name:  "group_ack_mode",
			Label: "群聊 @我 纯确认短消息（如「好的」「收到」「正在看」）",
			Kind:  wire.FieldKindChoice,
			Value: ackMode,
			Choices: []wire.Choice{
				{Value: "react", Title: "自动点 OK 表情（0 LLM · 不刷群聊）"},
				{Value: "reply", Title: "极短礼貌直回（0 LLM · 如「好，辛苦了」）"},
				{Value: "manual", Title: "全部人工审核确认"},
			},
		},
		{Type: wire.ComponentButton, Title: "保存处理方式", Action: &wire.Action{ID: "save_ack_mode", Submit: true}},
	}

	// Core & muted groups picker
	var chatsResp studioChatsResponse
	_ = a.callStudioAPI(ctx, http.MethodGet, "/api/inbox/chats", nil, &chatsResp)
	var groupItems []wire.Component
	for _, cid := range sortedKeys(inb.FocusChats) {
		cname := nonEmpty(inb.FocusChats[cid], cid)
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "focus:" + cid,
			Title:    cname,
			Subtitle: "核心群白名单",
			Icon:     "star",
			Badge:    &wire.Badge{Text: "核心群", Tone: wire.TonePositive},
			Action:   ext.Open("open_chat:focus:"+cid, "", vipRadarState{Tab: s.Tab, OpenChat: "focus:" + cid}, cname),
		}
		if r.UIVersion >= 6 {
			row.Actions = []wire.RowAction{{Title: "移出核心群", Swipe: true, Action: wire.Action{ID: "unfocus_chat:" + cid}}}
		}
		groupItems = append(groupItems, row)
	}
	for _, cid := range sortedKeys(inb.MutedChats) {
		cname := nonEmpty(inb.MutedChats[cid], cid)
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "muted:" + cid,
			Title:    cname,
			Subtitle: "已静音（不再推送常规草稿）",
			Icon:     "pause",
			Badge:    &wire.Badge{Text: "已静音", Tone: wire.ToneNeutral},
			Action:   ext.Open("open_chat:muted:"+cid, "", vipRadarState{Tab: s.Tab, OpenChat: "muted:" + cid}, cname),
		}
		if r.UIVersion >= 6 {
			row.Actions = []wire.RowAction{{Title: "取消静音", Swipe: true, Action: wire.Action{ID: "unmute_chat:" + cid}}}
		}
		groupItems = append(groupItems, row)
	}
	if len(chatsResp.Chats) > 0 {
		choices := []wire.Choice{{Value: "", Title: "选择 Lark 群聊…"}}
		for _, ch := range chatsResp.Chats {
			lbl := nonEmpty(ch.Name, ch.ChatID)
			choices = append(choices, wire.Choice{Value: ch.ChatID + "|" + lbl, Title: lbl})
		}
		groupItems = append(groupItems,
			wire.Component{Type: wire.ComponentField, Name: "pick_group_chat", Label: "快速管理群聊", Kind: wire.FieldKindChoice, Value: "", Choices: choices},
			wire.Component{Type: wire.ComponentButton, Title: "设为核心群", Action: &wire.Action{ID: "pick_focus_chat", Submit: true}},
			wire.Component{Type: wire.ComponentButton, Title: "设为静音群", Action: &wire.Action{ID: "pick_mute_chat", Submit: true}},
		)
	} else if len(groupItems) == 0 {
		groupItems = append(groupItems, wire.Component{Type: wire.ComponentEmpty, Title: "暂无单独配置的核心群或静音群", Subtitle: "待群列表同步后可在此下拉选择。", Icon: "chat"})
	}

	// Always-review senders
	arKeys := sortedKeys(inb.AlwaysReviewSenders)
	arItems := make([]wire.Component, 0, len(arKeys)+2)
	for _, sid := range arKeys {
		sname := nonEmpty(inb.AlwaysReviewSenders[sid], maskOpenID(sid))
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "ar:" + sid,
			Title:    sname,
			Subtitle: maskOpenID(sid),
			Avatar:   initialsAvatar(sname),
			Badge:    &wire.Badge{Text: "必审", Tone: wire.ToneCaution},
			Action:   ext.Open("open_sender:ar:"+sid, "", vipRadarState{Tab: s.Tab, OpenSender: "ar:" + sid}, sname),
		}
		if r.UIVersion >= 6 {
			row.Actions = []wire.RowAction{{
				Title:  "移出必审",
				Role:   wire.ButtonRoleDestructive,
				Swipe:  true,
				Action: wire.Action{ID: "remove_ar_sender:" + sid, Confirm: "确认移出必审名单？"},
			}}
		}
		arItems = append(arItems, row)
	}
	arItems = append(arItems,
		wire.Component{
			Type:        wire.ComponentField,
			Name:        "new_ar_sender",
			Label:       "新增必审联系人（搜姓名/邮箱或填 ou_...）",
			Kind:        wire.FieldKindText,
			Value:       clipRunes(s.ARContactQ, 80),
			Placeholder: "输入姓名/邮箱点「搜通讯录」，或直填 ou_...",
		},
		wire.Component{Type: wire.ComponentButton, Title: "搜通讯录选必审", Action: &wire.Action{ID: "search_ar_contact", Submit: true}},
		wire.Component{Type: wire.ComponentButton, Title: "直接添加必审", Action: &wire.Action{ID: "add_ar_sender", Submit: true}},
	)
	if strings.TrimSpace(s.ARContactQ) != "" {
		var cResp studioContactsResponse
		_ = a.callStudioAPI(ctx, http.MethodGet, "/api/inbox/contacts?q="+url.QueryEscape(s.ARContactQ), nil, &cResp)
		addedAR := 0
		for i, u := range cResp.Users {
			if i >= 6 || !strings.HasPrefix(u.OpenID, "ou_") {
				continue
			}
			if _, exists := inb.AlwaysReviewSenders[u.OpenID]; exists {
				continue
			}
			addedAR++
			uname := nonEmpty(u.Name, maskOpenID(u.OpenID))
			sub := maskOpenID(u.OpenID)
			if u.Department != "" {
				sub += " · " + clipRunes(u.Department, 30)
			}
			arItems = append(arItems, wire.Component{
				Type:     wire.ComponentRow,
				Key:      "ar_pick:" + u.OpenID,
				Title:    uname,
				Subtitle: sub,
				Avatar:   initialsAvatar(uname),
				Badge:    &wire.Badge{Text: "加入必审", Tone: wire.ToneCaution},
				Action:   &wire.Action{ID: "pick_ar_sender:" + u.OpenID + "|" + clipRunes(uname, 40)},
			})
		}
		if addedAR == 0 {
			arItems = append(arItems, wire.Component{
				Type:  wire.ComponentText,
				Style: wire.TextStyleSecondary,
				Text:  fmt.Sprintf("未找到可添加的「%s」必审候选人。", s.ARContactQ),
			})
		}
	}

	// Quiet Hours section (only P0 VIP & critical incidents penetrate!)
	qStart := nonEmpty(inb.QuietStart, "22:30")
	qEnd := nonEmpty(inb.QuietEnd, "08:30")
	timeKind := wire.FieldKindText
	if r.UIVersion >= 6 {
		timeKind = wire.FieldKindTime
	}
	var quietItems []wire.Component
	if r.UIVersion >= 6 {
		quietItems = append(quietItems,
			wire.Component{
				Type:     wire.ComponentRow,
				Key:      "sw_quiet_enabled",
				Title:    "开启夜间 / 休息免打扰",
				Subtitle: "时段内普通消息静默暂存不弹飞书卡，仅老板 P0 与故障词穿透",
				Icon:     "moon",
				Control: &wire.RowControl{
					Kind:   wire.RowControlKindSwitch,
					Name:   "quiet_enabled",
					On:     inb.QuietHoursEnabled,
					Action: wire.Action{ID: "toggle_quiet_enabled"},
				},
			},
			wire.Component{
				Type:     wire.ComponentRow,
				Key:      "sw_quiet_weekends",
				Title:    "周末全天免打扰",
				Subtitle: "周六/周日全天静默普通消息（仍保留老板 P0 穿透）",
				Icon:     "calendar",
				Control: &wire.RowControl{
					Kind:   wire.RowControlKindSwitch,
					Name:   "quiet_weekends",
					On:     inb.QuietWeekends,
					Action: wire.Action{ID: "toggle_quiet_weekends"},
				},
			},
		)
	} else {
		qlbl := "开启免打扰时段"
		if inb.QuietHoursEnabled {
			qlbl = "关闭免打扰时段"
		}
		quietItems = append(quietItems, wire.Component{Type: wire.ComponentButton, Title: qlbl, Action: &wire.Action{ID: "toggle_quiet_enabled"}})
	}
	quietItems = append(quietItems,
		wire.Component{Type: wire.ComponentField, Name: "quiet_start", Label: "免打扰开始时间（24 小时制）", Kind: timeKind, Value: qStart, Placeholder: "22:30"},
		wire.Component{Type: wire.ComponentField, Name: "quiet_end", Label: "免打扰结束时间（24 小时制）", Kind: timeKind, Value: qEnd, Placeholder: "08:30"},
		wire.Component{Type: wire.ComponentButton, Title: "保存免打扰时段", Action: &wire.Action{ID: "save_quiet_hours", Submit: true}},
	)

	// Local Style Self-Learning Manager (collapsible on v18!)
	var stylesResp studioStylesResponse
	_ = a.callStudioAPI(ctx, http.MethodGet, "/api/inbox/styles", nil, &stylesResp)
	styleItems := []wire.Component{}
	for idx, rule := range stylesResp.CustomRules {
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      fmt.Sprintf("style_rule:%d", idx),
			Title:    nonEmpty(rule, "自定义规则"),
			Subtitle: "永久生效的自定义回复语气规则",
			Icon:     "tag",
			Badge:    &wire.Badge{Text: "自定义规则", Tone: wire.TonePositive},
			Action:   &wire.Action{ID: fmt.Sprintf("delete_style_rule:%d", idx), Confirm: "确认删除该条风格规则？"},
		}
		styleItems = append(styleItems, row)
	}
	for i, ex := range stylesResp.Examples {
		if i >= 12 {
			break
		}
		title := clipRunes(nonEmpty(ex.OwnerReply, "(空)"), 56)
		sub := "对方：" + clipRunes(nonEmpty(ex.Incoming, "…"), 42)
		if ex.AIDraft != "" {
			sub += " · 原稿：" + clipRunes(ex.AIDraft, 36)
		}
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "style_ex:" + nonEmpty(ex.SourceID, strconv.Itoa(i)),
			Title:    title,
			Subtitle: sub,
			Icon:     "edit",
			Badge:    &wire.Badge{Text: "学习样本", Tone: wire.ToneNeutral},
			Action:   &wire.Action{ID: "delete_style_example:" + ex.SourceID, Confirm: "删除这条风格样本后，后续拟稿不再参考它，确认删除？"},
		}
		if r.UIVersion >= 6 && ex.SourceID != "" {
			row.Actions = []wire.RowAction{{
				Title:  "删除坏样本",
				Role:   wire.ButtonRoleDestructive,
				Swipe:  true,
				Action: wire.Action{ID: "delete_style_example:" + ex.SourceID, Confirm: "确认删除这条风格样本？"},
			}}
		}
		styleItems = append(styleItems, row)
	}
	if len(stylesResp.Examples) == 0 && len(stylesResp.CustomRules) == 0 {
		styleItems = append(styleItems, wire.Component{
			Type:     wire.ComponentEmpty,
			Title:    "暂无已学习的风格样本",
			Subtitle: "当你在卡片或此处微调回复并发送后，系统会自动脱敏学习你的语气习惯。",
			Icon:     "edit",
		})
	}
	styleItems = append(styleItems,
		wire.Component{
			Type:        wire.ComponentField,
			Name:        "new_style_rule",
			Label:       "新增自定义回复风格规则（最多 6 条）",
			Kind:        wire.FieldKindText,
			Placeholder: "例如：回复不超过两句话，少用感叹号，直接给结论",
		},
		wire.Component{Type: wire.ComponentButton, Title: "添加风格规则", Action: &wire.Action{ID: "add_style_rule", Submit: true}},
	)
	if len(stylesResp.Examples) > 0 {
		styleItems = append(styleItems, wire.Component{
			Type:   wire.ComponentButton,
			Title:  "清空全部学习样本",
			Role:   wire.ButtonRoleDestructive,
			Action: &wire.Action{ID: "clear_style_examples", Confirm: "确认清空全部本地风格学习样本（自定义规则保留）？"},
		})
	}
	styleSec := wire.Section{
		Title:  fmt.Sprintf("本地风格自学习（%d 样本 · %d 规则）", len(stylesResp.Examples), len(stylesResp.CustomRules)),
		Icon:   sectionIcon(r, "edit"),
		Footer: fmt.Sprintf("当前综合采纳率 %.1f%%；点击或左滑任意学歪的样本即可删除。", stylesResp.Summary.AdoptionRatePct),
		Items:  styleItems,
	}
	if r.UIVersion >= 18 {
		styleSec.Collapsible = wire.SectionFoldFlagTrue
		styleSec.Collapsed = wire.SectionFoldFlagTrue
	}

	swSec := wire.Section{Title: "开关与自动化规则", Icon: sectionIcon(r, "settings"), Items: swItems}
	if r.UIVersion >= 8 {
		swSec.Columns = 2
	}
	return []wire.Section{
		swSec,
		{Title: "免打扰时段（Quiet Hours）", Icon: sectionIcon(r, "moon"), Footer: "跨午夜（如 22:30 → 08:30）自动生效；仅老板 P0 与生产异常词穿透提醒。", Items: quietItems},
		{Title: "群纯确认策略", Icon: sectionIcon(r, "check"), Items: ackItems},
		{Title: "核心群与静音群", Icon: sectionIcon(r, "chat"), Items: groupItems},
		{Title: fmt.Sprintf("必审联系人保护名单（%d 人）", len(arKeys)), Icon: sectionIcon(r, "lock"), Items: arItems},
		styleSec,
	}
}
