package bridge

import (
	"context"
	"fmt"
	"strings"

	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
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
