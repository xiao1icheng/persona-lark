// Author: xiaolicheng
package main

import (
	"fmt"
	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
	"strings"
)

func (a *app) vipDraftDetailView(r *ext.UIRequest, s vipRadarState, inb studioInboxResponse) *wire.View {
	var target *studioDraft
	for i := range inb.Drafts {
		if inb.Drafts[i].Key == s.OpenDraft {
			cp := inb.Drafts[i]
			target = &cp
			break
		}
	}
	if target == nil {
		items := []wire.Component{{Type: wire.ComponentEmpty, Title: "该条消息已处理或过期", Icon: "info"}}
		if r.UIVersion < 3 {
			items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回列表", Action: &wire.Action{ID: "back"}})
		}
		return &wire.View{Title: "消息详情", State: ext.EncodeState(s), NoCache: true, Sections: []wire.Section{{Items: items}}}
	}

	var badges []wire.Badge
	switch {
	case target.IsVipRadar && target.VipPriority == "P0":
		badges = append(badges, wire.Badge{Text: "P0 老板反馈", Tone: wire.ToneDanger})
	case target.IsVipRadar:
		badges = append(badges, wire.Badge{Text: "P1 老板动态", Tone: wire.ToneCaution})
	case target.ChatType == "group":
		badges = append(badges, wire.Badge{Text: "群聊 @我", Tone: wire.ToneCaution})
	default:
		badges = append(badges, wire.Badge{Text: "个人私聊", Tone: wire.ToneNeutral})
	}
	if len(target.Attachments) > 0 {
		badges = append(badges, wire.Badge{Text: "含 " + strings.Join(target.Attachments, "/"), Tone: wire.ToneCaution})
	}
	if target.IsVipRadar && target.VipPriority == "P0" && target.Status == "pending" {
		if t := shortClock(target.UrgentSentAt); t != "" {
			badges = append(badges, wire.Badge{Text: "已加急 " + t, Tone: wire.ToneDanger})
		} else if t := shortClock(target.UrgentDueAt); t != "" {
			badges = append(badges, wire.Badge{Text: t + " 自动加急", Tone: wire.ToneCaution})
		}
	}
	if !isPendingDraft(*target) {
		badges = append(badges, wire.Badge{Text: clipRunes(target.Status, 14), Tone: wire.TonePositive})
	}

	facts := []wire.Fact{}
	if t := shortClock(target.Created); t != "" {
		facts = append(facts, wire.Fact{Label: "时间", Value: t, Icon: "clock"})
	}
	if target.ChatName != "" {
		facts = append(facts, wire.Fact{Label: "所在群", Value: target.ChatName, Icon: "chat"})
	} else {
		facts = append(facts, wire.Fact{Label: "类型", Value: "一对一私聊", Icon: "person"})
	}
	if target.TaskCreated != "" {
		facts = append(facts, wire.Fact{Label: "待办", Value: "已创建", Icon: "check"})
	}
	if target.DispatchedSession != "" {
		facts = append(facts, wire.Fact{Label: "总管排查", Value: "会话 " + clipRunes(target.DispatchedSession, 24), Icon: "robot"})
	}

	displayName := nonEmpty(target.Name, nonEmpty(target.ChatName, "未知会话"))
	headItems := []wire.Component{}
	if r.UIVersion >= 4 {
		headItems = append(headItems, wire.Component{
			Type:   wire.ComponentHeader,
			Title:  displayName,
			Avatar: initialsAvatar(displayName),
			Badges: badges,
			Facts:  facts,
		})
	} else {
		headItems = append(headItems, wire.Component{Type: wire.ComponentText, Style: wire.TextStyleBody, Text: displayName})
	}
	if target.IsVipRadar && strings.TrimSpace(target.VipSummary) != "" {
		headItems = append(headItems,
			wire.Component{Type: wire.ComponentText, Style: wire.TextStyleHeadline, Text: "雷达研判提炼"},
			wire.Component{Type: wire.ComponentText, Style: wire.TextStyleBody, Text: clipRunes(strings.TrimSpace(target.VipSummary), 1200)},
		)
	}
	headItems = append(headItems,
		wire.Component{Type: wire.ComponentText, Style: wire.TextStyleHeadline, Text: "对方原话"},
		wire.Component{Type: wire.ComponentText, Style: wire.TextStyleBody, Text: clipRunes(nonEmpty(strings.TrimSpace(target.Preview), "（无文本内容）"), 2000)},
	)
	if strings.TrimSpace(target.Evidence) != "" {
		headItems = append(headItems,
			wire.Component{Type: wire.ComponentText, Style: wire.TextStyleSecondary, Text: "核对依据（仅你可见）：" + clipRunes(strings.TrimSpace(target.Evidence), 1200)},
		)
	}
	if target.ChatType == "group" {
		if link := a.chatAppLink(target.Chat); link != "" {
			headItems = append(headItems, wire.Component{Type: wire.ComponentLink, Title: "在 Lark 中打开原群查看完整上下文", URL: link})
		}
	}

	sections := []wire.Section{{Items: headItems}}

	if target.Status == "pending" || target.Status == "snoozed" {
		clippedReply := clipRunes(target.Reply, 1950)
		var replyItems []wire.Component
		if r.UIVersion >= 4 {
			replyItems = []wire.Component{{
				Type:        wire.ComponentComposer,
				Name:        "reply_text",
				Value:       clippedReply,
				Placeholder: "直接发送或微调回复内容，发送时自动以本人身份发出…",
				Buttons: []wire.ComposerButton{
					{
						Title:  "发送回复",
						Tone:   wire.TonePositive,
						Action: wire.Action{ID: "draft_send", Submit: true},
					},
					{
						Title:  "精简重拟",
						Action: wire.Action{ID: "draft_choice:redraft_short"},
					},
					{
						Title:  "转 @fast 查证",
						Action: wire.Action{ID: "draft_choice:investigate"},
					},
					{
						Title:  "忽略",
						Tone:   wire.ToneDanger,
						Action: wire.Action{ID: "draft_choice:skip", Confirm: "确认忽略这条消息？"},
					},
				},
			}}
		} else {
			replyItems = []wire.Component{
				{
					Type:        wire.ComponentField,
					Name:        "reply_text",
					Label:       "回复正文（可直接微调）",
					Kind:        wire.FieldKindText,
					Value:       clippedReply,
					Placeholder: "输入或微调要回复的内容…",
				},
				{Type: wire.ComponentButton, Title: "发送回复", Action: &wire.Action{ID: "draft_send", Submit: true}},
				{Type: wire.ComponentButton, Title: "精简重拟", Action: &wire.Action{ID: "draft_choice:redraft_short"}},
				{Type: wire.ComponentButton, Title: "忽略此条", Role: wire.ButtonRoleDestructive, Action: &wire.Action{ID: "draft_choice:skip", Confirm: "确认忽略这条消息？"}},
			}
		}
		sections = append(sections, wire.Section{
			Title:  "回复正文",
			Icon:   sectionIcon(r, "edit"),
			Footer: "已自动合并「确认发送 / 修改并发送」：未改动直接发原稿，改过字自动按修改稿发送。",
			Items:  replyItems,
		})

		moreItems := []wire.Component{
			{
				Type:      wire.ComponentRow,
				Key:       "act_dispatch_persona",
				Title:     "转 Persona 总管开工排查",
				Subtitle:  "带原话、摘要与附件自动拉起新会话，先只读定位根因再汇报",
				Icon:      "robot",
				IconColor: rowIconColor(r, wire.ColorBlue),
				Action:    &wire.Action{ID: "draft_dispatch_persona", Confirm: "将此条消息的原话与摘要发给 Persona 总管新建会话排查？"},
			},
			{
				Type:      wire.ComponentRow,
				Key:       "act_enqueue_task",
				Title:     "加入待执行任务队列",
				Subtitle:  "带原话与摘要收入「任务队列看板」按并发顺序自动推进，不硬顶当前槽位",
				Icon:      "list",
				IconColor: rowIconColor(r, wire.ColorGreen),
				Action:    &wire.Action{ID: "draft_enqueue_task"},
			},
			{
				Type:     wire.ComponentRow,
				Key:      "act_redraft_alt",
				Title:    "换一档模型重新拟稿",
				Subtitle: "用不同推理档位生成替代话术",
				Icon:     "refresh",
				Action:   &wire.Action{ID: "draft_choice:redraft_alt"},
			},
			{
				Type:     wire.ComponentRow,
				Key:      "act_todo",
				Title:    "记为跟进待办",
				Subtitle: "同步加入本机待跟进清单",
				Icon:     "check",
				Action:   &wire.Action{ID: "draft_choice:todo"},
			},
			{
				Type:     wire.ComponentRow,
				Key:      "act_snooze",
				Title:    "30 分钟后再提醒",
				Subtitle: "暂缓处理，P0 自动加急计时也会同步顺延",
				Icon:     "clock",
				Action:   &wire.Action{ID: "draft_choice:snooze_30m"},
			},
		}
		sections = append(sections, wire.Section{
			Title: "更多处理",
			Icon:  sectionIcon(r, "list"),
			Items: moreItems,
		})
	} else {
		sections = append(sections, wire.Section{
			Title: "当前状态",
			Items: []wire.Component{{Type: wire.ComponentText, Text: nonEmpty(target.Status, "已处理")}},
		})
	}

	// Clean native switch rows for contact/chat preferences (tucked neatly at bottom of detail view).
	var prefItems []wire.Component
	if strings.HasPrefix(target.SenderID, "ou_") {
		_, isVip := inb.VipWatchSenders[target.SenderID]
		_, isAR := inb.AlwaysReviewSenders[target.SenderID]
		if r.UIVersion >= 6 {
			prefItems = append(prefItems,
				wire.Component{
					Type:     wire.ComponentRow,
					Key:      "sw_detail_vip",
					Title:    "纳入老板全群雷达",
					Subtitle: "在所有群里未 @你 也会隐身研判并推送",
					Icon:     "bell",
					Control: &wire.RowControl{
						Kind:   wire.RowControlKindSwitch,
						Name:   "detail_vip",
						On:     isVip,
						Action: wire.Action{ID: "detail_toggle_vip"},
					},
				},
				wire.Component{
					Type:     wire.ComponentRow,
					Key:      "sw_detail_ar",
					Title:    "必审联系人保护",
					Subtitle: "绝不触发自动直回，始终人工确认",
					Icon:     "lock",
					Control: &wire.RowControl{
						Kind:   wire.RowControlKindSwitch,
						Name:   "detail_ar",
						On:     isAR,
						Action: wire.Action{ID: "detail_toggle_ar"},
					},
				},
			)
		} else {
			vipBtn := "加入老板全群雷达"
			if isVip {
				vipBtn = "移出老板全群雷达"
			}
			prefItems = append(prefItems, wire.Component{Type: wire.ComponentButton, Title: vipBtn, Action: &wire.Action{ID: "detail_toggle_vip"}})
		}
		curTone := ""
		if pt, ok := inb.PeerTones[target.SenderID]; ok {
			curTone = pt.Preset
		}
		prefItems = append(prefItems,
			wire.Component{
				Type:  wire.ComponentField,
				Name:  "peer_tone",
				Label: "对该联系人的专属语气",
				Kind:  wire.FieldKindChoice,
				Value: curTone,
				Choices: []wire.Choice{
					{Value: "", Title: "默认全局"},
					{Value: "concise", Title: "简短直给"},
					{Value: "formal", Title: "正式敬语"},
					{Value: "english", Title: "英文简洁"},
					{Value: "warm", Title: "温和协作"},
				},
			},
			wire.Component{Type: wire.ComponentButton, Title: "保存语气", Action: &wire.Action{ID: "detail_save_tone", Submit: true}},
		)
	}
	if target.ChatType == "group" && strings.HasPrefix(target.Chat, "oc_") && r.UIVersion >= 6 {
		_, isVipMuted := inb.VipWatchMutedChats[target.Chat]
		_, isFocus := inb.FocusChats[target.Chat]
		prefItems = append(prefItems,
			wire.Component{
				Type:     wire.ComponentRow,
				Key:      "sw_detail_vip_mute",
				Title:    "屏蔽此群老板雷达",
				Subtitle: "仅排除老板雷达，不影响常规 @我",
				Icon:     "pause",
				Control: &wire.RowControl{
					Kind:   wire.RowControlKindSwitch,
					Name:   "detail_vip_mute",
					On:     isVipMuted,
					Action: wire.Action{ID: "detail_toggle_vip_mute"},
				},
			},
			wire.Component{
				Type:     wire.ComponentRow,
				Key:      "sw_detail_focus",
				Title:    "设为群聊 @我 核心群",
				Subtitle: "开启「仅核心群实时」时优先推送",
				Icon:     "star",
				Control: &wire.RowControl{
					Kind:   wire.RowControlKindSwitch,
					Name:   "detail_focus",
					On:     isFocus,
					Action: wire.Action{ID: "detail_toggle_focus"},
				},
			},
		)
	}
	if len(prefItems) > 0 {
		prefSec := wire.Section{
			Title:  "联系人与群聊设置",
			Icon:   sectionIcon(r, "settings"),
			Footer: "可按需调整该联系人的全群雷达盯梢、必审保护、专属语气及所在群范围。",
			Items:  prefItems,
		}
		if r.UIVersion >= 18 {
			prefSec.Collapsible = wire.SectionFoldFlagTrue
			prefSec.Collapsed = wire.SectionFoldFlagTrue
		}
		sections = append(sections, prefSec)
	}
	if r.UIVersion < 3 {
		sections = append(sections, wire.Section{Items: []wire.Component{{Type: wire.ComponentButton, Title: "返回列表", Action: &wire.Action{ID: "back"}}}})
	}

	return &wire.View{
		Title:    nonEmpty(cleanSenderLabel(displayName), "消息详情"),
		State:    ext.EncodeState(s),
		NoCache:  true,
		Sections: sections,
	}
}

func (a *app) vipSenderDetailView(r *ext.UIRequest, s vipRadarState, inb studioInboxResponse) *wire.View {
	isAROnly := strings.HasPrefix(s.OpenSender, "ar:")
	sid := strings.TrimPrefix(s.OpenSender, "ar:")
	name := inb.VipWatchSenders[sid]
	if name == "" {
		name = inb.AlwaysReviewSenders[sid]
	}
	if name == "" {
		name = nonEmpty(sid, "未知联系人")
	}
	items := []wire.Component{}
	if r.UIVersion >= 4 {
		items = append(items, wire.Component{
			Type:   wire.ComponentHeader,
			Title:  name,
			Avatar: initialsAvatar(name),
			Facts: []wire.Fact{
				{Label: "标识", Value: nonEmpty(maskOpenID(sid), "-"), Icon: "person"},
				{Label: "老板全群雷达", Value: boolLabel(inb.VipWatchSenders[sid] != "", "已开启盯梢", "未加入"), Icon: "bell"},
				{Label: "必审保护", Value: boolLabel(inb.AlwaysReviewSenders[sid] != "", "已保护", "未加入"), Icon: "lock"},
			},
		})
	} else {
		items = append(items, wire.Component{
			Type: wire.ComponentText,
			Text: fmt.Sprintf("%s（%s）· 老板雷达：%s · 必审保护：%s",
				name, maskOpenID(sid),
				boolLabel(inb.VipWatchSenders[sid] != "", "已开启", "未加入"),
				boolLabel(inb.AlwaysReviewSenders[sid] != "", "已保护", "未加入"),
			),
		})
	}
	if !isAROnly && inb.VipWatchSenders[sid] != "" {
		items = append(items, wire.Component{
			Type:   wire.ComponentButton,
			Title:  "移出老板全群雷达",
			Role:   wire.ButtonRoleDestructive,
			Action: &wire.Action{ID: "remove_vip_sender:" + sid, Confirm: "确认将 " + name + " 移出老板全群雷达？"},
		})
	}
	if inb.AlwaysReviewSenders[sid] != "" {
		items = append(items, wire.Component{
			Type:   wire.ComponentButton,
			Title:  "移出必审保护名单",
			Role:   wire.ButtonRoleDestructive,
			Action: &wire.Action{ID: "remove_ar_sender:" + sid, Confirm: "确认将 " + name + " 移出必审保护名单？"},
		})
	}
	if r.UIVersion < 3 {
		items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回", Action: &wire.Action{ID: "back"}})
	}
	return &wire.View{Title: name, State: ext.EncodeState(s), NoCache: true, Sections: []wire.Section{{Items: items}}}
}

func (a *app) vipChatDetailView(r *ext.UIRequest, s vipRadarState, inb studioInboxResponse) *wire.View {
	kind, cid, _ := strings.Cut(s.OpenChat, ":")
	cname := nonEmpty(cid, "未知群聊")
	actTitle, actID := "移除设置", ""
	statusText := "自定义群"
	switch kind {
	case "vip_muted":
		cname = nonEmpty(inb.VipWatchMutedChats[cid], cname)
		actTitle, actID = "恢复此群老板雷达监控", "unmute_vip_chat:"+cid
		statusText = "已排除老板雷达"
	case "focus":
		cname = nonEmpty(inb.FocusChats[cid], cname)
		actTitle, actID = "移出核心群白名单", "unfocus_chat:"+cid
		statusText = "核心群白名单"
	case "muted":
		cname = nonEmpty(inb.MutedChats[cid], cname)
		actTitle, actID = "取消此群静音", "unmute_chat:"+cid
		statusText = "已静音"
	}
	items := []wire.Component{}
	if r.UIVersion >= 4 {
		items = append(items, wire.Component{
			Type:  wire.ComponentHeader,
			Title: cname,
			Facts: []wire.Fact{
				{Label: "群 ID", Value: nonEmpty(cid, "-"), Icon: "chat"},
				{Label: "当前规则", Value: statusText, Icon: "settings"},
			},
		})
	} else {
		items = append(items, wire.Component{Type: wire.ComponentText, Text: cname + " · " + statusText})
	}
	if link := a.chatAppLink(cid); link != "" {
		items = append(items, wire.Component{Type: wire.ComponentLink, Title: "在 Lark 中打开该群", URL: link})
	}
	if actID != "" {
		items = append(items, wire.Component{Type: wire.ComponentButton, Title: actTitle, Action: &wire.Action{ID: actID}})
	}
	if r.UIVersion < 3 {
		items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回", Action: &wire.Action{ID: "back"}})
	}
	return &wire.View{Title: cname, State: ext.EncodeState(s), NoCache: true, Sections: []wire.Section{{Items: items}}}
}
