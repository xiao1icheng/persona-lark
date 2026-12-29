// Author: xiaolicheng
package main

import (
	"context"
	"fmt"
	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
	"net/http"
	"strings"
	"time"
)

type vipRadarState struct {
	Tab        string `json:"tab,omitempty"`          // inbox | vip | rules
	Filter     string `json:"filter,omitempty"`       // all | vip | group | p2p | done
	Q          string `json:"q,omitempty"`            // search query
	OpenDraft  string `json:"open_draft,omitempty"`   // draft Key for detail view
	OpenSender string `json:"open_sender,omitempty"`  // sender_id for VIP detail/remove
	OpenChat   string `json:"open_chat,omitempty"`    // kind:chat_id for muted/focus chat detail
	ContactQ   string `json:"contact_q,omitempty"`    // VIP contact search keyword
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
	Initializing        bool                      `json:"initializing"`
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
			Sections: []wire.Section{
				backendErrorSection(err, "等待连接本地消息引擎", "未连接到本地飞书协同消息引擎", "refresh"),
			},
		}, nil
	}
	if inb.Initializing {
		return &wire.View{
			Title:   "消息与老板雷达",
			State:   ext.EncodeState(s),
			NoCache: true,
			Sections: []wire.Section{{
				Items: []wire.Component{
					{Type: wire.ComponentEmpty, Title: "本地消息引擎正在后台初始化", Subtitle: nonEmpty(strings.TrimSpace(inb.Warning), "请稍候几秒后点击刷新即可载入最新消息与老板雷达。"), Icon: "clock"},
					{Type: wire.ComponentButton, Title: "刷新状态", Action: &wire.Action{ID: "refresh"}},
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
