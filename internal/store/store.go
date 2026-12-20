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
	PersonaMachineID string    `json:"persona_machine_id,omitempty"`
	PersonaSessionID string    `json:"persona_session_id,omitempty"`
	Status           string    `json:"status"` // queued | running | waiting | done | error | stopped | drained
	LastSummary      string    `json:"last_summary,omitempty"`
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

type snapshot struct {
	SeenEvents  map[string]int64      `json:"seen_events"`
	Tasks       map[string]TaskRecord `json:"tasks"`
	TriageItems map[string]TriageItem `json:"triage_items"`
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
