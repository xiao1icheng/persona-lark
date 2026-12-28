// Author: xiaolicheng
package main

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

type taskQueueState struct {
	Tab      string `json:"tab,omitempty"`       // pending | running | waiting | finished
	OpenTask string `json:"open_task,omitempty"` // task_id for detail view
}

type studioQueueControl struct {
	MaxConcurrent    int    `json:"max_concurrent"`
	MaxQueueSize     int    `json:"max_queue_size"`
	Paused           bool   `json:"paused"`
	SerializeSameCWD *bool  `json:"serialize_same_cwd,omitempty"`
	UpdatedAt        string `json:"updated_at"`
}

type studioQueueTask struct {
	TaskID          string `json:"task_id"`
	Title           string `json:"title"`
	Prompt          string `json:"prompt"`
	CWD             string `json:"cwd"`
	Role            string `json:"role"`
	Priority        string `json:"priority"`
	Source          string `json:"source"`
	Status          string `json:"status"`
	QueuePos        int    `json:"queue_pos"`
	CurrentStep     string `json:"current_step"`
	LastSummary     string `json:"last_summary"`
	EngineUsed      string `json:"engine_used"`
	CancelRequested bool   `json:"cancel_requested"`
	UpdatedAt       string `json:"updated_at"`
	ReadOnlyQueue   bool   `json:"read_only_queue"`
	ExternalURL     string `json:"external_url"`
	PersonaPhase    string `json:"persona_phase"`
}

func (t studioQueueTask) isPersonaManaged() bool {
	src := strings.ToLower(strings.TrimSpace(t.Source))
	return t.ReadOnlyQueue || src == "persona" || strings.HasPrefix(src, "persona_")
}

type studioAvailableRole struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	ReadOnly bool   `json:"read_only"`
	Group    string `json:"group"`
	Provider string `json:"provider"`
}

type studioQueueResponse struct {
	OK                    bool                  `json:"ok"`
	Error                 string                `json:"error"`
	Message               string                `json:"message"`
	Control               studioQueueControl    `json:"control"`
	SerializeSameCWD      *bool                 `json:"serialize_same_cwd,omitempty"`
	ActiveSlots           int                   `json:"active_slots"`
	BridgeActiveSlots     int                   `json:"bridge_active_slots"`
	PersonaQueued         int                   `json:"persona_queued"`
	PersonaQueuedTasks    int                   `json:"persona_queued_tasks"`
	PersonaRunning        int                   `json:"persona_running"`
	PersonaWaiting        int                   `json:"persona_waiting"`
	PersonaDeferred       int                   `json:"persona_deferred"`
	PersonaRunningTasks   int                   `json:"persona_running_tasks"`
	PersonaActiveSessions int                   `json:"persona_active_sessions"`
	PersonaWaitingTasks   int                   `json:"persona_waiting_tasks"`
	PersonaInteractions   int                   `json:"persona_interactions"`
	PersonaPlans          int                   `json:"persona_plans"`
	PersonaOnline         bool                  `json:"persona_online"`
	PersonaStale          bool                  `json:"persona_stale"`
	PersonaError          string                `json:"persona_error"`
	PersonaSyncedAt       string                `json:"persona_synced_at"`
	PersonaURL            string                `json:"persona_url"`
	Shrinking             bool                  `json:"shrinking"`
	DefaultCWD            string                `json:"default_cwd"`
	Workspaces            map[string]string     `json:"workspaces"`
	AvailableRoles        []studioAvailableRole `json:"available_roles"`
	Backlog               []studioQueueTask     `json:"backlog"`
	Queued                []studioQueueTask     `json:"queued"`
	Running               []studioQueueTask     `json:"running"`
	Waiting               []studioQueueTask     `json:"waiting"`
	Finished              []studioQueueTask     `json:"finished"`
}

func (r studioQueueResponse) effectiveSerializeSameCWD() bool {
	if r.Control.SerializeSameCWD != nil {
		return *r.Control.SerializeSameCWD
	}
	if r.SerializeSameCWD != nil {
		return *r.SerializeSameCWD
	}
	return true
}

func normalizeQueueTab(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "running", "waiting", "finished":
		return strings.ToLower(strings.TrimSpace(t))
	default:
		return "pending"
	}
}

func floatPtr(v float64) *float64 { return &v }

func shortBaseDir(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "-"
	}
	b := filepath.Base(p)
	if b == "" || b == "." || b == string(filepath.Separator) {
		return p
	}
	return b
}

func priorityTone(pri string) string {
	switch strings.ToUpper(strings.TrimSpace(pri)) {
	case "P0":
		return wire.ToneDanger
	case "P2":
		return wire.ToneNeutral
	default:
		return wire.ToneCaution
	}
}

func (a *app) taskQueueView(ctx context.Context, r *ext.UIRequest) (*wire.View, error) {
	var s taskQueueState
	if err := r.DecodeState(&s); err != nil {
		return nil, err
	}
	s.Tab = normalizeQueueTab(s.Tab)

	var resp studioQueueResponse
	if err := a.callStudioAPI(ctx, http.MethodGet, "/api/queue", nil, &resp); err != nil {
		return &wire.View{
			Title:   "任务队列看板",
			State:   ext.EncodeState(s),
			NoCache: true,
			Sections: []wire.Section{
				offlineBackendSection("等待连接本地飞书协同中枢", "未连接到本地飞书协同后台", "q_refresh"),
			},
		}, nil
	}

	if s.OpenTask != "" {
		return a.taskQueueDetailView(r, s, resp), nil
	}

	maxConc := resp.Control.MaxConcurrent
	if maxConc < 1 {
		maxConc = 3
	}
	runTone := wire.ToneNeutral
	if len(resp.Running) > 0 {
		runTone = wire.TonePositive
	}
	slotTone := wire.TonePositive
	if resp.Control.Paused || resp.Shrinking {
		slotTone = wire.ToneCaution
	}
	queuedTone := wire.ToneNeutral
	if resp.PersonaQueued > 0 {
		queuedTone = wire.ToneCaution
	}
	waitTone := wire.ToneNeutral
	if len(resp.Waiting) > 0 {
		waitTone = wire.ToneDanger
	}

	sections := []wire.Section{
		{
			Items: []wire.Component{
				{
					Type: wire.ComponentStatGrid,
					Stats: []wire.Stat{
						{Label: "总执行中", Value: fmt.Sprint(len(resp.Running)), Tone: runTone},
						{Label: "桥接槽位", Value: fmt.Sprintf("%d/%d", resp.ActiveSlots, maxConc), Tone: slotTone},
						{Label: "排队待执行", Value: fmt.Sprint(len(resp.Queued)), Tone: queuedTone},
						{Label: "等待拍板", Value: fmt.Sprint(len(resp.Waiting)), Tone: waitTone},
						{Label: "暂存区", Value: fmt.Sprint(len(resp.Backlog))},
					},
				},
			},
		},
	}
	if resp.PersonaQueued > 0 {
		sections = append(sections, wire.Section{
			Items: []wire.Component{
				{
					Type:      wire.ComponentRow,
					Key:       "q_persona_queued_warn",
					Title:     fmt.Sprintf("Persona 后台有 %d 个任务处于准入排队", resp.PersonaQueued),
					Subtitle:  "已派发但暂未启动（常见原因为本机内存/Swap 触及准入红线），可在「待执行」页查看原因，资源释放后将自动启动",
					Icon:      "clock",
					IconColor: rowIconColor(r, wire.ColorOrange),
					Badge:     &wire.Badge{Text: "准入排队", Tone: wire.ToneCaution},
					Action:    &wire.Action{ID: "q_refresh"},
				},
			},
		})
	}
	if !resp.PersonaOnline || strings.TrimSpace(resp.PersonaError) != "" {
		warnTitle := "Persona 实时状态同步异常"
		if resp.PersonaStale {
			warnTitle = "Persona 拉取超时（暂展示缓存）"
		}
		warnSub := nonEmpty(strings.TrimSpace(resp.PersonaError), "暂未获取到 Persona 后台任务与待拍板数据，当前仅展示桥接本地队列")
		sections = append(sections, wire.Section{
			Items: []wire.Component{
				{
					Type:      wire.ComponentRow,
					Key:       "q_persona_warn",
					Title:     warnTitle,
					Subtitle:  warnSub,
					Icon:      "warning",
					IconColor: rowIconColor(r, wire.ColorOrange),
					Badge:     &wire.Badge{Text: "点击刷新", Tone: wire.ToneCaution},
					Action:    &wire.Action{ID: "q_refresh"},
				},
			},
		})
	}
	sections = append(sections, a.queueControlsSection(r, resp))

	switch s.Tab {
	case "running":
		sections = append(sections, a.queueListSection(r, s, fmt.Sprintf("执行中（%d）", len(resp.Running)), "gauge", resp.Running, "当前没有正在执行的任务"))
	case "waiting":
		sections = append(sections, a.queueListSection(r, s, fmt.Sprintf("等待拍板（%d）", len(resp.Waiting)), "bell", resp.Waiting, "当前没有待拍板的任务"))
	case "finished":
		fin := resp.Finished
		if len(fin) > 15 {
			fin = fin[:15]
		}
		sections = append(sections, a.queueListSection(r, s, fmt.Sprintf("近期已完成与异常（%d）", len(fin)), "check", fin, "暂无历史任务记录"))
	default:
		sections = append(sections,
			a.queueListSection(r, s, fmt.Sprintf("排队待执行（%d）", len(resp.Queued)), "clock", resp.Queued, "排队队列为空，可从下方新建或从暂存区入队"),
			a.queueListSection(r, s, fmt.Sprintf("暂存待入队（%d）", len(resp.Backlog)), "list", resp.Backlog, "暂存区为空"),
			a.queueCreateSection(r, resp.AvailableRoles),
		)
	}

	v := &wire.View{
		Title:        "任务队列看板",
		State:        ext.EncodeState(s),
		NoCache:      true,
		RefreshAfter: 30,
		Sections:     sections,
	}
	if r.UIVersion >= 3 {
		pendingBadge := ""
		if n := len(resp.Queued) + len(resp.Backlog); n > 0 {
			pendingBadge = strconv.Itoa(n)
		}
		runBadge := ""
		if len(resp.Running) > 0 {
			runBadge = strconv.Itoa(len(resp.Running))
		}
		waitBadge := ""
		if len(resp.Waiting) > 0 {
			waitBadge = strconv.Itoa(len(resp.Waiting))
		}
		v.Tabs = &wire.Tabs{
			Name:  "qtab",
			Value: s.Tab,
			Items: []wire.Tab{
				{Value: "pending", Title: "待执行", Badge: pendingBadge},
				{Value: "running", Title: "执行中", Badge: runBadge},
				{Value: "waiting", Title: "待拍板", Badge: waitBadge},
				{Value: "finished", Title: "已完成"},
			},
			Action: wire.Action{ID: "q_switch_tab", Submit: true},
		}
	}
	return v, nil
}

func (a *app) queueControlsSection(r *ext.UIRequest, resp studioQueueResponse) wire.Section {
	maxConc := resp.Control.MaxConcurrent
	if maxConc < 1 {
		maxConc = 3
	}
	concSub := fmt.Sprintf("仅控飞书桥接入口（当前 %d / %d）；Persona 后台任务异步运行不占桥接槽 · 热生效不重启", resp.ActiveSlots, maxConc)
	if resp.Shrinking {
		concSub = fmt.Sprintf("缩容收敛中：桥接当前在跑 %d > 目标 %d，等待自然释放", resp.ActiveSlots, maxConc)
	} else if resp.PersonaRunning > 0 || resp.PersonaQueued > 0 {
		var parts []string
		if resp.PersonaRunning > 0 {
			if resp.PersonaRunningTasks > 0 || resp.PersonaActiveSessions > 0 {
				parts = append(parts, fmt.Sprintf("另有 %d 个 Persona 后台异步任务在跑（任务 %d · 活跃会话 %d）",
					resp.PersonaRunning, resp.PersonaRunningTasks, resp.PersonaActiveSessions))
			} else {
				parts = append(parts, fmt.Sprintf("另有 %d 个 Persona 后台异步任务在跑", resp.PersonaRunning))
			}
		}
		if resp.PersonaQueued > 0 {
			parts = append(parts, fmt.Sprintf("%d 个 Persona 任务准入排队中", resp.PersonaQueued))
		}
		concSub = fmt.Sprintf("桥接槽位占用 %d / %d（%s，不占桥接槽）· 热生效不重启", resp.ActiveSlots, maxConc, strings.Join(parts, "，"))
	}
	pauseSub := "开启：有空位自动按优先级取队首开工；关闭：暂停新派发，在途照常收尾"
	if resp.Control.Paused {
		pauseSub = "当前已暂停自动派发，可自由整理队列后再恢复"
	}
	serializeCWD := resp.effectiveSerializeSameCWD()
	cwdLockSub := "已关闭（推荐）：同目录飞书消息可按并发槽位真正并行，适配 Persona 独立 worktree"
	cwdLockColor := wire.ColorGreen
	if serializeCWD {
		cwdLockSub = "已开启：同目录写任务逐条串行防撞车；若默认都落同一目录，实际并发会被压成 1"
		cwdLockColor = wire.ColorOrange
	}

	items := []wire.Component{}
	if r.UIVersion >= 6 {
		items = append(items,
			wire.Component{
				Type:      wire.ComponentRow,
				Key:       "q_ctrl_concurrency",
				Title:     "同时执行并发槽位",
				Subtitle:  concSub,
				Icon:      "gauge",
				IconColor: rowIconColor(r, wire.ColorBlue),
				Control: &wire.RowControl{
					Kind:    wire.RowControlKindStepper,
					Name:    "q_max_concurrent",
					Value:   floatPtr(float64(maxConc)),
					Min:     floatPtr(1),
					Max:     floatPtr(16),
					Step:    floatPtr(1),
					Unit:    "并发",
					Display: fmt.Sprintf("%d 并发", maxConc),
					Action:  wire.Action{ID: "q_set_concurrency"},
				},
			},
			wire.Component{
				Type:      wire.ComponentRow,
				Key:       "q_ctrl_paused",
				Title:     "队列自动派发",
				Subtitle:  pauseSub,
				Icon:      "shield",
				IconColor: rowIconColor(r, wire.ColorGreen),
				Control: &wire.RowControl{
					Kind:   wire.RowControlKindSwitch,
					Name:   "q_auto_dispatch",
					On:     !resp.Control.Paused,
					Action: wire.Action{ID: "q_toggle_pause"},
				},
			},
			wire.Component{
				Type:      wire.ComponentRow,
				Key:       "q_ctrl_cwd_lock",
				Title:     "同目录写任务串行锁",
				Subtitle:  cwdLockSub,
				Icon:      "lock",
				IconColor: rowIconColor(r, cwdLockColor),
				Control: &wire.RowControl{
					Kind:   wire.RowControlKindSwitch,
					Name:   "q_serialize_same_cwd",
					On:     serializeCWD,
					Action: wire.Action{ID: "q_toggle_cwd_lock"},
				},
			},
		)
	} else {
		items = append(items,
			wire.Component{
				Type:  wire.ComponentField,
				Name:  "q_max_concurrent",
				Label: "同时执行并发槽位（1–16）",
				Kind:  wire.FieldKindNumber,
				Value: strconv.Itoa(maxConc),
			},
			wire.Component{Type: wire.ComponentButton, Title: "保存并发数", Action: &wire.Action{ID: "q_set_concurrency", Submit: true}},
			wire.Component{
				Type:   wire.ComponentButton,
				Title:  map[bool]string{true: "恢复自动派发", false: "暂停自动派发"}[resp.Control.Paused],
				Action: &wire.Action{ID: "q_toggle_pause"},
			},
			wire.Component{
				Type:   wire.ComponentButton,
				Title:  map[bool]string{true: "关闭同目录写锁（释放并行）", false: "开启同目录写锁"}[serializeCWD],
				Action: &wire.Action{ID: "q_toggle_cwd_lock"},
			},
		)
	}

	capLabel := "不限"
	if resp.Control.MaxQueueSize > 0 {
		capLabel = fmt.Sprintf("%d 条", resp.Control.MaxQueueSize)
	}
	items = append(items,
		wire.Component{
			Type:        wire.ComponentField,
			Name:        "q_max_queue_size",
			Label:       fmt.Sprintf("等待队列上限（当前：%s，0=不限）", capLabel),
			Kind:        wire.FieldKindNumber,
			Value:       strconv.Itoa(resp.Control.MaxQueueSize),
			Placeholder: "0 表示不限，最大 200",
		},
		wire.Component{
			Type:   wire.ComponentButton,
			Title:  "应用等待上限",
			Action: &wire.Action{ID: "q_set_cap", Submit: true},
		},
		wire.Component{
			Type:   wire.ComponentButton,
			Title:  "立即刷新实时状态",
			Action: &wire.Action{ID: "q_refresh"},
		},
	)

	footer := "调节后 1–2 秒内对 Bridge 实时生效；本页每 30 秒自动刷新；满员任务自动落入暂存区，绝不丢单。"
	if resp.PersonaDeferred > 0 {
		footer = fmt.Sprintf("调节后 1–2 秒内对 Bridge 实时生效；本页每 30 秒自动刷新；另有 %d 项 Persona 任务等待外部回复/依赖（不占待拍板）。", resp.PersonaDeferred)
	}
	return wire.Section{
		Title:  "处理队列大小与派发控制",
		Icon:   sectionIcon(r, "settings"),
		Footer: footer,
		Items:  items,
	}
}

func (a *app) queueListSection(r *ext.UIRequest, s taskQueueState, title, icon string, tasks []studioQueueTask, emptyMsg string) wire.Section {
	if len(tasks) == 0 {
		return wire.Section{
			Title: title,
			Icon:  sectionIcon(r, icon),
			Items: []wire.Component{{Type: wire.ComponentEmpty, Title: emptyMsg, Icon: "info"}},
		}
	}
	rows := make([]wire.Component, 0, len(tasks))
	for _, t := range tasks {
		pri := nonEmpty(t.Priority, "P1")
		loc := shortBaseDir(t.CWD)
		if t.isPersonaManaged() {
			loc = nonEmpty(strings.TrimSpace(t.CWD), "Persona 后台")
		}
		subParts := []string{loc, nonEmpty(t.Role, "main")}
		if t.QueuePos > 0 && t.Status == "queued" {
			subParts = append([]string{fmt.Sprintf("#%d", t.QueuePos)}, subParts...)
		}
		if st := strings.TrimSpace(t.CurrentStep); st != "" {
			subParts = append(subParts, clipRunes(st, 42))
		} else if sm := strings.TrimSpace(t.LastSummary); sm != "" {
			subParts = append(subParts, clipRunes(sm, 42))
		}
		badgeText := pri
		badgeTone := priorityTone(pri)
		if t.isPersonaManaged() {
			switch strings.ToLower(strings.TrimSpace(t.Source)) {
			case "persona_plan":
				badgeText = "Persona · 待启动计划"
				badgeTone = wire.ToneDanger
			case "persona_interaction":
				badgeText = "Persona · 待拍板"
				badgeTone = wire.ToneDanger
			case "persona_session":
				badgeText = "Persona · 活跃会话"
				badgeTone = wire.TonePositive
			default:
				switch t.Status {
				case "waiting":
					badgeText = "Persona · 待拍板"
					badgeTone = wire.ToneDanger
				case "queued":
					badgeText = "Persona · 准入排队"
					badgeTone = wire.ToneCaution
				default:
					badgeText = "Persona · 执行中"
					badgeTone = wire.TonePositive
				}
			}
		} else if t.Status != "queued" && t.Status != "backlog" {
			badgeText = pri + " · " + t.Status
			if t.Status == "done" {
				badgeTone = wire.TonePositive
			} else if t.Status == "error" || t.Status == "stopped" || t.Status == "interrupted" {
				badgeTone = wire.ToneDanger
			}
		}

		detailState := taskQueueState{Tab: s.Tab, OpenTask: t.TaskID}
		row := wire.Component{
			Type:     wire.ComponentRow,
			Key:      "qt:" + t.TaskID,
			Title:    nonEmpty(t.Title, t.TaskID),
			Subtitle: strings.Join(subParts, " · "),
			Icon:     icon,
			Badge:    &wire.Badge{Text: badgeText, Tone: badgeTone},
			Action:   ext.Open("open_qtask:"+t.TaskID, "", detailState, clipRunes(nonEmpty(t.Title, t.TaskID), 24)),
		}
		if r.UIVersion >= 6 && !t.isPersonaManaged() {
			var acts []wire.RowAction
			switch t.Status {
			case "backlog":
				acts = append(acts,
					wire.RowAction{Title: "立即入队", Icon: "check", Swipe: true, Action: wire.Action{ID: "qt_act:enqueue:" + t.TaskID}},
					wire.RowAction{Title: "置顶P0", Icon: "star", Action: wire.Action{ID: "qt_act:move_top:" + t.TaskID}},
					wire.RowAction{Title: "删除", Icon: "pause", Role: wire.ButtonRoleDestructive, Action: wire.Action{ID: "qt_act:delete:" + t.TaskID, Confirm: "确认删除该暂存任务？"}},
				)
			case "queued":
				acts = append(acts,
					wire.RowAction{Title: "置顶P0", Icon: "star", Swipe: true, Action: wire.Action{ID: "qt_act:move_top:" + t.TaskID}},
					wire.RowAction{Title: "放暂存", Icon: "pause", Swipe: true, Action: wire.Action{ID: "qt_act:defer:" + t.TaskID}},
					wire.RowAction{Title: "上移", Icon: "list", Action: wire.Action{ID: "qt_act:move_up:" + t.TaskID}},
					wire.RowAction{Title: "取消", Icon: "warning", Role: wire.ButtonRoleDestructive, Action: wire.Action{ID: "qt_act:cancel:" + t.TaskID, Confirm: "确认取消该排队任务？"}},
				)
			case "running", "waiting":
				acts = append(acts,
					wire.RowAction{Title: "停止", Icon: "pause", Role: wire.ButtonRoleDestructive, Swipe: true, Action: wire.Action{ID: "qt_act:stop:" + t.TaskID, Confirm: "确认停止正在执行的任务？"}},
				)
			default:
				acts = append(acts,
					wire.RowAction{Title: "重试入队", Icon: "refresh", Swipe: true, Action: wire.Action{ID: "qt_act:retry:" + t.TaskID}},
					wire.RowAction{Title: "删除", Icon: "pause", Role: wire.ButtonRoleDestructive, Action: wire.Action{ID: "qt_act:delete:" + t.TaskID, Confirm: "确认删除该历史任务？"}},
				)
			}
			row.Actions = acts
		}
		rows = append(rows, row)
	}
	return wire.Section{
		Title: title,
		Icon:  sectionIcon(r, icon),
		Items: rows,
	}
}

func (a *app) queueCreateSection(r *ext.UIRequest, available []studioAvailableRole) wire.Section {
	roleChoices := make([]wire.Choice, 0, len(available)+5)
	for _, ar := range available {
		if strings.TrimSpace(ar.ID) == "" {
			continue
		}
		roleChoices = append(roleChoices, wire.Choice{
			Value: ar.ID,
			Title: nonEmpty(ar.Label, "@"+ar.ID),
		})
	}
	if len(roleChoices) == 0 {
		roleChoices = []wire.Choice{
			{Value: "main", Title: "main · 主脑编排"},
			{Value: "fast", Title: "@fast · 硬只读快手"},
			{Value: "pm", Title: "@pm · 产品梳理"},
			{Value: "dev1", Title: "@dev · 研发实现"},
			{Value: "review1", Title: "@review · 只读审查"},
		}
	}
	return wire.Section{
		Title: "新建待执行任务",
		Icon:  sectionIcon(r, "edit"),
		Items: []wire.Component{
			{Type: wire.ComponentField, Name: "new_q_title", Label: "任务标题", Kind: wire.FieldKindText, Placeholder: "简短描述任务（可留空自动取指令首行）"},
			{Type: wire.ComponentField, Name: "new_q_prompt", Label: "执行指令", Kind: wire.FieldKindMultiline, Placeholder: "写明目标与约束"},
			{
				Type:    wire.ComponentField,
				Name:    "new_q_role",
				Label:   "执行角色（含自定义工作角色）",
				Kind:    wire.FieldKindChoice,
				Value:   "main",
				Choices: roleChoices,
			},
			{
				Type:  wire.ComponentField,
				Name:  "new_q_priority",
				Label: "优先级",
				Kind:  wire.FieldKindChoice,
				Value: "P1",
				Choices: []wire.Choice{
					{Value: "P0", Title: "P0 · 紧急置顶"},
					{Value: "P1", Title: "P1 · 普通"},
					{Value: "P2", Title: "P2 · 低优"},
				},
			},
			{Type: wire.ComponentButton, Title: "加入排队队列", Action: &wire.Action{ID: "q_create:queued", Submit: true}},
			{Type: wire.ComponentButton, Title: "先存暂存区", Action: &wire.Action{ID: "q_create:backlog", Submit: true}},
		},
	}
}

func (a *app) taskQueueDetailView(r *ext.UIRequest, s taskQueueState, resp studioQueueResponse) *wire.View {
	var target *studioQueueTask
	for _, list := range [][]studioQueueTask{resp.Backlog, resp.Queued, resp.Running, resp.Waiting, resp.Finished} {
		for i := range list {
			if list[i].TaskID == s.OpenTask {
				t := list[i]
				target = &t
				break
			}
		}
		if target != nil {
			break
		}
	}
	if target == nil {
		items := []wire.Component{{Type: wire.ComponentEmpty, Title: "该任务不存在或已删除", Icon: "info"}}
		if r.UIVersion < 3 {
			items = append(items, wire.Component{Type: wire.ComponentButton, Title: "返回", Action: &wire.Action{ID: "q_back"}})
		}
		return &wire.View{Title: "任务详情", State: ext.EncodeState(s), NoCache: true, Sections: []wire.Section{{Items: items}}}
	}

	sourceLabel := nonEmpty(target.Source, "-")
	if target.isPersonaManaged() {
		switch strings.ToLower(strings.TrimSpace(target.Source)) {
		case "persona_interaction":
			sourceLabel = "Persona 待确认交互"
		case "persona_plan":
			sourceLabel = "Persona 待启动计划"
		case "persona_session":
			sourceLabel = "Persona 活跃会话"
		default:
			sourceLabel = "Persona 后台异步任务"
		}
	}
	mdBody := fmt.Sprintf("**%s**\n\n- **编号**：`%s`\n- **状态**：`%s`　｜　**优先级**：`%s`\n- **项目 / 工作区**：`%s`　｜　**角色**：`%s`\n- **来源**：`%s`",
		nonEmpty(target.Title, target.TaskID), target.TaskID, target.Status, nonEmpty(target.Priority, "P1"),
		nonEmpty(target.CWD, "-"), nonEmpty(target.Role, "main"), sourceLabel)
	if strings.TrimSpace(target.CurrentStep) != "" {
		mdBody += "\n- **当前进展**：" + target.CurrentStep
	}
	if strings.TrimSpace(target.ExternalURL) != "" {
		mdBody += "\n- **Persona 任务页**：`" + target.ExternalURL + "`"
	}
	if strings.TrimSpace(target.LastSummary) != "" {
		heading := "**结果摘要**"
		if target.isPersonaManaged() {
			heading = "**阶段流水线**"
		}
		mdBody += "\n\n" + heading + "\n" + target.LastSummary
	}
	if strings.TrimSpace(target.Prompt) != "" {
		mdBody += "\n\n**执行指令**\n" + clipRunes(target.Prompt, 1200)
	}

	actItems := []wire.Component{}
	if target.isPersonaManaged() {
		actItems = append(actItems,
			wire.Component{Type: wire.ComponentButton, Title: "刷新实时进度", Action: &wire.Action{ID: "q_refresh"}},
			wire.Component{Type: wire.ComponentMarkdown, Text: "该任务由 Persona 后台异步托管执行，请在左侧「任务」页查看完整执行日志或中止任务。"},
		)
	} else {
		switch target.Status {
		case "backlog":
			actItems = append(actItems,
				wire.Component{Type: wire.ComponentButton, Title: "移入排队队列", Action: &wire.Action{ID: "qt_act:enqueue:" + target.TaskID}},
				wire.Component{Type: wire.ComponentButton, Title: "置顶为 P0", Action: &wire.Action{ID: "qt_act:move_top:" + target.TaskID}},
				wire.Component{Type: wire.ComponentButton, Title: "删除任务", Role: wire.ButtonRoleDestructive, Action: &wire.Action{ID: "qt_act:delete:" + target.TaskID, Confirm: "确认删除该暂存任务？"}},
			)
		case "queued":
			actItems = append(actItems,
				wire.Component{Type: wire.ComponentButton, Title: "置顶为 P0", Action: &wire.Action{ID: "qt_act:move_top:" + target.TaskID}},
				wire.Component{Type: wire.ComponentButton, Title: "上移顺位", Action: &wire.Action{ID: "qt_act:move_up:" + target.TaskID}},
				wire.Component{Type: wire.ComponentButton, Title: "下移顺位", Action: &wire.Action{ID: "qt_act:move_down:" + target.TaskID}},
				wire.Component{Type: wire.ComponentButton, Title: "放回暂存区", Action: &wire.Action{ID: "qt_act:defer:" + target.TaskID}},
				wire.Component{Type: wire.ComponentButton, Title: "取消任务", Role: wire.ButtonRoleDestructive, Action: &wire.Action{ID: "qt_act:cancel:" + target.TaskID, Confirm: "确认取消该排队任务？"}},
			)
		case "running", "waiting":
			actItems = append(actItems,
				wire.Component{Type: wire.ComponentButton, Title: "停止执行", Role: wire.ButtonRoleDestructive, Action: &wire.Action{ID: "qt_act:stop:" + target.TaskID, Confirm: "确认停止该正在执行的任务？"}},
			)
		default:
			actItems = append(actItems,
				wire.Component{Type: wire.ComponentButton, Title: "一键重试入队", Action: &wire.Action{ID: "qt_act:retry:" + target.TaskID}},
				wire.Component{Type: wire.ComponentButton, Title: "删除记录", Role: wire.ButtonRoleDestructive, Action: &wire.Action{ID: "qt_act:delete:" + target.TaskID, Confirm: "确认从看板删除该记录？"}},
			)
		}
	}
	if r.UIVersion < 3 {
		actItems = append(actItems, wire.Component{Type: wire.ComponentButton, Title: "返回看板", Action: &wire.Action{ID: "q_back"}})
	}

	return &wire.View{
		Title:        clipRunes(nonEmpty(target.Title, target.TaskID), 24),
		State:        ext.EncodeState(s),
		NoCache:      true,
		RefreshAfter: 30,
		Sections: []wire.Section{
			{Title: "任务信息", Icon: sectionIcon(r, "doc"), Items: []wire.Component{{Type: wire.ComponentMarkdown, Text: mdBody}}},
			{Title: "调度操作", Icon: sectionIcon(r, "settings"), Items: actItems},
		},
	}
}

func (a *app) taskQueueAction(ctx context.Context, r *ext.UIRequest) (*wire.ActionResult, error) {
	var s taskQueueState
	_ = r.DecodeState(&s)
	s.Tab = normalizeQueueTab(s.Tab)

	renderToast := func(toast string) (*wire.ActionResult, error) {
		r.State = ext.EncodeState(s)
		v, err := a.taskQueueView(ctx, r)
		if err != nil {
			return nil, err
		}
		return &wire.ActionResult{Toast: toast, View: v}, nil
	}

	switch {
	case r.Action == "start_studio":
		msg, err := a.startLocalStudioBackend(ctx)
		if err != nil {
			return renderToast(err.Error())
		}
		return renderToast(msg)

	case r.Action == "q_refresh":
		return renderToast("已刷新任务队列状态")

	case r.Action == "q_back":
		s.OpenTask = ""
		return renderToast("")

	case r.Action == "q_switch_tab":
		s.Tab = normalizeQueueTab(r.Values["qtab"])
		s.OpenTask = ""
		return renderToast("")

	case r.Action == "q_set_concurrency":
		raw := strings.TrimSpace(r.Values["q_max_concurrent"])
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return renderToast("请输入 1 到 16 之间的并发数")
		}
		n := int(f + 0.5)
		if n < 1 || n > 16 {
			return renderToast("同时执行并发数必须在 1 到 16 之间")
		}
		var resp studioQueueResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/queue/settings", map[string]any{"max_concurrent": n}, &resp); err != nil {
			return renderToast("调节并发数失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Message, fmt.Sprintf("并发槽位已调整为 %d", n)))

	case r.Action == "q_set_cap":
		raw := strings.TrimSpace(r.Values["q_max_queue_size"])
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 200 {
			return renderToast("等待队列上限须在 0（不限）到 200 之间")
		}
		var resp studioQueueResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/queue/settings", map[string]any{"max_queue_size": n}, &resp); err != nil {
			return renderToast("设置等待上限失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Message, "已更新等待队列上限"))

	case r.Action == "q_toggle_pause":
		var cur studioQueueResponse
		_ = a.callStudioAPI(ctx, http.MethodGet, "/api/queue", nil, &cur)
		wantAutoDispatch := switchTarget(r.Values, "q_auto_dispatch", cur.Control.Paused)
		paused := !wantAutoDispatch
		var resp studioQueueResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/queue/settings", map[string]any{"paused": paused}, &resp); err != nil {
			return renderToast("切换派发状态失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Message, "已更新队列派发状态"))

	case r.Action == "q_toggle_cwd_lock":
		var cur studioQueueResponse
		_ = a.callStudioAPI(ctx, http.MethodGet, "/api/queue", nil, &cur)
		wantLock := switchTarget(r.Values, "q_serialize_same_cwd", !cur.effectiveSerializeSameCWD())
		var resp studioQueueResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/queue/settings", map[string]any{"serialize_same_cwd": wantLock}, &resp); err != nil {
			return renderToast("切换同目录写锁失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Message, "已更新同目录写任务串行锁状态"))

	case strings.HasPrefix(r.Action, "q_create:"):
		target := strings.TrimPrefix(r.Action, "q_create:")
		title := strings.TrimSpace(r.Values["new_q_title"])
		prompt := strings.TrimSpace(r.Values["new_q_prompt"])
		if title == "" && prompt == "" {
			return renderToast("请先填写任务标题或执行指令")
		}
		var resp studioQueueResponse
		payload := map[string]any{
			"title":    title,
			"prompt":   prompt,
			"role":     nonEmpty(r.Values["new_q_role"], "main"),
			"priority": nonEmpty(r.Values["new_q_priority"], "P1"),
			"target":   target,
			"source":   "sidebar",
		}
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/queue/tasks", payload, &resp); err != nil {
			return renderToast("新建任务失败：" + err.Error())
		}
		return renderToast(nonEmpty(resp.Message, "任务已添加"))

	case strings.HasPrefix(r.Action, "qt_act:"):
		parts := strings.SplitN(strings.TrimPrefix(r.Action, "qt_act:"), ":", 2)
		if len(parts) != 2 {
			return renderToast("操作参数无效")
		}
		act, tid := parts[0], parts[1]
		var resp studioQueueResponse
		if err := a.callStudioAPI(ctx, http.MethodPost, "/api/queue/tasks/action", map[string]any{"task_id": tid, "action": act}, &resp); err != nil {
			return renderToast("操作失败：" + err.Error())
		}
		if act == "delete" && s.OpenTask == tid {
			s.OpenTask = ""
			r.State = ext.EncodeState(s)
			v, err := a.taskQueueView(ctx, r)
			if err != nil {
				return nil, err
			}
			return &wire.ActionResult{Toast: nonEmpty(resp.Message, "已删除任务"), View: v, Pop: r.UIVersion >= 3}, nil
		}
		return renderToast(nonEmpty(resp.Message, "操作已完成"))
	}

	return renderToast("")
}
