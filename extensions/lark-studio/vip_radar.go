// Author: xiaolicheng
package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

type vipRadarState struct {
	Tab        string `json:"tab,omitempty"`         // inbox | vip | rules
	Filter     string `json:"filter,omitempty"`      // all | vip | group | p2p | done
	Q          string `json:"q,omitempty"`           // search query
	OpenDraft  string `json:"open_draft,omitempty"`  // draft Key for detail view
	OpenSender string `json:"open_sender,omitempty"` // sender_id for VIP detail/remove
	OpenChat   string `json:"open_chat,omitempty"`   // kind:chat_id for muted/focus chat detail
	ContactQ   string `json:"contact_q,omitempty"`   // VIP contact search keyword
	ARContactQ string `json:"ar_contact_q,omitempty"` // Always-review contact search keyword
}

type studioDraft struct {
	Key               string   `json:"Key"`
	Chat              string   `json:"Chat"`
	Source            string   `json:"Source"`
	Name              string   `json:"Name"`
	Preview           string   `json:"Preview"`
	Reply             string   `json:"Reply"`
	Card              string   `json:"Card"`
	Status            string   `json:"Status"`
	Evidence          string   `json:"Evidence"`
	SenderID          string   `json:"SenderID"`
	ChatType          string   `json:"ChatType"`
	ChatName          string   `json:"ChatName"`
	Attachments       []string `json:"Attachments"`
	IsVipRadar        bool     `json:"IsVipRadar"`
	VipPriority       string   `json:"VipPriority"`
	VipSummary        string   `json:"VipSummary"`
	VipCategory       string   `json:"VipCategory"`
	UrgentDueAt       string   `json:"UrgentDueAt"`
	UrgentSentAt      string   `json:"UrgentSentAt"`
	UrgentChan        string   `json:"UrgentChan"`
	Created           string   `json:"Created"`
	SnoozeUntil       string   `json:"SnoozeUntil"`
	TaskCreated       string   `json:"TaskCreated"`
	QuietDeferred     bool     `json:"QuietDeferred"`
	DispatchedSession string   `json:"DispatchedSession"`
}

type studioVipFolded struct {
	MessageID  string `json:"message_id"`
	ChatID     string `json:"chat_id"`
	ChatName   string `json:"chat_name"`
	SenderID   string `json:"sender_id"`
	SenderName string `json:"sender_name"`
	Preview    string `json:"preview"`
	Reason     string `json:"reason"`
	FoldedAt   string `json:"folded_at"`
}

type studioPeerTone struct {
	Preset string `json:"preset"`
	Hint   string `json:"hint"`
}

type studioTodoItem struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Due     string `json:"due"`
}

type studioInboxResponse struct {
	Disabled            bool                      `json:"disabled"`
	Warning             string                    `json:"warning"`
	Cursor              string                    `json:"cursor"`
	Paused              bool                      `json:"paused"`
	GroupAtMe           bool                      `json:"group_at_me"`
	GroupSkipAtAll      *bool                     `json:"group_skip_at_all"`
	GroupFocusMode      bool                      `json:"group_focus_mode"`
	GroupAckMode        string                    `json:"group_ack_mode"`
	FocusChats          map[string]string         `json:"focus_chats"`
	AutoReply           bool                      `json:"auto_reply"`
	AutoReplyNotice     *bool                     `json:"auto_reply_notice"`
	AlwaysReviewSenders map[string]string         `json:"always_review_senders"`
	MutedSenders        map[string]string         `json:"muted_senders"`
	MutedChats          map[string]string         `json:"muted_chats"`
	VipWatchEnabled     bool                      `json:"vip_watch_enabled"`
	VipWatchSenders     map[string]string         `json:"vip_watch_senders"`
	VipWatchMutedChats  map[string]string         `json:"vip_watch_muted_chats"`
	VipUrgentAfterMin   int                       `json:"vip_urgent_after_min"`
	VipAlertBotProfile  string                    `json:"vip_alert_bot_profile"`
	VipFocusTopics      string                    `json:"vip_focus_topics"`
	VipFoldedRecent     []studioVipFolded         `json:"vip_folded_recent"`
	QuietHoursEnabled   bool                      `json:"quiet_hours_enabled"`
	QuietStart          string                    `json:"quiet_start"`
	QuietEnd            string                    `json:"quiet_end"`
	QuietWeekends       bool                      `json:"quiet_weekends"`
	QuietActiveNow      bool                      `json:"quiet_active_now"`
	QuietDeferredCount  int                       `json:"quiet_deferred_count"`
	PeerTones           map[string]studioPeerTone `json:"peer_tones"`
	Todos               []studioTodoItem          `json:"todos"`
	Drafts              []studioDraft             `json:"drafts"`
	Learning            struct {
		DebounceSec     int     `json:"debounce_sec"`
		CoalescedSaved  int     `json:"coalesced_saved"`
		ExamplesCount   int     `json:"examples_count"`
		AdoptionRatePct float64 `json:"adoption_rate_pct"`
	} `json:"learning"`
}

type studioChatsResponse struct {
	OK    bool `json:"ok"`
	Chats []struct {
		ChatID string `json:"chat_id"`
		Name   string `json:"name"`
	} `json:"chats"`
}

type studioContactsResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
	Users []struct {
		OpenID          string `json:"open_id"`
		Name            string `json:"name"`
		Department      string `json:"department"`
		EnterpriseEmail string `json:"enterprise_email"`
		HasChatted      bool   `json:"has_chatted"`
		Source          string `json:"source"`
	} `json:"users"`
}

type studioStylesResponse struct {
	OK       bool `json:"ok"`
	Examples []struct {
		SourceID   string `json:"source_id"`
		Incoming   string `json:"incoming"`
		AIDraft    string `json:"ai_draft"`
		OwnerReply string `json:"owner_reply"`
		Outcome    string `json:"outcome"`
		At         string `json:"at"`
	} `json:"examples"`
	CustomRules []string `json:"custom_rules"`
	Summary     struct {
		ExamplesCount   int     `json:"examples_count"`
		AdoptionRatePct float64 `json:"adoption_rate_pct"`
	} `json:"summary"`
}

func normalizeRadarTab(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "vip", "rules":
		return strings.ToLower(strings.TrimSpace(t))
	default:
		return "inbox"
	}
}

func normalizeRadarFilter(f string) string {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "vip", "group", "p2p", "done":
		return strings.ToLower(strings.TrimSpace(f))
	default:
		return "all"
	}
}

func cleanSenderLabel(name string) string {
	s := strings.TrimSpace(name)
	if idx := strings.LastIndex(s, "] "); idx >= 0 {
		s = strings.TrimSpace(s[idx+2:])
	}
	return s
}

func initialsAvatar(name string) *wire.Avatar {
	clean := cleanSenderLabel(name)
	if clean == "" {
		clean = "?"
	}
	runes := []rune(clean)
	text := string(runes[:1])
	if len(runes) >= 2 && runes[0] < 128 && runes[1] < 128 {
		text = strings.ToUpper(string(runes[:2]))
	}
	return &wire.Avatar{Text: text}
}

func shortClock(ts string) string {
	ts = strings.TrimSpace(ts)
	if ts == "" || strings.HasPrefix(ts, "0001-") {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, ts); err == nil {
		return t.Local().Format("15:04")
	}
	if len(ts) >= 16 {
		return ts[11:16]
	}
	return ts
}

func isPendingDraft(d studioDraft) bool {
	return d.Status == "pending" || d.Status == "investigating" || d.Status == "redrafting"
}

func (a *app) chatAppLink(chatID string) string {
	cid := strings.TrimSpace(chatID)
	if !strings.HasPrefix(cid, "oc_") {
		return ""
	}
	cfg, _, _, _ := a.loadData()
	host := "applink.larksuite.com"
	if strings.Contains(strings.ToLower(cfg.CommandBot.Domain), "feishu") {
		host = "applink.feishu.cn"
	}
	return "https://" + host + "/client/chat/open?openChatId=" + cid
}

func (a *app) vipRadarView(ctx context.Context, r *ext.UIRequest) (*wire.View, error) {
	var s vipRadarState
	if err := r.DecodeState(&s); err != nil {
		return nil, err
	}
	s.Tab = normalizeRadarTab(s.Tab)
	s.Filter = normalizeRadarFilter(s.Filter)

	var inb studioInboxResponse
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/inbox", nil, &inb); err != nil {
		return &wire.View{
			Title:   "消息与老板雷达",
			State:   ext.EncodeState(s),
			NoCache: true,
			Sections: []wire.Section{{
				Title: "等待连接本地消息引擎",
				Items: []wire.Component{
					{Type: wire.ComponentEmpty, Title: "未连接到本地飞书协同消息引擎", Subtitle: "请确认 com.persona-lark-studio.inbox 后台服务已启动后点击刷新。", Icon: "warning"},
					{Type: wire.ComponentButton, Title: "重新连接", Action: &wire.Action{ID: "refresh"}},
				},
			}},
		}, nil
	}
	if inb.Disabled {
		return &wire.View{
			Title:   "消息与老板雷达",
			State:   ext.EncodeState(s),
			NoCache: true,
			Sections: []wire.Section{{
				Items: []wire.Component{
					{Type: wire.ComponentEmpty, Title: "个人飞书消息监控尚未开启", Subtitle: "设置 STUDIO_INBOX_PROFILE 后自动接通。", Icon: "bell"},
				},
			}},
		}, nil
	}

	if s.OpenDraft != "" {
		return a.vipDraftDetailView(r, s, inb), nil
	}
	if s.OpenSender != "" {
		return a.vipSenderDetailView(r, s, inb), nil
	}
	if s.OpenChat != "" {
		return a.vipChatDetailView(r, s, inb), nil
	}

	pendingCount := 0
	vipPending := 0
	groupPending := 0
	p2pPending := 0
	for _, d := range inb.Drafts {
		if !isPendingDraft(d) {
			continue
		}
		pendingCount++
		switch {
		case d.IsVipRadar:
			vipPending++
		case d.ChatType == "group":
			groupPending++
		default:
			p2pPending++
		}
	}

	pendingBadge := ""
	if pendingCount > 0 {
		pendingBadge = fmt.Sprint(pendingCount)
	}
	vipBadge := ""
	if inb.VipWatchEnabled {
		vipBadge = fmt.Sprintf("%d人", len(inb.VipWatchSenders))
	}

	var sections []wire.Section
	switch s.Tab {
	case "vip":
		sections = a.buildVipConfigSections(ctx, r, s, inb)
	case "rules":
		sections = a.buildRulesSections(ctx, r, s, inb)
	default:
		sections = a.buildInboxListSections(r, s, inb, vipPending, groupPending, p2pPending)
	}

	v := &wire.View{
		Title:        "消息与老板雷达",
		State:        ext.EncodeState(s),
		NoCache:      true,
		RefreshAfter: 30,
		Sections:     sections,
	}
	if r.UIVersion >= 3 {
		v.Tabs = &wire.Tabs{
			Name:  "radar_tab",
			Value: s.Tab,
			Items: []wire.Tab{
				{Value: "inbox", Title: "待处理", Badge: pendingBadge},
				{Value: "vip", Title: "老板雷达", Badge: vipBadge},
				{Value: "rules", Title: "规则与群聊"},
			},
			Action: wire.Action{ID: "switch_tab", Submit: true},
		}
		if s.Tab == "inbox" {
			v.Search = &wire.Search{
				Placeholder: "搜索联系人、群名或消息内容",
				Value:       s.Q,
				Action:      wire.Action{ID: "search"},
			}
		}
	} else {
		tabBar := wire.Section{
			Items: []wire.Component{{
				Type:  wire.ComponentSegmented,
				Name:  "radar_tab",
				Value: s.Tab,
				Choices: []wire.Choice{
					{Value: "inbox", Title: "待处理"},
					{Value: "vip", Title: "老板雷达"},
					{Value: "rules", Title: "规则与群聊"},
				},
				Action: &wire.Action{ID: "switch_tab", Submit: true},
			}},
		}
		v.Sections = append([]wire.Section{tabBar}, v.Sections...)
	}
	return v, nil
}

func sectionIcon(r *ext.UIRequest, icon string) string {
	if r != nil && r.UIVersion >= 8 {
		return icon
	}
	return ""
}

func rowIconColor(r *ext.UIRequest, color string) string {
	if r != nil && r.UIVersion >= 6 {
		return color
	}
	return ""
}

func (a *app) buildInboxListSections(r *ext.UIRequest, s vipRadarState, inb studioInboxResponse, vipPending, groupPending, p2pPending int) []wire.Section {
	radarStatus := "已关闭"
	radarTone := wire.ToneNeutral
	if inb.Paused {
		radarStatus = "已暂停"
		radarTone = wire.ToneCaution
	} else if inb.VipWatchEnabled {
		radarTone = wire.TonePositive
		if inb.VipUrgentAfterMin > 0 {
			radarStatus = fmt.Sprintf("盯 %d 人 · %dm", len(inb.VipWatchSenders), inb.VipUrgentAfterMin)
		} else {
			radarStatus = fmt.Sprintf("盯 %d 人", len(inb.VipWatchSenders))
		}
	}
	vipTone := wire.ToneNeutral
	if vipPending > 0 {
		vipTone = wire.ToneDanger
	}
	groupTone := wire.ToneNeutral
	if groupPending > 0 {
		groupTone = wire.ToneCaution
	}

	topItems := []wire.Component{
		{
			Type: wire.ComponentStatGrid,
			Stats: []wire.Stat{
				{Label: "老板反馈", Value: fmt.Sprint(vipPending), Tone: vipTone},
				{Label: "群聊 @我", Value: fmt.Sprint(groupPending), Tone: groupTone},
				{Label: "个人私聊", Value: fmt.Sprint(p2pPending)},
				{Label: "老板雷达", Value: radarStatus, Tone: radarTone},
			},
		},
		{
			Type:  wire.ComponentSegmented,
			Name:  "inbox_filter",
			Value: s.Filter,
			Choices: []wire.Choice{
				{Value: "all", Title: "全部待办"},
				{Value: "vip", Title: "老板反馈"},
				{Value: "group", Title: "群聊 @我"},
				{Value: "p2p", Title: "私聊"},
				{Value: "done", Title: "已处理"},
			},
			Action: &wire.Action{ID: "switch_filter", Submit: true},
		},
	}
	if inb.QuietActiveNow {
		qStart := nonEmpty(inb.QuietStart, "22:30")
		qEnd := nonEmpty(inb.QuietEnd, "08:30")
		sub := fmt.Sprintf("时段 %s–%s · 普通消息静默暂存，仅老板 P0 与故障词穿透提醒", qStart, qEnd)
		if inb.QuietDeferredCount > 0 {
			sub += fmt.Sprintf("（已暂存 %d 条）", inb.QuietDeferredCount)
		}
		topItems = append(topItems, wire.Component{
			Type:      wire.ComponentRow,
			Key:       "inbox_quiet_banner",
			Title:     "免打扰时段生效中",
			Subtitle:  sub,
			Icon:      "moon",
			IconColor: rowIconColor(r, wire.ColorIndigo),
			Badge:     &wire.Badge{Text: "免打扰", Tone: wire.ToneNeutral},
		})
	}
	if strings.TrimSpace(inb.Warning) != "" {
		topItems = append(topItems, wire.Component{
			Type:      wire.ComponentRow,
			Key:       "inbox_warning",
			Title:     "监控状态提醒",
			Subtitle:  clipRunes(strings.TrimSpace(inb.Warning), 240),
			Icon:      "warning",
			IconColor: rowIconColor(r, wire.ColorAmber),
			Badge:     &wire.Badge{Text: "注意", Tone: wire.ToneCaution},
		})
	}

	sections := []wire.Section{{Items: topItems}}

	qLower := strings.ToLower(strings.TrimSpace(s.Q))
	matchesQuery := func(d studioDraft) bool {
		if qLower == "" {
			return true
		}
		hay := strings.ToLower(d.Name + " " + d.ChatName + " " + d.VipSummary + " " + d.Preview + " " + d.Reply)
		return strings.Contains(hay, qLower)
	}

	var vipRows, normalRows, doneRows []wire.Component
	makeDraftRow := func(d studioDraft) wire.Component {
		badge := &wire.Badge{Text: "私聊", Tone: wire.ToneNeutral}
		switch {
		case d.IsVipRadar && d.VipPriority == "P0":
			badge = &wire.Badge{Text: "P0 紧急", Tone: wire.ToneDanger}
		case d.IsVipRadar:
			badge = &wire.Badge{Text: "P1 关注", Tone: wire.ToneCaution}
		case d.Status == "snoozed":
			badge = &wire.Badge{Text: "延后中", Tone: wire.ToneNeutral}
		case d.Status == "investigating":
			badge = &wire.Badge{Text: "查证中", Tone: wire.ToneCaution}
		case !isPendingDraft(d):
			badge = &wire.Badge{Text: clipRunes(d.Status, 10), Tone: wire.TonePositive}
		case d.ChatType == "group":
			badge = &wire.Badge{Text: "群聊 @我", Tone: wire.ToneCaution}
		}

		bodyLine := strings.ReplaceAll(strings.TrimSpace(d.Preview), "\n", " ")
		if d.IsVipRadar && strings.TrimSpace(d.VipSummary) != "" {
			bodyLine = d.VipSummary
		}
		subParts := []string{clipRunes(bodyLine, 72)}
		if len(d.Attachments) > 0 {
			subParts = append(subParts, "含"+strings.Join(d.Attachments, "/"))
		}
		if d.QuietDeferred && d.Card == "" {
			subParts = append(subParts, "免打扰暂存")
		}
		if d.DispatchedSession != "" {
			subParts = append(subParts, "已转排查")
		}
		if t := shortClock(d.Created); t != "" {
			subParts = append(subParts, t)
		}

		displayName := nonEmpty(d.Name, nonEmpty(d.ChatName, "未知会话"))
		detailState := vipRadarState{Tab: s.Tab, Filter: s.Filter, Q: s.Q, OpenDraft: d.Key}
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "draft:" + d.Key,
			Title:    displayName,
			Subtitle: strings.Join(subParts, " · "),
			Avatar:   initialsAvatar(displayName),
			Badge:    badge,
			Action:   ext.Open("open_draft:"+d.Key, "", detailState, cleanSenderLabel(displayName)),
		}
		if r.UIVersion >= 6 && d.Status == "pending" {
			var acts []wire.RowAction
			if strings.TrimSpace(d.Reply) != "" {
				acts = append(acts, wire.RowAction{
					Title:  "直接发送",
					Icon:   "check",
					Swipe:  true,
					Action: wire.Action{ID: "quick_send:" + d.Key, Confirm: "确认以本人身份直接发送拟定回复？"},
				})
			}
			acts = append(acts, wire.RowAction{
				Title:  "忽略",
				Icon:   "pause",
				Swipe:  true,
				Action: wire.Action{ID: "quick_skip:" + d.Key},
			})
			row.Actions = acts
		}
		return row
	}

	for _, d := range inb.Drafts {
		if !matchesQuery(d) {
			continue
		}
		if !isPendingDraft(d) && d.Status != "snoozed" {
			if len(doneRows) < 15 {
				doneRows = append(doneRows, makeDraftRow(d))
			}
			continue
		}
		switch s.Filter {
		case "vip":
			if d.IsVipRadar {
				vipRows = append(vipRows, makeDraftRow(d))
			}
		case "group":
			if d.ChatType == "group" && !d.IsVipRadar {
				normalRows = append(normalRows, makeDraftRow(d))
			}
		case "p2p":
			if d.ChatType != "group" {
				normalRows = append(normalRows, makeDraftRow(d))
			}
		case "done":
			// handled below
		default:
			if d.IsVipRadar {
				vipRows = append(vipRows, makeDraftRow(d))
			} else {
				normalRows = append(normalRows, makeDraftRow(d))
			}
		}
	}

	if s.Filter == "done" {
		if len(doneRows) == 0 {
			doneRows = []wire.Component{{Type: wire.ComponentEmpty, Title: "暂无已处理记录", Icon: "check"}}
		}
		sections = append(sections, wire.Section{Title: "最近已处理", Icon: sectionIcon(r, "check"), Items: doneRows})
	} else {
		if len(vipRows) > 0 {
			sections = append(sections, wire.Section{Title: "老板反馈 · 优先处理", Icon: sectionIcon(r, "bell"), Items: vipRows})
		}
		if len(normalRows) > 0 {
			title := "待确认消息"
			if s.Filter == "group" {
				title = "群聊 @我 待确认"
			} else if s.Filter == "p2p" {
				title = "私聊待确认"
			}
			sections = append(sections, wire.Section{Title: title, Icon: sectionIcon(r, "chat"), Items: normalRows})
		}
		if len(vipRows) == 0 && len(normalRows) == 0 {
			emptyTitle := "当前没有待处理消息"
			emptySub := "新私聊、群聊 @我 或老板群内反馈到达后会自动出现在这里。"
			if qLower != "" {
				emptyTitle = "没有匹配「" + s.Q + "」的消息"
				emptySub = "试试清空搜索词或切换上方筛选标签。"
			}
			sections = append(sections, wire.Section{
				Items: []wire.Component{{Type: wire.ComponentEmpty, Title: emptyTitle, Subtitle: emptySub, Icon: "check"}},
			})
		}
	}

	if len(inb.Todos) > 0 && s.Filter == "all" && qLower == "" {
		todoItems := make([]wire.Component, 0, len(inb.Todos))
		for i, td := range inb.Todos {
			if i >= 6 {
				break
			}
			row := wire.Component{
				Type:     wire.ComponentRow,
				Key:      "todo:" + td.ID,
				Title:    nonEmpty(td.Summary, "待办事项"),
				Subtitle: nonEmpty(td.Due, "本机待办"),
				Icon:     "check",
				Action:   &wire.Action{ID: "complete_todo:" + td.ID, Confirm: "确认标记该待办已完成？"},
			}
			todoItems = append(todoItems, row)
		}
		sections = append(sections, wire.Section{Title: fmt.Sprintf("待跟进事项（%d）", len(inb.Todos)), Icon: sectionIcon(r, "list"), Items: todoItems})
	}

	return sections
}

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
		var resp struct{ Status string `json:"status"` }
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
		var resp struct{ Status string `json:"status"` }
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/styles", map[string]any{"action": "delete_example", "source_id": sid}, &resp); err != nil {
			return renderToast("删除样本失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已删除风格样本"))

	case r.Action == "clear_style_examples":
		var resp struct{ Status string `json:"status"` }
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/styles", map[string]any{"action": "clear_examples"}, &resp); err != nil {
			return renderToast("清空样本失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已清空全部学习样本"))

	case r.Action == "add_style_rule":
		rule := strings.TrimSpace(r.Values["new_style_rule"])
		if rule == "" {
			return renderToast("请输入自定义风格规则")
		}
		var resp struct{ Status string `json:"status"` }
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/inbox/styles", map[string]any{"action": "add_rule", "rule": rule}, &resp); err != nil {
			return renderToast("添加规则失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Status, "已添加自定义风格规则"))

	case strings.HasPrefix(r.Action, "delete_style_rule:"):
		idx, _ := strconv.Atoi(strings.TrimPrefix(r.Action, "delete_style_rule:"))
		var resp struct{ Status string `json:"status"` }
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
