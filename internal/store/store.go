// Author: xiaolicheng
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrOutboxUnknownRequiresForce is returned when attempting to retry an outbox item
// in ambiguous "unknown" state without explicit owner force confirmation.
var ErrOutboxUnknownRequiresForce = errors.New("该条消息处于结果未知状态（unknown），为防重复发送禁止直接重试；请先点“回读核验”或在确认未送达后强制重发")

// ErrTaskStopped prevents a late worker from publishing a result for a stopped or retried task.
var ErrTaskStopped = errors.New("任务已停止或重新排队")

// TaskRecord tracks one delegated command-lane or queued-kanban task and its Persona session binding.
type TaskRecord struct {
	TaskID           string    `json:"task_id"`
	RootMessageID    string    `json:"root_message_id"`
	ChatID           string    `json:"chat_id"`
	ProgressCardID      string    `json:"progress_card_id,omitempty"`
	FinalCardID         string    `json:"final_card_id,omitempty"`
	CoalescedMessageIDs []string  `json:"coalesced_message_ids,omitempty"`
	FreshSession        bool      `json:"fresh_session,omitempty"`
	Title            string    `json:"title"`
	Prompt           string    `json:"prompt,omitempty"`
	CWD              string    `json:"cwd"`
	Role             string    `json:"role,omitempty"`
	RoleHandle       string    `json:"role_handle,omitempty"`
	ReadOnly         bool      `json:"read_only,omitempty"`
	Priority         string    `json:"priority,omitempty"`         // P0 | P1 | P2 (default P1)
	Order            int64     `json:"order,omitempty"`            // manual sort key (smaller runs first)
	Source           string    `json:"source,omitempty"`           // lark | studio | sidebar | vip_radar
	Attempt          uint64    `json:"attempt,omitempty"`          // incremented on retry, independent of queue order
	CancelRequested  bool      `json:"cancel_requested,omitempty"` // cross-process stop request for running/waiting tasks
	CurrentStep      string    `json:"current_step,omitempty"`
	QueuePos         int       `json:"queue_pos,omitempty"`
	PlanTotal        int       `json:"plan_total,omitempty"`
	PlanDone         int       `json:"plan_done,omitempty"`
	PersonaMachineID string    `json:"persona_machine_id,omitempty"`
	PersonaSessionID string    `json:"persona_session_id,omitempty"`
	EngineUsed           string    `json:"engine_used,omitempty"`
	HandoffCount         int       `json:"handoff_count,omitempty"`
	HandoffHistory       []string  `json:"handoff_history,omitempty"`
	DegradedFromRole     string    `json:"degraded_from_role,omitempty"`
	DegradedFromLauncher string    `json:"degraded_from_launcher,omitempty"`
	SteerFastLane        bool      `json:"steer_fast_lane,omitempty"`
	SteeredByTaskID      string    `json:"steered_by_task_id,omitempty"`
	Lane                 string    `json:"lane,omitempty"`         // "" | "dev" | "ops"
	RouteReason          string    `json:"route_reason,omitempty"` // concise lane-routing attribution
	Status               string    `json:"status"`                 // backlog | queued | running | waiting | done | error | stopped | drained | interrupted | steered
	LastSummary      string    `json:"last_summary,omitempty"`
	LastActivityAt   time.Time `json:"last_activity_at,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// TriageItem represents one triaged morning/scheduled inbox decision item.
type TriageItem struct {
	ID              string    `json:"id"`
	Category        string    `json:"category"` // resolved | active | decision
	Source          string    `json:"source"`   // group | dm | docx | tracker | alert
	Title           string    `json:"title"`
	Summary         string    `json:"summary"`
	Evidence        string    `json:"evidence,omitempty"`
	ProposedReply   string    `json:"proposed_reply,omitempty"`
	TargetChatID    string    `json:"target_chat_id,omitempty"`
	TargetMessageID string    `json:"target_message_id,omitempty"`
	VerifierMode    string    `json:"verifier_mode,omitempty"` // persona_verified | heuristic_fallback | custom
	Approved        bool      `json:"approved"`
	Executed        bool      `json:"executed"`
	Dismissed       bool      `json:"dismissed,omitempty"`
	SendState       string    `json:"send_state,omitempty"` // "" | sending | sent | unknown | failed
	LastError       string    `json:"last_error,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// CanApproveSend reports whether this triage item carries an explicit, non-fallback
// proposed reply and concrete delivery target that can safely be authorized for sending.
func (it TriageItem) CanApproveSend() bool {
	if it.Executed || it.Dismissed || it.Category == "resolved" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(it.SendState)) {
	case "sending", "unknown", "sent":
		return false
	}
	if strings.EqualFold(strings.TrimSpace(it.VerifierMode), "heuristic_fallback") {
		return false
	}
	reply := strings.TrimSpace(it.ProposedReply)
	if reply == "" {
		return false
	}
	// Block legacy hardcoded fallback templates persisted prior to this fix.
	if strings.HasPrefix(reply, "已确认【") && strings.HasSuffix(reply, "】，请按约定方案继续推进。") {
		return false
	}
	return strings.TrimSpace(it.TargetMessageID) != "" || strings.TrimSpace(it.TargetChatID) != ""
}

// TriageCardMeta records the batch counters and item IDs belonging to a sent TriageCard
// so card callbacks can re-render and PatchCard in place with live item states.
type TriageCardMeta struct {
	TotalScanned  int      `json:"total_scanned"`
	ResolvedCount int      `json:"resolved_count"`
	ActiveCount   int      `json:"active_count"`
	ItemIDs       []string `json:"item_ids"`
}

// TriageCardMetaKey returns the store KV key used to persist metadata for a triage card message.
func TriageCardMetaKey(messageID string) string {
	return "triage_card:" + strings.TrimSpace(messageID)
}

// AuditEntry logs key operational events (redacted, never secrets).
type AuditEntry struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"`
	Message string    `json:"message"`
}

// OutboxItem stores a durable outbound Lark card/message delivery with idempotency,
// post-send readback verification, and unknown-state duplicate-send protection.
type OutboxItem struct {
	ID              string         `json:"id"`
	IdempotencyKey  string         `json:"idempotency_key"`
	Lane            string         `json:"lane"` // command | digest
	Op              string         `json:"op"`   // send_card | reply_card | patch_card | send_text
	TargetID        string         `json:"target_id"`
	InThread        bool           `json:"in_thread,omitempty"`
	Card            map[string]any `json:"card,omitempty"`
	Text            string         `json:"text,omitempty"`
	PayloadHash     string         `json:"payload_hash,omitempty"`
	State           string         `json:"state"` // pending | sending | sent | verified | unknown | dead
	RemoteMessageID string         `json:"remote_message_id,omitempty"`
	Attempts        int            `json:"attempts"`
	MaxAttempts     int            `json:"max_attempts"`
	NextRetryAt     time.Time      `json:"next_retry_at"`
	LastError       string         `json:"last_error,omitempty"`
	VerifyAttempts  int            `json:"verify_attempts,omitempty"`
	VerifyError     string         `json:"verify_error,omitempty"`
	LeaderEpoch     int64          `json:"leader_epoch,omitempty"`
	DispatchGen     int64          `json:"dispatch_gen,omitempty"`
	NextVerifyAt    time.Time      `json:"next_verify_at,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
	UpdatedAt       time.Time      `json:"updated_at"`
	SentAt          *time.Time     `json:"sent_at,omitempty"`
	VerifiedAt      *time.Time     `json:"verified_at,omitempty"`
}

type snapshot struct {
	Revision     int64                 `json:"revision,omitempty"`
	Leader       LeaderLease           `json:"leader,omitempty"`
	WriteGate    *WriteGate            `json:"write_gate,omitempty"`
	QueueControl *QueueControl         `json:"queue_control,omitempty"`
	SeenEvents   map[string]int64      `json:"seen_events"`
	Tasks        map[string]TaskRecord `json:"tasks"`
	TriageItems  map[string]TriageItem `json:"triage_items"`
	Outbox       map[string]OutboxItem `json:"outbox,omitempty"`
	KV           map[string]string     `json:"kv"`
	Audit        []AuditEntry          `json:"audit"`
}

func emptySnapshot() snapshot {
	return snapshot{
		SeenEvents:  map[string]int64{},
		Tasks:       map[string]TaskRecord{},
		TriageItems: map[string]TriageItem{},
		Outbox:      map[string]OutboxItem{},
		KV:          map[string]string{},
		Audit:       []AuditEntry{},
	}
}

func ensureMaps(d *snapshot) {
	if d.SeenEvents == nil {
		d.SeenEvents = map[string]int64{}
	}
	if d.Tasks == nil {
		d.Tasks = map[string]TaskRecord{}
	}
	if d.TriageItems == nil {
		d.TriageItems = map[string]TriageItem{}
	}
	if d.Outbox == nil {
		d.Outbox = map[string]OutboxItem{}
	}
	if d.KV == nil {
		d.KV = map[string]string{}
	}
}

// Store is a lightweight, zero-CGO transactional state store persisted atomically on disk
// with cross-process advisory file locking (flock) and automatic dirty-file reload.
type Store struct {
	mu          sync.Mutex
	journalMu   sync.Mutex
	path        string
	lockPath    string
	data        snapshot
	lastModNano int64
	lastSize    int64
	loaded      bool
}

// Open loads or creates the state file at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		path:     path,
		lockPath: path + ".lock",
		data:     emptySnapshot(),
	}
	if err := s.withReadLockErr(func() error { return nil }); err != nil {
		return nil, err
	}
	return s, nil
}

// Path returns the underlying state file path.
func (s *Store) Path() string {
	return s.path
}

func (s *Store) withReadLock(fn func()) {
	_ = s.withReadLockErr(func() error {
		fn()
		return nil
	})
}

func (s *Store) withReadLockErr(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	lf, err := lockFile(s.lockPath, false)
	if err == nil {
		defer unlockFile(lf)
	}
	if reloadErr := s.reloadIfChangedLocked(); reloadErr != nil {
		return reloadErr
	}
	return fn()
}

func (s *Store) withWriteLock(fn func() (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	lf, err := lockFile(s.lockPath, true)
	if err != nil {
		return fmt.Errorf("acquire store lock: %w", err)
	}
	defer unlockFile(lf)
	// Always reload from disk under exclusive flock before mutating so even
	// same-tick, same-byte-length writes from another process are never clobbered.
	if reloadErr := s.reloadLocked(true); reloadErr != nil {
		return reloadErr
	}
	dirty, err := fn()
	if err != nil {
		return err
	}
	if dirty {
		if err := s.flushLocked(); err != nil {
			// The atomic rename did not happen. Discard the uncommitted in-memory mutation.
			s.loaded = false
			return errors.Join(err, s.reloadLocked(true))
		}
	}
	return nil
}

func (s *Store) reloadIfChangedLocked() error {
	return s.reloadLocked(false)
}

func (s *Store) reloadLocked(force bool) error {
	fi, err := os.Stat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if !s.loaded {
				s.data = emptySnapshot()
				s.loaded = true
			}
			return nil
		}
		return err
	}
	modNano := fi.ModTime().UnixNano()
	sz := fi.Size()
	if !force && s.loaded && modNano == s.lastModNano && sz == s.lastSize {
		return nil
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	next := emptySnapshot()
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &next); err != nil {
			return err
		}
		ensureMaps(&next)
	}
	s.data = next
	s.lastModNano = modNano
	s.lastSize = sz
	s.loaded = true
	return nil
}

// ComputeOutboxPayloadHash returns a stable SHA-256 fingerprint of an outbound payload.
func ComputeOutboxPayloadHash(op, targetID string, card map[string]any, text string) string {
	b, _ := json.Marshal(map[string]any{
		"op":     op,
		"target": targetID,
		"card":   card,
		"text":   text,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// HasSeenEvent checks read-only whether an event/message ID has already been recorded.
func (s *Store) HasSeenEvent(eventID string) bool {
	if eventID == "" {
		return false
	}
	var exists bool
	s.withReadLock(func() {
		_, exists = s.data.SeenEvents[eventID]
	})
	return exists
}

// MarkEventOnce atomically checks and marks an event ID for deduplication.
// Returns true if this event is new and was recorded; false if already seen.
func (s *Store) MarkEventOnce(eventID string) (bool, error) {
	if eventID == "" {
		return false, errors.New("empty eventID")
	}
	created := false
	err := s.withWriteLock(func() (bool, error) {
		if _, exists := s.data.SeenEvents[eventID]; exists {
			return false, nil
		}
		now := time.Now().Unix()
		s.data.SeenEvents[eventID] = now
		if len(s.data.SeenEvents) > 5000 {
			cutoff := now - 7*86400
			for k, ts := range s.data.SeenEvents {
				if ts < cutoff {
					delete(s.data.SeenEvents, k)
				}
			}
		}
		created = true
		return true, nil
	})
	return created, err
}

// UpsertTask merges worker updates with queue decisions and card IDs under the file lock.
func (s *Store) UpsertTask(t TaskRecord) error {
	return s.withWriteLock(func() (bool, error) {
		if prev, exists := s.data.Tasks[t.TaskID]; exists {
			if prev.Status == "steered" && t.Status != "steered" {
				return false, errors.New("任务已被纠偏")
			}
			// Only the stop handler's own current snapshot can add its interrupt receipt.
			if prev.Attempt != t.Attempt || (prev.Status == "stopped" && (t.Status != "stopped" || !t.UpdatedAt.Equal(prev.UpdatedAt))) {
				return false, ErrTaskStopped
			}
			// Studio owns the pending stop. Merge a late session binding so the
			// dispatcher can interrupt it, but never let a result bury the request.
			if prev.CancelRequested && t.Status != "steered" {
				if t.Status != "running" && t.Status != "waiting" {
					return false, ErrTaskStopped
				}
				t.CancelRequested = true
				t.CurrentStep = prev.CurrentStep
			}
			if t.ProgressCardID == "" && prev.ProgressCardID != "" {
				t.ProgressCardID = prev.ProgressCardID
			}
			if t.FinalCardID == "" && prev.FinalCardID != "" {
				t.FinalCardID = prev.FinalCardID
			}
		}
		if t.CreatedAt.IsZero() {
			t.CreatedAt = time.Now()
		}
		t.UpdatedAt = time.Now()
		s.data.Tasks[t.TaskID] = t
		s.pruneTerminalTasksLocked(200)
		return true, nil
	})
}

func (s *Store) pruneTerminalTasksLocked(keep int) {
	if keep <= 0 || len(s.data.Tasks) <= keep {
		return
	}
	var terminal []TaskRecord
	for _, t := range s.data.Tasks {
		switch t.Status {
		case "queued", "running", "waiting", "backlog":
			continue
		default:
			terminal = append(terminal, t)
		}
	}
	if len(terminal) <= keep {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].UpdatedAt.After(terminal[j].UpdatedAt)
	})
	for _, old := range terminal[keep:] {
		delete(s.data.Tasks, old.TaskID)
	}
}

func (s *Store) pruneTerminalOutboxLocked(keep int) {
	if keep <= 0 || len(s.data.Outbox) <= keep {
		return
	}
	var terminal []OutboxItem
	for _, it := range s.data.Outbox {
		if it.State == "verified" || it.State == "sent" || it.State == "cancelled" {
			terminal = append(terminal, it)
		}
	}
	if len(terminal) <= keep {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].UpdatedAt.After(terminal[j].UpdatedAt)
	})
	for _, old := range terminal[keep:] {
		delete(s.data.Outbox, old.ID)
	}
}

// SetTaskCardIDs atomically records non-empty ProgressCardID / FinalCardID on an existing task
// without overwriting any concurrent status or summary updates.
func (s *Store) SetTaskCardIDs(taskID, progressCardID, finalCardID string) error {
	if taskID == "" || (progressCardID == "" && finalCardID == "") {
		return nil
	}
	return s.withWriteLock(func() (bool, error) {
		t, ok := s.data.Tasks[taskID]
		if !ok {
			return false, nil
		}
		changed := false
		if progressCardID != "" && t.ProgressCardID != progressCardID {
			t.ProgressCardID = progressCardID
			changed = true
		}
		if finalCardID != "" && t.FinalCardID != finalCardID {
			t.FinalCardID = finalCardID
			changed = true
		}
		if !changed {
			return false, nil
		}
		t.UpdatedAt = time.Now()
		s.data.Tasks[taskID] = t
		return true, nil
	})
}

// GetTask returns a task by ID.
func (s *Store) GetTask(taskID string) (TaskRecord, bool) {
	var t TaskRecord
	var ok bool
	s.withReadLock(func() {
		t, ok = s.data.Tasks[taskID]
	})
	return t, ok
}

// FindTaskByRootMessage follows the newest task in a thread, preferring tasks that already
// hold a bound PersonaSessionID so a queued follow-up never masks an established session,
// while never crossing backwards past a FreshSession (/new) reset boundary.
func (s *Store) FindTaskByRootMessage(rootID string) (TaskRecord, bool) {
	if rootID == "" {
		return TaskRecord{}, false
	}
	var bestWithSess, bestAny TaskRecord
	var okSess, okAny bool
	s.withReadLock(func() {
		var freshCutoff time.Time
		for _, t := range s.data.Tasks {
			if t.RootMessageID == rootID && t.FreshSession && t.CreatedAt.After(freshCutoff) {
				freshCutoff = t.CreatedAt
			}
		}
		for _, t := range s.data.Tasks {
			if t.RootMessageID != rootID {
				continue
			}
			if !okAny || t.CreatedAt.After(bestAny.CreatedAt) {
				bestAny = t
				okAny = true
			}
			if !freshCutoff.IsZero() && t.CreatedAt.Before(freshCutoff) {
				continue
			}
			if t.PersonaSessionID != "" && (!okSess || t.CreatedAt.After(bestWithSess.CreatedAt)) {
				bestWithSess = t
				okSess = true
			}
		}
	})
	if okSess {
		return bestWithSess, true
	}
	return bestAny, okAny
}

// FindTaskByMessageOrCard locates the thread task by rootID first, falling back to matching
// replyToID against a task's RootMessageID, CoalescedMessageIDs, ProgressCardID, or FinalCardID
// so replying to any message in a coalesced burst or a completion card continues the same session.
func (s *Store) FindTaskByMessageOrCard(rootID, replyToID string) (TaskRecord, bool) {
	if rec, ok := s.FindTaskByRootMessage(rootID); ok {
		return rec, true
	}
	candidates := make([]string, 0, 2)
	if rootID != "" {
		candidates = append(candidates, rootID)
	}
	if replyToID != "" && replyToID != rootID {
		candidates = append(candidates, replyToID)
	}
	if len(candidates) == 0 {
		return TaskRecord{}, false
	}
	matchesID := func(t TaskRecord, id string) bool {
		if t.RootMessageID == id || t.ProgressCardID == id || t.FinalCardID == id {
			return true
		}
		for _, cmid := range t.CoalescedMessageIDs {
			if cmid == id {
				return true
			}
		}
		return false
	}
	var fallback TaskRecord
	var okFallback bool
	s.withReadLock(func() {
		for _, t := range s.data.Tasks {
			matched := false
			for _, cid := range candidates {
				if matchesID(t, cid) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			if !okFallback || t.CreatedAt.After(fallback.CreatedAt) {
				fallback = t
				okFallback = true
			}
		}
	})
	if !okFallback {
		return TaskRecord{}, false
	}
	if fallback.RootMessageID != "" {
		if rec, ok := s.FindTaskByRootMessage(fallback.RootMessageID); ok {
			return rec, true
		}
	}
	return fallback, true
}

// FindLatestSessionForThread returns the newest prior task in the same thread that already has a
// bound Persona session, used right before execution starts to eliminate enqueue-time session races.
// It never crosses backwards past an explicit FreshSession (/new) reset boundary.
func (s *Store) FindLatestSessionForThread(rootID, excludeTaskID string, maxCreatedAt time.Time) (TaskRecord, bool) {
	if rootID == "" {
		return TaskRecord{}, false
	}
	var found TaskRecord
	var ok bool
	s.withReadLock(func() {
		var freshCutoff time.Time
		for _, t := range s.data.Tasks {
			if t.RootMessageID != rootID || !t.FreshSession {
				continue
			}
			if !maxCreatedAt.IsZero() && t.CreatedAt.After(maxCreatedAt) {
				continue
			}
			if t.CreatedAt.After(freshCutoff) {
				freshCutoff = t.CreatedAt
			}
		}
		for _, t := range s.data.Tasks {
			if t.RootMessageID != rootID || t.TaskID == excludeTaskID {
				continue
			}
			if t.PersonaSessionID == "" || t.PersonaMachineID == "" {
				continue
			}
			if !maxCreatedAt.IsZero() && t.CreatedAt.After(maxCreatedAt) {
				continue
			}
			if !freshCutoff.IsZero() && t.CreatedAt.Before(freshCutoff) {
				continue
			}
			if !ok || t.CreatedAt.After(found.CreatedAt) {
				found = t
				ok = true
			}
		}
	})
	return found, ok
}

// ListTasks returns tasks sorted newest first.
func (s *Store) ListTasks(limit int) []TaskRecord {
	var out []TaskRecord
	s.withReadLock(func() {
		out = make([]TaskRecord, 0, len(s.data.Tasks))
		for _, t := range s.data.Tasks {
			out = append(out, t)
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		})
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
	})
	return out
}

// ListActiveTasks returns tasks currently in queued/running/waiting states sorted oldest first.
func (s *Store) ListActiveTasks() []TaskRecord {
	var out []TaskRecord
	s.withReadLock(func() {
		out = make([]TaskRecord, 0)
		for _, t := range s.data.Tasks {
			if t.Status == "queued" || t.Status == "running" || t.Status == "waiting" {
				out = append(out, t)
			}
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		})
	})
	return out
}

// ReconcileStaleTasks marks any persisted running/waiting tasks (and legacy prompt-less queued tasks)
// left over from a prior bridge process as interrupted, while preserving backlog and resumable queued tasks.
func (s *Store) ReconcileStaleTasks(reason string) []TaskRecord {
	if reason == "" {
		reason = "服务重启前未完成，已自动收口（如需继续请直接重发或在原话题追问）"
	}
	var reconciled []TaskRecord
	_ = s.withWriteLock(func() (bool, error) {
		now := time.Now()
		for id, t := range s.data.Tasks {
			legacyQueued := t.Status == "queued" && len(t.Prompt) == 0
			if t.Status == "running" || t.Status == "waiting" || legacyQueued {
				t.Status = "interrupted"
				t.CurrentStep = ""
				t.QueuePos = 0
				t.CancelRequested = false
				if t.LastSummary == "" {
					t.LastSummary = reason
				} else {
					t.LastSummary = t.LastSummary + "\n\n（" + reason + "）"
				}
				t.UpdatedAt = now
				s.data.Tasks[id] = t
				reconciled = append(reconciled, t)
			}
		}
		if len(reconciled) > 0 {
			sort.Slice(reconciled, func(i, j int) bool {
				return reconciled[i].CreatedAt.Before(reconciled[j].CreatedAt)
			})
			return true, nil
		}
		return false, nil
	})
	return reconciled
}

// UpsertTriageItem stores a triage item.
func (s *Store) UpsertTriageItem(item TriageItem) error {
	return s.withWriteLock(func() (bool, error) {
		if item.CreatedAt.IsZero() {
			item.CreatedAt = time.Now()
		}
		s.data.TriageItems[item.ID] = item
		return true, nil
	})
}

// GetTriageItem retrieves a triage item by ID.
func (s *Store) GetTriageItem(id string) (TriageItem, bool) {
	var it TriageItem
	var ok bool
	s.withReadLock(func() {
		it, ok = s.data.TriageItems[id]
	})
	return it, ok
}

// ListTriageItems returns recent triage items sorted newest first.
func (s *Store) ListTriageItems(limit int) []TriageItem {
	var out []TriageItem
	s.withReadLock(func() {
		out = make([]TriageItem, 0, len(s.data.TriageItems))
		for _, it := range s.data.TriageItems {
			out = append(out, it)
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		})
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
	})
	return out
}

const ApprovalDegradeCounts = "bridge:approval_degrade_counts"

// MutateApprovalsFenced reloads and verifies the writer in the same file lock
// as the edit and transition counters. A nil result is a fenced read.
func (s *Store) MutateApprovalsFenced(key string, epoch int64, expectedOwner string, edit func(string) (any, map[string]string, error)) error {
	return s.withWriteLock(func() (bool, error) {
		l := s.data.Leader
		if epoch < 0 || epoch != l.Epoch || epoch > 0 && (expectedOwner == "" || expectedOwner != l.OwnerID || !time.Now().Before(l.LeaseUntil)) {
			return false, ErrStaleLeaderEpoch
		}
		state, reasons, err := edit(s.data.KV[key])
		if err != nil || state == nil {
			return false, err
		}
		b, err := json.Marshal(state)
		if err != nil {
			return false, err
		}
		if string(b) == s.data.KV[key] {
			return false, nil
		}
		var prev struct {
			Items map[string]struct {
				Reason string `json:"degrade_reason"`
			} `json:"items"`
		}
		if raw := s.data.KV[key]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &prev); err != nil {
				return false, err
			}
		}
		counts := map[string]uint64{}
		if raw := s.data.KV[ApprovalDegradeCounts]; raw != "" {
			if err := json.Unmarshal([]byte(raw), &counts); err != nil || counts == nil {
				return false, errors.New("invalid approval counters")
			}
		}
		for id, reason := range reasons {
			if reason != "" && prev.Items[id].Reason != reason {
				counts[reason]++
			}
		}
		stats, err := json.Marshal(counts)
		if err != nil {
			return false, err
		}
		if epoch > 0 && !time.Now().Before(l.LeaseUntil) {
			return false, ErrStaleLeaderEpoch
		}
		s.data.KV[key], s.data.KV[ApprovalDegradeCounts] = string(b), string(stats)
		return true, nil
	})
}

// SetKV stores a string key/value pair.
func (s *Store) SetKV(k, v string) error {
	return s.withWriteLock(func() (bool, error) {
		s.data.KV[k] = v
		return true, nil
	})
}

// GetKV reads a string key/value pair.
func (s *Store) GetKV(k string) string {
	var val string
	s.withReadLock(func() {
		val = s.data.KV[k]
	})
	return val
}

// DeleteKV removes a string key/value pair if present.
func (s *Store) DeleteKV(k string) error {
	return s.withWriteLock(func() (bool, error) {
		if _, ok := s.data.KV[k]; !ok {
			return false, nil
		}
		delete(s.data.KV, k)
		return true, nil
	})
}

// ClaimScheduleSlot atomically checks and claims a daily/slot key under cross-process flock.
// Returns true iff this caller won the claim (never previously claimed for dayKey).
func (s *Store) ClaimScheduleSlot(slotID, dayKey string) (bool, error) {
	if slotID == "" || dayKey == "" {
		return false, errors.New("empty schedule slot or day key")
	}
	kvKey := "sched:last:" + slotID
	won := false
	err := s.withWriteLock(func() (bool, error) {
		if s.data.KV[kvKey] == dayKey {
			return false, nil
		}
		s.data.KV[kvKey] = dayKey
		won = true
		return true, nil
	})
	return won, err
}

// ReleaseScheduleSlot rolls back a claimed schedule slot iff it currently matches dayKey
// (used when a pre-delivery error prevents sending and catch-up retry is still desired).
func (s *Store) ReleaseScheduleSlot(slotID, dayKey string) error {
	if slotID == "" || dayKey == "" {
		return nil
	}
	kvKey := "sched:last:" + slotID
	return s.withWriteLock(func() (bool, error) {
		if s.data.KV[kvKey] != dayKey {
			return false, nil
		}
		delete(s.data.KV, kvKey)
		return true, nil
	})
}

// SetJSON serializes v into KV under cross-process lock.
func (s *Store) SetJSON(k string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.SetKV(k, string(b))
}

// GetJSON deserializes KV[k] into out. Returns false if key is absent.
func (s *Store) GetJSON(k string, out any) (bool, error) {
	raw := s.GetKV(k)
	if raw == "" {
		return false, nil
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		return true, err
	}
	return true, nil
}

// AddAudit appends a redacted operational audit event (keeping latest 300).
func (s *Store) AddAudit(kind, message string) error {
	return s.withWriteLock(func() (bool, error) {
		s.data.Audit = append(s.data.Audit, AuditEntry{
			Time:    time.Now(),
			Kind:    kind,
			Message: message,
		})
		if len(s.data.Audit) > 300 {
			s.data.Audit = s.data.Audit[len(s.data.Audit)-300:]
		}
		return true, nil
	})
}

// ListAudit returns latest audit events newest first.
func (s *Store) ListAudit(limit int) []AuditEntry {
	var out []AuditEntry
	s.withReadLock(func() {
		n := len(s.data.Audit)
		l := limit
		if l <= 0 || l > n {
			l = n
		}
		out = make([]AuditEntry, 0, l)
		for i := n - 1; i >= n-l; i-- {
			out = append(out, s.data.Audit[i])
		}
	})
	return out
}

// EnqueueOutbox durably stores a pending outbound delivery deduplicated by IdempotencyKey.
// Returns (item, created, err). If an item with the same IdempotencyKey already exists, returns it unchanged.
func (s *Store) EnqueueOutbox(item OutboxItem) (OutboxItem, bool, error) {
	if item.ID == "" {
		return OutboxItem{}, false, errors.New("empty outbox id")
	}
	if item.Op == "" || item.TargetID == "" {
		return OutboxItem{}, false, errors.New("outbox requires op and target_id")
	}
	var result OutboxItem
	created := false
	err := s.withWriteLock(func() (bool, error) {
		if item.PayloadHash == "" {
			item.PayloadHash = ComputeOutboxPayloadHash(item.Op, item.TargetID, item.Card, item.Text)
		}
		if item.IdempotencyKey != "" {
			for _, ex := range s.data.Outbox {
				if ex.IdempotencyKey == item.IdempotencyKey {
					result = ex
					if ex.PayloadHash != "" && item.PayloadHash != "" && ex.PayloadHash != item.PayloadHash {
						s.appendJournalLocked(JournalRecord{
							Event:          "idempotency_conflict",
							Epoch:          s.data.Leader.Epoch,
							OutboxID:       ex.ID,
							IdempotencyKey: ex.IdempotencyKey,
							Lane:           ex.Lane,
							Op:             ex.Op,
							TargetID:       ex.TargetID,
							State:          ex.State,
							PayloadHash:    item.PayloadHash,
							Detail:         "existing_hash=" + ex.PayloadHash + " incoming_hash=" + item.PayloadHash,
						})
						return false, ErrIdempotencyPayloadConflict
					}
					return false, nil
				}
			}
		}
		now := time.Now().UTC()
		if item.Lane == "" {
			item.Lane = "command"
		}
		if item.MaxAttempts <= 0 {
			item.MaxAttempts = 8
		}
		item.State = "pending"
		if item.CreatedAt.IsZero() {
			item.CreatedAt = now
		}
		item.UpdatedAt = now
		if item.NextRetryAt.IsZero() {
			item.NextRetryAt = now
		}
		s.data.Outbox[item.ID] = item
		s.pruneOutboxLocked(200)
		s.appendJournalLocked(JournalRecord{
			Event:          "enqueued",
			Epoch:          s.data.Leader.Epoch,
			OutboxID:       item.ID,
			IdempotencyKey: item.IdempotencyKey,
			Lane:           item.Lane,
			Op:             item.Op,
			TargetID:       item.TargetID,
			State:          item.State,
			PayloadHash:    item.PayloadHash,
		})
		result = item
		created = true
		return true, nil
	})
	return result, created, err
}

// GetOutbox retrieves an outbox item by ID.
func (s *Store) GetOutbox(id string) (OutboxItem, bool) {
	var it OutboxItem
	var ok bool
	s.withReadLock(func() {
		it, ok = s.data.Outbox[id]
	})
	return it, ok
}

// FindOutboxByKey locates an outbox entry by its IdempotencyKey.
func (s *Store) FindOutboxByKey(idemKey string) (OutboxItem, bool) {
	if idemKey == "" {
		return OutboxItem{}, false
	}
	var found OutboxItem
	var ok bool
	s.withReadLock(func() {
		for _, it := range s.data.Outbox {
			if it.IdempotencyKey == idemKey {
				found = it
				ok = true
				return
			}
		}
	})
	return found, ok
}

// DueOutbox returns pending outbox items whose NextRetryAt <= now, oldest first.
func (s *Store) DueOutbox(now time.Time, limit int) []OutboxItem {
	var out []OutboxItem
	s.withReadLock(func() {
		for _, it := range s.data.Outbox {
			if it.State == "pending" && !it.NextRetryAt.After(now) {
				out = append(out, it)
			}
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		})
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
	})
	return out
}

// ClaimOutboxSending atomically transitions a pending outbox entry into "sending" on disk
// before an external network call begins, so a mid-flight crash promotes to "unknown" instead of double-sending.
func (s *Store) ClaimOutboxSending(id string) (OutboxItem, bool, error) {
	return s.ClaimOutboxSendingFenced(id, 0)
}

// MarkOutboxSent marks an outbox item delivered (unverified or verifier unavailable).
func (s *Store) MarkOutboxSent(id string) error {
	return s.MarkOutboxSentWithID(id, "", "")
}

// MarkOutboxSentWithID marks an outbox item delivered with its remote message ID and optional verify note.
func (s *Store) MarkOutboxSentWithID(id, remoteMsgID, verifyErr string) error {
	return s.withWriteLock(func() (bool, error) {
		it, ok := s.data.Outbox[id]
		if !ok {
			return false, nil
		}
		now := time.Now().UTC()
		if it.State != "sending" {
			it.Attempts++
		}
		it.State = "sent"
		if remoteMsgID != "" {
			it.RemoteMessageID = remoteMsgID
		}
		it.LastError = ""
		it.VerifyError = verifyErr
		if verifyErr != "" {
			it.VerifyAttempts++
		}
		it.SentAt = &now
		it.UpdatedAt = now
		// Once delivered (and no retry needed), drop heavy Card 2.0 JSON payload while preserving PayloadHash and RemoteMessageID.
		it.Card = nil
		s.data.Outbox[id] = it
		s.pruneTerminalOutboxLocked(200)
		s.appendJournalLocked(JournalRecord{
			Event:           "sent",
			Epoch:           s.data.Leader.Epoch,
			OutboxID:        it.ID,
			IdempotencyKey:  it.IdempotencyKey,
			Lane:            it.Lane,
			Op:              it.Op,
			TargetID:        it.TargetID,
			RemoteMessageID: it.RemoteMessageID,
			State:           it.State,
			PayloadHash:     it.PayloadHash,
			DispatchGen:     it.DispatchGen,
			Detail:          verifyErr,
		})
		return true, nil
	})
}

// MarkOutboxVerified marks an outbox item as delivered AND confirmed via post-send readback.
func (s *Store) MarkOutboxVerified(id, remoteMsgID string) error {
	return s.withWriteLock(func() (bool, error) {
		it, ok := s.data.Outbox[id]
		if !ok {
			return false, nil
		}
		now := time.Now().UTC()
		if it.State != "sending" && it.SentAt == nil {
			it.Attempts++
		}
		it.State = "verified"
		if remoteMsgID != "" {
			it.RemoteMessageID = remoteMsgID
		}
		it.LastError = ""
		it.VerifyError = ""
		it.VerifyAttempts++
		if it.SentAt == nil {
			it.SentAt = &now
		}
		it.VerifiedAt = &now
		it.NextVerifyAt = time.Time{}
		it.UpdatedAt = now
		// Drop heavy Card 2.0 JSON payload once verified so state.json stays compact over months of operation.
		it.Card = nil
		s.data.Outbox[id] = it
		s.pruneTerminalOutboxLocked(200)
		s.appendJournalLocked(JournalRecord{
			Event:           "verified",
			Epoch:           s.data.Leader.Epoch,
			OutboxID:        it.ID,
			IdempotencyKey:  it.IdempotencyKey,
			Lane:            it.Lane,
			Op:              it.Op,
			TargetID:        it.TargetID,
			RemoteMessageID: it.RemoteMessageID,
			State:           it.State,
			PayloadHash:     it.PayloadHash,
			DispatchGen:     it.DispatchGen,
		})
		return true, nil
	})
}

// MarkOutboxUnknown freezes an outbox item in ambiguous "unknown" state so automatic retries
// never duplicate a message that may already have been accepted remotely.
func (s *Store) MarkOutboxUnknown(id, remoteMsgID, reason string) error {
	return s.withWriteLock(func() (bool, error) {
		it, ok := s.data.Outbox[id]
		if !ok {
			return false, nil
		}
		now := time.Now().UTC()
		if it.State != "sending" {
			it.Attempts++
		}
		it.State = "unknown"
		if remoteMsgID != "" {
			it.RemoteMessageID = remoteMsgID
		}
		it.LastError = reason
		it.VerifyError = reason
		it.NextVerifyAt = now.Add(5 * time.Second)
		it.UpdatedAt = now
		s.data.Outbox[id] = it
		s.appendJournalLocked(JournalRecord{
			Event:           "unknown",
			Epoch:           s.data.Leader.Epoch,
			OutboxID:        it.ID,
			IdempotencyKey:  it.IdempotencyKey,
			Lane:            it.Lane,
			Op:              it.Op,
			TargetID:        it.TargetID,
			RemoteMessageID: it.RemoteMessageID,
			State:           it.State,
			PayloadHash:     it.PayloadHash,
			DispatchGen:     it.DispatchGen,
			Detail:          reason,
		})
		return true, nil
	})
}

// ReconcileSendingOutbox promotes any crash-interrupted "sending" items to "unknown" on startup.
func (s *Store) ReconcileSendingOutbox() ([]OutboxItem, error) {
	var promoted []OutboxItem
	err := s.withWriteLock(func() (bool, error) {
		now := time.Now().UTC()
		for id, it := range s.data.Outbox {
			if it.State == "sending" {
				it.State = "unknown"
				it.LastError = "进程在发送途中中断，为防重复发卡已转为 unknown（请回读核验或确认后处理）"
				it.NextVerifyAt = now
				it.UpdatedAt = now
				s.data.Outbox[id] = it
				promoted = append(promoted, it)
				s.appendJournalLocked(JournalRecord{
					Event:           "crash_reconciled_unknown",
					Epoch:           s.data.Leader.Epoch,
					OutboxID:        it.ID,
					IdempotencyKey:  it.IdempotencyKey,
					Lane:            it.Lane,
					Op:              it.Op,
					TargetID:        it.TargetID,
					RemoteMessageID: it.RemoteMessageID,
					State:           it.State,
					PayloadHash:     it.PayloadHash,
					DispatchGen:     it.DispatchGen,
					Detail:          it.LastError,
				})
			}
		}
		return len(promoted) > 0, nil
	})
	return promoted, err
}

// MarkOutboxFailed records a failed pre-delivery attempt and schedules next retry or marks dead once MaxAttempts is reached.
func (s *Store) MarkOutboxFailed(id, errMsg string, backoff time.Duration) error {
	return s.withWriteLock(func() (bool, error) {
		it, ok := s.data.Outbox[id]
		if !ok {
			return false, nil
		}
		now := time.Now().UTC()
		if it.State != "sending" {
			it.Attempts++
		}
		it.LastError = errMsg
		it.UpdatedAt = now
		if it.MaxAttempts <= 0 {
			it.MaxAttempts = 8
		}
		if it.Attempts >= it.MaxAttempts {
			it.State = "dead"
		} else {
			it.State = "pending"
			if backoff <= 0 {
				backoff = 5 * time.Second
			}
			it.NextRetryAt = now.Add(backoff)
		}
		s.data.Outbox[id] = it
		s.appendJournalLocked(JournalRecord{
			Event:          "failed",
			Epoch:          s.data.Leader.Epoch,
			OutboxID:       it.ID,
			IdempotencyKey: it.IdempotencyKey,
			Lane:           it.Lane,
			Op:             it.Op,
			TargetID:       it.TargetID,
			State:          it.State,
			PayloadHash:    it.PayloadHash,
			DispatchGen:    it.DispatchGen,
			Detail:         errMsg,
		})
		return true, nil
	})
}

// ListOutbox returns recent outbox items newest first.
func (s *Store) ListOutbox(limit int) []OutboxItem {
	var out []OutboxItem
	s.withReadLock(func() {
		out = make([]OutboxItem, 0, len(s.data.Outbox))
		for _, it := range s.data.Outbox {
			out = append(out, it)
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		})
		if limit > 0 && len(out) > limit {
			out = out[:limit]
		}
	})
	return out
}

// PendingOutboxCount returns the number of undelivered pending outbox items.
func (s *Store) PendingOutboxCount() int {
	n := 0
	s.withReadLock(func() {
		for _, it := range s.data.Outbox {
			if it.State == "pending" {
				n++
			}
		}
	})
	return n
}

// UnknownOutboxCount returns the number of ambiguous outbox entries awaiting readback verification.
func (s *Store) UnknownOutboxCount() int {
	n := 0
	s.withReadLock(func() {
		for _, it := range s.data.Outbox {
			if it.State == "unknown" || it.State == "sending" {
				n++
			}
		}
	})
	return n
}

// RetryOutboxNow resets an outbox entry (including dead-lettered items) for immediate redelivery.
// Ambiguous "unknown" entries are blocked unless RetryOutbox(id, true) is explicitly called.
func (s *Store) RetryOutboxNow(id string) (OutboxItem, bool, error) {
	return s.RetryOutbox(id, false)
}

// RetryOutbox resets an outbox entry for immediate redelivery; force=true is required for "unknown" items.
func (s *Store) RetryOutbox(id string, force bool) (OutboxItem, bool, error) {
	var res OutboxItem
	found := false
	err := s.withWriteLock(func() (bool, error) {
		it, ok := s.data.Outbox[id]
		if !ok {
			return false, nil
		}
		found = true
		if it.State == "unknown" && !force {
			res = it
			return false, ErrOutboxUnknownRequiresForce
		}
		now := time.Now().UTC()
		it.State = "pending"
		it.NextRetryAt = now
		if it.MaxAttempts <= 0 {
			it.MaxAttempts = 8
		}
		if it.Attempts >= it.MaxAttempts {
			it.MaxAttempts = it.Attempts + 3
		}
		it.UpdatedAt = now
		s.data.Outbox[id] = it
		s.appendJournalLocked(JournalRecord{
			Event:          "retry_requested",
			Epoch:          s.data.Leader.Epoch,
			OutboxID:       it.ID,
			IdempotencyKey: it.IdempotencyKey,
			Lane:           it.Lane,
			Op:             it.Op,
			TargetID:       it.TargetID,
			State:          it.State,
			PayloadHash:    it.PayloadHash,
			Detail:         fmt.Sprintf("force=%v", force),
		})
		res = it
		return true, nil
	})
	return res, found, err
}

// DeleteOutbox permanently discards an outbox entry by ID.
func (s *Store) DeleteOutbox(id string) (bool, error) {
	found := false
	err := s.withWriteLock(func() (bool, error) {
		it, ok := s.data.Outbox[id]
		if !ok {
			return false, nil
		}
		delete(s.data.Outbox, id)
		s.appendJournalLocked(JournalRecord{
			Event:          "deleted",
			Epoch:          s.data.Leader.Epoch,
			OutboxID:       it.ID,
			IdempotencyKey: it.IdempotencyKey,
			Lane:           it.Lane,
			Op:             it.Op,
			TargetID:       it.TargetID,
			State:          "deleted",
			PayloadHash:    it.PayloadHash,
		})
		found = true
		return true, nil
	})
	return found, err
}

func (s *Store) pruneOutboxLocked(maxTerminal int) {
	var terminal []OutboxItem
	for _, it := range s.data.Outbox {
		if it.State != "pending" && it.State != "unknown" && it.State != "sending" {
			terminal = append(terminal, it)
		}
	}
	if len(terminal) <= maxTerminal {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].UpdatedAt.After(terminal[j].UpdatedAt)
	})
	for _, old := range terminal[maxTerminal:] {
		delete(s.data.Outbox, old.ID)
	}
}

func (s *Store) flushLocked() error {
	s.data.Revision++
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", s.path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if fi, err := os.Stat(s.path); err == nil {
		s.lastModNano = fi.ModTime().UnixNano()
		s.lastSize = fi.Size()
		s.loaded = true
	}
	return nil
}
