// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"sort"
	"strings"
	"time"
)

func (e *Engine) retryExternalResolutionPatch(ctx context.Context, key string, rec globalApprovalRecord, now time.Time) {
	if rec.CardMsgID == "" {
		e.deleteTrackedApprovalRecord(key)
		return
	}
	if rec.Kind == "task_need" || rec.Kind == "interaction" {
		if _, busy := e.decisionPatches.LoadOrStore(rec.CardMsgID, true); busy {
			return
		}
		defer e.decisionPatches.Delete(rec.CardMsgID)
	}
	choice := "已在 Persona 客户端完成确认"
	if rec.Kind == "task_need" {
		choice = "本轮已采纳或任务已推进"
	}
	if rec.Void {
		choice = "原确认已失效或结果无法确认，请在客户端核实。"
	}
	err := e.commandBot.PatchCard(ctx, rec.CardMsgID, cards.AnsweredCardWithSpec(cards.AnsweredCardSpec{
		Title:         rec.Title,
		Choice:        choice,
		IsVoid:        rec.Void,
		ContextMeta:   rec.ContextMeta,
		PromptSummary: rec.PromptSummary,
		SourceLabel:   "Persona 客户端",
		RecordedAt:    now,
		IsExternal:    !rec.Void,
	}))
	if err == nil {
		e.deleteTrackedApprovalRecord(key)
		return
	}
	e.recordGlobalPollError("PatchCard(external)", err, now)
	if isPermanentLarkMessageGoneError(err) {
		e.deleteTrackedApprovalRecord(key)
		return
	}
	e.globalApprovalsMu.Lock()
	defer e.globalApprovalsMu.Unlock()
	st := e.loadGlobalApprovalsState()
	cur, ok := st.Items[key]
	if !ok || !cur.PendingExternalPatch {
		return
	}
	cur.ExternalPatchAttempts++
	if cur.ExternalPatchAttempts >= maxExternalPatchRetries {
		delete(st.Items, key)
	} else {
		st.Items[key] = cur
	}
	e.saveGlobalApprovalsState(st)
}

type planPollResult struct {
	plans            []persona.TaskPlan
	globalOK         bool
	globalMultiConv  bool
	fallbackRan      bool
	fallbackComplete bool
	queriedConvOK    map[string]bool
	queriedConvErr   map[string]bool
}

func canClearTrackedPlan(rec globalApprovalRecord, res planPollResult) bool {
	convID := strings.TrimSpace(rec.ConversationID)
	if convID != "" {
		if res.queriedConvErr[convID] {
			return false
		}
		if res.queriedConvOK[convID] {
			return true
		}
		if res.globalOK && res.globalMultiConv {
			return true
		}
		return false
	}
	// Legacy/unowned tracked plan without ConversationID:
	// Never clear when global query failed, or when fallback queried 0 background conversations / skipped active sessions.
	if !res.globalOK {
		return false
	}
	if res.globalMultiConv {
		return true
	}
	return res.fallbackRan && res.fallbackComplete
}

func planLifecycleRank(p persona.TaskPlan) int {
	switch {
	case p.IsClosed():
		return 5
	case p.IsCompleted():
		return 4
	case p.HasStartedOrTerminalEvidence():
		return 3
	case p.HasExplicitNoStart():
		return 2
	case p.NeedsStartApproval():
		return 1
	default:
		return 0
	}
}

func comparePlanTimestamp(a, b string) int {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return 0
	}
	parse := func(s string) (time.Time, bool) {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t, true
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t, true
		}
		return time.Time{}, false
	}
	ta, oka := parse(a)
	tb, okb := parse(b)
	if oka && okb {
		if ta.After(tb) {
			return 1
		}
		if ta.Before(tb) {
			return -1
		}
		return 0
	}
	if a > b {
		return 1
	}
	if a < b {
		return -1
	}
	return 0
}

// mergeTaskPlan merges two snapshots of the same plan.ID (e.g., global list vs fresher scoped conversation query),
// prioritizing terminal/started lifecycle state, explicit needs_start=false over stale pending, newer timestamps,
// and scoped freshness while backfilling missing metadata.
func mergeTaskPlan(prev, next persona.TaskPlan, nextIsScoped bool) persona.TaskPlan {
	prevRank := planLifecycleRank(prev)
	nextRank := planLifecycleRank(next)

	chooseNext := false
	switch {
	case prevRank >= 3 || nextRank >= 3:
		// Monotonic terminal/started states always beat non-terminal states regardless of timestamp.
		if nextRank > prevRank {
			chooseNext = true
		} else if prevRank > nextRank {
			chooseNext = false
		} else if cmp := comparePlanTimestamp(next.UpdatedAt, prev.UpdatedAt); cmp != 0 {
			chooseNext = cmp > 0
		} else {
			chooseNext = nextIsScoped || len(next.Tasks) > len(prev.Tasks)
		}
	case prevRank != nextRank:
		// Between explicit no-start (2), pending (1), and unknown (0): honor strictly newer timestamp if both present,
		// otherwise prefer the higher rank (e.g., explicit needs_start=false beats stale pending).
		if cmp := comparePlanTimestamp(next.UpdatedAt, prev.UpdatedAt); cmp != 0 && prevRank > 0 && nextRank > 0 {
			chooseNext = cmp > 0
		} else {
			chooseNext = nextRank > prevRank
		}
	default:
		if cmp := comparePlanTimestamp(next.UpdatedAt, prev.UpdatedAt); cmp > 0 {
			chooseNext = true
		} else if cmp < 0 {
			chooseNext = false
		} else if nextIsScoped {
			chooseNext = true
		} else if len(next.Tasks) > len(prev.Tasks) {
			chooseNext = true
		}
	}

	winner, fallback := prev, next
	if chooseNext {
		winner, fallback = next, prev
	}

	if strings.TrimSpace(winner.ID) == "" {
		winner.ID = fallback.ResolvedID()
	}
	if strings.TrimSpace(winner.PlanID) == "" {
		winner.PlanID = fallback.PlanID
	}
	if strings.TrimSpace(winner.Title) == "" {
		winner.Title = fallback.Title
	}
	if winner.ResolvedConversationID() == "" {
		winner.ConversationID = fallback.ResolvedConversationID()
	}
	if strings.TrimSpace(winner.UpdatedAt) == "" {
		winner.UpdatedAt = fallback.UpdatedAt
	}
	if len(winner.Tasks) == 0 && len(fallback.Tasks) > 0 {
		winner.Tasks = fallback.Tasks
	}
	// Monotonically preserve closed/completed/started timestamps and nested evidence if present on fallback.
	if strings.TrimSpace(winner.DismissedAt) == "" {
		winner.DismissedAt = fallback.DismissedAt
	}
	if strings.TrimSpace(winner.WithdrawnAt) == "" {
		winner.WithdrawnAt = fallback.WithdrawnAt
	}
	if strings.TrimSpace(winner.CancelledAt) == "" {
		winner.CancelledAt = fallback.CancelledAt
	}
	if strings.TrimSpace(winner.RejectedAt) == "" {
		winner.RejectedAt = fallback.RejectedAt
	}
	if strings.TrimSpace(winner.ExpiredAt) == "" {
		winner.ExpiredAt = fallback.ExpiredAt
	}
	if strings.TrimSpace(winner.CompletedAt) == "" {
		winner.CompletedAt = fallback.CompletedAt
	}
	if strings.TrimSpace(winner.StartedAt) == "" {
		winner.StartedAt = fallback.StartedAt
	}
	if fallback.NestedHasStarted {
		winner.NestedHasStarted = true
	}
	if fallback.HasStartedOrTerminalEvidence() {
		winner.ExtraStates = append(append([]string(nil), winner.ExtraStates...), fallback.ExtraStates...)
		for _, st := range []string{fallback.State, fallback.Status, fallback.Phase} {
			if s := strings.TrimSpace(st); s != "" {
				winner.ExtraStates = append(winner.ExtraStates, s)
			}
		}
	}
	winner.KnownKeys = persona.FilterKnownTaskPlanKeys(append(winner.KnownKeys, fallback.KnownKeys...))
	if fallback.UnknownKeyCount > winner.UnknownKeyCount {
		winner.UnknownKeyCount = fallback.UnknownKeyCount
	}
	return winner
}

// dedupeAndMergePlans merges duplicate plan IDs inside a single ListTaskPlans slice before processing or counting.
func dedupeAndMergePlans(plans []persona.TaskPlan) []persona.TaskPlan {
	if len(plans) <= 1 {
		return plans
	}
	out := make([]persona.TaskPlan, 0, len(plans))
	indexByID := make(map[string]int, len(plans))
	for _, pl := range plans {
		pid := pl.ResolvedID()
		if pid == "" {
			out = append(out, pl)
			continue
		}
		if idx, exists := indexByID[pid]; exists {
			out[idx] = mergeTaskPlan(out[idx], pl, true)
			continue
		}
		indexByID[pid] = len(out)
		out = append(out, pl)
	}
	return out
}

// collectGlobalTaskPlans polls Persona task plans globally and falls back to bounded per-conversation
// polling (tracked plans, open-task discovery candidates, recent assistant sessions, recent Lark sessions)
// when the bare /api/v1/task-plans endpoint errors, returns empty, or only covers one conversation.
func (e *Engine) collectGlobalTaskPlans(
	ctx context.Context,
	now time.Time,
	state globalApprovalsState,
	activeSessions map[string]bool,
	allTasks []persona.TaskSummary,
	taskOK bool,
	inspector GlobalTaskInspector,
	hasInspector bool,
	fetchedTaskDetails map[string]roundTaskDetailFetch,
) planPollResult {
	res := planPollResult{
		queriedConvOK:  map[string]bool{},
		queriedConvErr: map[string]bool{},
	}
	planIndexByID := map[string]int{}
	seenGlobalConvs := map[string]bool{}

	upsertPlan := func(pl persona.TaskPlan, fromConv bool) {
		pid := pl.ResolvedID()
		if pid == "" {
			res.plans = append(res.plans, pl)
			return
		}
		if idx, exists := planIndexByID[pid]; exists {
			res.plans[idx] = mergeTaskPlan(res.plans[idx], pl, fromConv)
			return
		}
		planIndexByID[pid] = len(res.plans)
		res.plans = append(res.plans, pl)
	}

	globalHasMalformed := false
	globalPlans, globalErr := e.persona.ListTaskPlans(ctx, "")
	if globalErr != nil {
		e.recordGlobalPollError("ListTaskPlans(global)", globalErr, now)
	} else {
		res.globalOK = true
		if skipped := maxSkippedMalformedInBatch(globalPlans); skipped > 0 {
			globalHasMalformed = true
			e.recordMalformedPlanSkippedDiagnostic("ListTaskPlans(global)", skipped, len(globalPlans), now)
		}
		for _, pl := range globalPlans {
			if cid := pl.ResolvedConversationID(); cid != "" {
				seenGlobalConvs[cid] = true
			}
			upsertPlan(pl, false)
		}
		if len(seenGlobalConvs) >= 2 && !globalHasMalformed {
			res.globalMultiConv = true
		}
	}

	if res.globalOK && res.globalMultiConv {
		return res
	}

	// Build Priority 1 (active tracked plan conversations, excluding already-resolved pending-patch rows)
	// and deduplicated rotation pool for remaining candidates.
	var trackedConvs []string
	trackedSet := map[string]bool{}
	var trackedKeys []string
	for k, rec := range state.Items {
		if rec.Kind == "plan" && !rec.PendingExternalPatch && strings.TrimSpace(rec.ConversationID) != "" {
			trackedKeys = append(trackedKeys, k)
		}
	}
	sort.Strings(trackedKeys)
	for _, k := range trackedKeys {
		cid := strings.TrimSpace(state.Items[k].ConversationID)
		if cid != "" && !trackedSet[cid] {
			trackedSet[cid] = true
			trackedConvs = append(trackedConvs, cid)
		}
	}

	var pool []string
	poolSet := map[string]bool{}
	skippedActive := false
	addPool := func(cid string) {
		cid = strings.TrimSpace(cid)
		if cid == "" || trackedSet[cid] || poolSet[cid] {
			return
		}
		if activeSessions[cid] {
			skippedActive = true
			return
		}
		poolSet[cid] = true
		pool = append(pool, cid)
	}

	discoveryOK := true
	truncated := false

	// Priority 2: open Persona tasks split into:
	//   Pass 2A: zero-cost inline/cached discovery conversations across ALL open tasks (deduplicated).
	//            Tasks that only carry origin Conversation (no ExplicitSupervisor) STILL enter Pass 2B so their
	//            real supervision.supervisor is not missed!
	//   Pass 2B: separate GetTask detail budget (maxTaskSupervisorInspect) with rotation.
	if hasInspector {
		if !taskOK {
			discoveryOK = false
		}
		if len(allTasks) > 0 {
			openTasks := make([]persona.TaskSummary, 0, len(allTasks))
			for _, t := range allTasks {
				if strings.TrimSpace(t.ID) == "" || t.IsTerminal() {
					continue
				}
				openTasks = append(openTasks, t)
			}
			sort.Slice(openTasks, func(i, j int) bool {
				if openTasks[i].UpdatedAt != openTasks[j].UpdatedAt {
					return openTasks[i].UpdatedAt > openTasks[j].UpdatedAt
				}
				return openTasks[i].ID < openTasks[j].ID
			})

			e.globalApprovalsMu.Lock()
			if e.taskSupervisorCache == nil {
				e.taskSupervisorCache = map[string]cachedTaskSupervisor{}
			}
			cacheSnap := make(map[string]cachedTaskSupervisor, len(e.taskSupervisorCache))
			for tid, c := range e.taskSupervisorCache {
				cacheSnap[tid] = c
			}
			e.globalApprovalsMu.Unlock()

			var needDetailTasks []persona.TaskSummary
			for _, t := range openTasks {
				// Always harvest any inline discovery conversations (supervisor + origin) first.
				for _, cid := range t.PlanDiscoveryConversations() {
					addPool(cid)
				}
				// If summary already carries an explicit supervisor, no GetTask needed for discovery.
				if t.ExplicitSupervisor() != "" {
					continue
				}
				if cached, ok := cacheSnap[t.ID]; ok &&
					cached.updatedAt == t.UpdatedAt &&
					now.Sub(cached.cachedAt) < taskSupervisorCacheTTL {
					for _, cid := range cached.discoveryConvs {
						addPool(cid)
					}
					continue
				}
				needDetailTasks = append(needDetailTasks, t)
			}

			// Pass 2B: apply GetTask detail budget strictly to tasks lacking an explicit inline/cached supervisor.
			selectedDetailTasks := needDetailTasks
			if len(needDetailTasks) > maxTaskSupervisorInspect {
				truncated = true
				e.globalApprovalsMu.Lock()
				offset := e.taskDetailCursor % len(needDetailTasks)
				e.taskDetailCursor = (offset + maxTaskSupervisorInspect) % len(needDetailTasks)
				e.globalApprovalsMu.Unlock()
				selectedDetailTasks = make([]persona.TaskSummary, 0, maxTaskSupervisorInspect)
				for i := 0; i < maxTaskSupervisorInspect; i++ {
					selectedDetailTasks = append(selectedDetailTasks, needDetailTasks[(offset+i)%len(needDetailTasks)])
				}
			}

			newCacheEntries := map[string]cachedTaskSupervisor{}
			for _, t := range selectedDetailTasks {
				detail, err := inspector.GetTask(ctx, t.ID)
				if fetchedTaskDetails != nil && (err == nil || !isTransientGetTaskError(err)) {
					fetchedTaskDetails[t.ID] = roundTaskDetailFetch{detail: detail, err: err}
				}
				if err != nil {
					discoveryOK = false
					e.recordGlobalPollError("GetTask", err, now)
					continue
				}
				convs := detail.PlanDiscoveryConversations()
				newCacheEntries[t.ID] = cachedTaskSupervisor{
					updatedAt:      t.UpdatedAt,
					discoveryConvs: convs,
					cachedAt:       now,
				}
				for _, cid := range convs {
					addPool(cid)
				}
			}

			if len(newCacheEntries) > 0 {
				e.globalApprovalsMu.Lock()
				if e.taskSupervisorCache == nil {
					e.taskSupervisorCache = map[string]cachedTaskSupervisor{}
				}
				for tid, entry := range newCacheEntries {
					e.taskSupervisorCache[tid] = entry
				}
				if len(e.taskSupervisorCache) > 200 {
					for tid, c := range e.taskSupervisorCache {
						if now.Sub(c.cachedAt) >= taskSupervisorCacheTTL {
							delete(e.taskSupervisorCache, tid)
						}
					}
				}
				e.globalApprovalsMu.Unlock()
			}
		}
	}

	// Priority 3: recent assistant sessions from ListSessions.
	if sessions, err := e.persona.ListSessions(ctx, 50); err == nil {
		var assistantSessions []persona.SessionSummary
		for _, s := range sessions {
			if s.Assistant && strings.TrimSpace(s.ResolvedID()) != "" {
				assistantSessions = append(assistantSessions, s)
			}
		}
		sort.Slice(assistantSessions, func(i, j int) bool {
			if assistantSessions[i].UpdatedAt != assistantSessions[j].UpdatedAt {
				return assistantSessions[i].UpdatedAt > assistantSessions[j].UpdatedAt
			}
			return assistantSessions[i].ResolvedID() < assistantSessions[j].ResolvedID()
		})
		for _, s := range assistantSessions {
			addPool(s.ResolvedID())
		}
	} else {
		discoveryOK = false
		e.recordGlobalPollError("ListSessions", err, now)
	}

	// Priority 4: recent Lark-bound Persona sessions from local store.
	if e.store != nil {
		for _, rec := range e.store.ListTasks(40) {
			sid := strings.TrimSpace(rec.PersonaSessionID)
			if sid == "" {
				continue
			}
			ts := rec.UpdatedAt
			if ts.IsZero() {
				ts = rec.CreatedAt
			}
			if !ts.IsZero() && now.Sub(ts) > recentStoreSessionWindow {
				continue
			}
			addPool(sid)
		}
	}

	// Select up to maxPlanFallbackSessions (12) candidates while reserving at least 1-2 rotation slots
	// for new pool candidates even when trackedConvs >= 12 (prevents permanent 13th-session starvation).
	candidates := make([]string, 0, maxPlanFallbackSessions)
	poolReserve := 0
	if len(pool) > 0 {
		poolReserve = minNewCandidateRotationSlots
		if len(pool) < poolReserve {
			poolReserve = len(pool)
		}
	}
	trackedLimit := maxPlanFallbackSessions - poolReserve
	if len(trackedConvs) <= trackedLimit {
		candidates = append(candidates, trackedConvs...)
	} else {
		truncated = true
		e.globalApprovalsMu.Lock()
		offset := e.trackedFallbackCursor % len(trackedConvs)
		e.trackedFallbackCursor = (offset + trackedLimit) % len(trackedConvs)
		e.globalApprovalsMu.Unlock()
		for i := 0; i < trackedLimit; i++ {
			candidates = append(candidates, trackedConvs[(offset+i)%len(trackedConvs)])
		}
	}

	rem := maxPlanFallbackSessions - len(candidates)
	if rem > 0 && len(pool) > 0 {
		if len(pool) <= rem {
			candidates = append(candidates, pool...)
		} else {
			truncated = true
			e.globalApprovalsMu.Lock()
			offset := e.planFallbackCursor % len(pool)
			e.planFallbackCursor = (offset + rem) % len(pool)
			e.globalApprovalsMu.Unlock()
			for i := 0; i < rem; i++ {
				candidates = append(candidates, pool[(offset+i)%len(pool)])
			}
		}
	} else if len(pool) > 0 {
		truncated = true
	}

	anyFallbackErr := globalHasMalformed
	for _, convID := range candidates {
		cPlans, cErr := e.persona.ListTaskPlans(ctx, convID)
		if cErr != nil {
			anyFallbackErr = true
			res.queriedConvErr[convID] = true
			e.recordGlobalPollError("ListTaskPlans(conversation)", cErr, now)
			continue
		}
		if skipped := maxSkippedMalformedInBatch(cPlans); skipped > 0 {
			anyFallbackErr = true
			res.queriedConvErr[convID] = true
			e.recordMalformedPlanSkippedDiagnostic("ListTaskPlans(conversation)", skipped, len(cPlans), now)
		} else {
			res.queriedConvOK[convID] = true
		}
		for _, pl := range cPlans {
			if pl.ResolvedConversationID() == "" {
				pl.ConversationID = convID
			}
			upsertPlan(pl, true)
		}
	}

	res.fallbackRan = true
	// Require actual coverage of >=1 background conversation with zero active-session skips and zero truncation.
	res.fallbackComplete = res.globalOK && discoveryOK && !anyFallbackErr && !truncated && !skippedActive && len(res.queriedConvOK) > 0
	return res
}

// resolveGlobalOrDetachedAnswer handles Lark Card 2.0 button callbacks that are not bound to an active
// in-memory askOwner waiter (e.g. globally forwarded background approvals or post-restart callbacks).
func (e *Engine) resolveGlobalOrDetachedAnswer(ctx context.Context, qid, ans string) (baseTitle, patchMsgID string, retryOpts []string, pctx approvalPatchContext, handledExternally bool, err error) {
	pctx.sourceLabel = "Lark 卡片"
	pctx.recordedAt = e.now()
	if reason, cancelled := e.isApprovalCancelled(qid); cancelled {
		_ = e.store.AddAudit("approval_cancelled_blocked", fmt.Sprintf("拦截已取消任务的孤儿审批卡点击（ref=%s）", safeAuditRef(qid)))
		return "审批确认", "", nil, pctx, true, errors.New(reason)
	}
	if strings.HasPrefix(qid, "taskask:") && e.persona == nil {
		return "", "", nil, pctx, true, errSupervisorUnavailable
	}
	if e.persona == nil || strings.HasPrefix(qid, "sa-") {
		return "", "", nil, pctx, false, nil
	}

	// Acquire resolvingQIDs defensively if caller invoked resolveGlobalOrDetachedAnswer directly.
	e.mu.Lock()
	if e.resolvingQIDs == nil {
		e.resolvingQIDs = map[string]bool{}
	}
	ownedHere := false
	if !e.resolvingQIDs[qid] {
		e.resolvingQIDs[qid] = true
		ownedHere = true
	}
	e.mu.Unlock()
	if ownedHere {
		defer e.clearResolvingQID(qid)
	}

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
		baseTitle = matched.Title
		patchMsgID = matched.CardMsgID
		retryOpts = append([]string(nil), matched.Options...)
		pctx.contextMeta = matched.ContextMeta
		pctx.promptSummary = matched.PromptSummary
		pctx.deadline = matched.Deadline
		pctx.options = resolveStructuredOptions(matched.OptionDetails, matched.Options)
		pctx.questions = cloneApprovalQuestions(matched.Questions)
		pctx.isForm = matched.IsForm
		pctx.clientTarget = matched.ClientTarget
		pctx.sessionURL = matched.SessionURL

		// If Persona already resolved this card externally and only PatchCard retry is pending,
		// forbid re-executing any Persona writeback and complete the external-resolved card patch instead.
		if matched.AlreadySubmitted && !matched.PendingExternalPatch {
			if matched.Kind == "task_need" {
				return baseTitle, patchMsgID, nil, pctx, true, errors.New("已提交，请勿重复拍板")
			}
			return baseTitle, patchMsgID, nil, pctx, true, persona.ErrInteractionQueued
		}
		if matched.PendingExternalPatch {
			e.retryExternalResolutionPatch(ctx, matchedKey, *matched, e.now())
			return baseTitle, patchMsgID, nil, pctx, true, nil
		}
	}

	var writeErr error
	if strings.HasPrefix(qid, "taskask:") {
		if matched == nil || matched.QuestionID != qid {
			return baseTitle, patchMsgID, nil, pctx, true, errSupervisorUnavailable
		}
		if matched.RequiresClientClick && matched.DegradeReason != "" {
			return baseTitle, patchMsgID, nil, pctx, true, errSupervisorUnavailable
		}
		if !matched.SupervisorTargetVerified || matched.RequiresClientClick {
			return baseTitle, patchMsgID, nil, pctx, false, errLegacyTaskNeedClientClick
		}
		pctx.decision = matched
		writeErr = e.submitDecision(ctx, *matched, ans)
		return baseTitle, patchMsgID, retryOpts, pctx, false, writeErr
	} else {
		writeErr = e.resolveDetachedAnswer(ctx, qid, ans)
		if strings.HasPrefix(qid, "plan:") {
			planID := strings.TrimPrefix(qid, "plan:")
			wantStart := strings.HasPrefix(ans, "确认启动")
			convID := ""
			if matched != nil {
				convID = matched.ConversationID
			}
			writeErr = e.refinePlanConflictError(ctx, convID, planID, wantStart, writeErr)
		}
	}

	if errors.Is(writeErr, persona.ErrInteractionQueued) {
		return baseTitle, patchMsgID, nil, pctx, false, writeErr
	}
	if errors.Is(writeErr, errDesktopClientClickRequired) {
		if matchedKey != "" {
			if err = e.degradeTrackedApprovalToClientOnly(matchedKey, reasonNotice("desktop_native")); err != nil {
				return baseTitle, patchMsgID, nil, pctx, true, err
			}
		}
		return baseTitle, patchMsgID, nil, pctx, false, writeErr
	}

	terminalOutcome := writeErr == nil ||
		errors.Is(writeErr, persona.ErrPlanAlreadyHandled) ||
		errors.Is(writeErr, persona.ErrPlanStateConflict) ||
		errors.Is(writeErr, persona.ErrInteractionAlreadyHandled)
	if !terminalOutcome {
		return baseTitle, patchMsgID, retryOpts, pctx, false, writeErr
	}

	// Mark resolved BEFORE deleting from persisted state so slow background snapshots cannot resurrect the card.
	now := e.now()
	var resolvedKeys []string
	if matchedKey != "" {
		resolvedKeys = append(resolvedKeys, matchedKey)
	}
	if matched != nil && matched.QuestionID != "" {
		resolvedKeys = append(resolvedKeys, matched.QuestionID)
	}
	resolvedKeys = append(resolvedKeys, qid)
	e.markRecentlyResolved(now, resolvedKeys...)

	if writeErr == nil && matched != nil && matched.Kind == "interaction" && matched.LoopBreakEligible && strings.TrimSpace(matched.Fingerprint) != "" {
		e.markRecentlyResolvedFP(now, matched.Fingerprint, qid, patchMsgID, baseTitle)
	}

	if matchedKey != "" {
		if err = e.deleteTrackedApprovalRecord(matchedKey); err != nil {
			return baseTitle, patchMsgID, nil, pctx, true, err
		}
	}
	if writeErr == nil {
		_ = e.store.AddAudit("global_approval_resolved", fmt.Sprintf("飞书按钮已回写 Persona 确认项（type=%s ref=%s）", approvalRefKind(qid), safeAuditRef(qid)))
	}
	pctx.recordedAt = now
	return baseTitle, patchMsgID, retryOpts, pctx, false, writeErr
}

// resolveGlobalOrDetachedFormAnswer handles Card 2.0 multi-question / multi-select form submissions
// for globally tracked or post-restart Persona interactions.
func (e *Engine) resolveGlobalOrDetachedFormAnswer(ctx context.Context, qid string, formValues map[string]any) (baseTitle, patchMsgID string, pctx approvalPatchContext, handledExternally bool, err error) {
	pctx.sourceLabel = "Lark 表单"
	pctx.recordedAt = e.now()
	pctx.isForm = true
	if strings.HasPrefix(qid, "taskask:") || strings.HasPrefix(qid, "taskneed:") {
		return "", "", pctx, true, errSupervisorUnavailable
	}

	if reason, cancelled := e.isApprovalCancelled(qid); cancelled {
		_ = e.store.AddAudit("approval_cancelled_blocked", fmt.Sprintf("拦截已取消任务的孤儿表单提交（ref=%s）", safeAuditRef(qid)))
		return "审批确认", "", pctx, true, errors.New(reason)
	}
	if e.persona == nil || strings.HasPrefix(qid, "sa-") {
		return "", "", pctx, false, nil
	}

	e.mu.Lock()
	if e.resolvingQIDs == nil {
		e.resolvingQIDs = map[string]bool{}
	}
	ownedHere := false
	if !e.resolvingQIDs[qid] {
		e.resolvingQIDs[qid] = true
		ownedHere = true
	}
	e.mu.Unlock()
	if ownedHere {
		defer e.clearResolvingQID(qid)
	}

	var matched *globalApprovalRecord
	var matchedKey string
	e.globalApprovalsMu.Lock()
	st := e.loadGlobalApprovalsState()
	for k, rec := range st.Items {
		if rec.QuestionID == qid || k == qid || k == "ix:"+qid {
			cp := rec
			cp.Questions = cloneApprovalQuestions(rec.Questions)
			matched = &cp
			matchedKey = k
			break
		}
	}
	e.globalApprovalsMu.Unlock()

	if matched != nil {
		baseTitle = matched.Title
		patchMsgID = matched.CardMsgID
		pctx.contextMeta = matched.ContextMeta
		pctx.promptSummary = matched.PromptSummary
		pctx.deadline = matched.Deadline
		pctx.questions = cloneApprovalQuestions(matched.Questions)
		pctx.clientTarget = matched.ClientTarget
		pctx.sessionURL = matched.SessionURL
		if matched.AlreadySubmitted && !matched.PendingExternalPatch {
			return baseTitle, patchMsgID, pctx, true, persona.ErrInteractionQueued
		}
		if matched.PendingExternalPatch {
			e.retryExternalResolutionPatch(ctx, matchedKey, *matched, e.now())
			return baseTitle, patchMsgID, pctx, true, nil
		}
	}

	// If tracked state lacked structured questions (e.g. cold restart after a transient card retry),
	// recover them directly from Persona's live interactions list.
	if len(pctx.questions) == 0 {
		ixList, lErr := e.persona.ListInteractions(ctx)
		if lErr != nil {
			return baseTitle, patchMsgID, pctx, false, lErr
		}
		foundLive := false
		for _, ix := range ixList {
			if ix.ID != qid {
				continue
			}
			foundLive = true
			if isQueued(ix) {
				return baseTitle, patchMsgID, pctx, false, persona.ErrInteractionQueued
			}
			if clientOnly, _ := interactionClientOnlyGuidance(ix); clientOnly {
				pctx.clientTarget = interactionClientTarget(ix)
				pctx.sessionURL = interactionSessionURL(e.cfg.PersonaURL, ix)
				if matchedKey != "" {
					if err = e.degradeTrackedApprovalToClientOnly(matchedKey, reasonNotice("desktop_native")); err != nil {
						return baseTitle, patchMsgID, pctx, true, err
					}
				}
				return baseTitle, patchMsgID, pctx, false, errDesktopClientClickRequired
			}
			fa := formatInteractionCardSpec(ix, false)
			if baseTitle == "" {
				baseTitle = fa.title
			}
			if pctx.contextMeta == "" {
				pctx.contextMeta = fa.contextMeta
			}
			if pctx.promptSummary == "" {
				pctx.promptSummary = persistPromptSummary(fa.body)
			}
			pctx.deadline = fa.deadline
			pctx.questions = cloneApprovalQuestions(fa.questions)
			pctx.clientTarget = interactionClientTarget(ix)
			pctx.sessionURL = interactionSessionURL(e.cfg.PersonaURL, ix)
			break
		}
		if !foundLive {
			if matchedKey != "" {
				if err = e.deleteTrackedApprovalRecord(matchedKey); err != nil {
					return baseTitle, patchMsgID, pctx, true, err
				}
			}
			return baseTitle, patchMsgID, pctx, false, persona.ErrInteractionAlreadyHandled
		}
	}

	answers, customNote, choices, valErr := extractFormSubmissionAnswers(pctx.questions, formValues)
	if valErr != nil {
		return baseTitle, patchMsgID, pctx, false, valErr
	}

	writeErr := e.resolveDetachedFormAnswer(ctx, qid, answers, customNote)
	if errors.Is(writeErr, persona.ErrInteractionQueued) {
		return baseTitle, patchMsgID, pctx, false, writeErr
	}
	if errors.Is(writeErr, errDesktopClientClickRequired) {
		if matchedKey != "" {
			if err = e.degradeTrackedApprovalToClientOnly(matchedKey, reasonNotice("desktop_native")); err != nil {
				return baseTitle, patchMsgID, pctx, true, err
			}
		}
		return baseTitle, patchMsgID, pctx, false, writeErr
	}

	terminalOutcome := writeErr == nil || errors.Is(writeErr, persona.ErrInteractionAlreadyHandled)
	if !terminalOutcome {
		return baseTitle, patchMsgID, pctx, false, writeErr
	}

	now := e.now()
	var resolvedKeys []string
	if matchedKey != "" {
		resolvedKeys = append(resolvedKeys, matchedKey)
	}
	if matched != nil && matched.QuestionID != "" {
		resolvedKeys = append(resolvedKeys, matched.QuestionID)
	}
	resolvedKeys = append(resolvedKeys, qid)
	e.markRecentlyResolved(now, resolvedKeys...)

	if writeErr == nil && matched != nil && matched.Kind == "interaction" && matched.LoopBreakEligible && strings.TrimSpace(matched.Fingerprint) != "" {
		e.markRecentlyResolvedFP(now, matched.Fingerprint, qid, patchMsgID, baseTitle)
	}
	if matchedKey != "" {
		if err = e.deleteTrackedApprovalRecord(matchedKey); err != nil {
			return baseTitle, patchMsgID, pctx, true, err
		}
	}
	if writeErr == nil {
		_ = e.store.AddAudit("global_approval_resolved", fmt.Sprintf("飞书表单已回写 Persona 多题确认项（type=%s ref=%s questions=%d）", approvalRefKind(qid), safeAuditRef(qid), len(answers)))
	}
	pctx.multiChoices = choices
	pctx.customNote = customNote
	pctx.recordedAt = now
	return baseTitle, patchMsgID, pctx, false, writeErr
}
