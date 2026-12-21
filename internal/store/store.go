package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// TaskRecord tracks one delegated command-lane task and its Persona session binding.
type TaskRecord struct {
	TaskID           string    `json:"task_id"`
	RootMessageID    string    `json:"root_message_id"`
	ChatID           string    `json:"chat_id"`
	ProgressCardID   string    `json:"progress_card_id,omitempty"`
	Title            string    `json:"title"`
	CWD              string    `json:"cwd"`
	Role             string    `json:"role,omitempty"`
	ReadOnly         bool      `json:"read_only,omitempty"`
	CurrentStep      string    `json:"current_step,omitempty"`
	QueuePos         int       `json:"queue_pos,omitempty"`
	PlanTotal        int       `json:"plan_total,omitempty"`
	PlanDone         int       `json:"plan_done,omitempty"`
	PersonaMachineID string    `json:"persona_machine_id,omitempty"`
	PersonaSessionID string    `json:"persona_session_id,omitempty"`
	Status           string    `json:"status"` // queued | running | waiting | done | error | stopped | drained | interrupted
	LastSummary      string    `json:"last_summary,omitempty"`
	LastActivityAt   time.Time `json:"last_activity_at,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// TriageItem represents one triaged morning/scheduled inbox decision item.
type TriageItem struct {
	ID            string    `json:"id"`
	Category      string    `json:"category"` // resolved | active | decision
	Source        string    `json:"source"`   // group | dm | docx | tracker | alert
	Title         string    `json:"title"`
	Summary       string    `json:"summary"`
	Evidence      string    `json:"evidence,omitempty"`
	ProposedReply string    `json:"proposed_reply,omitempty"`
	TargetChatID  string    `json:"target_chat_id,omitempty"`
	Approved      bool      `json:"approved"`
	Executed      bool      `json:"executed"`
	CreatedAt     time.Time `json:"created_at"`
}

// AuditEntry logs key operational events (redacted, never secrets).
type AuditEntry struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"`
	Message string    `json:"message"`
}

// OutboxItem stores a durable outbound Lark card/message delivery with idempotency and retry backoff.
type OutboxItem struct {
	ID             string         `json:"id"`
	IdempotencyKey string         `json:"idempotency_key"`
	Lane           string         `json:"lane"` // command | digest
	Op             string         `json:"op"`   // send_card | reply_card | patch_card | send_text
	TargetID       string         `json:"target_id"`
	InThread       bool           `json:"in_thread,omitempty"`
	Card           map[string]any `json:"card,omitempty"`
	Text           string         `json:"text,omitempty"`
	State          string         `json:"state"` // pending | sent | dead
	Attempts       int            `json:"attempts"`
	MaxAttempts    int            `json:"max_attempts"`
	NextRetryAt    time.Time      `json:"next_retry_at"`
	LastError      string         `json:"last_error,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
	SentAt         *time.Time     `json:"sent_at,omitempty"`
}

type snapshot struct {
	SeenEvents  map[string]int64      `json:"seen_events"`
	Tasks       map[string]TaskRecord `json:"tasks"`
	TriageItems map[string]TriageItem `json:"triage_items"`
	Outbox      map[string]OutboxItem `json:"outbox,omitempty"`
	KV          map[string]string     `json:"kv"`
	Audit       []AuditEntry          `json:"audit"`
}

// Store is a lightweight, zero-CGO transactional state store persisted atomically on disk.
type Store struct {
	mu   sync.Mutex
	path string
	data snapshot
}

// Open loads or creates the state file at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		path: path,
		data: snapshot{
			SeenEvents:  map[string]int64{},
			Tasks:       map[string]TaskRecord{},
			TriageItems: map[string]TriageItem{},
			Outbox:      map[string]OutboxItem{},
			KV:          map[string]string{},
			Audit:       []AuditEntry{},
		},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &s.data); err != nil {
			return nil, err
		}
		if s.data.SeenEvents == nil {
			s.data.SeenEvents = map[string]int64{}
		}
		if s.data.Tasks == nil {
			s.data.Tasks = map[string]TaskRecord{}
		}
		if s.data.TriageItems == nil {
			s.data.TriageItems = map[string]TriageItem{}
		}
		if s.data.Outbox == nil {
			s.data.Outbox = map[string]OutboxItem{}
		}
		if s.data.KV == nil {
			s.data.KV = map[string]string{}
		}
	}
	return s, nil
}

// MarkEventOnce atomically checks and marks an event ID for deduplication.
// Returns true if this event is new and was recorded; false if already seen.
func (s *Store) MarkEventOnce(eventID string) (bool, error) {
	if eventID == "" {
		return false, errors.New("empty eventID")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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
	return true, s.flushLocked()
}

// UpsertTask saves a task record atomically.
func (s *Store) UpsertTask(t TaskRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now()
	}
	t.UpdatedAt = time.Now()
	s.data.Tasks[t.TaskID] = t
	return s.flushLocked()
}

// GetTask returns a task by ID.
func (s *Store) GetTask(taskID string) (TaskRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.data.Tasks[taskID]
	return t, ok
}

// FindTaskByRootMessage locates a thread's task by Lark root_message_id.
func (s *Store) FindTaskByRootMessage(rootID string) (TaskRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.data.Tasks {
		if t.RootMessageID == rootID {
			return t, true
		}
	}
	return TaskRecord{}, false
}

// ListTasks returns tasks sorted newest first.
func (s *Store) ListTasks(limit int) []TaskRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TaskRecord, 0, len(s.data.Tasks))
	for _, t := range s.data.Tasks {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ListActiveTasks returns tasks currently in queued/running/waiting states sorted oldest first.
func (s *Store) ListActiveTasks() []TaskRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TaskRecord, 0)
	for _, t := range s.data.Tasks {
		if t.Status == "queued" || t.Status == "running" || t.Status == "waiting" {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// ReconcileStaleTasks marks any persisted queued/running/waiting tasks left over from a prior
// bridge process as interrupted so restarts never leave ghost active tasks behind.
func (s *Store) ReconcileStaleTasks(reason string) []TaskRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reason == "" {
		reason = "服务重启前未完成，已自动收口（如需继续请直接重发或在原话题追问）"
	}
	now := time.Now()
	reconciled := make([]TaskRecord, 0)
	for id, t := range s.data.Tasks {
		if t.Status == "queued" || t.Status == "running" || t.Status == "waiting" {
			t.Status = "interrupted"
			t.CurrentStep = ""
			t.QueuePos = 0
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
		_ = s.flushLocked()
	}
	return reconciled
}

// UpsertTriageItem stores a triage item.
func (s *Store) UpsertTriageItem(item TriageItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now()
	}
	s.data.TriageItems[item.ID] = item
	return s.flushLocked()
}

// GetTriageItem retrieves a triage item by ID.
func (s *Store) GetTriageItem(id string) (TriageItem, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.data.TriageItems[id]
	return it, ok
}

// ListTriageItems returns recent triage items sorted newest first.
func (s *Store) ListTriageItems(limit int) []TriageItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TriageItem, 0, len(s.data.TriageItems))
	for _, it := range s.data.TriageItems {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// SetKV stores a string key/value pair.
func (s *Store) SetKV(k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.KV[k] = v
	return s.flushLocked()
}

// GetKV reads a string key/value pair.
func (s *Store) GetKV(k string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.KV[k]
}

// DeleteKV removes a string key/value pair if present.
func (s *Store) DeleteKV(k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.KV[k]; !ok {
		return nil
	}
	delete(s.data.KV, k)
	return s.flushLocked()
}

// AddAudit appends a redacted operational audit event (keeping latest 300).
func (s *Store) AddAudit(kind, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Audit = append(s.data.Audit, AuditEntry{
		Time:    time.Now(),
		Kind:    kind,
		Message: message,
	})
	if len(s.data.Audit) > 300 {
		s.data.Audit = s.data.Audit[len(s.data.Audit)-300:]
	}
	return s.flushLocked()
}

// ListAudit returns latest audit events newest first.
func (s *Store) ListAudit(limit int) []AuditEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.data.Audit)
	if limit <= 0 || limit > n {
		limit = n
	}
	out := make([]AuditEntry, 0, limit)
	for i := n - 1; i >= n-limit; i-- {
		out = append(out, s.data.Audit[i])
	}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	if item.IdempotencyKey != "" {
		for _, ex := range s.data.Outbox {
			if ex.IdempotencyKey == item.IdempotencyKey {
				return ex, false, nil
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
	return item, true, s.flushLocked()
}

// DueOutbox returns pending outbox items whose NextRetryAt <= now, oldest first.
func (s *Store) DueOutbox(now time.Time, limit int) []OutboxItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []OutboxItem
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
	return out
}

// MarkOutboxSent marks an outbox item delivered.
func (s *Store) MarkOutboxSent(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.data.Outbox[id]
	if !ok {
		return nil
	}
	now := time.Now().UTC()
	it.State = "sent"
	it.Attempts++
	it.LastError = ""
	it.SentAt = &now
	it.UpdatedAt = now
	s.data.Outbox[id] = it
	return s.flushLocked()
}

// MarkOutboxFailed records a failed delivery attempt and schedules next retry or marks dead once MaxAttempts is reached.
func (s *Store) MarkOutboxFailed(id, errMsg string, backoff time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.data.Outbox[id]
	if !ok {
		return nil
	}
	now := time.Now().UTC()
	it.Attempts++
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
	return s.flushLocked()
}

// ListOutbox returns recent outbox items newest first.
func (s *Store) ListOutbox(limit int) []OutboxItem {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]OutboxItem, 0, len(s.data.Outbox))
	for _, it := range s.data.Outbox {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// PendingOutboxCount returns the number of undelivered pending outbox items.
func (s *Store) PendingOutboxCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, it := range s.data.Outbox {
		if it.State == "pending" {
			n++
		}
	}
	return n
}

// RetryOutboxNow resets an outbox entry (including dead-lettered items) so it is eligible for immediate redelivery.
func (s *Store) RetryOutboxNow(id string) (OutboxItem, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.data.Outbox[id]
	if !ok {
		return OutboxItem{}, false, nil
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
	return it, true, s.flushLocked()
}

// DeleteOutbox permanently discards an outbox entry by ID.
func (s *Store) DeleteOutbox(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.Outbox[id]; !ok {
		return false, nil
	}
	delete(s.data.Outbox, id)
	return true, s.flushLocked()
}

func (s *Store) pruneOutboxLocked(maxTerminal int) {
	var terminal []OutboxItem
	for _, it := range s.data.Outbox {
		if it.State != "pending" {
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
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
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
	return os.Rename(tmp, s.path)
}
