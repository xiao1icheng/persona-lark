// Author: xiaolicheng
package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ErrQueueFull indicates the queued lane has reached the configured max_queue_size limit.
var ErrQueueFull = errors.New("等待队列已满")

// QueueControl holds cross-process hot-adjustable queue settings shared between Studio and Bridge.
type QueueControl struct {
	MaxConcurrent    int       `json:"max_concurrent,omitempty"`     // 1..16; 0 falls back to config.json
	DevMaxConcurrent int       `json:"dev_max_concurrent,omitempty"` // 1..16; dual-lane dev pool override
	OpsMaxConcurrent int       `json:"ops_max_concurrent,omitempty"` // 1..16; dual-lane ops pool override
	MaxQueueSize     int       `json:"max_queue_size,omitempty"`     // 0 = unlimited; 1..200
	Paused           bool      `json:"paused,omitempty"`             // true freezes dispatching queued tasks
	SerializeSameCWD *bool     `json:"serialize_same_cwd,omitempty"` // nil falls back to config.json notifications.serialize_same_cwd
	UpdatedAt        time.Time `json:"updated_at,omitempty"`
}

// NormalizeLane coerces lane into "ops" or "dev" (default "dev").
func NormalizeLane(lane string) string {
	switch strings.ToLower(strings.TrimSpace(lane)) {
	case "ops", "biz", "fast":
		return "ops"
	default:
		return "dev"
	}
}

// EffectiveSerializeSameCWD returns the active same-CWD write serialization flag,
// falling back to cfgDefault when QueueControl has not explicitly overridden it.
func (c QueueControl) EffectiveSerializeSameCWD(cfgDefault bool) bool {
	if c.SerializeSameCWD != nil {
		return *c.SerializeSameCWD
	}
	return cfgDefault
}

// QueueSnapshot is a grouped view of all kanban columns plus live queue control settings.
type QueueSnapshot struct {
	Control  QueueControl `json:"control"`
	Backlog  []TaskRecord `json:"backlog"`
	Queued   []TaskRecord `json:"queued"`
	Running  []TaskRecord `json:"running"`
	Waiting  []TaskRecord `json:"waiting"`
	Finished []TaskRecord `json:"finished"`
}

// TaskMutation carries optional payload fields for queue task actions.
type TaskMutation struct {
	Title        string
	Prompt       string
	CWD          string
	Role         string
	RoleHandle   string
	ReadOnly     *bool
	Priority     string
	MaxQueueSize int
}

// NormalizePriority coerces priority into P0, P1, or P2 (default P1).
func NormalizePriority(p string) string {
	switch strings.ToUpper(strings.TrimSpace(p)) {
	case "P0", "HIGH", "URGENT":
		return "P0"
	case "P2", "LOW":
		return "P2"
	default:
		return "P1"
	}
}

// PriorityRank orders P0 < P1 < P2.
func PriorityRank(p string) int {
	switch NormalizePriority(p) {
	case "P0":
		return 0
	case "P2":
		return 2
	default:
		return 1
	}
}

func sortPendingTasks(items []TaskRecord) {
	sort.Slice(items, func(i, j int) bool {
		ri, rj := PriorityRank(items[i].Priority), PriorityRank(items[j].Priority)
		if ri != rj {
			return ri < rj
		}
		if items[i].Order != items[j].Order {
			if items[i].Order == 0 {
				return false
			}
			if items[j].Order == 0 {
				return true
			}
			return items[i].Order < items[j].Order
		}
		if !items[i].CreatedAt.Equal(items[j].CreatedAt) {
			return items[i].CreatedAt.Before(items[j].CreatedAt)
		}
		return items[i].TaskID < items[j].TaskID
	})
}

func newQueueTaskID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "tsk_" + hex.EncodeToString(b)
}

// Revision returns the current monotonic state revision.
func (s *Store) Revision() int64 {
	var rev int64
	s.withReadLock(func() {
		rev = s.data.Revision
	})
	return rev
}

// GetQueueControl returns persisted queue settings with fallback defaults applied.
func (s *Store) GetQueueControl(defaultMaxConc, defaultMaxQueue int) QueueControl {
	if defaultMaxConc < 1 || defaultMaxConc > 16 {
		defaultMaxConc = 3
	}
	if defaultMaxQueue < 0 || defaultMaxQueue > 200 {
		defaultMaxQueue = 0
	}
	out := QueueControl{
		MaxConcurrent: defaultMaxConc,
		MaxQueueSize:  defaultMaxQueue,
	}
	s.withReadLock(func() {
		if s.data.QueueControl != nil {
			qc := *s.data.QueueControl
			if qc.MaxConcurrent >= 1 && qc.MaxConcurrent <= 16 {
				out.MaxConcurrent = qc.MaxConcurrent
			}
			if qc.DevMaxConcurrent >= 1 && qc.DevMaxConcurrent <= 16 {
				out.DevMaxConcurrent = qc.DevMaxConcurrent
			}
			if qc.OpsMaxConcurrent >= 1 && qc.OpsMaxConcurrent <= 16 {
				out.OpsMaxConcurrent = qc.OpsMaxConcurrent
			}
			if qc.MaxQueueSize >= 0 && qc.MaxQueueSize <= 200 {
				out.MaxQueueSize = qc.MaxQueueSize
			}
			out.Paused = qc.Paused
			if qc.SerializeSameCWD != nil {
				v := *qc.SerializeSameCWD
				out.SerializeSameCWD = &v
			}
			out.UpdatedAt = qc.UpdatedAt
		}
	})
	return out
}

// UpdateQueueControl atomically updates hot-adjustable queue settings while preserving SerializeSameCWD.
func (s *Store) UpdateQueueControl(defaultMaxConc, defaultMaxQueue int, maxConc, maxQueue *int, paused *bool) (QueueControl, error) {
	return s.UpdateQueueControlWithCWDLock(defaultMaxConc, defaultMaxQueue, maxConc, maxQueue, paused, nil)
}

// UpdateQueueControlWithCWDLock atomically updates hot-adjustable queue settings including SerializeSameCWD.
func (s *Store) UpdateQueueControlWithCWDLock(defaultMaxConc, defaultMaxQueue int, maxConc, maxQueue *int, paused, serializeSameCWD *bool) (QueueControl, error) {
	if maxConc != nil && (*maxConc < 1 || *maxConc > 16) {
		return QueueControl{}, errors.New("同时执行并发数必须在 1 到 16 之间")
	}
	if maxQueue != nil && (*maxQueue < 0 || *maxQueue > 200) {
		return QueueControl{}, errors.New("等待队列上限必须在 0（不限）到 200 之间")
	}
	if defaultMaxConc < 1 || defaultMaxConc > 16 {
		defaultMaxConc = 3
	}
	if defaultMaxQueue < 0 || defaultMaxQueue > 200 {
		defaultMaxQueue = 0
	}
	var result QueueControl
	err := s.withWriteLock(func() (bool, error) {
		cur := QueueControl{
			MaxConcurrent: defaultMaxConc,
			MaxQueueSize:  defaultMaxQueue,
		}
		if s.data.QueueControl != nil {
			qc := *s.data.QueueControl
			if qc.MaxConcurrent >= 1 && qc.MaxConcurrent <= 16 {
				cur.MaxConcurrent = qc.MaxConcurrent
			}
			if qc.DevMaxConcurrent >= 1 && qc.DevMaxConcurrent <= 16 {
				cur.DevMaxConcurrent = qc.DevMaxConcurrent
			}
			if qc.OpsMaxConcurrent >= 1 && qc.OpsMaxConcurrent <= 16 {
				cur.OpsMaxConcurrent = qc.OpsMaxConcurrent
			}
			if qc.MaxQueueSize >= 0 && qc.MaxQueueSize <= 200 {
				cur.MaxQueueSize = qc.MaxQueueSize
			}
			cur.Paused = qc.Paused
			if qc.SerializeSameCWD != nil {
				v := *qc.SerializeSameCWD
				cur.SerializeSameCWD = &v
			}
		}
		if maxConc != nil {
			cur.MaxConcurrent = *maxConc
		}
		if maxQueue != nil {
			cur.MaxQueueSize = *maxQueue
		}
		if paused != nil {
			cur.Paused = *paused
		}
		if serializeSameCWD != nil {
			v := *serializeSameCWD
			cur.SerializeSameCWD = &v
		}
		cur.UpdatedAt = time.Now().UTC()
		s.data.QueueControl = &cur
		result = cur
		if cur.SerializeSameCWD != nil {
			v := *cur.SerializeSameCWD
			result.SerializeSameCWD = &v
		}
		return true, nil
	})
	return result, err
}

// UpdateLaneConcurrency atomically hot-adjusts per-lane concurrency limits (1..16) without altering other flags.
func (s *Store) UpdateLaneConcurrency(defaultMaxConc, defaultMaxQueue int, devConc, opsConc *int) (QueueControl, error) {
	if devConc != nil && (*devConc < 1 || *devConc > 16) {
		return QueueControl{}, errors.New("研发池并发数必须在 1 到 16 之间")
	}
	if opsConc != nil && (*opsConc < 1 || *opsConc > 16) {
		return QueueControl{}, errors.New("业务快车道并发数必须在 1 到 16 之间")
	}
	if defaultMaxConc < 1 || defaultMaxConc > 16 {
		defaultMaxConc = 3
	}
	if defaultMaxQueue < 0 || defaultMaxQueue > 200 {
		defaultMaxQueue = 0
	}
	var result QueueControl
	err := s.withWriteLock(func() (bool, error) {
		cur := QueueControl{
			MaxConcurrent: defaultMaxConc,
			MaxQueueSize:  defaultMaxQueue,
		}
		if s.data.QueueControl != nil {
			qc := *s.data.QueueControl
			if qc.MaxConcurrent >= 1 && qc.MaxConcurrent <= 16 {
				cur.MaxConcurrent = qc.MaxConcurrent
			}
			if qc.DevMaxConcurrent >= 1 && qc.DevMaxConcurrent <= 16 {
				cur.DevMaxConcurrent = qc.DevMaxConcurrent
			}
			if qc.OpsMaxConcurrent >= 1 && qc.OpsMaxConcurrent <= 16 {
				cur.OpsMaxConcurrent = qc.OpsMaxConcurrent
			}
			if qc.MaxQueueSize >= 0 && qc.MaxQueueSize <= 200 {
				cur.MaxQueueSize = qc.MaxQueueSize
			}
			cur.Paused = qc.Paused
			if qc.SerializeSameCWD != nil {
				v := *qc.SerializeSameCWD
				cur.SerializeSameCWD = &v
			}
		}
		if devConc != nil {
			cur.DevMaxConcurrent = *devConc
		}
		if opsConc != nil {
			cur.OpsMaxConcurrent = *opsConc
		}
		cur.UpdatedAt = time.Now().UTC()
		s.data.QueueControl = &cur
		result = cur
		if cur.SerializeSameCWD != nil {
			v := *cur.SerializeSameCWD
			result.SerializeSameCWD = &v
		}
		return true, nil
	})
	return result, err
}

func (s *Store) queuedCountLocked() int {
	n := 0
	for _, t := range s.data.Tasks {
		if t.Status == "queued" {
			n++
		}
	}
	return n
}

func (s *Store) nextOrderLocked() int64 {
	var maxOrd int64
	for _, t := range s.data.Tasks {
		if t.Order > maxOrd {
			maxOrd = t.Order
		}
	}
	if maxOrd <= 0 {
		return 1000
	}
	return maxOrd + 100
}

func (s *Store) minOrderForStatusLocked(status string) int64 {
	var minOrd int64
	found := false
	for _, t := range s.data.Tasks {
		if t.Status != status || t.Order == 0 {
			continue
		}
		if !found || t.Order < minOrd {
			minOrd = t.Order
			found = true
		}
	}
	if !found {
		return 1000
	}
	return minOrd
}

// CreateQueuedTask atomically inserts a new task into "queued" or "backlog".
// When target is "queued" and maxQueueSize > 0 is already reached, the task is safely parked
// into "backlog" instead of being dropped, and overflowedToBacklog returns true.
func (s *Store) CreateQueuedTask(rec TaskRecord, maxQueueSize int) (created TaskRecord, overflowedToBacklog bool, err error) {
	err = s.withWriteLock(func() (bool, error) {
		now := time.Now()
		if strings.TrimSpace(rec.TaskID) == "" {
			rec.TaskID = newQueueTaskID()
		}
		rec.Priority = NormalizePriority(rec.Priority)
		if rec.Status != "backlog" {
			rec.Status = "queued"
		}
		effectiveCap := maxQueueSize
		if s.data.QueueControl != nil && s.data.QueueControl.MaxQueueSize >= 0 {
			effectiveCap = s.data.QueueControl.MaxQueueSize
		}
		if rec.Status == "queued" && effectiveCap > 0 && s.queuedCountLocked() >= effectiveCap {
			rec.Status = "backlog"
			rec.CurrentStep = fmt.Sprintf("等待队列已满（上限 %d），已自动转入暂存区", effectiveCap)
			overflowedToBacklog = true
		}
		if rec.Order == 0 {
			rec.Order = s.nextOrderLocked()
		}
		if rec.CreatedAt.IsZero() {
			rec.CreatedAt = now
		}
		rec.UpdatedAt = now
		rec.CancelRequested = false
		s.data.Tasks[rec.TaskID] = rec
		created = rec
		return true, nil
	})
	return created, overflowedToBacklog, err
}

// ListQueuedTasksSorted returns all queued tasks ordered by Priority -> Order -> CreatedAt.
func (s *Store) ListQueuedTasksSorted() []TaskRecord {
	var out []TaskRecord
	s.withReadLock(func() {
		out = make([]TaskRecord, 0)
		for _, t := range s.data.Tasks {
			if t.Status == "queued" {
				t.Priority = NormalizePriority(t.Priority)
				out = append(out, t)
			}
		}
		sortPendingTasks(out)
		for i := range out {
			out[i].QueuePos = i + 1
		}
	})
	return out
}

// GetQueueSnapshot returns grouped kanban columns and effective queue control settings.
func (s *Store) GetQueueSnapshot(defaultMaxConc, defaultMaxQueue, finishedLimit int) QueueSnapshot {
	if finishedLimit <= 0 {
		finishedLimit = 50
	}
	ctrl := s.GetQueueControl(defaultMaxConc, defaultMaxQueue)
	snap := QueueSnapshot{
		Control:  ctrl,
		Backlog:  []TaskRecord{},
		Queued:   []TaskRecord{},
		Running:  []TaskRecord{},
		Waiting:  []TaskRecord{},
		Finished: []TaskRecord{},
	}
	s.withReadLock(func() {
		for _, t := range s.data.Tasks {
			t.Priority = NormalizePriority(t.Priority)
			switch t.Status {
			case "backlog":
				snap.Backlog = append(snap.Backlog, t)
			case "queued":
				snap.Queued = append(snap.Queued, t)
			case "running":
				snap.Running = append(snap.Running, t)
			case "waiting":
				snap.Waiting = append(snap.Waiting, t)
			default:
				snap.Finished = append(snap.Finished, t)
			}
		}
		sortPendingTasks(snap.Backlog)
		sortPendingTasks(snap.Queued)
		for i := range snap.Queued {
			snap.Queued[i].QueuePos = i + 1
		}
		sort.Slice(snap.Running, func(i, j int) bool { return snap.Running[i].UpdatedAt.After(snap.Running[j].UpdatedAt) })
		sort.Slice(snap.Waiting, func(i, j int) bool { return snap.Waiting[i].UpdatedAt.After(snap.Waiting[j].UpdatedAt) })
		sort.Slice(snap.Finished, func(i, j int) bool { return snap.Finished[i].UpdatedAt.After(snap.Finished[j].UpdatedAt) })
		if len(snap.Finished) > finishedLimit {
			snap.Finished = snap.Finished[:finishedLimit]
		}
	})
	return snap
}

// MutateQueueTask performs atomic kanban mutations on a single task.
func (s *Store) MutateQueueTask(taskID, action string, opts TaskMutation) (TaskRecord, error) {
	taskID = strings.TrimSpace(taskID)
	action = strings.ToLower(strings.TrimSpace(action))
	if taskID == "" {
		return TaskRecord{}, errors.New("缺少任务 ID")
	}
	var updated TaskRecord
	err := s.withWriteLock(func() (bool, error) {
		t, ok := s.data.Tasks[taskID]
		if !ok {
			return false, errors.New("未找到对应任务")
		}
		now := time.Now()
		t.Priority = NormalizePriority(t.Priority)
		effectiveCap := opts.MaxQueueSize
		if s.data.QueueControl != nil && s.data.QueueControl.MaxQueueSize >= 0 {
			effectiveCap = s.data.QueueControl.MaxQueueSize
		}

		switch action {
		case "enqueue":
			if t.Status != "backlog" {
				return false, fmt.Errorf("当前状态（%s）无法直接入队", t.Status)
			}
			if effectiveCap > 0 && s.queuedCountLocked() >= effectiveCap {
				return false, fmt.Errorf("%w（当前上限 %d 条，请调大上限或等待空位）", ErrQueueFull, effectiveCap)
			}
			t.Status = "queued"
			t.CancelRequested = false
			if t.Order == 0 {
				t.Order = s.nextOrderLocked()
			}
			t.CurrentStep = "已加入排队队列，等待空闲槽位开工"

		case "defer":
			if t.Status != "queued" {
				return false, fmt.Errorf("仅排队中的任务可放回暂存区（当前：%s）", t.Status)
			}
			t.Status = "backlog"
			t.QueuePos = 0
			t.CurrentStep = "已放回暂存区，待手动入队"

		case "move_top":
			if t.Status != "queued" && t.Status != "backlog" {
				return false, fmt.Errorf("仅暂存或排队任务支持置顶（当前：%s）", t.Status)
			}
			t.Priority = "P0"
			t.Order = s.minOrderForStatusLocked(t.Status) - 100

		case "move_up", "move_down":
			if t.Status != "queued" && t.Status != "backlog" {
				return false, fmt.Errorf("仅暂存或排队任务支持排序（当前：%s）", t.Status)
			}
			// Build normalized order across all tasks in this column so adjacent swaps always move visibly.
			var peers []TaskRecord
			for _, item := range s.data.Tasks {
				if item.Status == t.Status {
					item.Priority = NormalizePriority(item.Priority)
					peers = append(peers, item)
				}
			}
			sortPendingTasks(peers)
			idx := -1
			for i, item := range peers {
				if item.TaskID == taskID {
					idx = i
					break
				}
			}
			if idx < 0 {
				return false, errors.New("未找到对应任务")
			}
			targetIdx := idx - 1
			if action == "move_down" {
				targetIdx = idx + 1
			}
			if targetIdx < 0 || targetIdx >= len(peers) {
				updated = t
				return false, nil
			}
			// Align priority with neighbor when crossing priority boundary, then assign clean sequential orders.
			peers[idx].Priority = peers[targetIdx].Priority
			peers[idx], peers[targetIdx] = peers[targetIdx], peers[idx]
			for i := range peers {
				peers[i].Order = int64((i + 1) * 100)
				if peers[i].TaskID == taskID {
					peers[i].UpdatedAt = now
					t = peers[i]
				}
				s.data.Tasks[peers[i].TaskID] = peers[i]
			}
			updated = t
			return true, nil

		case "set_priority":
			if t.Status != "queued" && t.Status != "backlog" {
				return false, fmt.Errorf("仅暂存或排队任务可改优先级（当前：%s）", t.Status)
			}
			t.Priority = NormalizePriority(opts.Priority)

		case "edit":
			if t.Status != "queued" && t.Status != "backlog" {
				return false, fmt.Errorf("仅暂存或排队任务可编辑（当前：%s）", t.Status)
			}
			if strings.TrimSpace(opts.Title) != "" {
				t.Title = strings.TrimSpace(opts.Title)
			}
			if strings.TrimSpace(opts.Prompt) != "" {
				t.Prompt = strings.TrimSpace(opts.Prompt)
			}
			if strings.TrimSpace(opts.CWD) != "" {
				t.CWD = strings.TrimSpace(opts.CWD)
			}
			if strings.TrimSpace(opts.Role) != "" {
				t.Role = strings.TrimSpace(opts.Role)
			}
			if opts.RoleHandle != "" || strings.TrimSpace(opts.Role) == "main" {
				t.RoleHandle = strings.TrimSpace(opts.RoleHandle)
			}
			if opts.ReadOnly != nil {
				t.ReadOnly = *opts.ReadOnly
			}
			if strings.TrimSpace(opts.Priority) != "" {
				t.Priority = NormalizePriority(opts.Priority)
			}

		case "cancel", "stop":
			switch t.Status {
			case "backlog", "queued":
				t.Status = "stopped"
				t.QueuePos = 0
				t.CancelRequested = false
				t.CurrentStep = ""
				t.LastSummary = "已在任务队列看板中取消"
			case "running", "waiting":
				t.CancelRequested = true
				t.CurrentStep = "正在请求停止执行…"
			default:
				return false, fmt.Errorf("当前状态（%s）无需停止", t.Status)
			}

		case "retry":
			if t.Status == "running" || t.Status == "waiting" || t.Status == "queued" {
				return false, fmt.Errorf("当前状态（%s）不可重试", t.Status)
			}
			if strings.TrimSpace(t.Prompt) == "" {
				t.Prompt = strings.TrimSpace(t.Title)
			}
			if strings.TrimSpace(t.Prompt) == "" {
				return false, errors.New("该历史任务缺少执行指令，无法自动重试")
			}
			if effectiveCap > 0 && s.queuedCountLocked() >= effectiveCap {
				t.Status = "backlog"
				t.CurrentStep = fmt.Sprintf("等待队列已满（上限 %d），重试任务已放入暂存区", effectiveCap)
			} else {
				t.Status = "queued"
				t.CurrentStep = "已重新入队，等待空闲槽位执行"
			}
			t.Attempt++
			t.CancelRequested = false
			t.LastSummary = ""
			t.PersonaSessionID = ""
			t.PersonaMachineID = ""
			t.FreshSession = true
			t.EngineUsed = ""
			t.HandoffCount = 0
			t.HandoffHistory = nil
			t.Order = s.nextOrderLocked()

		case "delete":
			if t.Status == "running" || t.Status == "waiting" {
				return false, errors.New("执行中或待拍板任务不可直接删除，请先停止")
			}
			delete(s.data.Tasks, taskID)
			updated = t
			return true, nil

		default:
			return false, fmt.Errorf("不支持的队列操作：%s", action)
		}

		t.UpdatedAt = now
		s.data.Tasks[taskID] = t
		updated = t
		return true, nil
	})
	return updated, err
}

// StopTask claims a stop and snapshots the latest session under the same file lock.
// A zero record means another dispatcher already handled it or the request expired.
func (s *Store) StopTask(taskID, summary string, requestedOnly bool) (stopped TaskRecord, wasActive bool, err error) {
	err = s.withWriteLock(func() (bool, error) {
		t, ok := s.data.Tasks[taskID]
		if !ok || (requestedOnly && !t.CancelRequested) {
			return false, nil
		}
		wasActive = t.Status == "running" || t.Status == "waiting"
		if !wasActive && t.Status != "queued" && t.Status != "backlog" {
			return false, nil
		}
		t.Status = "stopped"
		t.QueuePos = 0
		t.CancelRequested = false
		t.CurrentStep = ""
		t.LastSummary = summary
		t.UpdatedAt = time.Now()
		s.data.Tasks[taskID] = t
		stopped = t
		return true, nil
	})
	return
}
