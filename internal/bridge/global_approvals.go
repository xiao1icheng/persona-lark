// Package bridge global Persona approval forwarding & writeback across background/supervisor sessions.
// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
)

const (
	globalApprovalsKVKey  = "bridge:global_approvals_v1"
	permissionGracePeriod = 35 * time.Second
)

// GlobalTaskInspector is an optional PersonaAPI capability implemented by *persona.Client
// to discover background Persona tasks waiting on owner decisions (phase == "needs_you").
type GlobalTaskInspector interface {
	ListTasks(ctx context.Context) ([]persona.TaskSummary, error)
	GetTask(ctx context.Context, taskID string) (*persona.TaskDetail, error)
}

type globalApprovalRecord struct {
	Key                 string    `json:"key"`                             // ix:<id> | plan:<id> | taskneed:<id>@<since>
	Kind                string    `json:"kind"`                            // interaction | plan | task_need
	QuestionID          string    `json:"question_id,omitempty"`           // card button id (ixID, plan:<id>, taskask:<id>)
	Title               string    `json:"title"`                           // human-readable card title
	TaskTitle           string    `json:"task_title,omitempty"`            // reminder summary title
	ChatID              string    `json:"chat_id"`                         // Lark chat where the card was sent
	CardMsgID           string    `json:"card_msg_id,omitempty"`           // Lark message_id for in-place PatchCard
	Options             []string  `json:"options,omitempty"`               // interactive choices (empty when client-only)
	RequiresClientClick bool      `json:"requires_client_click,omitempty"` // true when grants_execute requires native Persona button
	TaskID              string    `json:"task_id,omitempty"`               // Persona todo_xxx id
	SupervisorSessionID string    `json:"supervisor_session_id,omitempty"` // supervisor session id for non-escalation reply
	SupervisorMachineID string    `json:"supervisor_machine_id,omitempty"` // machine id for SendMessage
	SentAt              time.Time `json:"sent_at"`
	LastRemindedAt      time.Time `json:"last_reminded_at,omitempty"`
}

type globalApprovalsState struct {
	Items map[string]globalApprovalRecord `json:"items"`
}

func (e *Engine) loadGlobalApprovalsState() globalApprovalsState {
	st := globalApprovalsState{Items: map[string]globalApprovalRecord{}}
	if e.store == nil {
		return st
	}
	_, _ = e.store.GetJSON(globalApprovalsKVKey, &st)
	if st.Items == nil {
		st.Items = map[string]globalApprovalRecord{}
	}
	return st
}

func (e *Engine) saveGlobalApprovalsState(st globalApprovalsState) {
	if e.store == nil {
		return
	}
	if st.Items == nil {
		st.Items = map[string]globalApprovalRecord{}
	}
	_ = e.store.SetJSON(globalApprovalsKVKey, st)
}

// isNoiseScreenInteraction returns true for non-blocking terminal CLI nag/upsell prompts
// (such as Codex's "Approaching rate limits / Switch to <cheap model>") that must not spam Lark approval cards.
func isNoiseScreenInteraction(ix persona.Interaction) bool {
	if !strings.EqualFold(strings.TrimSpace(ix.Kind), "screen") {
		return false
	}
	var parts []string
	if ix.Dialog != nil {
		parts = append(parts, ix.Dialog.Question, ix.Dialog.Detail)
		for _, opt := range ix.Dialog.Options {
			parts = append(parts, opt.Label, opt.Detail)
		}
	}
	if len(parts) == 0 && strings.TrimSpace(ix.Screen) != "" {
		parts = append(parts, tailNonEmptyLines(ix.Screen, 12))
	}
	combined := strings.ToLower(strings.Join(parts, "\n"))
	if strings.Contains(combined, "approaching rate limits") &&
		(strings.Contains(combined, "keep current model") ||
			strings.Contains(combined, "lower credit usage") ||
			strings.Contains(combined, "switch to ")) {
		return true
	}
	if strings.Contains(combined, "hide future rate limit reminders about switching models") {
		return true
	}
	return false
}

func tailNonEmptyLines(raw string, maxLines int) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var clean []string
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			clean = append(clean, t)
		}
	}
	if len(clean) > maxLines {
		clean = clean[len(clean)-maxLines:]
	}
	return strings.Join(clean, "\n")
}

func interactionContextHeader(ix persona.Interaction) string {
	var parts []string
	if t := strings.TrimSpace(ix.TaskTitle); t != "" {
		parts = append(parts, fmt.Sprintf("**来源任务**：%s", redact.Text(t)))
	}
	if s := strings.TrimSpace(ix.SessionTitle); s != "" && !strings.EqualFold(s, strings.TrimSpace(ix.TaskTitle)) {
		parts = append(parts, fmt.Sprintf("**会话**：%s", clipRunes(redact.Text(s), 60)))
	}
	if c := strings.TrimSpace(ix.CWD); c != "" {
		parts = append(parts, fmt.Sprintf("**目录**：`%s`", cwdDisplayName(c)))
	}
	return strings.Join(parts, "\n")
}

func resolveScreenOptionKey(ix persona.Interaction, ans string) (key string, dismiss bool, ok bool) {
	want := strings.TrimSpace(ans)
	if want == "" {
		return "", false, false
	}
	if want == "忽略" || want == "取消" || strings.EqualFold(want, "dismiss") {
		return "", true, true
	}
	if ix.Dialog == nil {
		return "", false, false
	}
	for _, opt := range ix.Dialog.Options {
		lbl := strings.TrimSpace(opt.Label)
		k := strings.TrimSpace(opt.Key)
		if k == "" {
			continue
		}
		if strings.EqualFold(want, lbl) || strings.EqualFold(want, k) || (lbl != "" && want == k+". "+lbl) {
			return k, false, true
		}
	}
	return "", false, false
}

// formatInteractionPrompt renders a Persona interaction into card title, markdown body, question key, and button options.
func formatInteractionPrompt(ix persona.Interaction) (title, displayPrompt, questionKey string, opts []string) {
	opts = []string{"允许继续", "拒绝"}
	title = "Persona 请求确认"
	questionKey = ix.Summary
	displayPrompt = ix.Summary
	ctxHdr := interactionContextHeader(ix)
	prependCtx := func(body string) string {
		body = strings.TrimSpace(body)
		if ctxHdr == "" {
			return body
		}
		if body == "" {
			return ctxHdr
		}
		return ctxHdr + "\n\n" + body
	}

	if ix.Kind == "permission" {
		title = "Persona 操作审批"
		if displayPrompt == "" {
			displayPrompt = strings.TrimSpace(ix.ToolTitle + " " + ix.Command)
		}
		if displayPrompt == "" && ix.ToolName != "" {
			displayPrompt = "请求执行工具：" + ix.ToolName
		}
		if ix.Reason != "" && !strings.Contains(displayPrompt, ix.Reason) {
			displayPrompt = strings.TrimSpace(displayPrompt + "\n\n**说明**：" + ix.Reason)
		}
		questionKey = displayPrompt
		return title, prependCtx(displayPrompt), questionKey, opts
	}
	if ix.Kind == "plan" {
		title = "Persona 方案确认"
		if displayPrompt == "" {
			displayPrompt = "Agent 提交了执行方案等待确认。"
		}
		questionKey = displayPrompt
		return title, prependCtx(displayPrompt), questionKey, []string{"批准执行", "拒绝"}
	}
	if ix.Kind == "screen" {
		title = "Persona 终端确认"
		if t := strings.TrimSpace(ix.TaskTitle); t != "" {
			title = "Persona 终端确认 · " + clipTitle(redact.Text(t))
		} else if s := strings.TrimSpace(ix.SessionTitle); s != "" {
			title = "Persona 终端确认 · " + clipTitle(redact.Text(s))
		}
		var sb strings.Builder
		if ix.Dialog != nil {
			if q := strings.TrimSpace(ix.Dialog.Question); q != "" {
				questionKey = q
				sb.WriteString("**" + redact.Text(q) + "**")
			}
			if d := strings.TrimSpace(ix.Dialog.Detail); d != "" {
				if sb.Len() > 0 {
					sb.WriteString("\n\n")
				}
				sb.WriteString(redact.Text(d))
			}
			var selectable []string
			var descLines []string
			hasFreeTextOnly := false
			for _, opt := range ix.Dialog.Options {
				lbl := strings.TrimSpace(opt.Label)
				if lbl == "" {
					lbl = strings.TrimSpace(opt.Key)
				}
				if lbl == "" {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(opt.Kind), "type_something") {
					hasFreeTextOnly = true
				} else if strings.TrimSpace(opt.Key) != "" {
					selectable = append(selectable, lbl)
				}
				if det := strings.TrimSpace(opt.Detail); det != "" {
					descLines = append(descLines, fmt.Sprintf("- **%s**：%s", redact.Text(lbl), redact.Text(det)))
				} else {
					descLines = append(descLines, fmt.Sprintf("- **%s**", redact.Text(lbl)))
				}
			}
			if len(descLines) > 0 {
				if sb.Len() > 0 {
					sb.WriteString("\n\n**终端选项：**\n")
				}
				sb.WriteString(strings.Join(descLines, "\n"))
			}
			if !ix.Secret && !ix.Dialog.Multi && !hasFreeTextOnly && len(selectable) > 0 && len(selectable) <= 4 {
				opts = selectable
			} else {
				// Requires typing, multi-select, or secret input -> guide owner to Persona client instead of fake buttons.
				opts = nil
			}
		} else {
			opts = nil
			if tail := tailNonEmptyLines(redact.Text(ix.Screen), 10); tail != "" {
				sb.WriteString("**终端最后输出：**\n```text\n" + clipRunes(tail, 600) + "\n```")
			}
		}
		if sb.Len() == 0 {
			sb.WriteString("后台终端会话出现交互提示，需要确认。")
		}
		return title, prependCtx(sb.String()), questionKey, opts
	}
	if ix.Kind == "question" && len(ix.Questions) > 0 {
		q0 := ix.Questions[0]
		title = "Persona 需要你拍板"
		if h, ok := q0["header"].(string); ok && strings.TrimSpace(h) != "" {
			title = "Persona 需要你拍板 · " + strings.TrimSpace(h)
		}
		if q, ok := q0["question"].(string); ok && strings.TrimSpace(q) != "" {
			questionKey = strings.TrimSpace(q)
		}
		var sb strings.Builder
		if questionKey != "" {
			sb.WriteString("**" + questionKey + "**")
		}
		if body, ok := q0["body"].(string); ok && strings.TrimSpace(body) != "" {
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString(strings.TrimSpace(body))
		}
		if rawOpts, ok := q0["options"].([]any); ok && len(rawOpts) > 0 {
			opts = opts[:0]
			var descLines []string
			for _, ro := range rawOpts {
				if s, ok := ro.(string); ok && strings.TrimSpace(s) != "" {
					opts = append(opts, strings.TrimSpace(s))
				} else if m, ok := ro.(map[string]any); ok {
					if l, ok := m["label"].(string); ok && strings.TrimSpace(l) != "" {
						l = strings.TrimSpace(l)
						opts = append(opts, l)
						if d, ok := m["description"].(string); ok && strings.TrimSpace(d) != "" {
							descLines = append(descLines, fmt.Sprintf("- **%s**：%s", l, strings.TrimSpace(d)))
						}
					}
				}
			}
			if len(descLines) > 0 {
				if sb.Len() > 0 {
					sb.WriteString("\n\n**选项说明：**\n")
				}
				sb.WriteString(strings.Join(descLines, "\n"))
			}
		}
		if sb.Len() > 0 {
			displayPrompt = sb.String()
		}
		return title, prependCtx(displayPrompt), questionKey, opts
	}
	// Unknown interaction kind (e.g. elicitation) with no structured choices: never emit a contextless card with fake buttons.
	if ix.Kind != "question" {
		opts = nil
		if strings.TrimSpace(displayPrompt) == "" {
			kindLabel := strings.TrimSpace(ix.Kind)
			if kindLabel == "" {
				kindLabel = "unknown"
			}
			displayPrompt = fmt.Sprintf("后台会话收到 `%s` 类型交互请求，请打开 Persona 客户端查看并确认。", kindLabel)
		}
	}
	return title, prependCtx(displayPrompt), questionKey, opts
}

// formatTaskPlanPrompt renders a pending Persona task plan with concrete subtask titles so the owner can approve safely on mobile.
func formatTaskPlanPrompt(pl persona.TaskPlan) (title, prompt string) {
	title = "Persona 执行计划待确认"
	if t := strings.TrimSpace(pl.Title); t != "" {
		title = "Persona 计划待启动 · " + t
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("Persona 后台生成了包含 **%d** 个任务的执行计划，正在等你点「确认启动」：", len(pl.Tasks)))
	for i, t := range pl.Tasks {
		if i >= 6 {
			lines = append(lines, fmt.Sprintf("- … 另有 %d 个子任务", len(pl.Tasks)-i))
			break
		}
		tTitle, _ := t["title"].(string)
		if strings.TrimSpace(tTitle) == "" {
			tTitle, _ = t["name"].(string)
		}
		if strings.TrimSpace(tTitle) == "" {
			tTitle, _ = t["summary"].(string)
		}
		tTitle = strings.TrimSpace(tTitle)
		if tTitle == "" {
			tTitle = fmt.Sprintf("子任务 #%d", i+1)
		}
		cwd, _ := t["cwd"].(string)
		if strings.TrimSpace(cwd) != "" {
			lines = append(lines, fmt.Sprintf("- **%d. %s**（目录：`%s`）", i+1, tTitle, cwdDisplayName(cwd)))
		} else {
			lines = append(lines, fmt.Sprintf("- **%d. %s**", i+1, tTitle))
		}
	}
	return title, strings.Join(lines, "\n")
}

// syncGlobalPersonaApprovals polls Persona Hub globally for pending interactions, pending task plans,
// and background tasks in phase == "needs_you" across ALL sessions (including detached/supervisor threads
// whose original Lark turn already finished). It forwards unseen items to Lark immediately, syncs external
// resolutions done in Persona Desktop/Mobile back to Lark cards, and re-reminds unanswered cards.
func (e *Engine) syncGlobalPersonaApprovals(ctx context.Context, now time.Time) int {
	if e.persona == nil || e.commandBot == nil {
		return 0
	}
	if !e.globalApprovalsMu.TryLock() {
		return 0
	}
	defer e.globalApprovalsMu.Unlock()

	activeTasks := e.store.ListActiveTasks()
	targetChat := e.resolveProgressTargetChat(activeTasks)
	if targetChat == "" {
		return 0
	}

	// Collect sessions & question IDs already handled live by an active Lark turn so we never double-send.
	activeSessions := map[string]bool{}
	for _, rec := range activeTasks {
		if (rec.Status == "running" || rec.Status == "waiting") && strings.TrimSpace(rec.PersonaSessionID) != "" {
			activeSessions[strings.TrimSpace(rec.PersonaSessionID)] = true
		}
	}
	activePendingQ := map[string]bool{}
	e.mu.Lock()
	for qid := range e.pendingQ {
		activePendingQ[qid] = true
	}
	e.mu.Unlock()

	state := e.loadGlobalApprovalsState()
	dirty := false
	sent := 0

	// Track which keys are still live per source so we only clear resolved records when that source succeeded.
	liveIx := map[string]bool{}
	livePlan := map[string]bool{}
	liveTaskNeed := map[string]bool{}
	ixOK, planOK, taskOK := false, false, false

	// 1. Global pending interactions (ask_user / plan / long-stuck permission).
	if ixList, err := e.persona.ListInteractions(ctx); err == nil {
		ixOK = true
		seenPermIDs := map[string]bool{}
		for _, ix := range ixList {
			if strings.TrimSpace(ix.ID) == "" {
				continue
			}
			// Suppress non-blocking CLI rate-limit/upsell terminal menus so they never spam Lark approval cards.
			if isNoiseScreenInteraction(ix) {
				continue
			}
			key := "ix:" + ix.ID
			liveIx[key] = true

			if activePendingQ[ix.ID] || (ix.SessionID != "" && activeSessions[ix.SessionID]) {
				continue
			}
			if _, exists := state.Items[key]; exists {
				continue
			}
			// Internal worker permissions are usually auto-approved by Persona's supervisor within seconds.
			// Wait a short grace period before forwarding raw permission prompts to Lark to avoid noise storms.
			if ix.Kind == "permission" {
				seenPermIDs[ix.ID] = true
				e.mu.Lock()
				if e.permFirstSeen == nil {
					e.permFirstSeen = map[string]time.Time{}
				}
				first, ok := e.permFirstSeen[ix.ID]
				if !ok {
					e.permFirstSeen[ix.ID] = now
					e.mu.Unlock()
					continue
				}
				waited := now.Sub(first)
				e.mu.Unlock()
				if waited < permissionGracePeriod {
					continue
				}
			}

			title, prompt, _, opts := formatInteractionPrompt(ix)
			if strings.TrimSpace(prompt) == "" {
				prompt = "Persona 后台会话正在等待你的确认，请打开 Persona 客户端查看详情。"
			}
			var card map[string]any
			requiresClientClick := len(opts) == 0
			if requiresClientClick {
				lines := []string{prompt, "", "请打开 **Persona 客户端** 处理该终端/表单交互；处理后本卡片会自动同步为已处理。"}
				if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" && ix.MachineID != "" && ix.SessionID != "" {
					lines = append(lines, fmt.Sprintf("直达路径：`%s/s/%s/%s`", base, ix.MachineID, ix.SessionID))
				}
				card = cards.TaskAlertCard(title, "warn", lines, "")
			} else {
				card = cards.ApprovalCard(title, "orange", ix.ID, prompt, opts)
			}
			if msgID, sendErr := e.commandBot.SendCard(ctx, targetChat, card); sendErr == nil {
				taskTitle := strings.TrimSpace(ix.TaskTitle)
				if taskTitle == "" {
					taskTitle = title
				}
				state.Items[key] = globalApprovalRecord{
					Key:                 key,
					Kind:                "interaction",
					QuestionID:          ix.ID,
					Title:               title,
					TaskTitle:           taskTitle,
					ChatID:              targetChat,
					CardMsgID:           msgID,
					Options:             append([]string(nil), opts...),
					RequiresClientClick: requiresClientClick,
					SentAt:              now,
				}
				dirty = true
				sent++
				_ = e.store.AddAudit("global_approval_push", fmt.Sprintf("转发 Persona 后台确认卡到飞书：%s (%s)", redact.Text(title), ix.ID))
			}
		}
		// Prune stale entries from permFirstSeen so the map stays bounded.
		e.mu.Lock()
		for pid := range e.permFirstSeen {
			if !seenPermIDs[pid] {
				delete(e.permFirstSeen, pid)
			}
		}
		e.mu.Unlock()
	}

	// 2. Global pending task plans (e.g. "Start" approval cards emitted by background supervisor sessions).
	if plans, err := e.persona.ListTaskPlans(ctx, ""); err == nil {
		planOK = true
		for _, pl := range plans {
			if strings.TrimSpace(pl.ID) == "" || pl.State != "pending" {
				continue
			}
			qid := "plan:" + pl.ID
			key := qid
			livePlan[key] = true

			if activePendingQ[qid] {
				continue
			}
			if convID := pl.ResolvedConversationID(); convID != "" && activeSessions[convID] {
				continue
			}
			if _, exists := state.Items[key]; exists {
				continue
			}

			title, prompt := formatTaskPlanPrompt(pl)
			opts := []string{"确认启动（推荐）", "暂不启动"}
			card := cards.ApprovalCard(title, "turquoise", qid, prompt, opts)
			if msgID, sendErr := e.commandBot.SendCard(ctx, targetChat, card); sendErr == nil {
				state.Items[key] = globalApprovalRecord{
					Key:        key,
					Kind:       "plan",
					QuestionID: qid,
					Title:      title,
					TaskTitle:  title,
					ChatID:     targetChat,
					CardMsgID:  msgID,
					Options:    opts,
					SentAt:     now,
				}
				dirty = true
				sent++
				_ = e.store.AddAudit("global_plan_push", fmt.Sprintf("转发 Persona 待启动计划卡到飞书：%s (%s)", redact.Text(title), pl.ID))
			}
		}
	}

	// 3. Global background tasks waiting on owner decision (phase == "needs_you").
	if inspector, ok := e.persona.(GlobalTaskInspector); ok {
		if tasks, err := inspector.ListTasks(ctx); err == nil {
			taskOK = true
			for _, t := range tasks {
				if strings.TrimSpace(t.ID) == "" || strings.ToLower(strings.TrimSpace(t.Phase)) != "needs_you" {
					continue
				}
				since := ""
				if t.Needs != nil {
					since = strings.TrimSpace(t.Needs.Since)
				}
				if since == "" {
					since = strings.TrimSpace(t.UpdatedAt)
				}
				key := "taskneed:" + t.ID + "@" + since
				liveTaskNeed[key] = true

				if _, exists := state.Items[key]; exists {
					continue
				}

				rec, card := e.buildTaskNeedCard(ctx, inspector, t, targetChat, key, now)
				if msgID, sendErr := e.commandBot.SendCard(ctx, targetChat, card); sendErr == nil {
					rec.CardMsgID = msgID
					state.Items[key] = rec
					dirty = true
					sent++
					_ = e.store.AddAudit("global_task_need_push", fmt.Sprintf("转发 Persona 后台待拍板任务到飞书：%s (%s)", redact.Text(t.Title), t.ID))
				}
			}
		}
	}

	// 4. Sync external resolutions (owner already clicked in Persona Desktop/Mobile) & re-remind unanswered cards.
	ncfg := e.cfg.EffectiveNotifications()
	remindDur := time.Duration(ncfg.ApprovalRemindMin) * time.Minute
	const remindCooldown = 30 * time.Minute

	keys := make([]string, 0, len(state.Items))
	for k := range state.Items {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, k := range keys {
		rec := state.Items[k]
		stillLive := true
		switch rec.Kind {
		case "interaction":
			if ixOK && !liveIx[k] {
				stillLive = false
			}
		case "plan":
			if planOK && !livePlan[k] {
				stillLive = false
			}
		case "task_need":
			if taskOK && !liveTaskNeed[k] {
				stillLive = false
			}
		}

		if !stillLive {
			// Skip patching if a Lark button callback is currently resolving this exact card in-flight.
			e.mu.Lock()
			inFlightResolve := e.resolvingQIDs[rec.QuestionID] || e.resolvingQIDs[k]
			e.mu.Unlock()
			if inFlightResolve {
				continue
			}
			if rec.CardMsgID != "" {
				_ = e.commandBot.PatchCard(ctx, rec.CardMsgID, cards.AnsweredCard(rec.Title+" · 已处理", "已在 Persona 客户端完成确认"))
			}
			delete(state.Items, k)
			dirty = true
			continue
		}

		if remindDur > 0 && !rec.SentAt.IsZero() {
			waited := now.Sub(rec.SentAt)
			if waited >= remindDur && (rec.LastRemindedAt.IsZero() || now.Sub(rec.LastRemindedAt) >= remindCooldown) {
				rec.LastRemindedAt = now
				state.Items[k] = rec
				dirty = true
				chat := strings.TrimSpace(rec.ChatID)
				if chat == "" {
					chat = targetChat
				}
				if rec.RequiresClientClick || len(rec.Options) == 0 {
					lines := []string{
						fmt.Sprintf("**任务**：%s", rec.TaskTitle),
						fmt.Sprintf("**等待时长**：已等你拍板 **%s**。", fmtDurSimple(waited)),
						"该项涉及权限解锁，请打开 **Persona 客户端** 在对应待办卡片上直接点选确认按钮。",
					}
					card := cards.TaskAlertCard("待拍板催办 · "+rec.Title, "warn", lines, "")
					e.sendCardDurable(ctx, chat, fmt.Sprintf("remind:global-approval:%s:%d", k, now.Unix()/1800), card)
				} else {
					card := cards.ApprovalReminderCard(rec.Title, rec.QuestionID, rec.TaskTitle, waited, rec.Options)
					e.sendCardDurable(ctx, chat, fmt.Sprintf("remind:global-approval:%s:%d", k, now.Unix()/1800), card)
				}
				sent++
			}
		}
	}

	if dirty {
		e.saveGlobalApprovalsState(state)
	}
	return sent
}

func (e *Engine) buildTaskNeedCard(ctx context.Context, inspector GlobalTaskInspector, t persona.TaskSummary, targetChat, key string, now time.Time) (globalApprovalRecord, map[string]any) {
	taskTitle := strings.TrimSpace(t.Title)
	if taskTitle == "" {
		taskTitle = t.ID
	}
	cardTitle := "Persona 任务待拍板 · " + taskTitle
	var latestReview *persona.TaskReview
	supervisorID := ""
	machineID := ""

	if detail, err := inspector.GetTask(ctx, t.ID); err == nil && detail != nil {
		if detail.Task.Supervision != nil {
			supervisorID = strings.TrimSpace(detail.Task.Supervision.Supervisor)
			for i := len(detail.Task.Supervision.Reviews) - 1; i >= 0; i-- {
				rv := detail.Task.Supervision.Reviews[i]
				if rv.Verdict == "needs_user" || rv.Headline != "" || len(rv.Options) > 0 {
					cp := rv
					latestReview = &cp
					break
				}
			}
		}
		for _, ag := range detail.Task.Agents {
			if strings.TrimSpace(ag.MachineID) != "" {
				machineID = strings.TrimSpace(ag.MachineID)
				break
			}
		}
	}

	requiresClientClick := false
	var opts []string
	var optDesc []string
	if latestReview != nil {
		for _, o := range latestReview.Options {
			if o.GrantsExecute {
				requiresClientClick = true
			}
			lbl := strings.TrimSpace(o.Label)
			if lbl == "" {
				continue
			}
			opts = append(opts, lbl)
			if strings.TrimSpace(o.LeadsTo) != "" {
				optDesc = append(optDesc, fmt.Sprintf("- **%s**：%s", lbl, strings.TrimSpace(o.LeadsTo)))
			}
		}
	}

	var lines []string
	lines = append(lines, fmt.Sprintf("**后台任务**：%s", taskTitle))
	if latestReview != nil {
		if h := strings.TrimSpace(latestReview.Headline); h != "" {
			lines = append(lines, fmt.Sprintf("**待拍板**：%s", h))
		}
		if r := strings.TrimSpace(latestReview.Reason); r != "" {
			lines = append(lines, fmt.Sprintf("**原因**：%s", r))
		}
		if c := strings.TrimSpace(latestReview.CostOfWaiting); c != "" {
			lines = append(lines, fmt.Sprintf("**等待影响**：%s", c))
		}
		if recOpt := strings.TrimSpace(latestReview.Recommend); recOpt != "" {
			lines = append(lines, fmt.Sprintf("**建议选择**：%s", recOpt))
		}
	} else {
		lines = append(lines, "该后台任务已进入「待你处理」状态，需要你拍板后才能继续推进。")
	}
	if len(optDesc) > 0 {
		lines = append(lines, "", "**可选方案：**")
		lines = append(lines, optDesc...)
	}

	// Resolve supervisor machine ID lazily if we plan to allow direct Lark button reply.
	if !requiresClientClick && supervisorID != "" && machineID == "" {
		if sessions, err := e.persona.ListSessions(ctx, 50); err == nil {
			for _, s := range sessions {
				if s.ResolvedID() == supervisorID && s.ResolvedMachine() != "" {
					machineID = s.ResolvedMachine()
					break
				}
			}
		}
	}

	rec := globalApprovalRecord{
		Key:                 key,
		Kind:                "task_need",
		Title:               cardTitle,
		TaskTitle:           taskTitle,
		ChatID:              targetChat,
		RequiresClientClick: requiresClientClick,
		TaskID:              t.ID,
		SupervisorSessionID: supervisorID,
		SupervisorMachineID: machineID,
		SentAt:              now,
	}

	// If this decision involves read-only -> execute permission escalation (grants_execute=true),
	// Persona enforces clicking the native card button in the Persona client (text replies cannot escalate).
	if requiresClientClick || supervisorID == "" || machineID == "" || len(opts) == 0 {
		rec.RequiresClientClick = true
		if requiresClientClick {
			lines = append(lines, "", "⚠️ **涉及只读权限解锁**：Persona 安全校验要求直接打开 **Persona 客户端 → 待你处理** 点击原卡片按钮确认（在聊天里回复文字无法解锁）。")
		} else {
			lines = append(lines, "", "请打开 **Persona 客户端 → 待你处理** 完成拍板；处理后本卡片会自动同步为已处理。")
		}
		if base := strings.TrimRight(strings.TrimSpace(e.cfg.PersonaURL), "/"); base != "" {
			lines = append(lines, fmt.Sprintf("直达路径：`%s/todos/%s`", base, t.ID))
		}
		return rec, cards.TaskAlertCard(cardTitle, "critical", lines, "")
	}

	qid := "taskask:" + t.ID
	rec.QuestionID = qid
	rec.Options = append([]string(nil), opts...)
	return rec, cards.ApprovalCard(cardTitle, "orange", qid, strings.Join(lines, "\n"), opts)
}

// resolveGlobalOrDetachedAnswer handles Lark Card 2.0 button callbacks that are not bound to an active
// in-memory askOwner waiter (e.g. globally forwarded background approvals or post-restart callbacks).
func (e *Engine) resolveGlobalOrDetachedAnswer(ctx context.Context, qid, ans string) (cardTitle, patchMsgID string, retryOpts []string, err error) {
	if e.persona == nil || strings.HasPrefix(qid, "sa-") {
		return "", "", nil, nil
	}

	e.mu.Lock()
	if e.resolvingQIDs == nil {
		e.resolvingQIDs = map[string]bool{}
	}
	e.resolvingQIDs[qid] = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.resolvingQIDs, qid)
		e.mu.Unlock()
	}()

	// Look up matching globally tracked approval record (if any) without holding the lock across HTTP I/O.
	var matched *globalApprovalRecord
	var matchedKey string
	e.globalApprovalsMu.Lock()
	st := e.loadGlobalApprovalsState()
	for k, rec := range st.Items {
		if rec.QuestionID == qid || k == qid || k == "ix:"+qid {
			cp := rec
			matched = &cp
			matchedKey = k
			break
		}
	}
	e.globalApprovalsMu.Unlock()

	if matched != nil {
		cardTitle = matched.Title + " · 已确认"
		patchMsgID = matched.CardMsgID
		retryOpts = append([]string(nil), matched.Options...)
	}

	if strings.HasPrefix(qid, "taskask:") {
		if matched == nil || matched.SupervisorSessionID == "" || matched.SupervisorMachineID == "" {
			return cardTitle, patchMsgID, retryOpts, errors.New("未找到对应督办会话，请在 Persona 客户端确认")
		}
		replyText := fmt.Sprintf("我在飞书确认卡上对任务「%s」选择了：%s。请按此决定直接推进，无需再发确认卡。", matched.TaskTitle, ans)
		msgID := fmt.Sprintf("lark-taskask-%s-%d", matched.TaskID, e.now().UnixNano())
		if err := e.persona.SendMessage(ctx, matched.SupervisorMachineID, matched.SupervisorSessionID, replyText, msgID); err != nil {
			return cardTitle, patchMsgID, retryOpts, err
		}
	} else {
		if err := e.resolveDetachedAnswer(ctx, qid, ans); err != nil {
			return cardTitle, patchMsgID, retryOpts, err
		}
	}

	if matchedKey != "" {
		e.globalApprovalsMu.Lock()
		latest := e.loadGlobalApprovalsState()
		delete(latest.Items, matchedKey)
		e.saveGlobalApprovalsState(latest)
		e.globalApprovalsMu.Unlock()
	}
	_ = e.store.AddAudit("global_approval_resolved", fmt.Sprintf("飞书按钮已回写 Persona 确认项 %s → %s", qid, redact.Text(ans)))
	return cardTitle, patchMsgID, retryOpts, nil
}
