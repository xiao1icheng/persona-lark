// Author: xiaolicheng
package bridge

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// SyncQueueControl reloads hot-adjustable queue parameters from config.json and state.json
// and honors any cross-process CancelRequested flags set by Studio or Persona Sidebar.
func (e *Engine) SyncQueueControl() store.QueueControl {
	e.mu.Lock()
	defConc := e.cfg.MaxConcurrent
	defCap := e.cfg.EffectiveQueue().MaxQueueSize
	prevSerialize := e.cfg.EffectiveNotifications().SerializeSameCWD
	studioHome := strings.TrimSpace(e.cfg.StudioHome)
	e.mu.Unlock()

	diskSerialize := prevSerialize
	configReloaded := false
	var configModTime time.Time
	// Reload config.json if modified on disk (cross-process update from Studio).
	if studioHome != "" {
		cfgPath := config.ConfigPath(studioHome)
		if fi, err := os.Stat(cfgPath); err == nil {
			mod := fi.ModTime().UnixNano()
			prevMod := e.lastConfigMod.Load()
			if mod != prevMod {
				if loaded, lErr := config.Load(studioHome); lErr == nil && loaded != nil {
					e.lastConfigMod.Store(mod)
					configReloaded = prevMod != 0
					configModTime = fi.ModTime()
					var qCopy *config.QueueConfig
					if loaded.Queue != nil {
						q := *loaded.Queue
						if q.ReleaseSlotOnWaiting != nil {
							v := *q.ReleaseSlotOnWaiting
							q.ReleaseSlotOnWaiting = &v
						}
						if q.Lanes != nil {
							lc := *q.Lanes
							if lc.LLMClassifierEnabled != nil {
								v := *lc.LLMClassifierEnabled
								lc.LLMClassifierEnabled = &v
							}
							if len(lc.OpsKeywords) > 0 {
								lc.OpsKeywords = append([]string(nil), lc.OpsKeywords...)
							}
							if len(lc.DevKeywords) > 0 {
								lc.DevKeywords = append([]string(nil), lc.DevKeywords...)
							}
							q.Lanes = &lc
						}
						qCopy = &q
					}
					nCopy := loaded.EffectiveNotifications()
					autoCopy := loaded.EffectiveAutoApproveOutbound()
					var autoPtr *config.AutoApproveOutboundConfig
					if loaded.AutoApproveOutbound != nil {
						autoPtr = &autoCopy
					}
					autoPlansCopy := loaded.EffectiveAutoApproveTaskPlans()
					var autoPlansPtr *config.AutoApproveTaskPlansConfig
					if loaded.AutoApproveTaskPlans != nil {
						autoPlansPtr = &autoPlansCopy
					}
					autoPermsCopy := loaded.EffectiveAutoApprovePermissions()
					var autoPermsPtr *config.AutoApprovePermissionsConfig
					if loaded.AutoApprovePermissions != nil {
						autoPermsPtr = &autoPermsCopy
					}
					e.mu.Lock()
					e.cfg.MaxConcurrent = loaded.MaxConcurrent
					e.cfg.Queue = qCopy
					e.cfg.Notifications = &nCopy
					e.cfg.AutoApproveOutbound = autoPtr
					e.cfg.AutoApproveTaskPlans = autoPlansPtr
					e.cfg.AutoApprovePermissions = autoPermsPtr
					e.mu.Unlock()
					defConc = loaded.MaxConcurrent
					defCap = loaded.EffectiveQueue().MaxQueueSize
					diskSerialize = nCopy.SerializeSameCWD
				}
			}
		}
	}

	qc := e.store.GetQueueControl(defConc, defCap)
	effectiveSerialize := qc.EffectiveSerializeSameCWD(diskSerialize)
	if configReloaded && (qc.UpdatedAt.IsZero() || configModTime.After(qc.UpdatedAt)) {
		effectiveSerialize = diskSerialize
	}
	e.mu.Lock()
	nNext := e.cfg.EffectiveNotifications()
	curSerialize := nNext.SerializeSameCWD
	nNext.SerializeSameCWD = effectiveSerialize
	e.cfg.Notifications = &nNext
	e.mu.Unlock()
	if curSerialize != effectiveSerialize {
		stateLabel := "已关闭（允许同目录并行）"
		if effectiveSerialize {
			stateLabel = "已开启（同目录写任务串行）"
		}
		_ = e.store.AddAudit("queue_cwd_lock", "同目录写任务串行锁热调整："+stateLabel)
	}
	vSer := effectiveSerialize
	qc.SerializeSameCWD = &vSer

	e.mu.Lock()
	lcfg := e.effectiveLanesLocked()
	e.mu.Unlock()
	if lcfg.Enabled && e.opsSlotPool != nil {
		diskOverridesStore := configReloaded && (qc.UpdatedAt.IsZero() || configModTime.After(qc.UpdatedAt))
		devLim := lcfg.DevMaxConcurrent
		opsLim := lcfg.OpsMaxConcurrent
		if diskOverridesStore {
			d, o := devLim, opsLim
			if updated, uErr := e.store.UpdateLaneConcurrency(defConc, defCap, &d, &o); uErr == nil {
				qc = updated
			}
		} else {
			if qc.DevMaxConcurrent >= 1 && qc.DevMaxConcurrent <= 16 {
				devLim = qc.DevMaxConcurrent
			}
			if qc.OpsMaxConcurrent >= 1 && qc.OpsMaxConcurrent <= 16 {
				opsLim = qc.OpsMaxConcurrent
			}
		}
		if oldD, newD, ch := e.slotPool.SetLimit(devLim); ch {
			_ = e.store.AddAudit("queue_resize", fmt.Sprintf("研发池并发槽位热调整：%d → %d（当前在途 %d）", oldD, newD, e.slotPool.InUse()))
		}
		if oldO, newO, ch := e.opsSlotPool.SetLimit(opsLim); ch {
			_ = e.store.AddAudit("queue_resize", fmt.Sprintf("业务快车道并发槽位热调整：%d → %d（当前在途 %d）", oldO, newO, e.opsSlotPool.InUse()))
		}
	} else {
		oldLim, newLim, changed := e.slotPool.SetLimit(qc.MaxConcurrent)
		if changed {
			_ = e.store.AddAudit("queue_resize", fmt.Sprintf("并发队列槽位热调整：%d → %d（当前在途 %d）", oldLim, newLim, e.slotPool.InUse()))
		}
	}
	e.maxQueueSize.Store(int64(qc.MaxQueueSize))
	e.queuePaused.Store(qc.Paused)

	// Honor cross-process stop/cancel requests written by Studio or Persona Sidebar.
	for _, rec := range e.store.ListActiveTasks() {
		if rec.CancelRequested {
			e.honorStopRequest(rec.TaskID)
		}
	}
	return qc
}

// UpdateQueueSettings updates hot-adjustable queue parameters in store + config.json and triggers dispatch.
func (e *Engine) UpdateQueueSettings(maxConc, maxQueue *int, paused *bool) (store.QueueControl, error) {
	return e.UpdateQueueSettingsWithCWDLock(maxConc, maxQueue, paused, nil)
}

// UpdateQueueSettingsWithCWDLock updates hot-adjustable queue parameters including SerializeSameCWD.
func (e *Engine) UpdateQueueSettingsWithCWDLock(maxConc, maxQueue *int, paused, serializeSameCWD *bool) (store.QueueControl, error) {
	e.mu.Lock()
	defConc := e.cfg.MaxConcurrent
	defCap := e.cfg.EffectiveQueue().MaxQueueSize
	studioHome := e.cfg.StudioHome
	e.mu.Unlock()

	qc, err := e.store.UpdateQueueControlWithCWDLock(defConc, defCap, maxConc, maxQueue, paused, serializeSameCWD)
	if err != nil {
		return store.QueueControl{}, err
	}
	if maxConc != nil || maxQueue != nil || serializeSameCWD != nil {
		e.mu.Lock()
		if maxConc != nil {
			e.cfg.MaxConcurrent = *maxConc
		}
		if maxQueue != nil {
			if e.cfg.Queue == nil {
				e.cfg.Queue = config.DefaultQueue()
			}
			e.cfg.Queue.MaxQueueSize = *maxQueue
		}
		if serializeSameCWD != nil {
			n := e.cfg.EffectiveNotifications()
			n.SerializeSameCWD = *serializeSameCWD
			e.cfg.Notifications = &n
		}
		e.mu.Unlock()
		if strings.TrimSpace(studioHome) != "" {
			if _, statErr := os.Stat(config.ConfigPath(studioHome)); statErr == nil {
				// Use cross-process locked read-modify-write so Studio's edits (Workspaces/Knowledge/etc.) are never clobbered.
				_, _, _ = config.Update(studioHome, func(disk *config.Config) error {
					if maxConc != nil {
						disk.MaxConcurrent = *maxConc
					}
					if maxQueue != nil {
						if disk.Queue == nil {
							disk.Queue = config.DefaultQueue()
						}
						disk.Queue.MaxQueueSize = *maxQueue
					}
					if serializeSameCWD != nil {
						n := disk.EffectiveNotifications()
						n.SerializeSameCWD = *serializeSameCWD
						disk.Notifications = &n
					}
					return nil
				})
				if fi, sErr := os.Stat(config.ConfigPath(studioHome)); sErr == nil {
					e.lastConfigMod.Store(fi.ModTime().UnixNano())
				}
			}
		}
	}

	e.slotPool.SetLimit(qc.MaxConcurrent)
	e.maxQueueSize.Store(int64(qc.MaxQueueSize))
	e.queuePaused.Store(qc.Paused)
	if !qc.Paused && !e.draining.Load() {
		e.dispatchReadyTasks()
	}
	return qc, nil
}

// SetSerializeSameCWD hot-toggles same-directory write serialization without restarting Bridge.
func (e *Engine) SetSerializeSameCWD(enabled bool) (store.QueueControl, error) {
	return e.UpdateQueueSettingsWithCWDLock(nil, nil, nil, &enabled)
}

// SetMaxConcurrent hot-resizes the live concurrency slot limit (1..16) and immediately wakes queued work if expanded.
func (e *Engine) SetMaxConcurrent(limit int) (store.QueueControl, error) {
	return e.UpdateQueueSettings(&limit, nil, nil)
}

// SetQueuePaused pauses or resumes automatic dispatching of queued tasks.
func (e *Engine) SetQueuePaused(paused bool) (store.QueueControl, error) {
	return e.UpdateQueueSettings(nil, nil, &paused)
}

// SetLaneConcurrency hot-resizes dev and/or ops lane concurrency limits (1..16) without restarting Bridge.
func (e *Engine) SetLaneConcurrency(devConc, opsConc *int) (store.QueueControl, error) {
	e.mu.Lock()
	defConc := e.cfg.MaxConcurrent
	defCap := e.cfg.EffectiveQueue().MaxQueueSize
	studioHome := e.cfg.StudioHome
	e.mu.Unlock()

	qc, err := e.store.UpdateLaneConcurrency(defConc, defCap, devConc, opsConc)
	if err != nil {
		return store.QueueControl{}, err
	}
	e.mu.Lock()
	if e.cfg.Queue == nil {
		e.cfg.Queue = config.DefaultQueue()
	}
	if e.cfg.Queue.Lanes == nil {
		lc := e.cfg.EffectiveQueue().EffectiveLanes()
		lc.Enabled = true
		e.cfg.Queue.Lanes = &lc
	}
	if devConc != nil {
		e.cfg.Queue.Lanes.DevMaxConcurrent = *devConc
	}
	if opsConc != nil {
		e.cfg.Queue.Lanes.OpsMaxConcurrent = *opsConc
	}
	e.mu.Unlock()
	if strings.TrimSpace(studioHome) != "" {
		if _, statErr := os.Stat(config.ConfigPath(studioHome)); statErr == nil {
			_, _, _ = config.Update(studioHome, func(disk *config.Config) error {
				if disk.Queue == nil {
					disk.Queue = config.DefaultQueue()
				}
				if disk.Queue.Lanes == nil {
					lc := disk.EffectiveQueue().EffectiveLanes()
					lc.Enabled = true
					disk.Queue.Lanes = &lc
				}
				if devConc != nil {
					disk.Queue.Lanes.DevMaxConcurrent = *devConc
				}
				if opsConc != nil {
					disk.Queue.Lanes.OpsMaxConcurrent = *opsConc
				}
				return nil
			})
			if fi, sErr := os.Stat(config.ConfigPath(studioHome)); sErr == nil {
				e.lastConfigMod.Store(fi.ModTime().UnixNano())
			}
		}
	}
	if devConc != nil {
		e.slotPool.SetLimit(*devConc)
	}
	if opsConc != nil && e.opsSlotPool != nil {
		e.opsSlotPool.SetLimit(*opsConc)
	}
	if !qc.Paused && !e.draining.Load() {
		e.dispatchReadyTasks()
	}
	return qc, nil
}

// StartQueueDispatcher runs the cross-process 1s queue scheduler loop so tasks queued from Studio,
// Persona Sidebar, or persisted across Bridge restarts are automatically dispatched in priority order.
func (e *Engine) StartQueueDispatcher(ctx context.Context, tickInterval time.Duration) {
	if tickInterval <= 0 {
		tickInterval = 1 * time.Second
	}
	// Run immediately on startup to resume persisted queued tasks after restart.
	e.dispatchReadyTasks()

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.dispatchReadyTasks()
		}
	}
}

// RunDispatchPass executes one deterministic dispatch pass (useful for tests and immediate wakeups).
func (e *Engine) RunDispatchPass() int {
	return e.dispatchReadyTasks()
}

func (e *Engine) isCWDBusyLocked(cwdKey string) bool {
	if cwdKey == "" {
		return false
	}
	if _, held := e.cwdOwners[cwdKey]; held {
		return true
	}
	for _, reserved := range e.inFlightCWD {
		if reserved == cwdKey {
			return true
		}
	}
	return false
}

func (e *Engine) isThreadBusyLocked(rootID string) bool {
	if rootID == "" {
		return false
	}
	for _, th := range e.inFlightThread {
		if th == rootID {
			return true
		}
	}
	return false
}

// dispatchReadyTasks scans persisted queued tasks in Priority -> Order -> CreatedAt sequence,
// skips write tasks blocked on an active same-CWD lock (preventing head-of-line blocking),
// and launches as many tasks as free dynamic slots allow.
func (e *Engine) dispatchReadyTasks() int {
	qc := e.SyncQueueControl()
	if e.draining.Load() || qc.Paused {
		return 0
	}

	queued := e.store.ListQueuedTasksSorted()
	if len(queued) == 0 {
		return 0
	}
	e.mu.Lock()
	serializeSameCWD := e.cfg.EffectiveNotifications().SerializeSameCWD
	dualLane := e.effectiveLanesLocked().Enabled
	e.mu.Unlock()
	launched := 0
	fullPools := map[string]bool{}

	for _, rec := range queued {
		if strings.TrimSpace(rec.Prompt) == "" {
			continue
		}
		if rec.CancelRequested {
			_ = e.cancelTaskByID(context.Background(), rec.TaskID, "已在任务队列看板中取消", true)
			continue
		}

		e.mu.Lock()
		if e.draining.Load() {
			e.mu.Unlock()
			break
		}
		if e.inFlight[rec.TaskID] {
			e.mu.Unlock()
			continue
		}
		pool, poolKey := e.poolForLaneLocked(rec.Lane)
		if fullPools[poolKey] {
			e.mu.Unlock()
			continue
		}
		// Keep messages in the exact same Lark thread serialized without wasting a global slot.
		if rec.RootMessageID != "" && e.isThreadBusyLocked(rec.RootMessageID) {
			e.mu.Unlock()
			continue
		}
		cwdKey := ""
		if !rec.ReadOnly && serializeSameCWD {
			cwdKey = normalizeCWDKey(rec.CWD)
			if cwdKey != "" && e.isCWDBusyLocked(cwdKey) {
				holder := e.cwdOwners[cwdKey]
				e.mu.Unlock()
				waitMsg := fmt.Sprintf("等待同目录（%s）上一写任务完成后自动开工", cwdDisplayName(rec.CWD))
				if holder != "" {
					waitMsg = fmt.Sprintf("等待同目录任务 %s 完成后自动开工", holder)
				}
				e.setTaskSameCWDWait(rec.TaskID, true, waitMsg)
				if rec.CurrentStep != waitMsg {
					rec.CurrentStep = waitMsg
					_ = e.store.UpsertTask(rec)
					e.patchProgress(context.Background(), rec, waitMsg, "")
				}
				continue
			}
		}

		if !pool.TryAcquire() {
			fullPools[poolKey] = true
			e.mu.Unlock()
			if !dualLane || (fullPools[LaneDev] && fullPools[LaneOps]) {
				break
			}
			continue
		}

		// Reserve tracking state synchronously under e.mu before spawning goroutine so
		// sibling iterations never double-dispatch or race on the same CWD/thread.
		e.inFlight[rec.TaskID] = true
		e.taskHoldingSlot[rec.TaskID] = true
		e.taskSlotLane[rec.TaskID] = poolKey
		if cwdKey != "" {
			e.inFlightCWD[rec.TaskID] = cwdKey
		}
		if rec.RootMessageID != "" {
			e.inFlightThread[rec.TaskID] = rec.RootMessageID
		}
		e.wg.Add(1)
		e.mu.Unlock()

		e.registerTaskMeta(rec)
		launched++
		go e.runDispatchedTask(rec)
	}
	return launched
}

func (e *Engine) slotPoolByKey(poolKey string) *DynamicSlotPool {
	if poolKey == LaneOps && e.opsSlotPool != nil {
		return e.opsSlotPool
	}
	return e.slotPool
}

func (e *Engine) suspendTaskSlot(taskID string) {
	if !e.cfg.EffectiveQueue().ReleaseSlotWhileWaiting() {
		return
	}
	e.mu.Lock()
	held := e.taskHoldingSlot[taskID]
	poolKey := e.taskSlotLane[taskID]
	if held {
		e.taskHoldingSlot[taskID] = false
	}
	e.mu.Unlock()
	if held {
		e.slotPoolByKey(poolKey).Release()
		if !e.draining.Load() {
			go e.dispatchReadyTasks()
		}
	}
}

func (e *Engine) resumeTaskSlot(taskID string) {
	if !e.cfg.EffectiveQueue().ReleaseSlotWhileWaiting() {
		return
	}
	e.mu.Lock()
	held := e.taskHoldingSlot[taskID]
	poolKey := e.taskSlotLane[taskID]
	if !held {
		e.taskHoldingSlot[taskID] = true
	}
	e.mu.Unlock()
	if !held {
		e.slotPoolByKey(poolKey).ForceAcquire()
	}
}

func (e *Engine) finishTaskTracking(taskID string) {
	e.mu.Lock()
	held := e.taskHoldingSlot[taskID]
	poolKey := e.taskSlotLane[taskID]
	delete(e.taskHoldingSlot, taskID)
	delete(e.taskSlotLane, taskID)
	delete(e.inFlight, taskID)
	delete(e.inFlightCWD, taskID)
	delete(e.inFlightThread, taskID)
	delete(e.cancels, taskID)
	delete(e.steeredTasks, taskID)
	e.mu.Unlock()

	e.unregisterTaskMeta(taskID)
	if held {
		e.slotPoolByKey(poolKey).Release()
	}
}

func (e *Engine) honorStopRequest(taskID string) {
	_ = e.cancelTaskByID(context.Background(), taskID, "已在任务队列看板中手动停止", true)
}

func (e *Engine) cancelTaskByID(ctx context.Context, taskID, summary string, requestedOnly bool) error {
	// Snapshot the cancel function before marking the task retryable.
	e.mu.Lock()
	cancel := e.cancels[taskID]
	e.mu.Unlock()

	rec, wasActive, err := e.store.StopTask(taskID, summary, requestedOnly)
	if err != nil || rec.TaskID == "" {
		return err
	}
	e.invalidatePendingApprovalsForTask(ctx, taskID, "所属任务已停止，该确认卡片已自动失效")
	if cancel != nil {
		cancel()
	}

	if wasActive && rec.PersonaMachineID != "" && rec.PersonaSessionID != "" {
		if si, ok := e.persona.(SessionInterrupter); ok {
			intCtx, intCancel := context.WithTimeout(ctx, 5*time.Second)
			err := si.InterruptSession(intCtx, rec.PersonaMachineID, rec.PersonaSessionID)
			intCancel()
			if err == nil {
				rec.LastSummary = summary + "（已向 Persona 发送中断信号）"
				if err := e.store.UpsertTask(rec); err != nil {
					return err
				}
			}
		}
	}
	cardCtx, cardCancel := context.WithTimeout(ctx, 10*time.Second)
	defer cardCancel()
	e.deliverFinalCard(cardCtx, rec, rec.LastSummary)
	return nil
}
