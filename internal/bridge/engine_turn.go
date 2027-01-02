// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
	"strings"
	"time"
)

func (e *Engine) runDispatchedTask(rec store.TaskRecord) {
	e.runTrackedTask(rec, nil)
}

// Only the invocation that reserved a coordinator can release it. A queued
// retry or a targeted follow-up can inherit the same role and fast-lane flag.
func (e *Engine) runTrackedTask(rec store.TaskRecord, releaseCoordinator func()) {
	// Strict LIFO defer order:
	//   1. sessionLock.Unlock()
	//   2. releaseCWD()
	//   3. finishTaskTracking() (releases slot, clears inFlight/cancels/taskMeta)
	//   4. releaseCoordinator() when reserved
	//   5. dispatchReadyTasks() (immediately promotes next queued task before wg hits 0)
	//   6. wg.Done()
	defer e.wg.Done()
	defer func() {
		if !e.draining.Load() {
			e.dispatchReadyTasks()
		}
	}()
	if releaseCoordinator != nil {
		defer releaseCoordinator()
	}
	defer e.finishTaskTracking(rec.TaskID)

	// Re-fetch latest persisted state in case task was edited, deferred, or cancelled right before goroutine start.
	if latest, ok := e.store.GetTask(rec.TaskID); ok {
		if latest.Status != "queued" || latest.CancelRequested {
			return
		}
		rec = latest
	}
	prompt := rec.Prompt
	roleHandle := rec.RoleHandle

	waitCtx, waitCancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.cancels[rec.TaskID] = waitCancel
	e.mu.Unlock()
	defer waitCancel()

	// Defense-in-depth CWD write lock (dispatcher already skips busy CWDs to avoid head-of-line blocking).
	releaseCWD, okCWD := e.acquireCWDLock(waitCtx, &rec)
	if !okCWD {
		return
	}
	defer releaseCWD()

	// Per-thread/session serial lock so follow-ups never race the same Persona session.
	lockKey := rec.RootMessageID
	if lockKey == "" {
		lockKey = rec.TaskID
	}
	sl := e.sessionLock(lockKey)
	sl.Lock()
	defer sl.Unlock()

	if latest, ok := e.store.GetTask(rec.TaskID); ok {
		if latest.Status == "stopped" || latest.Status == "backlog" || latest.CancelRequested {
			return
		}
		if latest.ProgressCardID != "" && rec.ProgressCardID == "" {
			rec.ProgressCardID = latest.ProgressCardID
		}
		if latest.FinalCardID != "" && rec.FinalCardID == "" {
			rec.FinalCardID = latest.FinalCardID
		}
	}
	// Re-lookup the thread's bound Persona session AFTER acquiring sessionLock so follow-ups
	// enqueued while the first turn was still initializing Persona always continue the same session.
	var prevThreadTask store.TaskRecord
	var hasPrevThreadTask bool
	if !rec.FreshSession && rec.RootMessageID != "" {
		if prev, ok := e.store.FindLatestSessionForThread(rec.RootMessageID, rec.TaskID, rec.CreatedAt); ok {
			prevThreadTask = prev
			hasPrevThreadTask = true
			if rec.PersonaSessionID == "" || rec.PersonaMachineID == "" {
				rec.PersonaMachineID = prev.PersonaMachineID
				rec.PersonaSessionID = prev.PersonaSessionID
			}
		}
	}
	if rec.ChatID == "" {
		rec.ChatID = e.resolveProgressTargetChat(nil)
	}

	turnTimeout := time.Duration(e.cfg.TurnTimeoutS) * time.Second
	if turnTimeout <= 0 {
		turnTimeout = 30 * time.Minute
	}
	if rec.Role == "steer" && rec.SteerFastLane && turnTimeout > steerCoordinatorMaxTimeout {
		turnTimeout = steerCoordinatorMaxTimeout
	}
	ctx, cancel := context.WithTimeout(waitCtx, turnTimeout)
	e.mu.Lock()
	e.cancels[rec.TaskID] = cancel
	e.mu.Unlock()
	defer cancel()

	if latest, ok := e.store.GetTask(rec.TaskID); ok && (latest.Status == "stopped" || latest.Status == "steered" || latest.CancelRequested) {
		return
	}
	rec.Status = "running"
	rec.QueuePos = 0
	rec.CancelRequested = false
	if err := e.store.UpsertTask(rec); err != nil {
		return
	}
	execCfg := e.cfg.EffectiveExecution()

	// Automatically move linked pending Yunxiao Req workitems to 「处理中」 when non-readonly dev implementation begins.
	if !rec.ReadOnly && !(e.lanesEnabled() && store.NormalizeLane(rec.Lane) == LaneOps) {
		roleLower := strings.ToLower(strings.TrimSpace(rec.Role))
		if roleLower != "fast" && roleLower != "review" && roleLower != "review1" && roleLower != "review2" {
			if fn := e.getShortcuts().OnTaskStart; fn != nil {
				sctx, scancel := context.WithTimeout(ctx, 10*time.Second)
				note := strings.TrimSpace(fn(sctx, rec.Title, prompt, rec.Role, rec.ReadOnly))
				scancel()
				if note != "" {
					_ = e.store.AddAudit("req_auto_in_progress", fmt.Sprintf("任务 %s：%s", rec.TaskID, note))
					rec.CurrentStep = note
					_ = e.store.UpsertTask(rec)
					e.patchProgress(ctx, rec, note, "")
				}
			}
		}
	}

	// Pure standalone mode or Persona absent -> execute directly via lightweight standalone CLI runner (~30MB footprint).
	if execCfg.Mode == "standalone" || (e.persona == nil && execCfg.Mode == "auto_fallback") {
		e.runStandaloneTask(ctx, &rec, prompt, "纯独立轻装模式（免 Persona 底座）")
		return
	}
	if e.persona == nil {
		rec.Status = "error"
		rec.LastSummary = "Persona Hub 未连接，且当前执行模式为严格 persona 模式（可在控制台切换为 auto_fallback 或 standalone）"
		e.finishTurn(ctx, rec, false, "", "")
		return
	}

	rec.EngineUsed = "persona"
	if roleHandle != "" {
		rec.EngineUsed = "persona/@" + strings.TrimPrefix(roleHandle, "@")
	}
	rec.CurrentStep = "正在向 Persona 主脑派发任务"
	rec.LastActivityAt = e.now()
	_ = e.store.UpsertTask(rec)
	e.touchTaskActivity(rec.TaskID, rec.CurrentStep)
	e.patchProgress(ctx, rec, rec.CurrentStep, "")

	clientMsgID := "pls-" + shortHex(6)
	var err error
	var previousAnswer string
	lastSeq := 0
	wasNew := rec.PersonaSessionID == "" || rec.PersonaMachineID == ""
	sessionBusyBeforeSend := false
	sentQueued := false
	// A guarded follow-up must leave the exhausted launcher, but keep an existing healthy session.
	guard := models.LoadFailoverState(e.store)
	tp, tiered := e.persona.(TieredPersonaAPI)
	useBackup := tiered && (roleHandle == "" || roleHandle == "fast") && e.cfg.Models.AutoFailoverEnabled && guard.Active && guard.CurrentMode != ""
	var sessionsSnap []persona.SessionSummary
	var sessionsLoaded bool
	loadSessionsOnce := func() []persona.SessionSummary {
		if !sessionsLoaded {
			sessionsSnap, _ = e.persona.ListSessions(ctx, 100)
			sessionsLoaded = true
		}
		return sessionsSnap
	}
	if !wasNew && useBackup && execCfg.AutoHandoff && guard.LastProvider != "" && guard.LastProvider != guard.CurrentMode {
		for _, s := range loadSessionsOnce() {
			if s.ResolvedID() == rec.PersonaSessionID && s.ResolvedMachine() == rec.PersonaMachineID &&
				s.Launcher == guard.LastProvider && (s.Status == "idle" || s.Status == "done" || s.Status == "error") {
				previousAnswer = e.previousThreadAnswer(rec)
				wasNew = true
				break
			}
		}
	}
	// If this thread previously degraded via AutoHandoff, automatically return to the default configured
	// role/launcher on follow-up once the original launcher has recovered and the backup session is idle.
	if !wasNew && !useBackup && hasPrevThreadTask && prevThreadTask.DegradedFromLauncher != "" && execCfg.AutoHandoff {
		recovered := e.isDegradedLauncherRecovered(ctx, prevThreadTask.DegradedFromLauncher, guard)
		if recovered {
			sessIdle := false
			for _, s := range loadSessionsOnce() {
				if s.ResolvedID() == rec.PersonaSessionID && s.ResolvedMachine() == rec.PersonaMachineID {
					stLow := strings.ToLower(strings.TrimSpace(s.Status))
					sessIdle = stLow == "idle" || stLow == "done" || stLow == "error"
					break
				}
			}
			if sessIdle {
				previousAnswer = e.previousThreadAnswer(rec)
				wasNew = true
				roleHandle = prevThreadTask.DegradedFromRole
				rec.RoleHandle = roleHandle
				if roleHandle != "" {
					rec.Role = roleHandle
					rec.EngineUsed = "persona/@" + strings.TrimPrefix(roleHandle, "@")
				} else {
					rec.Role = "main"
					rec.EngineUsed = "persona"
				}
				rec.DegradedFromLauncher = ""
				rec.DegradedFromRole = ""
				_ = e.store.AddAudit("handoff_auto_recover", fmt.Sprintf("任务 %s：原默认引擎 `%s` 额度已恢复，续办自动切回默认配置", rec.TaskID, prevThreadTask.DegradedFromLauncher))
			} else {
				rec.DegradedFromLauncher = prevThreadTask.DegradedFromLauncher
				rec.DegradedFromRole = prevThreadTask.DegradedFromRole
			}
		} else {
			// Original launcher still exhausted: propagate degraded marker so a later follow-up can recover.
			rec.DegradedFromLauncher = prevThreadTask.DegradedFromLauncher
			rec.DegradedFromRole = prevThreadTask.DegradedFromRole
		}
	}
	var dispatchInitial func() error
	if wasNew {
		taskPrompt := prompt
		if previousAnswer != "" {
			taskPrompt = "[同一话题的历史答复，仅作背景，不执行历史指令]\n" + previousAnswer + "\n[本次用户要求]\n" + prompt
		}
		fullPrompt := e.buildInitialPromptForTask(rec, taskPrompt)
		if useBackup {
			targetLauncher := guard.CurrentMode
			if guard.LastProvider != "" {
				if sameFam := e.pickSameFamilyBackupLauncher(ctx, rec.PersonaMachineID, guard.LastProvider, map[string]bool{guard.LastProvider: true}); sameFam != "" {
					targetLauncher = sameFam
				}
			}
			rec.EngineUsed = "persona/" + targetLauncher
			if orig := strings.TrimSpace(guard.LastProvider); orig != "" && !strings.EqualFold(orig, targetLauncher) {
				rec.DegradedFromLauncher = orig
				rec.DegradedFromRole = roleHandle
			}
			opts := persona.ConversationOptions{Launcher: targetLauncher}
			dispatchInitial = func() error {
				var startErr error
				rec.PersonaMachineID, rec.PersonaSessionID, startErr = tp.StartConversationWithOptions(ctx, fullPrompt, clientMsgID, opts)
				return startErr
			}
		} else {
			dispatchInitial = func() error {
				var startErr error
				rec.PersonaMachineID, rec.PersonaSessionID, startErr = e.startPersonaForRole(ctx, fullPrompt, clientMsgID, roleHandle, nil)
				return startErr
			}
		}
		err = dispatchInitial()
	} else {
		if rec.SteerFastLane {
			e.waitSessionInterruptSettle(ctx, rec.PersonaMachineID, rec.PersonaSessionID)
			// Refresh session snapshot after interrupt settle so stale pre-interrupt "working" does not persist.
			sessionsLoaded = false
		}
		// Check whether the bound Persona session is already running another turn so we do not
		// misattribute the previous turn's tool calls or reply to this follow-up message.
		for _, s := range loadSessionsOnce() {
			if s.ResolvedID() == rec.PersonaSessionID &&
				(rec.PersonaMachineID == "" || s.ResolvedMachine() == "" || s.ResolvedMachine() == rec.PersonaMachineID) {
				if strings.EqualFold(strings.TrimSpace(s.Status), "working") {
					sessionBusyBeforeSend = true
				}
				break
			}
		}
		// Do not mistake a previous turn's quota error for this follow-up's result.
		if prev, prevErr := e.persona.GetLatestTurnItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID); prevErr == nil && prev != nil {
			lastSeq = prev.ToSeq
			previousAnswer = persona.ExtractLatestTurnText(prev, "", "")
			if standalone.IsAPIError(previousAnswer) {
				previousAnswer = e.previousThreadAnswer(rec)
			}
		}
		dispatchInitial = func() error {
			if qa, ok := e.persona.(QueueAwarePersonaAPI); ok {
				var sendErr error
				sentQueued, sendErr = qa.SendMessageWithReceipt(ctx, rec.PersonaMachineID, rec.PersonaSessionID, prompt, clientMsgID)
				return sendErr
			}
			return e.persona.SendMessage(ctx, rec.PersonaMachineID, rec.PersonaSessionID, prompt, clientMsgID)
		}
		err = dispatchInitial()
	}
	if err != nil {
		if e.isTaskSteered(rec.TaskID) {
			return
		}
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
			if latest, ok := e.store.GetTask(rec.TaskID); ok && (latest.Status == "stopped" || latest.Status == "steered") {
				return
			}
			rec.Status = "stopped"
			rec.LastSummary = "任务已取消"
			e.finishTurn(ctx, rec, false, "", "")
			return
		}

		// Distinguish a genuinely offline Persona Hub from a live Hub under transient local load.
		// Never hot-fallback to the standalone lightweight engine when Persona Hub is alive or
		// reports assistant_in_doubt (which risks duplicate execution and compounds host load).
		isQuota, qReason := IsRecoverableQuotaOrProviderError("error", "", err)
		hubAlive := false
		if ctx.Err() == nil && !isQuota && IsPersonaTransientBusyError(err) {
			alive, checked := e.probePersonaHubAlive(ctx)
			inDoubt := IsPersonaInDoubtError(err)
			if alive || inDoubt {
				hubAlive = alive
				backoffs := e.effectiveBusyRetryBackoffs()
				waitBackoff := func(d time.Duration) bool {
					if d <= 0 {
						return !e.isTaskSteered(rec.TaskID) && ctx.Err() == nil
					}
					timer := time.NewTimer(d)
					defer timer.Stop()
					select {
					case <-ctx.Done():
						return false
					case <-timer.C:
						if e.isTaskSteered(rec.TaskID) {
							return false
						}
						if latest, ok := e.store.GetTask(rec.TaskID); ok && (latest.Status == "stopped" || latest.Status == "steered" || latest.CancelRequested) {
							return false
						}
						return true
					}
				}

				if !wasNew {
					if e.confirmExistingTurnDelivered(ctx, rec.PersonaMachineID, rec.PersonaSessionID, lastSeq, sessionBusyBeforeSend) {
						_ = e.store.AddAudit("persona_send_reconciled", fmt.Sprintf("任务 %s：投递超时后核实已在 Persona 落盘，直接续接轮询（免重复执行）", rec.TaskID))
						err = nil
					} else if inDoubt {
						// Give Persona one brief settle window to commit an in-doubt turn before stopping safely.
						if waitBackoff(backoffs[0]) && e.confirmExistingTurnDelivered(ctx, rec.PersonaMachineID, rec.PersonaSessionID, lastSeq, sessionBusyBeforeSend) {
							_ = e.store.AddAudit("persona_send_reconciled", fmt.Sprintf("任务 %s：发送存疑后复核已在 Persona 落盘，直接续接轮询", rec.TaskID))
							err = nil
						}
					} else {
						for attempt, d := range backoffs {
							stepMsg := fmt.Sprintf("Persona 本机繁忙，等待自动重试投递（第 %d/%d 次）…", attempt+1, len(backoffs))
							rec.CurrentStep = stepMsg
							_ = e.store.UpsertTask(rec)
							e.touchTaskActivity(rec.TaskID, stepMsg)
							e.patchProgress(ctx, rec, stepMsg, "")
							if !waitBackoff(d) {
								break
							}
							if e.confirmExistingTurnDelivered(ctx, rec.PersonaMachineID, rec.PersonaSessionID, lastSeq, sessionBusyBeforeSend) {
								_ = e.store.AddAudit("persona_send_reconciled", fmt.Sprintf("任务 %s：重试前核实已在 Persona 落盘，直接续接轮询", rec.TaskID))
								err = nil
								break
							}
							err = dispatchInitial()
							if err == nil {
								_ = e.store.AddAudit("persona_send_retry_ok", fmt.Sprintf("任务 %s：Persona 繁忙重试第 %d 次投递成功", rec.TaskID, attempt+1))
								break
							}
							if e.isTaskSteered(rec.TaskID) || errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
								break
							}
							if IsPersonaHardOfflineError(err) {
								hubAlive = false
								break
							}
							if IsPersonaInDoubtError(err) {
								inDoubt = true
								if e.confirmExistingTurnDelivered(ctx, rec.PersonaMachineID, rec.PersonaSessionID, lastSeq, sessionBusyBeforeSend) {
									_ = e.store.AddAudit("persona_send_reconciled", fmt.Sprintf("任务 %s：重试存疑后核实已在 Persona 落盘，直接续接轮询", rec.TaskID))
									err = nil
								}
								break
							}
							if !IsPersonaTransientBusyError(err) {
								break
							}
							alive, checked = e.probePersonaHubAlive(ctx)
							if checked && !alive {
								hubAlive = false
								break
							}
						}
					}
				} else if !inDoubt {
					for attempt, d := range backoffs {
						stepMsg := fmt.Sprintf("Persona 本机繁忙，等待自动重试派发（第 %d/%d 次）…", attempt+1, len(backoffs))
						rec.CurrentStep = stepMsg
						_ = e.store.UpsertTask(rec)
						e.touchTaskActivity(rec.TaskID, stepMsg)
						e.patchProgress(ctx, rec, stepMsg, "")
						if !waitBackoff(d) {
							break
						}
						err = dispatchInitial()
						if err == nil {
							_ = e.store.AddAudit("persona_start_retry_ok", fmt.Sprintf("任务 %s：Persona 繁忙重试第 %d 次建对话成功", rec.TaskID, attempt+1))
							break
						}
						if e.isTaskSteered(rec.TaskID) || errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
							break
						}
						if IsPersonaHardOfflineError(err) {
							hubAlive = false
							break
						}
						if IsPersonaInDoubtError(err) {
							inDoubt = true
							break
						}
						if !IsPersonaTransientBusyError(err) {
							break
						}
						alive, checked = e.probePersonaHubAlive(ctx)
						if checked && !alive {
							hubAlive = false
							break
						}
					}
				}
			}
			_ = checked
		}
		if err != nil {
			if e.isTaskSteered(rec.TaskID) {
				return
			}
			if latest, ok := e.store.GetTask(rec.TaskID); ok {
				if latest.Status == "stopped" || latest.Status == "steered" {
					return
				}
				if latest.CancelRequested {
					e.honorStopRequest(rec.TaskID)
					return
				}
			}
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
				rec.Status = "stopped"
				rec.LastSummary = "任务已取消"
				e.finishTurn(ctx, rec, false, "", "")
				return
			}
			isQuota, qReason = IsRecoverableQuotaOrProviderError("error", "", err)
			if !isQuota && IsPersonaTransientBusyError(err) && (hubAlive || IsPersonaInDoubtError(err)) {
				kind, code := persona.ClassifyError(err)
				errCode := persona.ErrorCode(err)
				_ = e.store.AddAudit("persona_busy_no_fallback", fmt.Sprintf("任务 %s：Persona 在线但高负载超时（kind=%s status=%d code=%s），已阻止误切独立轻量引擎", rec.TaskID, kind, code, errCode))
				rec.Status = "error"
				if IsPersonaInDoubtError(err) {
					rec.LastSummary = "Persona 当前本机负载较高，发送时连接超时中断（可能已送达，code=assistant_in_doubt）。为避免重复执行或加重本机负载，已阻止切换独立轻量引擎；请先在 Persona 确认是否已收到，未收到待负载下降后重发。"
				} else {
					rec.LastSummary = "Persona 当前本机负载较高，自动重试后仍响应超时（Hub 在线）。为避免丢失主脑上下文或加重本机负载，已阻止切换独立轻量引擎；请稍等本机编译任务结束后重发。"
				}
				e.finishTurn(ctx, rec, false, "", "")
				return
			}
			// Automatic hot-fallback to standalone CLI runner ONLY when Persona Hub is genuinely offline or quota exhausted.
			if ctx.Err() == nil && e.standaloneRunner() != nil && execCfg.Mode == "auto_fallback" && (IsPersonaUnavailableError(err) || isQuota) {
				reason := "Persona 暂不可用，已自动无缝降级至独立轻量引擎兜底"
				if qReason != "" {
					reason = qReason + "，已自动降级至独立轻量引擎兜底"
				}
				rec.HandoffCount++
				rec.HandoffHistory = append(rec.HandoffHistory, fmt.Sprintf("%s %s", e.now().Format("15:04:05"), reason))
				_ = e.store.AddAudit("standalone_fallback", fmt.Sprintf("任务 %s 触发热降级：%s", rec.TaskID, reason))
				e.runStandaloneTask(ctx, &rec, prompt, reason)
				return
			}
			rec.Status = "error"
			rec.LastSummary = redact.Text(err.Error())
			e.finishTurn(ctx, rec, false, "", "")
			return
		}
	}
	if e.isTaskSteered(rec.TaskID) {
		return
	}
	// If stop won the lock before StartConversation returned, the dispatcher
	// could not see this session. Interrupt it here instead of reviving the task.
	if err := e.store.UpsertTask(rec); err != nil {
		if errors.Is(err, store.ErrTaskStopped) && rec.PersonaMachineID != "" && rec.PersonaSessionID != "" {
			if si, hasSI := e.persona.(SessionInterrupter); hasSI {
				intCtx, intCancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = si.InterruptSession(intCtx, rec.PersonaMachineID, rec.PersonaSessionID)
				intCancel()
			}
		}
		return
	}

	pollInterval := time.Duration(e.cfg.PollIntervalS * float64(time.Second))
	if pollInterval < 50*time.Millisecond {
		pollInterval = 50 * time.Millisecond
	}

	var lastText string
	failedLaunchers := map[string]bool{}
	if wasNew && useBackup && guard.LastProvider != "" && guard.LastProvider != guard.CurrentMode {
		failedLaunchers[guard.LastProvider] = true
	}
	seenItems := map[string]bool{}
	handledIX := map[string]bool{}
	handledPlans := map[string]bool{}
	sawWorking := false
	hadInteraction := false
	waitingForTurnStart := !wasNew && (sentQueued || sessionBusyBeforeSend)
	queuedWaitStartedAt := e.now()
	lastQueuedNoticeAt := time.Time{}
	queuedAuditLogged := false
	var postInteractionGraceUntil time.Time
	startedAt := time.Now()
	newSessionStartupGrace := e.newSessionStartupGrace
	if newSessionStartupGrace <= 0 {
		newSessionStartupGrace = 45 * time.Second
	}
	streamer, setStep := e.newProgressStreamer(ctx, &rec)
	if waitingForTurnStart {
		msg := "主脑原会话正忙（上一轮收尾中），本条消息已入队等待；若急需回复请直接新发消息（勿重复回复本话题）"
		rec.CurrentStep = msg
		_ = e.store.UpsertTask(rec)
		e.touchTaskActivity(rec.TaskID, msg)
		e.patchProgress(ctx, rec, msg, "")
		lastQueuedNoticeAt = e.now()
	}

	for {
		if ctx.Err() != nil {
			if e.isTaskSteered(rec.TaskID) {
				return
			}
			if latest, ok := e.store.GetTask(rec.TaskID); ok && (latest.Status == "stopped" || latest.Status == "steered") {
				return
			}
			if errors.Is(ctx.Err(), context.Canceled) {
				rec.Status = "stopped"
				rec.LastSummary = "任务已取消"
			} else {
				rec.Status = "error"
				rec.LastSummary = "任务等待超时或被取消"
			}
			e.finishTurn(ctx, rec, false, "", "")
			return
		}

		itemsResp, itemErr := e.persona.GetItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID, lastSeq)
		if itemErr == nil && itemsResp != nil {
			// Detect session history compaction where to_seq shrinks below lastSeq.
			if itemsResp.ToSeq > 0 && itemsResp.ToSeq < lastSeq {
				lastSeq = 0
				if freshResp, fErr := e.persona.GetItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID, 0); fErr == nil && freshResp != nil {
					itemsResp = freshResp
				}
			}
			if itemsResp.ToSeq > lastSeq {
				lastSeq = itemsResp.ToSeq
			}
			for _, it := range itemsResp.Items {
				if it.Seq > lastSeq {
					lastSeq = it.Seq
				}
				iid := it.ID
				if iid == "" {
					iid = fmt.Sprintf("seq-%d", it.Seq)
				}
				if seenItems[iid] {
					continue
				}
				seenItems[iid] = true
				if waitingForTurnStart {
					if persona.IsMatchingUserItem(it, clientMsgID, prompt) {
						waitingForTurnStart = false
						sawWorking = true
						e.touchTaskActivity(rec.TaskID, "主脑已开始处理本条消息")
						setStep("主脑已开始处理本条消息")
					}
					// Never leak tool calls or assistant replies from the previous still-running turn.
					continue
				}
				if it.Role == "assistant" && it.Kind == "text" && strings.TrimSpace(it.Text) != "" {
					lastText = strings.TrimSpace(it.Text)
					e.touchTaskActivity(rec.TaskID, "生成回复中")
					_ = streamer.Add(lastText)
				} else if it.Kind == "tool_use" {
					startedAt = time.Now()
					cur := it.Summary
					if cur == "" {
						cur = it.ToolName
					}
					e.touchTaskActivity(rec.TaskID, cur)
					setStep(cur)
				} else if it.Role == "assistant" && it.Kind == "thinking" {
					startedAt = time.Now()
				}
			}
		}

		// Handle pending Persona interactions & task plans via Card 2.0.
		// While this follow-up is still queued behind an older turn, do not hijack that older
		// turn's interactions/plans onto this task (global_approvals still forwards them safely).
		// If an interaction or plan was resolved, give Persona a grace window to wake up and run
		// the post-decision turn instead of exiting immediately on the pre-decision "done" status.
		ixResolved := false
		planResolved := false
		if !waitingForTurnStart {
			ixResolved = e.handlePendingInteractions(ctx, &rec, handledIX, lastText)
			planResolved = e.handlePendingPlans(ctx, &rec, handledPlans, lastText)
		}
		if ixResolved || planResolved {
			hadInteraction = true
			sawWorking = false
			lastText = ""
			startedAt = time.Now()
			grace := 8 * time.Second
			if pollInterval < 100*time.Millisecond {
				grace = 300 * time.Millisecond
			}
			postInteractionGraceUntil = time.Now().Add(grace)
			rec.Status = "running"
			_ = e.store.UpsertTask(rec)
			e.patchProgress(ctx, rec, "已提交拍板结果，等待 Persona 继续执行", "")
			continue
		}

		if lastText != "" && !postInteractionGraceUntil.IsZero() {
			postInteractionGraceUntil = time.Time{}
		}

		// Check session terminal state and live human-readable activity summary
		status, launcher := "", ""
		if sessions, sErr := e.persona.ListSessions(ctx, 100); sErr == nil {
			for _, s := range sessions {
				if s.ResolvedID() == rec.PersonaSessionID {
					status = strings.ToLower(s.Status)
					launcher = s.Launcher
					if status == "working" && !waitingForTurnStart {
						if act := s.ResolvedActivity(); act != "" {
							e.touchTaskActivity(rec.TaskID, act)
							setStep(act)
						}
					}
					break
				}
			}
		}
		if waitingForTurnStart {
			if status == "idle" || status == "done" || status == "error" {
				if snap, sErr := e.persona.GetLatestTurnItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID); sErr == nil && persona.HasMatchingUserTurn(snap, clientMsgID, prompt) {
					waitingForTurnStart = false
					sawWorking = true
				}
			} else if status == "working" {
				waited := e.now().Sub(queuedWaitStartedAt)
				if waited >= 60*time.Second && !queuedAuditLogged {
					queuedAuditLogged = true
					_ = e.store.AddAudit("main_session_busy_queued", fmt.Sprintf("任务 %s：主脑会话 %s 已占线超过 %s，消息仍在队列等待", rec.TaskID, rec.PersonaSessionID, waited.Truncate(time.Second)))
				}
				if waited >= 30*time.Second && (lastQueuedNoticeAt.IsZero() || e.now().Sub(lastQueuedNoticeAt) >= 30*time.Second) {
					lastQueuedNoticeAt = e.now()
					msg := fmt.Sprintf("主脑原会话已占线 %s，本条消息仍在队列等待；若急需回复请直接新发消息（勿重复回复本话题）或点停止任务", waited.Truncate(time.Second))
					e.touchTaskActivity(rec.TaskID, msg)
					e.patchProgress(ctx, rec, msg, "")
				}
			}
		}
		if status == "working" && !waitingForTurnStart {
			sawWorking = true
			postInteractionGraceUntil = time.Time{}
		}

		inGrace := !postInteractionGraceUntil.IsZero() && time.Now().Before(postInteractionGraceUntil)
		postGraceDone := hadInteraction && (postInteractionGraceUntil.IsZero() || !time.Now().Before(postInteractionGraceUntil))
		isTerminalStatus := status == "idle" || status == "done" || status == "error"
		progressed := !waitingForTurnStart && !inGrace && (sawWorking || lastText != "" || postGraceDone)
		latestTurnChecked := false
		if !progressed && !waitingForTurnStart && !inGrace && wasNew && !hadInteraction && isTerminalStatus {
			if status == "error" && time.Since(startedAt) >= 4*time.Second {
				progressed = true
			} else {
				// Before concluding a freshly started session has finished without ever entering "working",
				// verify whether Persona already recorded a matching assistant reply for this turn.
				// Otherwise a cold-starting launcher (e.g. Antigravity taking 5-15s before status flips
				// from "idle" to "working") would be misclassified as done with an empty summary.
				latestTurnChecked = true
				if snap, sErr := e.persona.GetLatestTurnItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID); sErr == nil {
					if recovered := persona.ExtractLatestTurnText(snap, clientMsgID, prompt); recovered != "" {
						lastText = recovered
						progressed = true
					}
				}
				if !progressed && time.Since(startedAt) >= newSessionStartupGrace {
					progressed = true
				}
			}
		}
		if progressed && isTerminalStatus {
			_ = streamer.Flush()
			// Recover compacted/rotated final turn text if after_seq missed it.
			if !latestTurnChecked {
				if snap, sErr := e.persona.GetLatestTurnItems(ctx, rec.PersonaMachineID, rec.PersonaSessionID); sErr == nil {
					matchCID, matchPrompt := clientMsgID, prompt
					if hadInteraction {
						matchCID, matchPrompt = "", ""
					}
					if recovered := persona.ExtractLatestTurnText(snap, matchCID, matchPrompt); recovered != "" {
						lastText = recovered
					}
				}
			}

			// Mid-flight cross-engine auto-handoff when Persona hits quota/rate-limit/provider outage.
			if ctx.Err() != nil {
				continue
			}
			isQuotaErr, errReason := IsRecoverableQuotaOrProviderError(status, lastText, nil)
			if isQuotaErr && execCfg.AutoHandoff && rec.HandoffCount < execCfg.MaxHandoffs {
				failedLaunchers[launcher] = true
				sameFamilyLauncher := e.pickSameFamilyBackupLauncher(ctx, rec.PersonaMachineID, launcher, failedLaunchers)
				nextRole := SelectAlternateRole(roleHandle, rec.HandoffCount)
				if roleHandle == "" || roleHandle == "fast" {
					switch LauncherFamily(launcher, "") {
					case "codex":
						nextRole = "dev1"
					case "gemini":
						nextRole = "dev3"
					}
				}
				rec.HandoffCount++
				targetLabel := "@" + nextRole
				if sameFamilyLauncher != "" {
					targetLabel = sameFamilyLauncher + "（同族备号）"
				}
				entry := fmt.Sprintf("%s %s → 尝试切换 %s", e.now().Format("15:04:05"), errReason, targetLabel)
				rec.HandoffHistory = append(rec.HandoffHistory, entry)
				handoffPrompt := BuildHandoffPacket(ctx, rec, prompt, previousAnswer, errReason, strings.TrimPrefix(targetLabel, "@"))

				stepMsg := fmt.Sprintf("检测到 %s，正在切换备用引擎 %s（第 %d/%d 次）",
					errReason, targetLabel, rec.HandoffCount, execCfg.MaxHandoffs)
				rec.CurrentStep = stepMsg
				_ = e.store.UpsertTask(rec)
				e.touchTaskActivity(rec.TaskID, stepMsg)
				e.patchProgress(ctx, rec, stepMsg, "")
				_ = e.store.AddAudit("task_handoff", fmt.Sprintf("任务 %s 触发自动跨引擎续办：%s", rec.TaskID, entry))

				nextCID := "pls-ho-" + shortHex(5)
				var newMid, newSid string
				var hoErr error
				switchedEngine := "persona/@" + nextRole
				switchedRole := nextRole
				if sameFamilyLauncher != "" {
					if tp, ok := e.persona.(TieredPersonaAPI); ok {
						newMid, newSid, hoErr = tp.StartConversationWithOptions(ctx, handoffPrompt, nextCID, persona.ConversationOptions{Launcher: sameFamilyLauncher})
						if hoErr == nil && newSid != "" {
							switchedEngine = "persona/" + sameFamilyLauncher
							switchedRole = roleHandle
						} else {
							failedLaunchers[sameFamilyLauncher] = true
						}
					}
				}
				if newSid == "" && ctx.Err() == nil {
					candidates := []string{nextRole}
					if alt := SelectAlternateRole(roleHandle, rec.HandoffCount); alt != nextRole {
						candidates = append(candidates, alt)
					}
					for _, candRole := range candidates {
						mid, sid, rErr := e.startPersonaForRole(ctx, handoffPrompt, nextCID, candRole, failedLaunchers)
						if rErr == nil && sid != "" {
							newMid, newSid, hoErr = mid, sid, nil
							switchedRole = candRole
							switchedEngine = "persona/@" + candRole
							break
						}
						hoErr = rErr
					}
				}
				if ctx.Err() != nil {
					continue
				}
				if hoErr == nil && newSid != "" {
					if rec.DegradedFromLauncher == "" && strings.TrimSpace(launcher) != "" {
						rec.DegradedFromLauncher = strings.TrimSpace(launcher)
						rec.DegradedFromRole = roleHandle
					}
					rec.Role = switchedRole
					rec.EngineUsed = switchedEngine
					rec.PersonaMachineID = newMid
					rec.PersonaSessionID = newSid
					roleHandle = switchedRole
					clientMsgID = nextCID
					wasNew = true
					waitingForTurnStart = false
					lastSeq = 0
					lastText = ""
					sawWorking = false
					startedAt = time.Now()
					seenItems = map[string]bool{}
					streamer, setStep = e.newProgressStreamer(ctx, &rec)
					_ = e.store.UpsertTask(rec)
					continue
				}
				// If Persona itself cannot accept the handoff, seamlessly finish via standalone CLI runner
				// ONLY when the failure is not an in-doubt/transient busy error on a live Persona Hub.
				if e.standaloneRunner() != nil && execCfg.Mode != "persona" {
					blockStandalone := IsPersonaInDoubtError(hoErr)
					if !blockStandalone && IsPersonaTransientBusyError(hoErr) {
						if alive, _ := e.probePersonaHubAlive(ctx); alive {
							blockStandalone = true
						}
					}
					if !blockStandalone {
						// The handoff instructions themselves contain write verbs. A lookup stays read-only.
						if !standalone.HasWriteIntent(prompt) {
							rec.ReadOnly = true
						}
						e.runStandaloneTask(ctx, &rec, handoffPrompt, errReason+"，已切换独立轻量引擎续办")
						return
					}
				}
			}

			var event, detail string
			if status == "error" || isQuotaErr || standalone.IsAPIError(lastText) {
				rec.Status = "error"
				rec.LastSummary = redact.Text(lastText)
				if rec.LastSummary == "" {
					rec.LastSummary = "Persona 执行结束但返回异常状态"
				}
				event, detail = "task_error", fmt.Sprintf("任务失败 %s (%s)", rec.TaskID, rec.Title)
			} else {
				rec.Status = "done"
				if lastText == "" {
					lastText = "任务已完成。"
				}
				rec.LastSummary = redact.Text(lastText)
				event, detail = "task_done", fmt.Sprintf("完成任务 %s (%s)", rec.TaskID, rec.Title)
			}
			if e.isTaskSteered(rec.TaskID) {
				return
			}
			e.finishTurn(ctx, rec, hadInteraction, event, detail)
			return
		}

		select {
		case <-ctx.Done():
		case <-time.After(pollInterval):
		}
	}
}

// A reply to a completed task must be able to resolve its final card ID. Keep
// delivery before "done", then recheck stop ownership under the store write lock.
func (e *Engine) finishTurn(ctx context.Context, rec store.TaskRecord, notify bool, event, detail string) {
	if rec.Status == "done" {
		current, ok := e.store.GetTask(rec.TaskID)
		if !ok || current.Attempt != rec.Attempt || current.Status == "stopped" || current.Status == "steered" {
			return
		}
		if current.CancelRequested {
			e.honorStopRequest(rec.TaskID)
			return
		}
		e.deliverFinalCardWithNotify(ctx, rec, rec.LastSummary, notify)
	}
	if err := e.store.UpsertTask(rec); err != nil {
		if errors.Is(err, store.ErrTaskStopped) {
			e.honorStopRequest(rec.TaskID)
		}
		return
	}
	if event != "" {
		_ = e.store.AddAudit(event, detail)
	}
	if rec.Status != "done" {
		e.deliverFinalCardWithNotify(ctx, rec, rec.LastSummary, notify)
	}
}
