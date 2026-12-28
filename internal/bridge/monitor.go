// Package bridge multi-task progress monitoring, receipts, workspace serialization, and startup recovery.
// Author: xiaolicheng
package bridge

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// ReactionMessenger is an optional Messenger capability implemented by *lark.CLIClient
// to attach instant emoji receipts to owner messages without blocking or spamming cards.
type ReactionMessenger interface {
	AddReaction(ctx context.Context, messageID, emojiType string) error
}

type taskRuntimeMeta struct {
	taskID           string
	chatID           string
	title            string
	role             string
	cwd              string
	readOnly         bool
	sameCWDWait      bool
	startedAt        time.Time
	lastActivityAt   time.Time
	currentStep      string
	planDone         int
	planTotal        int
	planTracked      bool
	lastStallAlertAt time.Time
	timeoutWarned    bool
}

func normalizeCWDKey(cwd string) string {
	clean := strings.TrimSpace(cwd)
	if clean == "" {
		return ""
	}
	return strings.ToLower(filepath.Clean(clean))
}

func cwdDisplayName(cwd string) string {
	clean := strings.TrimSpace(cwd)
	if clean == "" {
		return "-"
	}
	b := filepath.Base(filepath.Clean(clean))
	if b == "" || b == "." || b == string(filepath.Separator) {
		return clean
	}
	return b
}

func (e *Engine) now() time.Time {
	if e.nowFn != nil {
		return e.nowFn()
	}
	return time.Now()
}

func (e *Engine) effectiveNotifications() config.NotificationsConfig {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.EffectiveNotifications()
}

// sendReactionReceipt attaches an async best-effort emoji reaction on the owner's message.
// Missing reaction scopes automatically back off for 30 minutes so normal message flow never stalls.
func (e *Engine) sendReactionReceipt(messageID string) {
	if strings.TrimSpace(messageID) == "" || e.commandBot == nil {
		return
	}
	ncfg := e.effectiveNotifications()
	if !ncfg.ReactionReceipt {
		return
	}
	if e.LeaderEpoch() == store.StandbyEpoch {
		return
	}
	if e.store != nil && !e.store.WriteGateStatus().Open {
		return
	}
	rm, ok := unwrapMessenger(e.commandBot).(ReactionMessenger)
	if !ok {
		return
	}
	now := e.now()
	e.mu.Lock()
	if !e.reactionBackoffUntil.IsZero() && now.Before(e.reactionBackoffUntil) {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	emoji := ncfg.ReactionEmoji
	go func() {
		rctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := rm.AddReaction(rctx, messageID, emoji); err != nil {
			low := strings.ToLower(err.Error())
			backoff := 1 * time.Minute
			if strings.Contains(low, "99991672") || strings.Contains(low, "scope") || strings.Contains(low, "permission") || strings.Contains(low, "access denied") {
				backoff = 30 * time.Minute
				_ = e.store.AddAudit("receipt_scope_missing", "机器人尚未开通 im:message.reactions:write_only，表情回执已自动降级静默跳过")
			}
			e.mu.Lock()
			e.reactionBackoffUntil = e.now().Add(backoff)
			e.mu.Unlock()
		}
	}()
}

// acquireCWDLock serializes concurrent write tasks targeting the exact same workspace directory
// while remaining fully cancelable via ctx (so Stop button cancels waiting tasks immediately).
func (e *Engine) acquireCWDLock(ctx context.Context, rec *store.TaskRecord) (func(), bool) {
	if !e.effectiveNotifications().SerializeSameCWD || rec.ReadOnly {
		return func() {}, true
	}
	key := normalizeCWDKey(rec.CWD)
	if key == "" {
		return func() {}, true
	}

	e.mu.Lock()
	ch, exists := e.cwdLocks[key]
	if !exists {
		ch = make(chan struct{}, 1)
		e.cwdLocks[key] = ch
	}
	holder := e.cwdOwners[key]
	e.mu.Unlock()

	// Fast-path non-blocking acquire.
	select {
	case ch <- struct{}{}:
		e.mu.Lock()
		e.cwdOwners[key] = rec.TaskID
		e.mu.Unlock()
		return func() { e.releaseCWDLock(key, ch, rec.TaskID) }, true
	default:
	}

	// Another write task holds this workspace: notify on progress card without holding e.sem!
	waitMsg := fmt.Sprintf("等待同目录（%s）上一写任务完成后自动开工", cwdDisplayName(rec.CWD))
	if holder != "" {
		waitMsg = fmt.Sprintf("等待同目录任务 %s 完成后自动开工", holder)
	}
	rec.CurrentStep = waitMsg
	_ = e.store.UpsertTask(*rec)
	e.setTaskSameCWDWait(rec.TaskID, true, waitMsg)
	e.patchProgress(ctx, *rec, waitMsg, "")

	select {
	case ch <- struct{}{}:
		e.mu.Lock()
		e.cwdOwners[key] = rec.TaskID
		e.mu.Unlock()
		e.setTaskSameCWDWait(rec.TaskID, false, "")
		return func() { e.releaseCWDLock(key, ch, rec.TaskID) }, true
	case <-ctx.Done():
		e.setTaskSameCWDWait(rec.TaskID, false, "")
		return func() {}, false
	}
}

func (e *Engine) releaseCWDLock(key string, ch chan struct{}, taskID string) {
	e.mu.Lock()
	if e.cwdOwners[key] == taskID {
		delete(e.cwdOwners, key)
	}
	e.mu.Unlock()
	select {
	case <-ch:
	default:
	}
}

func (e *Engine) lockedCWDNames() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.cwdOwners))
	for k := range e.cwdOwners {
		out = append(out, cwdDisplayName(k))
	}
	sort.Strings(out)
	return out
}

func (e *Engine) registerTaskMeta(rec store.TaskRecord) {
	now := e.now()
	e.mu.Lock()
	e.taskMeta[rec.TaskID] = &taskRuntimeMeta{
		taskID:         rec.TaskID,
		chatID:         rec.ChatID,
		title:          rec.Title,
		role:           rec.Role,
		cwd:            rec.CWD,
		readOnly:       rec.ReadOnly,
		startedAt:      now,
		lastActivityAt: now,
		currentStep:    rec.CurrentStep,
	}
	e.mu.Unlock()
}

func (e *Engine) unregisterTaskMeta(taskID string) {
	e.mu.Lock()
	delete(e.taskMeta, taskID)
	e.mu.Unlock()
}

func (e *Engine) touchTaskActivity(taskID, step string) {
	now := e.now()
	e.mu.Lock()
	if m, ok := e.taskMeta[taskID]; ok {
		m.lastActivityAt = now
		if strings.TrimSpace(step) != "" {
			m.currentStep = strings.TrimSpace(step)
		}
	}
	e.mu.Unlock()
}

func (e *Engine) setTaskSameCWDWait(taskID string, waiting bool, step string) {
	e.mu.Lock()
	if m, ok := e.taskMeta[taskID]; ok {
		m.sameCWDWait = waiting
		if step != "" {
			m.currentStep = step
		}
	}
	e.mu.Unlock()
}

func (e *Engine) updateTaskPlanProgress(taskID string, done, total int) {
	e.mu.Lock()
	if m, ok := e.taskMeta[taskID]; ok {
		changed := m.planDone != done || m.planTotal != total
		m.planDone = done
		m.planTotal = total
		m.planTracked = true
		if changed {
			m.lastActivityAt = e.now()
		}
	}
	e.mu.Unlock()
}

func (e *Engine) recordTaskPlanCounts(rec *store.TaskRecord, plans []persona.TaskPlan) {
	if rec == nil {
		return
	}
	total, done := 0, 0
	for _, pl := range plans {
		if pl.IsClosed() {
			continue
		}
		for _, t := range pl.Tasks {
			total++
			st, _ := t["status"].(string)
			if st == "" {
				st, _ = t["state"].(string)
			}
			low := strings.ToLower(strings.TrimSpace(st))
			if low == "done" || low == "completed" || low == "succeeded" {
				done++
			}
		}
	}
	e.updateTaskPlanProgress(rec.TaskID, done, total)
	if rec.PlanTotal != total || rec.PlanDone != done {
		rec.PlanTotal = total
		rec.PlanDone = done
		if e.store != nil {
			_ = e.store.UpsertTask(*rec)
		}
	}
}

// buildMultiTaskView builds a read-only snapshot of all currently active/queued/waiting tasks and engine telemetry.
func (e *Engine) buildMultiTaskView(now time.Time) (cards.MultiTaskSummary, []cards.MultiTaskItem) {
	st := e.Status()
	ncfg := e.effectiveNotifications()
	stallDur := time.Duration(ncfg.StallWarnMin) * time.Minute

	active := e.store.ListActiveTasks()
	e.mu.Lock()
	metaCopy := make(map[string]taskRuntimeMeta, len(e.taskMeta))
	for k, v := range e.taskMeta {
		if v != nil {
			metaCopy[k] = *v
		}
	}
	locked := make([]string, 0, len(e.cwdOwners))
	for k := range e.cwdOwners {
		locked = append(locked, cwdDisplayName(k))
	}
	e.mu.Unlock()
	sort.Strings(locked)

	summary := cards.MultiTaskSummary{
		ActiveTasks:    st.ActiveTasks,
		MaxConcurrent:  st.MaxConcurrent,
		PendingAnswers: st.PendingAnswers,
		PendingOutbox:  st.PendingOutbox,
		Draining:       st.Draining,
		LockedDirs:     locked,
	}

	items := make([]cards.MultiTaskItem, 0, len(active))
	qPos := 0
	for _, rec := range active {
		if rec.Status == "queued" {
			qPos++
		}
		m, hasMeta := metaCopy[rec.TaskID]
		step := rec.CurrentStep
		lastAct := time.Duration(-1)
		sameCWDWait := false
		planDone, planTotal := rec.PlanDone, rec.PlanTotal
		if hasMeta {
			if m.currentStep != "" {
				step = m.currentStep
			}
			if !m.lastActivityAt.IsZero() {
				lastAct = now.Sub(m.lastActivityAt)
				if lastAct < 0 {
					lastAct = 0
				}
			}
			sameCWDWait = m.sameCWDWait
			if m.planTracked || m.planTotal > 0 {
				planDone, planTotal = m.planDone, m.planTotal
			}
		} else if !rec.LastActivityAt.IsZero() {
			lastAct = now.Sub(rec.LastActivityAt)
		}
		stall := rec.Status == "running" && stallDur > 0 && lastAct >= stallDur
		pos := 0
		if rec.Status == "queued" {
			pos = qPos
		}
		items = append(items, cards.MultiTaskItem{
			TaskID:       rec.TaskID,
			Title:        rec.Title,
			Status:       rec.Status,
			Role:         rec.Role,
			DirName:      cwdDisplayName(rec.CWD),
			CurrentStep:  step,
			Elapsed:      now.Sub(rec.CreatedAt),
			LastActive:   lastAct,
			QueuePos:     pos,
			PlanDone:     planDone,
			PlanTotal:    planTotal,
			SameCWDWait:  sameCWDWait,
			StallWarning: stall,
		})
	}
	return summary, items
}

func (e *Engine) resolveProgressTargetChat(items []store.TaskRecord) string {
	// 1. Prefer verified owner private P2P chat (auto-learned P2P or configured OwnerChatID).
	if p2p := e.resolveGlobalApprovalTargetChat(); p2p != "" {
		return p2p
	}
	// 2. Next prefer any non-group chat among the tasks.
	for _, t := range items {
		cid := strings.TrimSpace(t.ChatID)
		if strings.HasPrefix(cid, "oc_") && !e.isKnownGroupChat(cid) {
			return cid
		}
	}
	// 3. Fallback for group-allowlist deployments without a private chat: route back to the task's
	// own chat (never leaking into read-only team feed chats).
	for _, t := range items {
		cid := strings.TrimSpace(t.ChatID)
		if strings.HasPrefix(cid, "oc_") && (e.cfg == nil || !e.cfg.IsTeamFeedChat(cid)) {
			return cid
		}
	}
	return ""
}

func (e *Engine) sendCardDurable(ctx context.Context, chatID, idemKey string, card map[string]any) {
	if e.commandBot == nil || strings.TrimSpace(chatID) == "" {
		return
	}
	_, _ = ReliableSendFenced(ctx, e.store, e.commandBot, "command", idemKey, "send_card", chatID, false, card, "", e.LeaderEpoch())
}

// ReconcileOnStartup cleans up any persisted ghost queued/running/waiting tasks left by an abrupt restart,
// promotes crash-interrupted "sending" outbox rows to "unknown" to prevent duplicate sends,
// updates their original cards, and notifies the owner once with a concise recovery summary card.
func (e *Engine) ReconcileOnStartup(ctx context.Context) int {
	if promoted, err := e.store.ReconcileSendingOutbox(); err == nil && len(promoted) > 0 {
		_ = e.store.AddAudit("outbox_reconcile", fmt.Sprintf("重启发现 %d 条发送中断的 Outbox 记录，已转为 unknown 防重发", len(promoted)))
	}
	reconciled := e.store.ReconcileStaleTasks("服务重启前未完成，已自动收口（如需继续请直接重发或在原话题追问）")
	if len(reconciled) == 0 {
		return 0
	}
	lines := []string{
		fmt.Sprintf("检测到 **%d** 个上次进程遗留的未完成任务，已自动标记为 `interrupted` 收口，不会再假占并发名额：", len(reconciled)),
	}
	for _, rec := range reconciled {
		e.deliverFinalCard(ctx, rec, rec.LastSummary)
		lines = append(lines, fmt.Sprintf("- `%s` %s（目录：`%s`）", rec.TaskID, rec.Title, cwdDisplayName(rec.CWD)))
	}
	if target := e.resolveProgressTargetChat(reconciled); target != "" {
		card := cards.TaskAlertCard("服务重启 · 遗留任务已自动收口", "warn", lines, "")
		e.sendCardDurable(ctx, target, fmt.Sprintf("startup-reconcile:%d", e.now().Unix()/60), card)
	}
	_ = e.store.AddAudit("startup_reconcile", fmt.Sprintf("重启自动收口 %d 个遗留任务", len(reconciled)))
	return len(reconciled)
}

// StartProgressMonitor runs periodic stall/timeout/approval reminders and global Persona approval syncing.
func (e *Engine) StartProgressMonitor(ctx context.Context, tickInterval time.Duration) {
	if tickInterval <= 0 {
		tickInterval = 10 * time.Second
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.RunMonitorTick(ctx, e.now())
		}
	}
}

// RunMonitorTick executes one deterministic monitoring pass (stall/timeout/approval alerts and global Persona approvals).
// Periodic "任务进度" cards are intentionally disabled so task progress is viewed directly in Persona.
func (e *Engine) RunMonitorTick(ctx context.Context, now time.Time) int {
	if e.commandBot == nil {
		return 0
	}
	ncfg := e.effectiveNotifications()
	active := e.store.ListActiveTasks()
	sent := 0

	// 1. Per-task silent stall & approaching-timeout alerts.
	stallDur := time.Duration(ncfg.StallWarnMin) * time.Minute
	turnTimeout := time.Duration(e.cfg.TurnTimeoutS) * time.Second
	if turnTimeout <= 0 {
		turnTimeout = 30 * time.Minute
	}
	warnBefore := time.Duration(ncfg.TimeoutWarnMin) * time.Minute
	const alertCooldown = 30 * time.Minute

	for _, rec := range active {
		if rec.Status != "running" {
			continue
		}
		target := strings.TrimSpace(rec.ChatID)
		if target == "" {
			target = e.resolveProgressTargetChat(active)
		}
		if target == "" {
			continue
		}
		e.mu.Lock()
		m := e.taskMeta[rec.TaskID]
		var triggerStall, triggerTimeout bool
		var silentFor, elapsed, remaining time.Duration
		var step string
		if m != nil {
			elapsed = now.Sub(m.startedAt)
			if !m.lastActivityAt.IsZero() {
				silentFor = now.Sub(m.lastActivityAt)
			}
			step = m.currentStep
			if stallDur > 0 && silentFor >= stallDur && (m.lastStallAlertAt.IsZero() || now.Sub(m.lastStallAlertAt) >= alertCooldown) {
				triggerStall = true
				m.lastStallAlertAt = now
			}
			if warnBefore > 0 && turnTimeout > warnBefore && !m.timeoutWarned && elapsed >= turnTimeout-warnBefore {
				triggerTimeout = true
				m.timeoutWarned = true
				remaining = turnTimeout - elapsed
				if remaining < 0 {
					remaining = 0
				}
			}
		}
		e.mu.Unlock()

		if triggerStall {
			lines := []string{
				fmt.Sprintf("**任务**：`%s` %s", rec.TaskID, rec.Title),
				fmt.Sprintf("**目录**：`%s`　｜　**已运行**：%s", cwdDisplayName(rec.CWD), fmtDurSimple(elapsed)),
				fmt.Sprintf("**异常**：已连续 **%s** 未收到 Persona 新进展，可能在执行耗时命令或遇到卡顿。", fmtDurSimple(silentFor)),
			}
			if step != "" {
				lines = append(lines, "**最后步骤**："+step)
			}
			card := cards.TaskAlertCard("任务长时间无进展提醒", "warn", lines, rec.TaskID)
			e.sendCardDurable(ctx, target, fmt.Sprintf("alert:stall:%s:%d", rec.TaskID, now.Unix()/1800), card)
			sent++
		}
		if triggerTimeout {
			lines := []string{
				fmt.Sprintf("**任务**：`%s` %s", rec.TaskID, rec.Title),
				fmt.Sprintf("**目录**：`%s`　｜　**已运行**：%s（距单轮超时仅剩约 **%s**）", cwdDisplayName(rec.CWD), fmtDurSimple(elapsed), fmtDurSimple(remaining)),
				"如任务确实仍需更久，可在完成后继续追问续跑，或点击下方按钮提前安全停止。",
			}
			card := cards.TaskAlertCard("任务即将触及单轮超时上限", "critical", lines, rec.TaskID)
			e.sendCardDurable(ctx, target, "alert:timeout-warn:"+rec.TaskID, card)
			sent++
		}
	}

	// 3. Unanswered approval / decision card re-reminder.
	if ncfg.ApprovalRemindMin > 0 {
		remindDur := time.Duration(ncfg.ApprovalRemindMin) * time.Minute
		type dueQ struct {
			qid           string
			title         string
			taskTitle     string
			contextMeta   string
			promptSummary string
			chatID        string
			waited        time.Duration
			options       []string
			optionDetails []cards.ApprovalOption
			questionCount int
			isForm        bool
		}
		var due []dueQ
		e.mu.Lock()
		for qid, pq := range e.pendingQ {
			if pq == nil || pq.askedAt.IsZero() {
				continue
			}
			waited := now.Sub(pq.askedAt)
			if waited >= remindDur && (pq.lastRemindedAt.IsZero() || now.Sub(pq.lastRemindedAt) >= alertCooldown) {
				pq.lastRemindedAt = now
				due = append(due, dueQ{
					qid:           qid,
					title:         pq.cardTitle,
					taskTitle:     pq.taskTitle,
					contextMeta:   pq.contextMeta,
					promptSummary: pq.promptSummary,
					chatID:        pq.chatID,
					waited:        waited,
					options:       append([]string(nil), pq.options...),
					optionDetails: append([]cards.ApprovalOption(nil), pq.optionDetails...),
					questionCount: len(pq.questions),
					isForm:        pq.isForm,
				})
			}
		}
		e.mu.Unlock()
		for _, q := range due {
			target := strings.TrimSpace(q.chatID)
			if target == "" {
				target = e.resolveProgressTargetChat(active)
			}
			if target == "" {
				continue
			}
			card := cards.ApprovalReminderCardWithSpec(cards.ApprovalReminderSpec{
				Title:         q.title,
				QuestionID:    q.qid,
				TaskTitle:     q.taskTitle,
				ContextMeta:   q.contextMeta,
				PromptSummary: q.promptSummary,
				Waited:        q.waited,
				Options:       resolveStructuredOptions(q.optionDetails, q.options),
				QuestionCount: q.questionCount,
				IsForm:        q.isForm,
			})
			e.sendCardDurable(ctx, target, fmt.Sprintf("remind:approval:%s:%d", q.qid, now.Unix()/1800), card)
			sent++
		}
	}

	// 4. Global Persona background approvals (detached supervisor interactions, pending task plans, needs_you tasks).
	sent += e.syncGlobalPersonaApprovals(ctx, now)
	return sent
}

func fmtDurSimple(d time.Duration) string {
	sec := int(d.Seconds())
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%d 秒", sec)
	}
	mins, rem := sec/60, sec%60
	if mins < 60 {
		if rem == 0 || mins >= 10 {
			return fmt.Sprintf("%d 分钟", mins)
		}
		return fmt.Sprintf("%d 分 %d 秒", mins, rem)
	}
	hours, rmin := mins/60, mins%60
	if rmin == 0 {
		return fmt.Sprintf("%d 小时", hours)
	}
	return fmt.Sprintf("%d 小时 %d 分", hours, rmin)
}
