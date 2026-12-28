// Author: xiaolicheng
package bridge

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

const (
	maxConcurrentSteerCoordinators = 2
	steerCoordinatorMaxTimeout     = 5 * time.Minute
)

var (
	reTaskIDToken    = regexp.MustCompile(`(?i)\btsk_[a-z0-9]{4,16}\b`)
	reIssueKey       = regexp.MustCompile(`\b[A-Z]{2,8}-\d{1,6}\b`)
	reSingleLabel    = regexp.MustCompile(`(?:^|[\s,，、/（(【\[：:和与跟])([A-Za-z])(?:$|[\s,，、/）)】\]：:和与跟改换停别不顺加删])`)
	reOrdinalTaskRef = regexp.MustCompile(`第\s*(?:\d+|[一二三四五六七八九十两百]+)\s*[个条项路号]`)
	reTaskRangeRef   = regexp.MustCompile(`[前后]\s*(?:\d+|[一二三四五六七八九十两]+)\s*[个条项路]`)
)

// parseSteerCommand parses explicit "/steer ...", "/纠偏 ...", or "/改向 ..." commands.
// If the first argument after the command looks like a task ID prefix (tsk_xxxx),
// it is extracted as targetRef so single-task steering runs without invoking a coordinator LLM.
func parseSteerCommand(text string) (targetRef, instruction string, ok bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", "", false
	}
	cmd, rest, _ := strings.Cut(trimmed, " ")
	switch strings.ToLower(strings.TrimSpace(cmd)) {
	case "/steer", "/纠偏", "/改向":
	default:
		return "", "", false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", "", true
	}
	firstTok, tail, hasTail := strings.Cut(rest, " ")
	cand := strings.TrimSpace(firstTok)
	if looksLikeTaskIDRef(cand) {
		if hasTail {
			return cand, strings.TrimSpace(tail), true
		}
		return cand, "", true
	}
	return "", rest, true
}

func looksLikeTaskIDRef(tok string) bool {
	low := strings.ToLower(strings.TrimSpace(tok))
	if !strings.HasPrefix(low, "tsk_") || len(low) < 6 || len(low) > 20 {
		return false
	}
	for _, r := range low[4:] {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// IsProgressQueryOnly returns true when a message is merely asking for status/progress
// rather than requesting a mid-flight direction change. Such messages must never interrupt running work.
func IsProgressQueryOnly(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || HasSteerCue(trimmed) {
		return false
	}
	low := strings.ToLower(trimmed)
	for _, q := range []string{
		"进度", "怎么样", "好了没", "好了吗", "跑完了", "跑完没", "做完了", "做完没",
		"到哪一步", "到哪了", "卡住了", "卡了吗", "进展", "status", "progress", "done yet", "eta",
	} {
		if strings.Contains(low, q) {
			return true
		}
	}
	return false
}

// HasSteerCue reports whether text expresses an intent to redirect, amend, append to,
// or halt work mid-flight (Chinese + English cues).
func HasSteerCue(text string) bool {
	low := strings.ToLower(strings.TrimSpace(text))
	if low == "" {
		return false
	}
	for _, cue := range []string{
		"改一下", "改成", "改用", "改为", "改下", "改方向", "换个", "换成", "换下", "换思路",
		"不要", "别做", "别按", "先别", "不用做", "先不做", "停一下", "先停", "暂停", "打断",
		"取消刚才", "调整", "方向变", "需求变", "思路变", "新想法", "新改动", "补充", "顺便",
		"加上", "再加上", "去掉", "删掉", "别忘了", "还要加", "纠偏", "掉头", "调转",
		"重新来", "按新", "不用了", "改方案", "加个", "加字段", "加一个",
		"change to", "switch to", "instead", "actually ", "stop doing", "redirect", "pivot", "also add", "hold on", "wait,",
	} {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}

func hasExplicitNewTaskPhrase(low string) bool {
	for _, p := range []string{
		"新开一个", "另起一个", "新建一个", "再派一个新", "新建需求", "新需求：", "new task:", "separate task",
	} {
		if strings.Contains(low, p) {
			return true
		}
	}
	return false
}

func hasInFlightReferencePhrase(low string) bool {
	if reOrdinalTaskRef.MatchString(low) || reTaskRangeRef.MatchString(low) {
		return true
	}
	for _, ref := range []string{
		"刚才", "刚刚", "刚派", "正在跑", "在跑", "在途", "这几个", "那几个", "这批", "这一批",
		"前面那个", "刚才那个", "上面那个", "几个活", "几个任务", "哪些活", "其中", "别跑了",
		"掉头", "调转", "改方向", "中途", "重新调整", "workagent", "work agent", "subagent",
		"那两个", "那俩", "那几个活", "那个活", "其他继续", "别的继续", "其余继续",
		"不动", "别动", "继续跑",
	} {
		if strings.Contains(low, ref) {
			return true
		}
	}
	return false
}

func extractStandaloneLabels(s string) map[string]bool {
	out := map[string]bool{}
	for _, m := range reSingleLabel.FindAllStringSubmatch(s, 12) {
		if len(m) >= 2 && m[1] != "" {
			out[strings.ToLower(m[1])] = true
		}
	}
	return out
}

var steerStopTerms = map[string]bool{
	"修复": true, "优化": true, "调整": true, "处理": true, "修改": true, "新增": true,
	"支持": true, "实现": true, "重构": true, "排查": true, "检查": true, "问题": true,
	"需求": true, "功能": true, "接口": true, "页面": true, "任务": true, "代码": true,
	"一下": true, "一个": true, "这个": true, "那个": true, "帮我": true, "请帮": true,
	"task": true, "fix": true, "feat": true, "test": true, "main": true, "default": true,
	"workspace": true, "projects": true,
}

func extractTaskMatchTerms(rec store.TaskRecord) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" || seen[s] || steerStopTerms[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}

	// 1. Issue keys (e.g., DPSG-1154, RWCD-418) are highest-signal identifiers.
	for _, k := range reIssueKey.FindAllString(rec.Title+" "+rec.Prompt, 6) {
		add(k)
	}

	// 2. Workspace directory basename (when specific, len >= 3).
	if dir := cwdDisplayName(rec.CWD); len([]rune(dir)) >= 3 && dir != "-" {
		add(dir)
	}

	// 3. Clean title tokens (strip leading "[...]" role prefix).
	title := strings.TrimSpace(rec.Title)
	if strings.HasPrefix(title, "[") {
		if idx := strings.Index(title, "]"); idx > 0 && idx+1 < len(title) {
			title = strings.TrimSpace(title[idx+1:])
		}
	}
	// Split on punctuation/whitespace and collect meaningful ASCII tokens (len>=3) or Chinese chunks (len>=2).
	fields := strings.FieldsFunc(title, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
	})
	for _, f := range fields {
		rs := []rune(f)
		hasCJK := false
		for _, r := range rs {
			if unicode.Is(unicode.Han, r) {
				hasCJK = true
				break
			}
		}
		if hasCJK {
			// Strip common leading action verbs so "修复库存筛选" yields "库存筛选".
			stripped := f
			for _, pfx := range []string{"帮我", "请帮我", "请", "修复", "优化", "重构", "修改", "调整", "实现", "新增", "排查", "处理"} {
				stripped = strings.TrimPrefix(stripped, pfx)
			}
			srs := []rune(stripped)
			if len(srs) >= 2 && len(srs) <= 8 {
				add(stripped)
			} else if len(srs) > 8 {
				// Emit non-overlapping 3-rune and 4-rune slices from the core noun phrase.
				add(string(srs[:4]))
				add(string(srs[len(srs)-4:]))
			}
		} else if len(rs) >= 3 {
			add(f)
		}
	}
	return out
}

// ShouldAutoMultiTaskSteer decides conservatively whether a standalone message sent while
// tasks are running/waiting is actually a mid-flight redirect for active work (high precision,
// never falsely bypassing concurrency limits for unrelated brand-new tasks).
func ShouldAutoMultiTaskSteer(text string, active []store.TaskRecord) bool {
	if len(active) == 0 {
		return false
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.HasPrefix(trimmed, "/") {
		return false
	}
	low := strings.ToLower(trimmed)
	if hasExplicitNewTaskPhrase(low) && !hasInFlightReferencePhrase(low) {
		return false
	}
	if !HasSteerCue(trimmed) {
		return false
	}

	// Factor B1: directly mentions an active task ID or prefix.
	for _, tok := range reTaskIDToken.FindAllString(low, 6) {
		for _, rec := range active {
			if strings.HasPrefix(strings.ToLower(rec.TaskID), tok) {
				return true
			}
		}
	}

	// Factor B2: explicit in-flight reference wording ("刚派的/正在跑的/其中/掉头/...").
	if hasInFlightReferencePhrase(low) {
		return true
	}

	// Factor B3: references a specific active task's core title phrase, issue key, or workspace dir.
	msgLabels := extractStandaloneLabels(trimmed)
	for _, rec := range active {
		for _, term := range extractTaskMatchTerms(rec) {
			if strings.Contains(low, term) {
				return true
			}
		}
		if len(msgLabels) > 0 {
			taskLabels := extractStandaloneLabels(rec.Title)
			for lbl := range msgLabels {
				if taskLabels[lbl] {
					return true
				}
			}
		}
	}
	return false
}

func (e *Engine) listInFlightSteerableTasks() []store.TaskRecord {
	all := e.store.ListActiveTasks()
	out := make([]store.TaskRecord, 0, len(all))
	for _, t := range all {
		if t.Role == "steer" {
			continue
		}
		if t.Status == "running" || t.Status == "waiting" || t.Status == "queued" {
			out = append(out, t)
		}
	}
	rank := func(st string) int {
		switch st {
		case "running":
			return 0
		case "waiting":
			return 1
		default:
			return 2
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank(out[i].Status), rank(out[j].Status)
		if ri != rj {
			return ri < rj
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

func hasRunningOrWaitingTask(tasks []store.TaskRecord) bool {
	for _, t := range tasks {
		if t.Status == "running" || t.Status == "waiting" {
			return true
		}
	}
	return false
}

func findUniqueExplicitTaskID(text string, active []store.TaskRecord) (store.TaskRecord, bool) {
	low := strings.ToLower(text)
	toks := reTaskIDToken.FindAllString(low, 6)
	if len(toks) != 1 {
		return store.TaskRecord{}, false
	}
	var matched []store.TaskRecord
	for _, rec := range active {
		if strings.HasPrefix(strings.ToLower(rec.TaskID), toks[0]) {
			matched = append(matched, rec)
		}
	}
	if len(matched) == 1 {
		return matched[0], true
	}
	return store.TaskRecord{}, false
}

func (e *Engine) findSteerableThreadTask(rootID, replyToID string) (store.TaskRecord, bool) {
	threadRoot := rootID
	if matched, ok := e.store.FindTaskByMessageOrCard(rootID, replyToID); ok && matched.RootMessageID != "" {
		threadRoot = matched.RootMessageID
	}
	if threadRoot == "" {
		return store.TaskRecord{}, false
	}
	var bestRunning, bestQueued store.TaskRecord
	var okRunning, okQueued bool
	for _, t := range e.store.ListActiveTasks() {
		if t.Role == "steer" || t.RootMessageID != threadRoot {
			continue
		}
		if t.Status == "running" || t.Status == "waiting" {
			if !okRunning || t.CreatedAt.After(bestRunning.CreatedAt) {
				bestRunning = t
				okRunning = true
			}
		} else if t.Status == "queued" {
			if !okQueued || t.CreatedAt.After(bestQueued.CreatedAt) {
				bestQueued = t
				okQueued = true
			}
		}
	}
	if okRunning {
		return bestRunning, true
	}
	if okQueued {
		return bestQueued, true
	}
	return e.store.FindTaskByMessageOrCard(rootID, replyToID)
}

func (e *Engine) findTaskByRef(ref string) (store.TaskRecord, []store.TaskRecord) {
	low := strings.ToLower(strings.TrimSpace(ref))
	if low == "" {
		return store.TaskRecord{}, nil
	}
	if rec, ok := e.store.GetTask(ref); ok {
		return rec, nil
	}
	var activeMatches, allMatches []store.TaskRecord
	for _, t := range e.store.ListTasks(0) {
		if strings.HasPrefix(strings.ToLower(t.TaskID), low) {
			allMatches = append(allMatches, t)
			if t.Status == "running" || t.Status == "waiting" || t.Status == "queued" {
				activeMatches = append(activeMatches, t)
			}
		}
	}
	if len(activeMatches) == 1 {
		return activeMatches[0], nil
	}
	if len(activeMatches) > 1 {
		return store.TaskRecord{}, activeMatches
	}
	if len(allMatches) == 1 {
		return allMatches[0], nil
	}
	return store.TaskRecord{}, allMatches
}

// handleExplicitSteer handles explicit "/steer", "/纠偏", and "/改向" commands.
func (e *Engine) handleExplicitSteer(
	ctx context.Context,
	first InboundMessage,
	replyTargetMsgID string,
	hasExistingTask bool,
	existingTask store.TaskRecord,
	fullText, rawUserText string,
) (string, error) {
	targetRef, instruction, _ := parseSteerCommand(fullText)
	_, rawInstruction, _ := parseSteerCommand(rawUserText)
	if rawInstruction == "" {
		rawInstruction = instruction
	}

	if instruction == "" {
		if e.commandBot != nil {
			active := e.listInFlightSteerableTasks()
			var lines []string
			lines = append(lines, "用法：")
			lines = append(lines, "- `/steer <改动说明>` — 免排队跨多任务智能纠偏（例如：`/steer B 改用方案 2，C 顺便加字段 X，A 和 D 继续`）")
			lines = append(lines, "- `/steer <任务ID> <新要求>` — 定向立即打断并调整指定任务")
			if len(active) > 0 {
				lines = append(lines, "", "当前在途/排队任务：")
				for i, t := range active {
					if i >= 8 {
						break
					}
					lines = append(lines, fmt.Sprintf("- `%s` [%s] %s", t.TaskID, t.Status, clipTitle(t.Title)))
				}
			} else {
				lines = append(lines, "", "当前没有在途或排队中的飞书任务。")
			}
			_, _ = e.commandBot.SendText(ctx, first.ChatID, strings.Join(lines, "\n"))
		}
		return "", nil
	}

	// 1. Explicit targetRef (/steer tsk_xxxx ...)
	if targetRef != "" {
		target, ambiguous := e.findTaskByRef(targetRef)
		if target.TaskID == "" {
			if e.commandBot != nil {
				if len(ambiguous) > 1 {
					var ls []string
					ls = append(ls, fmt.Sprintf("前缀 `%s` 命中多个任务，请多输入几位避免误伤：", targetRef))
					for _, a := range ambiguous {
						ls = append(ls, fmt.Sprintf("- `%s` [%s] %s", a.TaskID, a.Status, clipTitle(a.Title)))
					}
					_, _ = e.commandBot.SendText(ctx, first.ChatID, strings.Join(ls, "\n"))
				} else {
					_, _ = e.commandBot.SendText(ctx, first.ChatID, fmt.Sprintf("未找到任务 `%s`，可发 `/progress` 或 `/history` 查看任务 ID。", targetRef))
				}
			}
			return "", nil
		}
		return e.steerSingleTask(ctx, target, instruction, rawInstruction, first, replyTargetMsgID, "定向 /steer 纠偏")
	}

	// 2. Replied inside an active task's thread with "/steer <instruction>"
	if hasExistingTask && (existingTask.Status == "running" || existingTask.Status == "waiting" || existingTask.Status == "queued") {
		return e.steerSingleTask(ctx, existingTask, instruction, rawInstruction, first, replyTargetMsgID, "线程 /steer 纠偏")
	}

	// 3. Multi-task natural language steer across all in-flight tasks & Persona active sessions
	active := e.listInFlightSteerableTasks()
	return e.launchMultiTaskSteerCoordinator(ctx, first, replyTargetMsgID, instruction, rawInstruction, active, true)
}

// steerSingleTask redirects one specific target task:
//   - queued  -> mutates prompt in-place & promotes to P0 (zero wasted tokens)
//   - running/waiting -> marks old task "steered", cancels local loop + InterruptSession,
//     and immediately launches a P0 fast-lane follow-up on the exact same Persona session/CWD
//   - done/stopped/error/steered -> starts a P0 follow-up reusing the same Persona session/CWD
func (e *Engine) steerSingleTask(
	ctx context.Context,
	target store.TaskRecord,
	instruction, rawInstruction string,
	first InboundMessage,
	replyTargetMsgID string,
	reasonLabel string,
) (string, error) {
	// Re-fetch latest state to minimize race windows.
	if latest, ok := e.store.GetTask(target.TaskID); ok {
		target = latest
	}

	// Case A: Still queued and hasn't started executing yet -> update in-place, zero wasted tokens!
	if target.Status == "queued" && !e.isTaskInFlight(target.TaskID) {
		target.Prompt = strings.TrimSpace(target.Prompt) + "\n\n[负责人开工前补充/纠偏要求]\n" + strings.TrimSpace(instruction)
		if !strings.HasPrefix(target.Title, "[已纠偏]") {
			target.Title = clipTitle("[已纠偏] " + target.Title)
		}
		target.Priority = "P0"
		target.CurrentStep = "开工前已收到中途纠偏，已更新要求并置顶 P0"
		target.UpdatedAt = e.now()
		_ = e.store.UpsertTask(target)
		_ = e.store.AddAudit("task_steer_queued", fmt.Sprintf("排队任务 %s 开工前原地纠偏并置顶 P0", target.TaskID))
		if e.commandBot != nil && replyTargetMsgID != "" {
			card := cards.ProgressCard(target.Title, "queued", target.CurrentStep,
				fmt.Sprintf("目标任务 `%s` 尚未开工，已原地合并最新要求并置顶 **P0**（零额外 token 消耗）。", target.TaskID), target.TaskID, 0)
			_, _ = e.commandBot.ReplyCard(ctx, replyTargetMsgID, card, true)
		}
		if !e.queuePaused.Load() && !e.draining.Load() {
			e.dispatchReadyTasks()
		}
		return target.TaskID, nil
	}

	newTaskID := "tsk_" + shortHex(6)
	wasActive := target.Status == "running" || target.Status == "waiting"
	if wasActive {
		e.interruptForSteer(ctx, target, newTaskID)
	}

	// Build concise redirected prompt preserving original context & worktree reuse directive.
	var pBuilder strings.Builder
	pBuilder.WriteString(prompts.SingleTaskSteerPrefix)
	pBuilder.WriteString("\n\n[原任务标题] ")
	pBuilder.WriteString(target.Title)
	pBuilder.WriteString("\n[最新纠偏要求]\n")
	pBuilder.WriteString(strings.TrimSpace(instruction))

	titleBase := cleanTaskTitle(rawInstruction)
	if titleBase == "" {
		titleBase = target.Title
	}
	title := clipTitle("[🎯 纠偏] " + titleBase)
	initStep := "快车道免排队 · 已打断旧回合，正在按新方向继续"
	if !wasActive {
		initStep = "原任务已结束，正在基于原会话按新方向续办"
	}

	rootID := target.RootMessageID
	if rootID == "" {
		rootID = first.MessageID
	}
	now := e.now()
	rec := store.TaskRecord{
		TaskID:           newTaskID,
		RootMessageID:    rootID,
		ChatID:           first.ChatID,
		Title:            title,
		Prompt:           pBuilder.String(),
		CWD:              target.CWD,
		Role:             target.Role,
		RoleHandle:       target.RoleHandle,
		ReadOnly:         target.ReadOnly,
		Priority:         "P0",
		Source:           "lark",
		SteerFastLane:    true,
		CurrentStep:      initStep,
		PersonaMachineID: target.PersonaMachineID,
		PersonaSessionID: target.PersonaSessionID,
		Status:           "queued",
		LastActivityAt:   now,
		CreatedAt:        now,
	}

	e.reserveSteerFastLane(rec.TaskID)
	_ = e.store.UpsertTask(rec)
	_ = e.store.AddAudit("task_steer_single", fmt.Sprintf("%s：旧任务 %s(%s) → 新纠偏任务 %s", reasonLabel, target.TaskID, target.Status, newTaskID))

	if e.commandBot != nil && replyTargetMsgID != "" {
		body := fmt.Sprintf("已立即中止旧任务 `%s` 的当前回合（复用原会话与 worktree），免排队按新方向继续。", target.TaskID)
		if !wasActive {
			body = fmt.Sprintf("原任务 `%s` 已处于 `%s` 状态，已自动基于原会话按新方向继续调整。", target.TaskID, target.Status)
		}
		card := cards.ProgressCard(title, "running", initStep, body, newTaskID, 0)
		if cardID, err := e.commandBot.ReplyCard(ctx, replyTargetMsgID, card, true); err == nil {
			rec.ProgressCardID = cardID
			_ = e.store.SetTaskCardIDs(rec.TaskID, cardID, "")
		}
	}

	e.launchReservedSteerTask(rec, nil)
	return newTaskID, nil
}

// interruptForSteer cleanly marks a running/waiting task as "steered" BEFORE cancelling its
// context so its goroutine exits silently without emitting a scary red error card, clears any
// pending interaction waiter, and calls Persona InterruptSession to stop burning tokens immediately.
func (e *Engine) interruptForSteer(ctx context.Context, prev store.TaskRecord, newTaskID string) {
	if latest, ok := e.store.GetTask(prev.TaskID); ok {
		prev = latest
	}
	prev.Status = "steered"
	prev.SteeredByTaskID = newTaskID
	prev.QueuePos = 0
	prev.CancelRequested = false
	prev.CurrentStep = "已收到中途纠偏，转入新方向"
	prev.LastSummary = fmt.Sprintf("已由负责人中途纠偏，立即止损并交接至任务 `%s` 继续执行。", newTaskID)
	prev.UpdatedAt = e.now()
	_ = e.store.UpsertTask(prev)

	// Unblock and invalidate any pending askOwner approval cards and mark in-memory steered flag BEFORE cancel()
	// to eliminate any TOCTOU window and ensure orphaned cards cannot later execute StartTaskPlan.
	e.invalidatePendingApprovalsForTask(ctx, prev.TaskID, fmt.Sprintf("所属任务已中途纠偏并交接至 %s，原确认卡片已失效", newTaskID))
	e.mu.Lock()
	e.steeredTasks[prev.TaskID] = true
	cancel := e.cancels[prev.TaskID]
	e.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	if e.persona != nil && prev.PersonaMachineID != "" && prev.PersonaSessionID != "" {
		if si, ok := e.persona.(SessionInterrupter); ok {
			ictx, icancel := context.WithTimeout(ctx, 5*time.Second)
			_ = si.InterruptSession(ictx, prev.PersonaMachineID, prev.PersonaSessionID)
			icancel()
		}
	}

	e.patchProgress(ctx, prev, prev.CurrentStep, prev.LastSummary)
}

// launchMultiTaskSteerCoordinator opens a bypass-queue, read-only SuperAgent coordinator turn
// carrying a live <in_flight_tasks> snapshot + MultiTaskSteerDirective so SuperAgent can
// attribute the user's change to the exact affected subset (e.g. B & C) and interrupt/redirect
// them immediately even when all regular concurrency slots are full.
func (e *Engine) launchMultiTaskSteerCoordinator(
	ctx context.Context,
	first InboundMessage,
	replyTargetMsgID string,
	instruction, rawInstruction string,
	active []store.TaskRecord,
	explicitCmd bool,
) (string, error) {
	snapshot, totalVisible := e.buildInFlightTasksSnapshot(ctx, active)
	if totalVisible == 0 {
		if explicitCmd && e.commandBot != nil {
			_, _ = e.commandBot.SendText(ctx, first.ChatID, "当前没有正在执行的在途任务或活跃会话，无需中途纠偏；请直接发送新任务或用 `/history` 查看历史任务。")
		}
		return "", nil
	}

	execCfg := e.cfg.EffectiveExecution()
	if e.persona == nil || execCfg.Mode == "standalone" {
		if len(active) == 1 {
			return e.steerSingleTask(ctx, active[0], instruction, rawInstruction, first, replyTargetMsgID, "单在途任务自动纠偏")
		}
		if e.commandBot != nil {
			var ls []string
			ls = append(ls, "当前为独立轻量引擎模式（未连接 Persona 主脑），无法跨会话自动调度多 WorkAgent。请指定任务 ID 定向纠偏：")
			for _, t := range active {
				ls = append(ls, fmt.Sprintf("- `/steer %s <新要求>` — [%s] %s", t.TaskID, t.Status, clipTitle(t.Title)))
			}
			_, _ = e.commandBot.SendText(ctx, first.ChatID, strings.Join(ls, "\n"))
		}
		return "", nil
	}

	// Guard against accidental steer-coordinator flood while keeping normal parallel steers instant.
	if cur := e.activeSteerCoordinators.Add(1); cur > maxConcurrentSteerCoordinators {
		e.activeSteerCoordinators.Add(-1)
		if e.commandBot != nil {
			_, _ = e.commandBot.SendText(ctx, first.ChatID, "已有中途纠偏调度正在执行，请稍候几秒再发，或使用 `/steer <任务ID> <新要求>` 直接定向纠偏。")
		}
		return "", nil
	}

	taskID := "tsk_" + shortHex(6)
	title := clipTitle("[🎯 多任务纠偏] " + cleanTaskTitle(rawInstruction))
	var fullPrompt strings.Builder
	fullPrompt.WriteString(prompts.MultiTaskSteerDirective)
	fullPrompt.WriteString("\n\n")
	fullPrompt.WriteString(snapshot)
	fullPrompt.WriteString("\n\n[负责人最新中途纠偏要求]\n")
	fullPrompt.WriteString(strings.TrimSpace(instruction))

	initStep := fmt.Sprintf("快车道免排队 · 正在归因 %d 个在途任务并立即通知受影响项掉头", totalVisible)
	now := e.now()
	cwd, _ := e.resolveWorkspace(first.ChatID, "")
	rec := store.TaskRecord{
		TaskID:        taskID,
		RootMessageID: first.MessageID,
		ChatID:        first.ChatID,
		Title:         title,
		Prompt:        fullPrompt.String(),
		CWD:           cwd,
		Role:          "steer",
		ReadOnly:      true,
		FreshSession:  true,
		Priority:      "P0",
		Source:        "lark",
		SteerFastLane: true,
		CurrentStep:   initStep,
		Status:        "queued",
		LastActivityAt: now,
		CreatedAt:     now,
	}

	e.reserveSteerFastLane(rec.TaskID)
	_ = e.store.UpsertTask(rec)
	_ = e.store.AddAudit("task_steer_multi", fmt.Sprintf("触发多任务快车道纠偏 %s（覆盖 %d 个在途项）", taskID, totalVisible))

	if e.commandBot != nil && replyTargetMsgID != "" {
		body := fmt.Sprintf("已绕过并发排队直接拉起 SuperAgent 归因调度（当前可见在途项 %d 个）：仅调整受影响任务，未受影响任务继续执行不受打扰。", totalVisible)
		card := cards.ProgressCard(title, "running", initStep, body, taskID, 0)
		if cardID, err := e.commandBot.ReplyCard(ctx, replyTargetMsgID, card, true); err == nil {
			rec.ProgressCardID = cardID
			_ = e.store.SetTaskCardIDs(rec.TaskID, cardID, "")
		}
	}

	e.launchReservedSteerTask(rec, func() { e.activeSteerCoordinators.Add(-1) })
	return taskID, nil
}

// buildInFlightTasksSnapshot renders a concise, sanitized snapshot of all active Bridge tasks
// plus any active Persona sessions not tracked in Bridge (e.g. started directly from Persona App).
func (e *Engine) buildInFlightTasksSnapshot(ctx context.Context, active []store.TaskRecord) (string, int) {
	var sb strings.Builder
	sb.WriteString("<in_flight_tasks>\n")
	trackedSessions := map[string]bool{}
	count := 0
	const maxBridgeSnapshot = 50
	const maxTotalSnapshot = 60
	omittedBridge := 0
	for _, t := range active {
		if count >= maxBridgeSnapshot {
			omittedBridge++
			continue
		}
		if t.PersonaSessionID != "" {
			trackedSessions[t.PersonaSessionID] = true
		}
		step := strings.TrimSpace(redact.Text(t.CurrentStep))
		if step == "" {
			step = "-"
		}
		fmt.Fprintf(&sb, "- task_id=%s | status=%s | title=%q | dir=%s | step=%q | persona_session=%s\n",
			t.TaskID, t.Status, clipTitle(redact.Text(t.Title)), cwdDisplayName(t.CWD), clipTitle(step), nonEmptyDash(t.PersonaSessionID))
		count++
	}
	if omittedBridge > 0 {
		fmt.Fprintf(&sb, "- (另有 %d 个在途/排队任务未展开，请结合 agents_list 查看全量)\n", omittedBridge)
	}

	// Best-effort read-only peek at live Persona Hub working sessions not originating from Lark.
	if e.persona != nil {
		lctx, lcancel := context.WithTimeout(ctx, 2*time.Second)
		sessions, err := e.persona.ListSessions(lctx, 60)
		lcancel()
		if err == nil {
			for _, s := range sessions {
				if count >= maxTotalSnapshot {
					break
				}
				sid := s.ResolvedID()
				if sid == "" || trackedSessions[sid] {
					continue
				}
				st := strings.ToLower(strings.TrimSpace(s.Status))
				if st != "working" && st != "running" {
					continue
				}
				fmt.Fprintf(&sb, "- source=persona_direct | status=%s | title=%q | activity=%q | persona_session=%s\n",
					st, clipTitle(redact.Text(s.Title)), clipTitle(redact.Text(s.ResolvedActivity())), sid)
				count++
			}
		}
	}
	sb.WriteString("</in_flight_tasks>")
	return sb.String(), count
}

func nonEmptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return strings.TrimSpace(s)
}

func (e *Engine) isTaskInFlight(taskID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.inFlight[taskID]
}

func (e *Engine) isTaskSteered(taskID string) bool {
	if taskID == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.steeredTasks[taskID]
}

// reserveSteerFastLane marks taskID inFlight before persisting to store so the background
// 1s StartQueueDispatcher cannot race and double-dispatch it.
func (e *Engine) reserveSteerFastLane(taskID string) {
	e.mu.Lock()
	e.inFlight[taskID] = true
	e.mu.Unlock()
}

// launchReservedSteerTask starts a P0 fast-lane steer goroutine immediately without waiting on
// regular slotPool concurrency slots, while still registering with e.wg for graceful --drain.
func (e *Engine) launchReservedSteerTask(rec store.TaskRecord, releaseCoordinator func()) {
	e.mu.Lock()
	if e.draining.Load() {
		delete(e.inFlight, rec.TaskID)
		e.mu.Unlock()
		if releaseCoordinator != nil {
			releaseCoordinator()
		}
		return
	}
	e.inFlight[rec.TaskID] = true
	e.taskHoldingSlot[rec.TaskID] = false
	if !rec.ReadOnly && rec.RootMessageID != "" {
		e.inFlightThread[rec.TaskID] = rec.RootMessageID
	}
	e.wg.Add(1)
	e.mu.Unlock()

	e.registerTaskMeta(rec)
	go e.runTrackedTask(rec, releaseCoordinator)
}

// waitSessionInterruptSettle briefly waits for Persona Hub to finish transitioning an
// interrupted session out of "working" before dispatching the redirected SendMessage.
func (e *Engine) waitSessionInterruptSettle(ctx context.Context, machineID, sessionID string) {
	if e.persona == nil || machineID == "" || sessionID == "" {
		return
	}
	maxWait := 1500 * time.Millisecond
	step := 150 * time.Millisecond
	if e.cfg != nil && e.cfg.PollIntervalS > 0 && time.Duration(e.cfg.PollIntervalS*float64(time.Second)) < 100*time.Millisecond {
		maxWait = 40 * time.Millisecond
		step = 10 * time.Millisecond
	}
	deadline := time.Now().Add(maxWait)
	for {
		sessions, err := e.persona.ListSessions(ctx, 100)
		if err != nil {
			return
		}
		stillWorking := false
		for _, s := range sessions {
			if s.ResolvedID() == sessionID {
				st := strings.ToLower(strings.TrimSpace(s.Status))
				if st == "working" || st == "running" {
					stillWorking = true
				}
				break
			}
		}
		if !stillWorking || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(step):
		}
	}
}
