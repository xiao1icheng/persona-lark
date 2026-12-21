package bridge

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
)

// TieredPersonaAPI is an optional extension implemented by *persona.Client for role-targeted launches.
type TieredPersonaAPI interface {
	StartConversationWithOptions(ctx context.Context, prompt, clientMsgID string, opts persona.ConversationOptions) (machineID, sessionID string, err error)
	ResolveRoleExecution(ctx context.Context, roleHandle string) (launcher, model, effort string, ok bool)
}

// InboxSnapshotView carries private-inbox status for Lark /inbox cards without coupling bridge to inbox.
type InboxSnapshotView struct {
	Paused      bool
	Pending     int
	Snoozed     int
	DebounceSec int
	Coalesced   int
	Samples     int
	AdoptionPct float64
}

// ShortcutDeps wires optional todo, private-inbox, and on-demand triage actions into Bridge quick commands.
type ShortcutDeps struct {
	ListTodos     func(ctx context.Context) ([]cards.TodoCardItem, string)
	CompleteTodo  func(ctx context.Context, id, source string) error
	InboxStatus   func(ctx context.Context) (InboxSnapshotView, bool)
	SetInboxPause func(ctx context.Context, paused bool) error
	TriggerTriage func(ctx context.Context) error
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
}

var roleShortcuts = map[string]roleSpec{
	"/fast":   {handle: "fast", label: "@fast 快手", directive: "请使用硬只读轻量角色 @fast 快速核查并简明给出结论（严禁修改代码或配置）：\n"},
	"/pm":     {handle: "pm", label: "@pm 产品", directive: "请由产品经理角色 @pm 梳理业务边界、待拍板清单与验收标准，按需在 doc/ 或指定目录落盘 PRD/流程图（严禁改业务源码）：\n"},
	"/design": {handle: "design", label: "@design 设计", directive: "请由 UI/UX 设计角色 @design 输出交互原型、视觉与状态规范或还原度走查（严禁改业务源码）：\n"},
	"/dev":    {handle: "dev1", label: "@dev 研发", directive: "请按标准研发流程派发技术角色在独立 worktree 中完成以下任务并过异构审查验证：\n"},
	"/review": {handle: "review1", label: "@review 红队审查", directive: "请以硬只读红队审查角色 @review1 对以下对象做逐行 diff 审查与对抗反例核验（严禁修改代码）：\n"},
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

// handleInlineCommand executes instant Lark commands (/help, /todo, /inbox, /triage) without occupying a worker slot.
func (e *Engine) handleInlineCommand(ctx context.Context, msg InboundMessage, text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	deps := e.getShortcuts()

	switch {
	case lower == "/progress" || lower == "进度" || lower == "任务进度" || lower == "/workers":
		if e.commandBot != nil {
			summary, items := e.buildMultiTaskView(e.now())
			ncfg := e.cfg.EffectiveNotifications()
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

	case lower == "/inbox" || lower == "/inbox status" || lower == "/inbox pause" || lower == "/inbox resume":
		if e.commandBot != nil {
			if lower == "/inbox pause" && deps.SetInboxPause != nil {
				_ = deps.SetInboxPause(ctx, true)
			} else if lower == "/inbox resume" && deps.SetInboxPause != nil {
				_ = deps.SetInboxPause(ctx, false)
			}
			if deps.InboxStatus != nil {
				if v, ok := deps.InboxStatus(ctx); ok {
					_, _ = e.commandBot.SendCard(ctx, msg.ChatID, cards.InboxStatusCard(
						v.Paused, v.Pending, v.Snoozed, v.DebounceSec, v.Coalesced, v.Samples, v.AdoptionPct,
					))
					return true
				}
			}
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "私聊智能回复监控当前未启用（设置 STUDIO_INBOX_PROFILE 后自动接通）。")
		}
		return true

	case lower == "/triage" || lower == "未读分拣":
		if deps.TriggerTriage == nil {
			if e.commandBot != nil {
				_, _ = e.commandBot.SendText(ctx, msg.ChatID, "未配置未读分拣触发器。")
			}
			return true
		}
		if e.commandBot != nil {
			_, _ = e.commandBot.SendText(ctx, msg.ChatID, "已触发未读实证分拣，核验完成后将由只读日报 Bot 推送拍板卡。")
		}
		go func() {
			_ = deps.TriggerTriage(context.Background())
		}()
		return true
	}
	return false
}

func (e *Engine) startPersonaForRole(ctx context.Context, fullPrompt, clientMsgID, roleHandle string) (string, string, error) {
	if roleHandle != "" {
		if tp, ok := e.persona.(TieredPersonaAPI); ok {
			var opts persona.ConversationOptions
			if l, m, eff, found := tp.ResolveRoleExecution(ctx, roleHandle); found {
				opts = persona.ConversationOptions{Launcher: l, Model: m, Effort: eff}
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
