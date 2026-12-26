// Author: xiaolicheng
package store

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// JournalRecord is one append-only, hash-chained delivery/control audit record stored in journal/delivery-YYYY-MM.jsonl.
type JournalRecord struct {
	Seq             int64     `json:"seq"`
	Time            time.Time `json:"time"`
	PrevHash        string    `json:"prev_hash"`
	Hash            string    `json:"hash"`
	Event           string    `json:"event"`
	Epoch           int64     `json:"epoch,omitempty"`
	OutboxID        string    `json:"outbox_id,omitempty"`
	IdempotencyKey  string    `json:"idempotency_key,omitempty"`
	Lane            string    `json:"lane,omitempty"`
	Op              string    `json:"op,omitempty"`
	TargetID        string    `json:"target_id,omitempty"`
	RemoteMessageID string    `json:"remote_message_id,omitempty"`
	State           string    `json:"state,omitempty"`
	PayloadHash     string    `json:"payload_hash,omitempty"`
	DispatchGen     int64     `json:"dispatch_gen,omitempty"`
	Detail          string    `json:"detail,omitempty"`
}

// JournalFilter filters structured delivery WAL queries.
type JournalFilter struct {
	Lane           string
	State          string
	Event          string
	OutboxID       string
	IdempotencyKey string
	Query          string
	Since          time.Time
	Until          time.Time
	Limit          int
}

// JournalVerifyReport reports cryptographic chain integrity across all delivery journal files.
type JournalVerifyReport struct {
	FilesChecked   int    `json:"files_checked"`
	RecordsChecked int    `json:"records_checked"`
	Intact         bool   `json:"intact"`
	LastSeq        int64  `json:"last_seq"`
	LastHash       string `json:"last_hash,omitempty"`
	FirstBrokenSeq int64  `json:"first_broken_seq,omitempty"`
	BrokenReason   string `json:"broken_reason,omitempty"`
}

func (s *Store) journalDir() string {
	return filepath.Join(filepath.Dir(s.path), "journal")
}

func (s *Store) journalLockPath() string {
	return filepath.Join(s.journalDir(), "journal.lock")
}

func computeJournalHash(r JournalRecord) string {
	payload, _ := json.Marshal(struct {
		Seq             int64  `json:"seq"`
		Time            string `json:"time"`
		PrevHash        string `json:"prev_hash"`
		Event           string `json:"event"`
		Epoch           int64  `json:"epoch,omitempty"`
		OutboxID        string `json:"outbox_id,omitempty"`
		IdempotencyKey  string `json:"idempotency_key,omitempty"`
		Lane            string `json:"lane,omitempty"`
		Op              string `json:"op,omitempty"`
		TargetID        string `json:"target_id,omitempty"`
		RemoteMessageID string `json:"remote_message_id,omitempty"`
		State           string `json:"state,omitempty"`
		PayloadHash     string `json:"payload_hash,omitempty"`
		DispatchGen     int64  `json:"dispatch_gen,omitempty"`
		Detail          string `json:"detail,omitempty"`
	}{
		Seq:             r.Seq,
		Time:            r.Time.UTC().Format(time.RFC3339Nano),
		PrevHash:        r.PrevHash,
		Event:           r.Event,
		Epoch:           r.Epoch,
		OutboxID:        r.OutboxID,
		IdempotencyKey:  r.IdempotencyKey,
		Lane:            r.Lane,
		Op:              r.Op,
		TargetID:        r.TargetID,
		RemoteMessageID: r.RemoteMessageID,
		State:           r.State,
		PayloadHash:     r.PayloadHash,
		DispatchGen:     r.DispatchGen,
		Detail:          r.Detail,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:16])
}

func (s *Store) listJournalFilesLocked() []string {
	entries, err := os.ReadDir(s.journalDir())
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "delivery-") && strings.HasSuffix(e.Name(), ".jsonl") {
			files = append(files, filepath.Join(s.journalDir(), e.Name()))
		}
	}
	sort.Strings(files)
	return files
}

// readLastJournalTail locates the last valid JSON record in path by reading from the tail
// (avoiding O(N) full-file scans on append). If the file ends with a crash-truncated partial line,
// it reports truncateOffset so the caller can cleanly chop the corrupt tail before appending.
func readLastJournalTail(path string) (seq int64, hash string, ok bool, truncateOffset int64, needNewline bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", false, -1, false
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || fi.Size() == 0 {
		return 0, "", false, -1, false
	}
	size := fi.Size()

	// Read tail chunks progressively (64KB -> 512KB -> full file) to stay O(1) in the normal case.
	window := int64(64 * 1024)
	if window > size {
		window = size
	}
	for {
		start := size - window
		buf := make([]byte, size-start)
		n, rErr := f.ReadAt(buf, start)
		if rErr != nil && rErr != io.EOF {
			return 0, "", false, -1, false
		}
		buf = buf[:n]

		// Walk lines backwards to find the last valid JSON record and check whether trailing bytes are corrupt.
		end := len(buf)
		for end > 0 && (buf[end-1] == '\n' || buf[end-1] == '\r') {
			end--
		}
		trailingNewline := len(buf) > 0 && buf[len(buf)-1] == '\n'
		pos := end
		firstNonEmpty := true
		for pos > 0 {
			nl := bytes.LastIndexByte(buf[:pos], '\n')
			lineStart := nl + 1
			if nl < 0 && start > 0 {
				// Reached start of partial window without finding a newline boundary; expand window.
				break
			}
			line := bytes.TrimSpace(buf[lineStart:pos])
			if len(line) > 0 {
				var rec JournalRecord
				if json.Unmarshal(line, &rec) == nil && rec.Seq > 0 && rec.Hash != "" {
					if !firstNonEmpty {
						// There was a crash-truncated/corrupt partial line after this valid record.
						// Truncate cleanly right after this valid record's newline.
						truncAt := start + int64(pos)
						if pos < len(buf) && buf[pos] == '\n' {
							truncAt++
							return rec.Seq, rec.Hash, true, truncAt, false
						}
						return rec.Seq, rec.Hash, true, truncAt, true
					}
					return rec.Seq, rec.Hash, true, -1, !trailingNewline
				}
				firstNonEmpty = false
			}
			if nl < 0 {
				break
			}
			pos = nl
		}
		if start == 0 {
			// Entire file had no valid JSON line (e.g., single truncated line at offset 0).
			if !firstNonEmpty {
				return 0, "", false, 0, false
			}
			return 0, "", false, -1, false
		}
		window *= 8
		if window > size {
			window = size
		}
	}
}

// appendJournalLocked writes a hash-chained immutable record to journal/delivery-YYYY-MM.jsonl.
// Best-effort under its own cross-process flock so journal writes never corrupt state.json.
func (s *Store) appendJournalLocked(rec JournalRecord) {
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	dir := s.journalDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	lf, err := lockFile(s.journalLockPath(), true)
	if err != nil {
		return
	}
	defer unlockFile(lf)

	var prevSeq int64
	prevHash := "genesis"
	files := s.listJournalFilesLocked()
	var tailPath string
	var tailTruncAt int64 = -1
	var tailNeedNL bool
	for i := len(files) - 1; i >= 0; i-- {
		seq, h, ok, truncAt, needNL := readLastJournalTail(files[i])
		if truncAt >= 0 {
			// Repair crash-truncated trailing bytes on the latest file so the chain never resets to genesis.
			_ = os.Truncate(files[i], truncAt)
			tailTruncAt = truncAt
		}
		if ok {
			prevSeq = seq
			prevHash = h
			tailPath = files[i]
			tailNeedNL = needNL
			break
		}
	}
	_ = tailTruncAt

	if rec.Time.IsZero() {
		rec.Time = time.Now().UTC()
	} else {
		rec.Time = rec.Time.UTC()
	}
	rec.Seq = prevSeq + 1
	rec.PrevHash = prevHash
	rec.Hash = computeJournalHash(rec)

	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')
	monthFile := filepath.Join(dir, fmt.Sprintf("delivery-%s.jsonl", rec.Time.Format("2006-01")))
	if tailNeedNL && monthFile == tailPath {
		line = append([]byte{'\n'}, line...)
	}
	f, err := os.OpenFile(monthFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Sync()
	_ = f.Close()
}

// QueryJournal searches the immutable delivery WAL across monthly files (newest first).
func (s *Store) QueryJournal(filter JournalFilter) ([]JournalRecord, error) {
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	if filter.Limit <= 0 {
		filter.Limit = 100
	}
	if filter.Limit > 1000 {
		filter.Limit = 1000
	}
	lf, err := lockFile(s.journalLockPath(), false)
	if err == nil {
		defer unlockFile(lf)
	}
	files := s.listJournalFilesLocked()
	var matched []JournalRecord
	qLow := strings.ToLower(strings.TrimSpace(filter.Query))

	for _, fp := range files {
		f, err := os.Open(fp)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 16*1024), 1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var rec JournalRecord
			if json.Unmarshal([]byte(line), &rec) != nil {
				continue
			}
			if filter.Lane != "" && rec.Lane != filter.Lane {
				continue
			}
			if filter.State != "" && rec.State != filter.State {
				continue
			}
			if filter.Event != "" && rec.Event != filter.Event {
				continue
			}
			if filter.OutboxID != "" && rec.OutboxID != filter.OutboxID {
				continue
			}
			if filter.IdempotencyKey != "" && rec.IdempotencyKey != filter.IdempotencyKey {
				continue
			}
			if !filter.Since.IsZero() && rec.Time.Before(filter.Since) {
				continue
			}
			if !filter.Until.IsZero() && rec.Time.After(filter.Until) {
				continue
			}
			if qLow != "" {
				hay := strings.ToLower(rec.Event + " " + rec.OutboxID + " " + rec.IdempotencyKey + " " + rec.RemoteMessageID + " " + rec.Detail)
				if !strings.Contains(hay, qLow) {
					continue
				}
			}
			matched = append(matched, rec)
		}
		_ = f.Close()
	}

	// Sort newest first by Seq.
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].Seq > matched[j].Seq
	})
	if len(matched) > filter.Limit {
		matched = matched[:filter.Limit]
	}
	if matched == nil {
		matched = []JournalRecord{}
	}
	return matched, nil
}

// VerifyJournalChain checks every sequence number, prev_hash link, and SHA-256 digest across all WAL files.
func (s *Store) VerifyJournalChain() (JournalVerifyReport, error) {
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	lf, err := lockFile(s.journalLockPath(), false)
	if err == nil {
		defer unlockFile(lf)
	}
	files := s.listJournalFilesLocked()
	rep := JournalVerifyReport{
		FilesChecked: len(files),
		Intact:       true,
	}
	var expectedSeq int64 = 1
	expectedPrev := "genesis"

	for _, fp := range files {
		f, err := os.Open(fp)
		if err != nil {
			return rep, err
		}
		// Use bufio.Reader.ReadBytes('\n') instead of bufio.Scanner so lines > 1MB
		// never silently stop verification and falsely report Intact=true.
		reader := bufio.NewReaderSize(f, 64*1024)
		for {
			rawLine, readErr := reader.ReadBytes('\n')
			if readErr != nil && readErr != io.EOF {
				_ = f.Close()
				rep.Intact = false
				rep.FirstBrokenSeq = expectedSeq
				rep.BrokenReason = "read_error: " + readErr.Error()
				return rep, readErr
			}
			line := strings.TrimSpace(string(rawLine))
			if line != "" {
				var rec JournalRecord
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					_ = f.Close()
					rep.Intact = false
					rep.FirstBrokenSeq = expectedSeq
					rep.BrokenReason = "corrupted_json_line"
					return rep, nil
				}
				rep.RecordsChecked++
				if rec.Seq != expectedSeq {
					_ = f.Close()
					rep.Intact = false
					rep.FirstBrokenSeq = rec.Seq
					rep.BrokenReason = fmt.Sprintf("seq_gap: expected %d got %d", expectedSeq, rec.Seq)
					return rep, nil
				}
				if rec.PrevHash != expectedPrev {
					_ = f.Close()
					rep.Intact = false
					rep.FirstBrokenSeq = rec.Seq
					rep.BrokenReason = "prev_hash_mismatch"
					return rep, nil
				}
				wantHash := computeJournalHash(rec)
				if rec.Hash != wantHash {
					_ = f.Close()
					rep.Intact = false
					rep.FirstBrokenSeq = rec.Seq
					rep.BrokenReason = "content_hash_tampered"
					return rep, nil
				}
				expectedSeq++
				expectedPrev = rec.Hash
				rep.LastSeq = rec.Seq
				rep.LastHash = rec.Hash
			}
			if readErr == io.EOF {
				break
			}
		}
		_ = f.Close()
	}
	return rep, nil
}
