// Author: xiaolicheng
package store

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Repository defines the pluggable persistence contract backed by JSON+WAL today
// and open to SQLite or other embedded engines in the future without touching domain services.
type Repository interface {
	// Event deduplication
	MarkEventOnce(eventID string) (bool, error)

	// Task lifecycle & persistent queue
	UpsertTask(t TaskRecord) error
	GetTask(taskID string) (TaskRecord, bool)
	ListTasks(limit int) []TaskRecord
	ListActiveTasks() []TaskRecord
	ListQueuedTasksSorted() []TaskRecord
	CreateQueuedTask(rec TaskRecord, maxQueueSize int) (TaskRecord, bool, error)
	ReconcileStaleTasks(reason string) []TaskRecord
	GetQueueControl(defaultMaxConc, defaultMaxQueue int) QueueControl
	UpdateQueueControl(defaultMaxConc, defaultMaxQueue int, maxConc, maxQueue *int, paused *bool) (QueueControl, error)

	// Reliable Outbox
	EnqueueOutbox(item OutboxItem) (OutboxItem, bool, error)
	GetOutbox(id string) (OutboxItem, bool)
	FindOutboxByKey(idemKey string) (OutboxItem, bool)
	DueOutbox(now time.Time, limit int) []OutboxItem
	ClaimOutboxSendingFenced(id string, expectedEpoch int64) (OutboxItem, bool, error)
	MarkOutboxSentWithID(id, remoteMsgID, verifyErr string) error
	MarkOutboxVerified(id, remoteMsgID string) error
	MarkOutboxFailed(id, lastErr string, retryAfter time.Duration) error
	MarkOutboxUnknown(id, remoteMsgID, reason string) error
	ListOutbox(limit int) []OutboxItem
	ReconcileSendingOutbox() ([]OutboxItem, error)

	// Leader Lease & Emergency Write Gate
	AcquireOrRenewLease(ownerID string, pid int, ttl time.Duration, now time.Time) (LeaderLease, bool, error)
	ReleaseLease(ownerID string) error
	CurrentLease() LeaderLease
	WriteGateStatus() WriteGate
	SetWriteGate(open bool, reason string) (WriteGate, error)

	// Triage, KV, Audit & WAL
	UpsertTriageItem(item TriageItem) error
	GetTriageItem(id string) (TriageItem, bool)
	ListTriageItems(limit int) []TriageItem
	SetKV(key, val string) error
	GetKV(key string) string
	AddAudit(kind, detail string) error
	QueryJournal(filter JournalFilter) ([]JournalRecord, error)
	VerifyJournalChain() (JournalVerifyReport, error)
}

// Compile-time assertion that the default zero-dependency JSON+WAL Store implements Repository.
var _ Repository = (*Store)(nil)

// DriverOpener opens a Repository implementation for the given path/DSN.
type DriverOpener func(path string) (Repository, error)

var (
	driversMu sync.RWMutex
	drivers   = map[string]DriverOpener{
		"json-wal": func(path string) (Repository, error) {
			return Open(path)
		},
	}
)

// RegisterDriver registers a named storage backend (e.g. "sqlite") without modifying core callers.
func RegisterDriver(name string, opener DriverOpener) error {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" || opener == nil {
		return errors.New("invalid storage driver registration")
	}
	driversMu.Lock()
	defer driversMu.Unlock()
	drivers[key] = opener
	return nil
}

// OpenRepository opens a Repository using the named driver (defaults to "json-wal" when empty).
func OpenRepository(driver, path string) (Repository, error) {
	key := strings.ToLower(strings.TrimSpace(driver))
	if key == "" {
		key = "json-wal"
	}
	driversMu.RLock()
	opener, ok := drivers[key]
	driversMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown storage driver %q", driver)
	}
	return opener(path)
}

// RegisteredDrivers returns all available storage backend names sorted alphabetically.
func RegisteredDrivers() []string {
	driversMu.RLock()
	defer driversMu.RUnlock()
	out := make([]string, 0, len(drivers))
	for k := range drivers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
