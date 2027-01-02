package bridge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/kbsync"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"github.com/xiao1icheng/persona-lark/internal/teamcollab"
)

// TieredPersonaAPI is an optional extension implemented by *persona.Client for role-targeted launches.
type TieredPersonaAPI interface {
	StartConversationWithOptions(ctx context.Context, prompt, clientMsgID string, opts persona.ConversationOptions) (machineID, sessionID string, err error)
	ResolveRoleExecution(ctx context.Context, roleHandle string) (launcher, model, effort string, ok bool)
}

// InboxSnapshotView carries private-inbox status for Lark /inbox cards without coupling bridge to inbox.
type InboxSnapshotView struct {
	Paused            bool
	Pending           int
	Snoozed           int
	DebounceSec       int
	Coalesced         int
	Samples           int
	AdoptionPct       float64
	GroupAtMe         bool
	GroupSkipAtAll    bool
	GroupFocusMode    bool
	GroupAckMode      string
	FocusChatsCount   int
	AutoReply         bool
	AutoReplyNotice   bool
	AlwaysReviewCount int
	VipWatchEnabled   bool
	VipWatchCount     int
	VipUrgentAfterMin int
	VipFoldedCount    int
}

// ShortcutDeps wires optional todo, private-inbox, and on-demand triage actions into Bridge quick commands.
type ShortcutDeps struct {
	ListTodos        func(ctx context.Context) ([]cards.TodoCardItem, string)
	CompleteTodo     func(ctx context.Context, id, source string) error
	InboxStatus      func(ctx context.Context) (InboxSnapshotView, bool)
	SetInboxPause    func(ctx context.Context, paused bool) error
	SetInboxGroup    func(ctx context.Context, enabled bool) error
	SetInboxAuto     func(ctx context.Context, enabled bool) error
	SetInboxGroupAck func(ctx context.Context, mode string) error
	SetInboxVip      func(ctx context.Context, enabled bool) error
	TriggerTriage    func(ctx context.Context) error
	SendTriageReply  func(ctx context.Context, item store.TriageItem) error
	// OnTaskStart runs once when a non-readonly task begins execution (e.g. moving a pending Yunxiao Req to 「处理中」).
	OnTaskStart func(ctx context.Context, title, prompt, role string, readOnly bool) string
}

// SetShortcuts installs optional handlers for /todo, /inbox, and /triage commands.
func (e *Engine) SetShortcuts(deps ShortcutDeps) {
	e.mu.Lock()
	e.shortcuts = deps
	e.mu.Unlock()
}

func (e *Engine) getShortcuts() ShortcutDeps {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.shortcuts
}

type roleSpec struct {
	handle    string
	label     string
	directive string
	readOnly  bool
}

var roleShortcuts = map[string]roleSpec{
	"/fast":   {handle: "fast", label: "@fast 快手", directive: prompts.FastDirective, readOnly: true},
	"/pm":     {handle: "pm", label: "@pm 产品", directive: prompts.PMDirective, readOnly: false},
	"/design": {handle: "design", label: "@design 设计", directive: prompts.DesignDirective, readOnly: false},
	"/dev":    {handle: "dev1", label: "@dev 研发", directive: prompts.DevDirective, readOnly: false},
	"/review": {handle: "review1", label: "@review 红队审查", directive: prompts.ReviewDirective, readOnly: true},
}

// ShouldAutoRouteFast conservatively identifies short, purely read-only lookup queries
// that can run on lightweight @fast instead of heavy main orchestration, saving tokens and latency.
// Any write, dev, design, PM, review, approval, or multi-line task fails closed back to main.
func ShouldAutoRouteFast(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.Contains(trimmed, "\n") {
		return false
	}
	if len([]rune(trimmed)) > 140 {
		return false
	}
	if standalone.HasWriteIntent(trimmed) {
		return false
	}
	low := strings.ToLower(trimmed)
	for _, block := range []string{
		"需求", "缺陷", "原型", "设计", "方案", "规划", "审查", "复盘", "拉取", "处理", "排查并",
		"审批", "批准", "放行", "发版", "上线", "合入", "合并", "分支", "pr", "mr", "sql",
		"bug", "review", "design", "prd", "spec", "plan", "refactor", "test", "验证", "测试",
		"帮我写", "写个", "生成", "整理报告", "出报告", "出文档", "周报", "日报", "报价",
	} {
		if strings.Contains(low, block) {
			return false
		}
	}
	for _, cue := range []string{
		"看下", "看一下", "查下", "查一下", "帮我看", "帮我查", "给我看", "查查", "查看",
		"列出", "有哪些", "是什么", "在哪", "状态怎么样", "进度怎么样", "目前状态", "检查状态",
		"总结一下", "多少", "show ", "list ", "check ", "what is ", "where is ", "status of ",
	} {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}

// parseRoleCommand splits "/fast <prompt>" style commands into roleSpec and remaining user prompt.
func parseRoleCommand(text string) (roleSpec, string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return roleSpec{}, text, false
	}
	cmd, rest, _ := strings.Cut(trimmed, " ")
	spec, ok := roleShortcuts[strings.ToLower(strings.TrimSpace(cmd))]
	if !ok {
		return roleSpec{}, text, false
	}
	return spec, strings.TrimSpace(rest), true
}

func directiveForWorkRole(wr config.WorkRole) string {
	base := ""
	switch config.NormalizeWorkRoleGroup(wr.Group) {
	case "pm":
		base = prompts.PMDirective
	case "design":
		base = prompts.DesignDirective
	case "dev":
		base = prompts.DevDirective
	case "review":
		base = prompts.ReviewDirective
	case "fast":
		base = prompts.FastDirective
	}
	custom := strings.TrimSpace(wr.Prompt)
	if custom == "" {
		return base
	}
	header := fmt.Sprintf("【工作角色规范 @%s · %s】\n%s\n\n用户请求：", wr.ID, wr.DisplayName, custom)
	if base != "" && !strings.Contains(custom, "【") {
		return header
	}
	return header
}

// parseRoleCommandForConfig resolves both built-in shortcuts (/fast, /pm, /design, /dev, /review)
// and any user-defined WorkRoles (e.g. /dev5, /qa, /dba, @qa), picking the first enabled role for group aliases.
func (e *Engine) parseRoleCommand(text string) (roleSpec, string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "@") {
		return roleSpec{}, text, false
	}
	cmdRaw, rest, _ := strings.Cut(trimmed, " ")
	cmd := strings.ToLower(strings.TrimSpace(cmdRaw))
	roleID := strings.TrimPrefix(strings.TrimPrefix(cmd, "/"), "@")
	rest = strings.TrimSpace(rest)

	cfg := e.liveConfig()
	if cfg != nil && roleID != "" {
		// Direct match against configured custom/built-in work roles (e.g. /dev5, /qa, @dba)
		if wr, ok := cfg.FindWorkRole(roleID); ok && wr.Enabled {
			// Preserve canonical directives for the 5 built-in shortcuts when matching default IDs
			if defSpec, isBuiltIn := roleShortcuts["/"+roleID]; isBuiltIn && strings.HasPrefix(cmd, "/") {
				defSpec.readOnly = wr.ReadOnly
				if strings.TrimSpace(wr.DisplayName) != "" {
					defSpec.label = "@" + wr.ID + " " + wr.DisplayName
				}
				return defSpec, rest, true
			}
			lbl := strings.TrimSpace(wr.DisplayName)
			if lbl == "" {
				lbl = "@" + wr.ID
			} else if !strings.HasPrefix(lbl, "@") {
				lbl = "@" + wr.ID + " " + lbl
			}
			return roleSpec{
				handle:    wr.ID,
				label:     lbl,
				directive: directiveForWorkRole(wr),
				readOnly:  wr.ReadOnly,
			}, rest, true
		}
		// Group shortcut (e.g. /dev -> first enabled dev role, /review -> first enabled review role)
		if strings.HasPrefix(cmd, "/") {
			if baseSpec, isBuiltIn := roleShortcuts[cmd]; isBuiltIn {
				grp := config.NormalizeWorkRoleGroup(roleID)
				if grp != "" {
					if candidates := cfg.EnabledWorkRolesByGroup(grp); len(candidates) > 0 {
						picked := candidates[0]
						baseSpec.handle = picked.ID
						baseSpec.readOnly = picked.ReadOnly
						return baseSpec, rest, true
					}
				}
				return baseSpec, rest, true
			}
		}
	}
	if strings.HasPrefix(cmd, "/") {
		return parseRoleCommand(text)
	}
	return roleSpec{}, text, false
}

// handleInlineCommand executes instant Lark commands (/help, /todo, /inbox, /triage) without occupying a worker slot.
func (e *Engine) handleInlineCommand(ctx context.Context, msg InboundMessage, text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	deps := e.getShortcuts()

	switch {
	case lower == "/queue" || strings.HasPrefix(lower, "/queue ") || lower == "队列" || lower == "看板" || lower == "/backlog" || strings.HasPrefix(lower, "/backlog "):
		e.handleQueueCommand(ctx, msg, strings.TrimSpace(text))
		return true

	case lower == "/progress" || lower == "进度" || lower == "任务进度" || lower == "/workers":
		if e.commandBot != nil {
			summary, items := e.buildMultiTaskView(e.now())
			ncfg := e.effectiveNotifications()
			card := cards.MultiTaskProgressCard(e.now().Local().Format("01-02 15:04"), items, summary, true, ncfg.ProgressIntervalMin)
			_, _ = e.commandBot.SendCard(ctx, msg.ChatID, card)
		}
		return true

	case lower == "/new" || lower == "新会话":
		_ = e.store.SetKV("reset:"+msg.ChatID, "1")
		if e.commandBot != nil {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "已开启干净新会话：下一条消息将创建新的 Persona 会话，不再携带旧话题上下文。")
		}
		return true

	case lower == "/cwd" || strings.HasPrefix(lower, "/cwd "):
		_, arg, _ := strings.Cut(strings.TrimSpace(text), " ")
		e.handleCWDCommand(ctx, msg, strings.TrimSpace(arg))
		return true

	case lower == "/history" || strings.HasPrefix(lower, "/history ") || lower == "历史":
		limit := 6
		if strings.HasPrefix(lower, "/history ") {
			if n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(lower, "/history "))); err == nil && n > 0 {
				if n > 10 {
					n = 10
				}
				limit = n
			}
		}
		if e.commandBot != nil {
			raw := e.store.ListTasks(limit)
			items := make([]cards.TaskHistoryItem, 0, len(raw))
			for _, t := range raw {
				items = append(items, cards.TaskHistoryItem{
					TaskID:    t.TaskID,
					Title:     t.Title,
					Status:    t.Status,
					CWD:       t.CWD,
					UpdatedAt: t.UpdatedAt.Local().Format("01-02 15:04"),
					Summary:   t.LastSummary,
				})
			}
			activeCWD, _ := e.resolveWorkspace(msg.ChatID, "")
			_, _ = e.commandBot.SendCard(ctx, msg.ChatID, cards.TaskHistoryCard(items, activeCWD))
		}
		return true

	case lower == "/help" || lower == "帮助" || lower == "指令":
		if e.commandBot != nil {
			_, _ = e.commandBot.SendCard(ctx, msg.ChatID, cards.ShortcutHelpCard())
		}
		return true

	case lower == "/todo" || lower == "待办" || lower == "/todos":
		if e.commandBot != nil {
			var items []cards.TodoCardItem
			note := "未配置待办源。"
			if deps.ListTodos != nil {
				items, note = deps.ListTodos(ctx)
			}
			st := e.Status()
			_, _ = e.commandBot.SendCard(ctx, msg.ChatID, cards.TodoListCard("今日待办与在途任务", items, st.ActiveTasks, note))
		}
		return true

	case lower == "/inbox" || lower == "/inbox status" || lower == "/inbox pause" || lower == "/inbox resume" ||
		lower == "/inbox group on" || lower == "/inbox group off" || lower == "/inbox auto on" || lower == "/inbox auto off" ||
		lower == "/inbox vip on" || lower == "/inbox vip off" ||
		lower == "/inbox ack react" || lower == "/inbox ack reply" || lower == "/inbox ack manual" || lower == "/inbox ack auto":
		if e.commandBot != nil {
			switch lower {
			case "/inbox pause":
				if deps.SetInboxPause != nil {
					_ = deps.SetInboxPause(ctx, true)
				}
			case "/inbox resume":
				if deps.SetInboxPause != nil {
					_ = deps.SetInboxPause(ctx, false)
				}
			case "/inbox group on":
				if deps.SetInboxGroup != nil {
					_ = deps.SetInboxGroup(ctx, true)
				}
			case "/inbox group off":
				if deps.SetInboxGroup != nil {
					_ = deps.SetInboxGroup(ctx, false)
				}
			case "/inbox auto on":
				if deps.SetInboxAuto != nil {
					_ = deps.SetInboxAuto(ctx, true)
				}
			case "/inbox auto off":
				if deps.SetInboxAuto != nil {
					_ = deps.SetInboxAuto(ctx, false)
				}
			case "/inbox vip on":
				if deps.SetInboxVip != nil {
					_ = deps.SetInboxVip(ctx, true)
				}
			case "/inbox vip off":
				if deps.SetInboxVip != nil {
					_ = deps.SetInboxVip(ctx, false)
				}
			case "/inbox ack react", "/inbox ack reply", "/inbox ack manual", "/inbox ack auto":
				if deps.SetInboxGroupAck != nil {
					_ = deps.SetInboxGroupAck(ctx, strings.TrimPrefix(lower, "/inbox ack "))
				}
			}
			if deps.InboxStatus != nil {
				if v, ok := deps.InboxStatus(ctx); ok {
					_, _ = e.commandBot.SendCard(ctx, msg.ChatID, cards.InboxStatusCardEx(cards.InboxStatusMeta{
						Paused:            v.Paused,
						Pending:           v.Pending,
						Snoozed:           v.Snoozed,
						DebounceSec:       v.DebounceSec,
						Coalesced:         v.Coalesced,
						Samples:           v.Samples,
						AdoptionPct:       v.AdoptionPct,
						GroupAtMe:         v.GroupAtMe,
						GroupSkipAtAll:    v.GroupSkipAtAll,
						GroupFocusMode:    v.GroupFocusMode,
						GroupAckMode:      v.GroupAckMode,
						FocusChatsCount:   v.FocusChatsCount,
						AutoReply:         v.AutoReply,
						AutoReplyNotice:   v.AutoReplyNotice,
						AlwaysReviewCount: v.AlwaysReviewCount,
						VipWatchEnabled:   v.VipWatchEnabled,
						VipWatchCount:     v.VipWatchCount,
						VipUrgentAfterMin: v.VipUrgentAfterMin,
						VipFoldedCount:    v.VipFoldedCount,
					}))
					return true
				}
			}
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "私聊智能回复监控当前未启用（设置 STUDIO_INBOX_PROFILE 后自动接通）。")
		}
		return true

	case lower == "/triage" || lower == "未读分拣" || lower == "群消息汇总":
		if deps.TriggerTriage == nil {
			if e.commandBot != nil {
				_, _ = e.commandBot.SendText(ctx, msg.ChatID, "未配置未读分拣触发器。")
			}
			return true
		}
		if e.commandBot != nil {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "已触发未读实证分拣，核验完成后将由指挥 Bot 推送拍板卡。")
		}
		go func() {
			_ = deps.TriggerTriage(context.Background())
		}()
		return true

	case lower == "/kb" || strings.HasPrefix(lower, "/kb "):
		_, arg, _ := strings.Cut(strings.TrimSpace(text), " ")
		e.handleKBCommand(ctx, msg, strings.TrimSpace(arg))
		return true

	case lower == "/team" || strings.HasPrefix(lower, "/team ") || lower == "/feed" || strings.HasPrefix(lower, "/feed "):
		_, arg, _ := strings.Cut(strings.TrimSpace(text), " ")
		e.handleTeamFeedCommand(ctx, msg, strings.TrimSpace(arg))
		return true

	case lower == "/conflicts" || strings.HasPrefix(lower, "/conflicts ") || lower == "/conflict" || strings.HasPrefix(lower, "/conflict "):
		_, arg, _ := strings.Cut(strings.TrimSpace(text), " ")
		e.handleTeamConflictsCommand(ctx, msg, strings.TrimSpace(arg))
		return true
	}
	return false
}

func (e *Engine) buildQueueBoardCard() map[string]any {
	qc := e.SyncQueueControl()
	snap := e.store.GetQueueSnapshot(qc.MaxConcurrent, qc.MaxQueueSize, 5)
	e.mu.Lock()
	serializeSameCWD := qc.EffectiveSerializeSameCWD(e.cfg.EffectiveNotifications().SerializeSameCWD)
	e.mu.Unlock()
	personaQueued := 0
	personaRunning := 0
	personaWaiting := 0
	personaError := ""
	var personaLines []string
	var personaQueuedLines []string

	localRunningSess := map[string]bool{}
	localWaitingSess := map[string]bool{}
	for _, r := range snap.Running {
		if sid := strings.TrimSpace(r.PersonaSessionID); sid != "" {
			localRunningSess[sid] = true
		}
	}
	for _, w := range snap.Waiting {
		if sid := strings.TrimSpace(w.PersonaSessionID); sid != "" {
			localWaitingSess[sid] = true
		}
	}

	if e.persona != nil {
		pctx, pcancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer pcancel()

		var (
			wg        sync.WaitGroup
			tasks     []persona.TaskSummary
			tasksErr  error
			hasTasks  bool
			sessions  []persona.SessionSummary
			sessErr   error
			ixList    []persona.Interaction
			ixErr     error
			plans     []persona.TaskPlan
			plansErr  error
		)
		if inspector, ok := e.persona.(interface {
			ListTasks(ctx context.Context) ([]persona.TaskSummary, error)
		}); ok && inspector != nil {
			hasTasks = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				tasks, tasksErr = inspector.ListTasks(pctx)
			}()
		}
		wg.Add(3)
		go func() {
			defer wg.Done()
			sessions, sessErr = e.persona.ListSessions(pctx, 100)
		}()
		go func() {
			defer wg.Done()
			ixList, ixErr = e.persona.ListInteractions(pctx)
		}()
		go func() {
			defer wg.Done()
			plans, plansErr = e.persona.ListTaskPlans(pctx, "")
		}()
		wg.Wait()

		var errParts []string
		if hasTasks && tasksErr != nil {
			errParts = append(errParts, "后台任务")
		}
		if sessErr != nil {
			errParts = append(errParts, "活跃会话")
		}
		if ixErr != nil {
			errParts = append(errParts, "待确认交互")
		}
		if plansErr != nil {
			errParts = append(errParts, "待启动计划")
		}
		if len(errParts) > 0 {
			personaError = "部分 Persona 状态拉取超时/失败（" + strings.Join(errParts, "、") + "）"
		}

		todoRunningSess := map[string]bool{}
		todoWaitingSess := map[string]bool{}
		seenTodoIDs := map[string]bool{}
		if hasTasks {
			for _, pt := range tasks {
				if strings.TrimSpace(pt.ID) == "" || pt.IsTerminal() {
					continue
				}
				if pt.NeedsOwnerApproval() {
					personaWaiting++
					seenTodoIDs[strings.TrimSpace(pt.ID)] = true
					for _, sid := range pt.PlanDiscoveryConversations() {
						todoWaitingSess[sid] = true
					}
					for _, ag := range pt.Agents {
						if sid := strings.TrimSpace(ag.SessionID); sid != "" {
							todoWaitingSess[sid] = true
						}
					}
				} else if pt.IsRunning() {
					personaRunning++
					seenTodoIDs[strings.TrimSpace(pt.ID)] = true
					for _, sid := range pt.PlanDiscoveryConversations() {
						todoRunningSess[sid] = true
					}
					for _, ag := range pt.Agents {
						if sid := strings.TrimSpace(ag.SessionID); sid != "" {
							todoRunningSess[sid] = true
						}
					}
					title := strings.TrimSpace(pt.Title)
					if title == "" {
						title = pt.ID
					}
					personaLines = append(personaLines, redact.Text(fmt.Sprintf("%s（%s）", title, pt.ProgressSummary())))
				} else if pt.IsQueued() {
					personaQueued++
					seenTodoIDs[strings.TrimSpace(pt.ID)] = true
					title := strings.TrimSpace(pt.Title)
					if title == "" {
						title = pt.ID
					}
					personaQueuedLines = append(personaQueuedLines, redact.Text(fmt.Sprintf("%s（%s）", title, pt.ProgressSummary())))
				}
			}
		}
		if ixErr == nil {
			seenIx := map[string]bool{}
			for _, ix := range ixList {
				id := strings.TrimSpace(ix.ID)
				if id == "" || seenIx[id] || persona.IsNoiseScreenInteraction(ix) {
					continue
				}
				sid := strings.TrimSpace(ix.SessionID)
				if sid != "" && (localWaitingSess[sid] || todoWaitingSess[sid]) {
					continue
				}
				seenIx[id] = true
				personaWaiting++
			}
		}
		if plansErr == nil {
			seenPlans := map[string]bool{}
			for _, pl := range plans {
				pid := pl.ResolvedID()
				if pid == "" || seenPlans[pid] || !pl.NeedsStartApproval() || pl.IsClosed() || pl.HasStartedOrTerminalEvidence() {
					continue
				}
				cid := pl.ResolvedConversationID()
				if cid != "" && (localWaitingSess[cid] || todoWaitingSess[cid]) {
					continue
				}
				seenPlans[pid] = true
				personaWaiting++
			}
		}
		if sessErr == nil {
			seenSess := map[string]bool{}
			for _, s := range sessions {
				sid := strings.TrimSpace(s.ResolvedID())
				if sid == "" || seenSess[sid] || !s.IsRunning() {
					continue
				}
				if localRunningSess[sid] || localWaitingSess[sid] || todoRunningSess[sid] || todoWaitingSess[sid] {
					continue
				}
				if tid := s.ResolvedTodoID(); tid != "" && seenTodoIDs[tid] {
					continue
				}
				seenSess[sid] = true
				personaRunning++
				title := strings.TrimSpace(s.Title)
				if title == "" {
					title = "Persona 活跃会话"
				}
				act := strings.TrimSpace(s.ResolvedActivity())
				if act != "" {
					personaLines = append(personaLines, redact.Text(fmt.Sprintf("%s（%s）", title, act)))
				} else {
					personaLines = append(personaLines, redact.Text(title+"（会话执行中）"))
				}
			}
		}
	}
	dualLane := e.lanesEnabled()
	devActive, devMax := e.slotPool.InUse(), e.slotPool.Limit()
	opsActive, opsMax := 0, 0
	activeSlots, maxSlots := devActive, devMax
	shrinking := e.slotPool.IsShrinking()
	if dualLane && e.opsSlotPool != nil {
		opsActive, opsMax = e.opsSlotPool.InUse(), e.opsSlotPool.Limit()
		activeSlots = devActive + opsActive
		maxSlots = devMax + opsMax
		shrinking = shrinking || e.opsSlotPool.IsShrinking()
	}
	return cards.QueueBoardCard(cards.QueueBoardMeta{
		ActiveSlots:        activeSlots,
		MaxSlots:           maxSlots,
		DualLaneEnabled:    dualLane,
		DevActiveSlots:     devActive,
		DevMaxSlots:        devMax,
		OpsActiveSlots:     opsActive,
		OpsMaxSlots:        opsMax,
		Shrinking:          shrinking,
		MaxQueueSize:       snap.Control.MaxQueueSize,
		Paused:             snap.Control.Paused,
		SerializeSameCWD:   serializeSameCWD,
		RunningCount:       len(snap.Running),
		PersonaRunning:     personaRunning,
		WaitingCount:       len(snap.Waiting),
		PersonaWaiting:     personaWaiting,
		PersonaQueued:      personaQueued,
		PersonaError:       personaError,
		PersonaActiveLines: personaLines,
		PersonaQueuedLines: personaQueuedLines,
		Queued:             snap.Queued,
		Backlog:            snap.Backlog,
	})
}

func (e *Engine) handleQueueCommand(ctx context.Context, msg InboundMessage, raw string) {
	if e.commandBot == nil {
		return
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	// Support `/backlog <content>` shorthand as `/queue add <content>`.
	if lower == "/backlog" || strings.HasPrefix(lower, "/backlog ") {
		_, content, _ := strings.Cut(raw, " ")
		content = strings.TrimSpace(content)
		if content == "" {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "用法：`/backlog <任务内容>` 或 `/queue add <任务内容>`（仅存入暂存区，不自动执行）")
			return
		}
		e.createBacklogFromCommand(ctx, msg, content)
		return
	}

	_, rest, hasArg := strings.Cut(raw, " ")
	rest = strings.TrimSpace(rest)
	if !hasArg || rest == "" {
		_, _ = e.commandBot.SendCard(ctx, msg.ChatID, e.buildQueueBoardCard())
		return
	}
	sub, arg, _ := strings.Cut(rest, " ")
	subLower := strings.ToLower(strings.TrimSpace(sub))
	arg = strings.TrimSpace(arg)

	switch subLower {
	case "add", "backlog":
		if arg == "" {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "用法：`/queue add <任务内容>`（支持前缀 `@工作区` 或 `/dev` `/fast` 指定角色）")
			return
		}
		e.createBacklogFromCommand(ctx, msg, arg)

	case "dev", "ops":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 || n > 16 {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, fmt.Sprintf("用法：`/queue %s <1-16>`（例如 `/queue dev 2` 或 `/queue ops 3` 热调单轨并发数）", subLower))
			return
		}
		var devPtr, opsPtr *int
		if subLower == "dev" {
			devPtr = &n
		} else {
			opsPtr = &n
		}
		if _, err := e.SetLaneConcurrency(devPtr, opsPtr); err != nil {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "调整双轨并发槽位失败："+err.Error())
			return
		}
		_, _ = e.commandBot.SendCard(ctx, msg.ChatID, e.buildQueueBoardCard())

	case "size", "concurrency", "slots":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 || n > 16 {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "用法：`/queue size <1-16>`（例如 `/queue size 4` 热调整并发执行槽位数）")
			return
		}
		if _, err := e.SetMaxConcurrent(n); err != nil {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "调整并发槽位失败："+err.Error())
			return
		}
		_, _ = e.commandBot.SendCard(ctx, msg.ChatID, e.buildQueueBoardCard())

	case "cap", "limit":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 0 || n > 200 {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "用法：`/queue cap <0-200>`（0 表示不限等待队列条数）")
			return
		}
		if _, err := e.UpdateQueueSettings(nil, &n, nil); err != nil {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "调整等待队列上限失败："+err.Error())
			return
		}
		_, _ = e.commandBot.SendCard(ctx, msg.ChatID, e.buildQueueBoardCard())

	case "cwdlock", "lock", "serialize":
		argLow := strings.ToLower(strings.TrimSpace(arg))
		switch argLow {
		case "on", "true", "1", "开", "开启":
			if _, err := e.SetSerializeSameCWD(true); err != nil {
				_, _ = e.commandBot.SendText(ctx, msg.ChatID, "切换同目录写锁失败："+err.Error())
				return
			}
			_, _ = e.commandBot.SendCard(ctx, msg.ChatID, e.buildQueueBoardCard())
		case "off", "false", "0", "关", "关闭":
			if _, err := e.SetSerializeSameCWD(false); err != nil {
				_, _ = e.commandBot.SendText(ctx, msg.ChatID, "切换同目录写锁失败："+err.Error())
				return
			}
			_, _ = e.commandBot.SendCard(ctx, msg.ChatID, e.buildQueueBoardCard())
		default:
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "用法：`/queue cwdlock off`（关闭同目录串行锁，释放真并发）或 `/queue cwdlock on`（开启同目录写任务串行）")
		}

	case "pause", "stop":
		if _, err := e.SetQueuePaused(true); err != nil {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "暂停派发失败："+err.Error())
			return
		}
		_, _ = e.commandBot.SendCard(ctx, msg.ChatID, e.buildQueueBoardCard())

	case "resume", "start":
		if _, err := e.SetQueuePaused(false); err != nil {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "恢复派发失败："+err.Error())
			return
		}
		_, _ = e.commandBot.SendCard(ctx, msg.ChatID, e.buildQueueBoardCard())

	default:
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "队列快捷指令：\n- `/queue` — 查看队列与槽位看板卡\n- `/queue size <1-16>` — 实时热调同时执行并发数\n- `/queue cap <0-200>` — 设置等待队列上限（0=不限）\n- `/queue cwdlock on|off` — 开启/关闭同目录写任务串行锁\n- `/queue pause` / `/queue resume` — 暂停/恢复自动派发\n- `/queue add <任务内容>` — 存入暂存区（backlog），待手动入队")
	}
}

func (e *Engine) createBacklogFromCommand(ctx context.Context, msg InboundMessage, text string) {
	roleSpec, roleRest, hasRole := e.parseRoleCommand(text)
	promptSrc := text
	roleName := "main"
	roleHandle := ""
	readOnly := false
	if hasRole && roleRest != "" {
		promptSrc = roleRest
		roleName = roleSpec.handle
		roleHandle = roleSpec.handle
		readOnly = roleSpec.readOnly
	}
	cwd, cleanPrompt := e.resolveWorkspace(msg.ChatID, promptSrc)
	title := cleanTaskTitle(cleanPrompt)
	if hasRole {
		title = clipTitle("[" + roleSpec.label + "] " + title)
		cleanPrompt = roleSpec.directive + cleanPrompt
	}
	rec := store.TaskRecord{
		ChatID:      msg.ChatID,
		Title:       title,
		Prompt:      cleanPrompt,
		CWD:         cwd,
		Role:        roleName,
		RoleHandle:  roleHandle,
		ReadOnly:    readOnly,
		Priority:    "P1",
		Source:      "lark",
		Status:      "backlog",
		CurrentStep: "已存入暂存区，待看板手动入队",
	}
	created, _, err := e.store.CreateQueuedTask(rec, 0)
	if err != nil {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "写入暂存区失败："+err.Error())
		return
	}
	_, _ = e.commandBot.SendText(ctx, msg.ChatID, fmt.Sprintf("已加入任务看板暂存区（%s）：%s\n目录：`%s` · 角色：`%s`\n在桌面控制台或 Persona 侧边栏「任务队列看板」中可排序、调优先级并一键入队。", created.TaskID, created.Title, cwdDisplayName(created.CWD), created.Role))
}

func (e *Engine) liveConfig() *config.Config {
	if e.cfg != nil && strings.TrimSpace(e.cfg.StudioHome) != "" {
		cfgPath := filepath.Join(e.cfg.StudioHome, "config.json")
		if _, err := os.Stat(cfgPath); err == nil {
			if latest, lErr := config.Load(e.cfg.StudioHome); lErr == nil && latest != nil {
				return latest
			}
		}
	}
	return e.cfg
}

func (e *Engine) handleKBCommand(ctx context.Context, msg InboundMessage, arg string) {
	if e.commandBot == nil {
		return
	}
	if arg == "" {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "用法：/kb <关键词>（可选前缀 team / local，如 `/kb team 发版规范`）")
		return
	}
	scope := "all"
	query := arg
	if head, rest, ok := strings.Cut(arg, " "); ok {
		h := strings.ToLower(strings.TrimSpace(head))
		if (h == "team" || h == "local" || h == "all") && strings.TrimSpace(rest) != "" {
			scope = h
			query = strings.TrimSpace(rest)
		}
	}
	res := kbsync.Query(e.liveConfig(), kbsync.QueryOptions{
		Query: query,
		Scope: scope,
		Role:  "main",
		TopK:  5,
	})
	if !res.OK {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "知识库检索失败："+res.Error)
		return
	}
	if len(res.Hits) == 0 {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, fmt.Sprintf("未命中「%s」（scope=%s）。请确认已同步云端知识库或调整关键词。", query, scope))
		return
	}
	lines := []string{fmt.Sprintf("知识库检索「%s」命中 %d 条（scope=%s）：", query, len(res.Hits), scope)}
	for i, h := range res.Hits {
		staleTag := ""
		if h.StaleWarning {
			staleTag = " [过期提醒]"
		}
		meta := h.SourceLabel
		if h.UpdatedAt != "" {
			meta += " · " + h.UpdatedAt
		}
		lines = append(lines, fmt.Sprintf("%d. [%s] %s%s (%s)", i+1, h.Scope, h.Title, staleTag, meta))
		if h.URL != "" {
			lines = append(lines, "   "+h.URL)
		}
		snip := strings.ReplaceAll(strings.TrimSpace(h.Excerpt), "\n", " ")
		if rs := []rune(snip); len(rs) > 160 {
			snip = string(rs[:160]) + "…"
		}
		if snip != "" {
			lines = append(lines, "   "+snip)
		}
	}
	lines = append(lines, "", "提示："+res.UntrustedDataNotice)
	_, _ = e.commandBot.SendText(ctx, msg.ChatID, strings.Join(lines, "\n"))
}

func (e *Engine) handleTeamFeedCommand(ctx context.Context, msg InboundMessage, arg string) {
	if e.commandBot == nil {
		return
	}
	refresh := strings.Contains(strings.ToLower(arg), "refresh") || strings.Contains(arg, "刷新")
	res := teamcollab.FetchFeed(ctx, e.liveConfig(), teamcollab.FeedOptions{
		Hours:   24,
		Refresh: refresh,
	})
	if !res.Configured || !res.Enabled {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "团队协同黑板尚未启用，请先在 Studio「知识库与团队协同」页配置共享 Base 与通气群。")
		return
	}
	if !res.OK {
		errMsg := res.Error
		if errMsg == "" && len(res.Errors) > 0 {
			errMsg = strings.Join(res.Errors, "; ")
		}
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "读取团队协同黑板失败："+errMsg)
		return
	}
	if res.CacheEmpty {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "本地尚无黑板缓存，发 `/team refresh` 立即拉取最新团队动态。")
		return
	}
	srcTag := "实时"
	if res.FromCache {
		srcTag = "缓存"
		if res.Stale {
			srcTag = "旧缓存，可发 /team refresh 更新"
		}
	}
	lines := []string{fmt.Sprintf("A2A 团队协同黑板（最近 24h · %s · 更新于 %s）：", srcTag, res.UpdatedAt)}
	lines = append(lines, fmt.Sprintf("- 在改分支锁：%d 条", len(res.ActiveWork)))
	for i, w := range res.ActiveWork {
		if i >= 5 {
			break
		}
		lines = append(lines, fmt.Sprintf("  · [%s] %s · %s@%s（%s）", w.Status, w.Member, w.Repo, w.Branch, w.Summary))
	}
	lines = append(lines, fmt.Sprintf("- 踩坑速记：%d 条", len(res.Pitfalls)))
	for i, p := range res.Pitfalls {
		if i >= 5 {
			break
		}
		lines = append(lines, fmt.Sprintf("  · %s（%s）：%s", p.Title, p.Author, p.Fix))
	}
	lines = append(lines, fmt.Sprintf("- 发版通告：%d 条", len(res.Releases)))
	for i, r := range res.Releases {
		if i >= 5 {
			break
		}
		lines = append(lines, fmt.Sprintf("  · %s %s [%s]（%s）：%s", r.Project, r.Version, r.Env, r.Author, r.Summary))
	}
	lines = append(lines, "", "提示："+res.UntrustedDataNotice)
	_, _ = e.commandBot.SendText(ctx, msg.ChatID, strings.Join(lines, "\n"))
}

func (e *Engine) handleTeamConflictsCommand(ctx context.Context, msg InboundMessage, arg string) {
	if e.commandBot == nil {
		return
	}
	fields := strings.Fields(arg)
	if len(fields) == 0 {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "用法：/conflicts <仓库名> [分支名]（例：`/conflicts op xlc/feature/demo`）")
		return
	}
	repo := fields[0]
	branch := ""
	if len(fields) >= 2 {
		branch = fields[1]
	}
	res := teamcollab.CheckConflict(ctx, e.liveConfig(), teamcollab.ConflictOptions{
		Repo:    repo,
		Branch:  branch,
		Refresh: true,
	})
	if !res.Configured {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "团队协同黑板尚未启用，无法执行防撞车检查。")
		return
	}
	if !res.OK {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, "防撞车检查失败："+res.Error)
		return
	}
	if len(res.Conflicts) == 0 {
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, fmt.Sprintf("防撞车检查通过：仓库 `%s`%s 当前无其他同事的在改分支锁。\n\n提示：%s",
			repo, func() string {
				if branch != "" {
					return " 分支 `" + branch + "`"
				}
				return ""
			}(), res.UntrustedDataNotice))
		return
	}
	lines := []string{fmt.Sprintf("⚠️ 检测到 %d 条潜在撞车锁（仓库 `%s`）：", len(res.Conflicts), repo)}
	for i, c := range res.Conflicts {
		if i >= 8 {
			break
		}
		flags := []string{}
		if c.SameBranch {
			flags = append(flags, "同分支")
		}
		if c.SameModule {
			flags = append(flags, "同模块")
		}
		flagStr := ""
		if len(flags) > 0 {
			flagStr = " [" + strings.Join(flags, "/") + "]"
		}
		lines = append(lines, fmt.Sprintf("%d. %s%s · %s@%s（%s）— %s", i+1, c.Member, flagStr, c.Repo, c.Branch, c.Status, c.Summary))
	}
	lines = append(lines, "", "提示："+res.UntrustedDataNotice)
	_, _ = e.commandBot.SendText(ctx, msg.ChatID, strings.Join(lines, "\n"))
}

func (e *Engine) startPersonaForRole(ctx context.Context, fullPrompt, clientMsgID, roleHandle string, failedLaunchers map[string]bool) (string, string, error) {
	if roleHandle != "" {
		if tp, ok := e.persona.(TieredPersonaAPI); ok {
			var opts persona.ConversationOptions
			if l, m, eff, found := tp.ResolveRoleExecution(ctx, roleHandle); found {
				opts = persona.ConversationOptions{Launcher: l, Model: m, Effort: eff}
			}
			if len(failedLaunchers) > 0 && (opts.Launcher == "" || failedLaunchers[opts.Launcher]) {
				return "", "", fmt.Errorf("no available alternate launcher for @%s", roleHandle)
			}
			return tp.StartConversationWithOptions(ctx, fullPrompt, clientMsgID, opts)
		}
	}
	return e.persona.StartConversation(ctx, fullPrompt, clientMsgID)
}

func roleUsageHint(cmd string) string {
	return fmt.Sprintf("用法：%s <具体内容>\n例如：/fast 查一下最近一次构建状态，或发送 /help 查看全部快捷指令。", cmd)
}

func (e *Engine) handleCWDCommand(ctx context.Context, msg InboundMessage, arg string) {
	if e.commandBot == nil {
		return
	}
	if arg == "" {
		activeCWD, _ := e.resolveWorkspace(msg.ChatID, "")
		var lines []string
		lines = append(lines, fmt.Sprintf("当前本聊天工作目录：`%s`", activeCWD))
		if len(e.cfg.Workspaces) > 0 {
			keys := make([]string, 0, len(e.cfg.Workspaces))
			for k := range e.cfg.Workspaces {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			lines = append(lines, "已配置快捷别名：")
			for _, k := range keys {
				lines = append(lines, fmt.Sprintf("- `%s` → `%s`", k, e.cfg.Workspaces[k]))
			}
		}
		lines = append(lines, "发送 `/cwd <别名或绝对路径>` 切换，或 `/cwd reset` 恢复默认目录。")
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, strings.Join(lines, "\n"))
		return
	}
	if strings.EqualFold(arg, "reset") || arg == "默认" {
		_ = e.store.DeleteKV("cwd:" + msg.ChatID)
		_, _ = e.commandBot.SendText(ctx, msg.ChatID, fmt.Sprintf("已恢复默认工作目录：`%s`", e.cfg.DefaultCWD))
		return
	}
	target := arg
	if mapped, ok := e.cfg.Workspaces[strings.TrimPrefix(arg, "@")]; ok && mapped != "" {
		target = mapped
	} else {
		target = config.ExpandHome(arg)
		fi, err := os.Stat(target)
		if err != nil || !fi.IsDir() {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, fmt.Sprintf("目录不存在或不可访问：`%s`（也可先发 `/cwd` 查看已配置别名）", arg))
			return
		}
	}
	_ = e.store.SetKV("cwd:"+msg.ChatID, target)
	_, _ = e.commandBot.SendText(ctx, msg.ChatID, fmt.Sprintf("已切换本聊天工作目录为：`%s`", target))
}
