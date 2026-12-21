// Author: xiaolicheng
package store

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

var (
	// ErrStaleLeaderEpoch prevents a split-brain or zombie bridge instance from sending outbox deliveries.
	ErrStaleLeaderEpoch = errors.New("当前进程租约代际已过期（stale leader epoch），已阻断外发以防脑裂重发")
	// ErrWriteGateClosed blocks outbound Lark sends while the emergency read-only write-gate is engaged.
	ErrWriteGateClosed = errors.New("紧急外发写闸门已关闭（只读冻结态），暂停自动外发；只读回读核验仍正常")
	// ErrIdempotencyPayloadConflict signals the same idempotency key was reused with a different payload.
	ErrIdempotencyPayloadConflict = errors.New("同一幂等键被提交了不同内容（payload_hash 冲突），已拒绝覆盖")
)

// StandbyEpoch marks a bridge process that has not acquired the active leader lease and must not send.
const StandbyEpoch int64 = -1

// LeaderLease enforces single-writer epoch fencing for outbound deliveries across bridge processes.
type LeaderLease struct {
	OwnerID    string    `json:"owner_id,omitempty"`
	PID        int       `json:"pid,omitempty"`
	Epoch      int64     `json:"epoch"`
	AcquiredAt time.Time `json:"acquired_at,omitempty"`
	LeaseUntil time.Time `json:"lease_until,omitempty"`
}

// WriteGate controls whether outbound Lark sends are permitted (mirrors runtime_control.write_gate_open).
type WriteGate struct {
	Open      bool      `json:"open"`
	Reason    string    `json:"reason,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// OutboxMetrics provides structured operational counts for Studio UI and alerts.
type OutboxMetrics struct {
	Total         int   `json:"total"`
	Pending       int   `json:"pending"`
	Sending       int   `json:"sending"`
	Sent          int   `json:"sent"`
	Verified      int   `json:"verified"`
	Unknown       int   `json:"unknown"`
	Dead          int   `json:"dead"`
	WriteGateOpen bool  `json:"write_gate_open"`
	LeaderEpoch   int64 `json:"leader_epoch"`
}

// AcquireOrRenewLease acquires or extends the single-writer outbox leader lease.
// Returns (lease, acquired, err). On takeover from an expired or dead owner, Epoch increments monotonically.
func (s *Store) AcquireOrRenewLease(ownerID string, pid int, ttl time.Duration, now time.Time) (LeaderLease, bool, error) {
	if ownerID == "" {
		return LeaderLease{}, false, errors.New("empty ownerID")
	}
	if ttl <= 0 {
		ttl = 45 * time.Second
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()

	var result LeaderLease
	won := false
	err := s.withWriteLock(func() (bool, error) {
		cur := s.data.Leader
		if cur.OwnerID == ownerID {
			cur.PID = pid
			cur.LeaseUntil = now.Add(ttl)
			if cur.Epoch <= 0 {
				cur.Epoch = 1
			}
			if cur.AcquiredAt.IsZero() {
				cur.AcquiredAt = now
			}
			s.data.Leader = cur
			result = cur
			won = true
			return true, nil
		}
		if cur.OwnerID == "" || !now.Before(cur.LeaseUntil) {
			nextEpoch := cur.Epoch + 1
			next := LeaderLease{
				OwnerID:    ownerID,
				PID:        pid,
				Epoch:      nextEpoch,
				AcquiredAt: now,
				LeaseUntil: now.Add(ttl),
			}
			s.data.Leader = next
			result = next
			won = true
			s.appendJournalLocked(JournalRecord{
				Event:  "lease_acquired",
				Epoch:  nextEpoch,
				Detail: fmt.Sprintf("owner=%s pid=%d takeover_from=%s", ownerID, pid, cur.OwnerID),
			})
			return true, nil
		}
		result = cur
		return false, nil
	})
	return result, won, err
}

// ReleaseLease releases the lease if currently held by ownerID (called during graceful --drain shutdown).
func (s *Store) ReleaseLease(ownerID string) error {
	if ownerID == "" {
		return nil
	}
	return s.withWriteLock(func() (bool, error) {
		if s.data.Leader.OwnerID != ownerID {
			return false, nil
		}
		ep := s.data.Leader.Epoch
		s.data.Leader.OwnerID = ""
		s.data.Leader.PID = 0
		s.data.Leader.LeaseUntil = time.Time{}
		s.appendJournalLocked(JournalRecord{
			Event:  "lease_released",
			Epoch:  ep,
			Detail: "owner=" + ownerID,
		})
		return true, nil
	})
}

// CurrentLease returns the active persisted leader lease snapshot.
func (s *Store) CurrentLease() LeaderLease {
	var out LeaderLease
	s.withReadLock(func() {
		out = s.data.Leader
	})
	return out
}

// WriteGateStatus returns the current emergency outbound write-gate status (defaults to Open=true).
func (s *Store) WriteGateStatus() WriteGate {
	var out WriteGate
	s.withReadLock(func() {
		if s.data.WriteGate == nil {
			out = WriteGate{Open: true}
		} else {
			out = *s.data.WriteGate
		}
	})
	return out
}

// SetWriteGate opens or closes the emergency outbound send gate and logs the transition to the immutable WAL.
func (s *Store) SetWriteGate(open bool, reason string) (WriteGate, error) {
	var out WriteGate
	err := s.withWriteLock(func() (bool, error) {
		wg := WriteGate{
			Open:      open,
			Reason:    reason,
			UpdatedAt: time.Now().UTC(),
		}
		s.data.WriteGate = &wg
		out = wg
		s.appendJournalLocked(JournalRecord{
			Event:  "write_gate_changed",
			Epoch:  s.data.Leader.Epoch,
			State:  fmt.Sprintf("open=%v", open),
			Detail: reason,
		})
		return true, nil
	})
	return out, err
}

// ClaimOutboxSendingFenced atomically enforces write-gate + leader epoch fencing before claiming a pending outbox row.
func (s *Store) ClaimOutboxSendingFenced(id string, expectedEpoch int64) (OutboxItem, bool, error) {
	var claimed OutboxItem
	ok := false
	err := s.withWriteLock(func() (bool, error) {
		if s.data.WriteGate != nil && !s.data.WriteGate.Open {
			return false, ErrWriteGateClosed
		}
		if expectedEpoch < 0 {
			return false, ErrStaleLeaderEpoch
		}
		if expectedEpoch > 0 && s.data.Leader.Epoch > expectedEpoch {
			return false, ErrStaleLeaderEpoch
		}
		it, exists := s.data.Outbox[id]
		if !exists || it.State != "pending" {
			return false, nil
		}
		now := time.Now().UTC()
		it.State = "sending"
		it.Attempts++
		it.DispatchGen++
		if s.data.Leader.Epoch > 0 {
			it.LeaderEpoch = s.data.Leader.Epoch
		}
		it.UpdatedAt = now
		s.data.Outbox[id] = it
		claimed = it
		ok = true
		s.appendJournalLocked(JournalRecord{
			Event:          "claimed_sending",
			Epoch:          it.LeaderEpoch,
			OutboxID:       it.ID,
			IdempotencyKey: it.IdempotencyKey,
			Lane:           it.Lane,
			Op:             it.Op,
			TargetID:       it.TargetID,
			State:          it.State,
			PayloadHash:    it.PayloadHash,
			DispatchGen:    it.DispatchGen,
		})
		return true, nil
	})
	return claimed, ok, err
}

// OutboxStats returns structured delivery counts + write-gate & leader epoch telemetry.
func (s *Store) OutboxStats() OutboxMetrics {
	var m OutboxMetrics
	s.withReadLock(func() {
		m.Total = len(s.data.Outbox)
		m.WriteGateOpen = s.data.WriteGate == nil || s.data.WriteGate.Open
		m.LeaderEpoch = s.data.Leader.Epoch
		for _, it := range s.data.Outbox {
			switch it.State {
			case "pending":
				m.Pending++
			case "sending":
				m.Sending++
			case "sent":
				m.Sent++
			case "verified":
				m.Verified++
			case "unknown":
				m.Unknown++
			case "dead":
				m.Dead++
			}
		}
	})
	return m
}

// ReconcilableOutbox returns unknown or unverified-sent entries eligible for read-only background readback verification.
func (s *Store) ReconcilableOutbox(now time.Time, maxVerifyAttempts int, limit int) []OutboxItem {
	if maxVerifyAttempts <= 0 {
		maxVerifyAttempts = 6
	}
	var out []OutboxItem
	s.withReadLock(func() {
		for _, it := range s.data.Outbox {
			if it.VerifyAttempts >= maxVerifyAttempts {
				continue
			}
			// Only read-only check unknown entries or sent entries missing confirmation (never missing_readback_scope loops).
			isUnknown := it.State == "unknown"
			isUnverifiedSent := it.State == "sent" && it.RemoteMessageID != "" && it.VerifiedAt == nil && it.VerifyError != "" && !strings.HasPrefix(it.VerifyError, "missing_readback_scope")
			if !isUnknown && !isUnverifiedSent {
				continue
			}
			if !it.NextVerifyAt.IsZero() && it.NextVerifyAt.After(now) {
				continue
			}
			out = append(out, it)
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		})
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// RecordOutboxVerifyAttempt records an inconclusive read-only verification attempt and schedules next readback check.
func (s *Store) RecordOutboxVerifyAttempt(id, note string, backoff time.Duration) error {
	return s.withWriteLock(func() (bool, error) {
		it, ok := s.data.Outbox[id]
		if !ok {
			return false, nil
		}
		now := time.Now().UTC()
		it.VerifyAttempts++
		it.VerifyError = note
		if backoff <= 0 {
			backoff = 30 * time.Second
		}
		it.NextVerifyAt = now.Add(backoff)
		it.UpdatedAt = now
		s.data.Outbox[id] = it
		s.appendJournalLocked(JournalRecord{
			Event:           "readback_inconclusive",
			Epoch:           s.data.Leader.Epoch,
			OutboxID:        it.ID,
			IdempotencyKey:  it.IdempotencyKey,
			Lane:            it.Lane,
			Op:              it.Op,
			TargetID:        it.TargetID,
			RemoteMessageID: it.RemoteMessageID,
			State:           it.State,
			Detail:          note,
		})
		return true, nil
	})
}
