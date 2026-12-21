// Author: xiaolicheng
package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
)

// ChatMessageFetcher abstracts Lark chat history listing so archiving is testable offline.
type ChatMessageFetcher interface {
	ListChatMessages(ctx context.Context, chatID string, since time.Time) ([]map[string]any, error)
}

// MessageRevision captures prior versions whenever a message is edited or deleted.
type MessageRevision struct {
	Body        string    `json:"body"`
	ContentHash string    `json:"content_hash"`
	Deleted     bool      `json:"deleted,omitempty"`
	ObservedAt  time.Time `json:"observed_at"`
}

// ArchivedMessage represents one deduplicated, redacted group/chat message with revision history.
type ArchivedMessage struct {
	MessageID   string            `json:"message_id"`
	ChatID      string            `json:"chat_id"`
	SenderID    string            `json:"sender_id,omitempty"`
	MsgType     string            `json:"msg_type,omitempty"`
	Body        string            `json:"body"`
	ContentHash string            `json:"content_hash"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	Deleted     bool              `json:"deleted,omitempty"`
	Revisions   []MessageRevision `json:"revisions,omitempty"`
}

// ChatCursor tracks sync coverage, watermarks, and counts for a single watched chat.
type ChatCursor struct {
	ChatID        string    `json:"chat_id"`
	SafeID        string    `json:"safe_id"`
	LastSyncedAt  time.Time `json:"last_synced_at"`
	LastMessageTS time.Time `json:"last_message_ts,omitempty"`
	CoverageStart time.Time `json:"coverage_start,omitempty"`
	CoverageEnd   time.Time `json:"coverage_end,omitempty"`
	MessageCount  int       `json:"message_count"`
	RevisionCount int       `json:"revision_count"`
	LastError     string    `json:"last_error,omitempty"`
}

// SyncChatResult reports incremental additions and revisions for one chat.
type SyncChatResult struct {
	ChatID       string            `json:"chat_id"`
	Fetched      int               `json:"fetched"`
	Added        int               `json:"added"`
	Revised      int               `json:"revised"`
	DaysWritten  int               `json:"days_written"`
	NewOrRevised []ArchivedMessage `json:"-"`
	Error        string            `json:"error,omitempty"`
}

// SyncReport summarizes a multi-chat incremental archive pass.
type SyncReport struct {
	SyncedAt     time.Time        `json:"synced_at"`
	ChatsSynced  int              `json:"chats_synced"`
	TotalFetched int              `json:"total_fetched"`
	TotalAdded   int              `json:"total_added"`
	TotalRevised int              `json:"total_revised"`
	Results      []SyncChatResult `json:"results"`
}

// Stats summarizes persisted archive health for Studio UI & overview.
type Stats struct {
	ChatCount     int          `json:"chat_count"`
	MessageCount  int          `json:"message_count"`
	RevisionCount int          `json:"revision_count"`
	MarkdownDir   string       `json:"markdown_dir"`
	Cursors       []ChatCursor `json:"cursors"`
}

type chatFile struct {
	ChatID   string                     `json:"chat_id"`
	Messages map[string]ArchivedMessage `json:"messages"`
}

type cursorFile struct {
	Cursors map[string]ChatCursor `json:"cursors"`
}

// Archiver incrementally archives watched Lark chats with revision tracking and Markdown KB projection.
type Archiver struct {
	mu      sync.Mutex
	baseDir string
}

// Open initializes an Archiver under <studioHome>/archive.
func Open(studioHome string) *Archiver {
	if strings.TrimSpace(studioHome) == "" {
		studioHome = config.DefaultHome()
	}
	return &Archiver{
		baseDir: filepath.Join(config.ExpandHome(studioHome), "archive"),
	}
}

// MarkdownDir returns the directory containing daily redacted Markdown logs for local KB indexing.
func (a *Archiver) MarkdownDir() string {
	return filepath.Join(a.baseDir, "markdown")
}

func (a *Archiver) lockPath() string {
	return filepath.Join(a.baseDir, "archive.lock")
}

func (a *Archiver) cursorsPath() string {
	return filepath.Join(a.baseDir, "cursors.json")
}

func (a *Archiver) chatPath(safeID string) string {
	return filepath.Join(a.baseDir, "chats", safeID+".json")
}

func safeChatID(chatID string) string {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return "unknown"
	}
	var sb strings.Builder
	for _, r := range chatID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	out := sb.String()
	if len(out) > 64 {
		sum := sha256.Sum256([]byte(chatID))
		out = out[:40] + "_" + hex.EncodeToString(sum[:8])
	}
	return out
}

func contentHash(body string, deleted bool) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%v:%s", deleted, body)))
	return hex.EncodeToString(sum[:12])
}

func writeAtomicJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicBytes(path, b)
}

func writeAtomicBytes(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	_ = f.Sync()
	_ = f.Close()
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, path)
}

func (a *Archiver) loadCursorsLocked() cursorFile {
	cf := cursorFile{Cursors: map[string]ChatCursor{}}
	raw, err := os.ReadFile(a.cursorsPath())
	if err != nil || len(raw) == 0 {
		return cf
	}
	_ = json.Unmarshal(raw, &cf)
	if cf.Cursors == nil {
		cf.Cursors = map[string]ChatCursor{}
	}
	return cf
}

func (a *Archiver) loadChatLocked(chatID, safeID string) chatFile {
	cf := chatFile{ChatID: chatID, Messages: map[string]ArchivedMessage{}}
	raw, err := os.ReadFile(a.chatPath(safeID))
	if err != nil || len(raw) == 0 {
		return cf
	}
	_ = json.Unmarshal(raw, &cf)
	if cf.Messages == nil {
		cf.Messages = map[string]ArchivedMessage{}
	}
	return cf
}

// SyncChat incrementally fetches and merges messages for chatID, recording edits/deletions and updating daily Markdown.
func (a *Archiver) SyncChat(ctx context.Context, fetcher ChatMessageFetcher, chatID string, lookback time.Duration) (SyncChatResult, error) {
	chatID = strings.TrimSpace(chatID)
	res := SyncChatResult{ChatID: chatID}
	if chatID == "" {
		return res, errors.New("empty chatID")
	}
	if fetcher == nil {
		return res, errors.New("message fetcher unavailable")
	}
	if lookback <= 0 {
		lookback = 24 * time.Hour
	}

	a.mu.Lock()
	cursors := a.loadCursorsLocked()
	cur := cursors.Cursors[chatID]
	now := time.Now().UTC()
	since := now.Add(-lookback)
	if !cur.LastMessageTS.IsZero() {
		// Overlap 5 minutes to catch late-arriving edits or deletions cleanly.
		since = cur.LastMessageTS.Add(-5 * time.Minute)
	}
	a.mu.Unlock()

	rawMsgs, err := fetcher.ListChatMessages(ctx, chatID, since)
	if err != nil {
		a.mu.Lock()
		lf, lerr := lockFile(a.lockPath(), true)
		cursors = a.loadCursorsLocked()
		cur = cursors.Cursors[chatID]
		cur.ChatID = chatID
		cur.SafeID = safeChatID(chatID)
		cur.LastSyncedAt = now
		cur.LastError = redact.Text(err.Error())
		cursors.Cursors[chatID] = cur
		_ = writeAtomicJSON(a.cursorsPath(), cursors)
		if lerr == nil {
			unlockFile(lf)
		}
		a.mu.Unlock()
		res.Error = redact.Text(err.Error())
		return res, err
	}

	res.Fetched = len(rawMsgs)
	a.mu.Lock()
	defer a.mu.Unlock()
	lf, lerr := lockFile(a.lockPath(), true)
	if lerr == nil {
		defer unlockFile(lf)
	}

	cursors = a.loadCursorsLocked()
	cur = cursors.Cursors[chatID]
	safeID := safeChatID(chatID)
	cur.ChatID = chatID
	cur.SafeID = safeID
	cur.LastSyncedAt = now
	cur.LastError = ""
	if cur.CoverageStart.IsZero() || since.Before(cur.CoverageStart) {
		cur.CoverageStart = since
	}
	if cur.CoverageEnd.IsZero() || now.After(cur.CoverageEnd) {
		cur.CoverageEnd = now
	}

	chatData := a.loadChatLocked(chatID, safeID)
	dirtyDays := map[string]bool{}

	for idx, raw := range rawMsgs {
		msg := normalizeRawMessage(chatID, raw, idx, now)
		if msg.MessageID == "" {
			continue
		}
		if msg.CreatedAt.After(cur.LastMessageTS) {
			cur.LastMessageTS = msg.CreatedAt
		}
		day := msg.CreatedAt.In(time.Local).Format("2006-01-02")
		if existing, exists := chatData.Messages[msg.MessageID]; !exists {
			chatData.Messages[msg.MessageID] = msg
			res.Added++
			res.NewOrRevised = append(res.NewOrRevised, msg)
			dirtyDays[day] = true
		} else if existing.ContentHash != msg.ContentHash || existing.Deleted != msg.Deleted {
			existing.Revisions = append(existing.Revisions, MessageRevision{
				Body:        existing.Body,
				ContentHash: existing.ContentHash,
				Deleted:     existing.Deleted,
				ObservedAt:  now,
			})
			existing.Body = msg.Body
			existing.ContentHash = msg.ContentHash
			existing.Deleted = msg.Deleted
			existing.UpdatedAt = now
			chatData.Messages[msg.MessageID] = existing
			res.Revised++
			res.NewOrRevised = append(res.NewOrRevised, existing)
			dirtyDays[day] = true
		}
	}

	totalRev := 0
	for _, m := range chatData.Messages {
		totalRev += len(m.Revisions)
	}
	cur.MessageCount = len(chatData.Messages)
	cur.RevisionCount = totalRev
	cursors.Cursors[chatID] = cur

	if err := writeAtomicJSON(a.chatPath(safeID), chatData); err != nil {
		return res, err
	}
	if err := writeAtomicJSON(a.cursorsPath(), cursors); err != nil {
		return res, err
	}
	for day := range dirtyDays {
		if err := a.renderMarkdownDayLocked(chatID, safeID, day, chatData.Messages); err == nil {
			res.DaysWritten++
		}
	}
	return res, nil
}

// SyncAll archives all configured chatIDs sequentially and aggregates metrics.
func (a *Archiver) SyncAll(ctx context.Context, fetcher ChatMessageFetcher, chatIDs []string, lookback time.Duration) SyncReport {
	rep := SyncReport{
		SyncedAt: time.Now().UTC(),
		Results:  make([]SyncChatResult, 0, len(chatIDs)),
	}
	seen := map[string]bool{}
	for _, cid := range chatIDs {
		cid = strings.TrimSpace(cid)
		if cid == "" || seen[cid] {
			continue
		}
		seen[cid] = true
		r, _ := a.SyncChat(ctx, fetcher, cid, lookback)
		rep.Results = append(rep.Results, r)
		if r.Error == "" {
			rep.ChatsSynced++
		}
		rep.TotalFetched += r.Fetched
		rep.TotalAdded += r.Added
		rep.TotalRevised += r.Revised
	}
	return rep
}

// RecentMessages returns archived non-deleted messages across chatIDs created or updated since cutoff.
func (a *Archiver) RecentMessages(chatIDs []string, since time.Time, maxItems int) []ArchivedMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []ArchivedMessage
	for _, cid := range chatIDs {
		cid = strings.TrimSpace(cid)
		if cid == "" {
			continue
		}
		cf := a.loadChatLocked(cid, safeChatID(cid))
		for _, m := range cf.Messages {
			if m.Deleted || strings.TrimSpace(m.Body) == "" {
				continue
			}
			if !since.IsZero() && m.CreatedAt.Before(since) && m.UpdatedAt.Before(since) {
				continue
			}
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	if maxItems > 0 && len(out) > maxItems {
		out = out[len(out)-maxItems:]
	}
	return out
}

// Stats returns persisted coverage and message/revision totals.
func (a *Archiver) Stats() Stats {
	a.mu.Lock()
	defer a.mu.Unlock()
	cf := a.loadCursorsLocked()
	st := Stats{
		ChatCount:   len(cf.Cursors),
		MarkdownDir: a.MarkdownDir(),
		Cursors:     make([]ChatCursor, 0, len(cf.Cursors)),
	}
	for _, c := range cf.Cursors {
		st.MessageCount += c.MessageCount
		st.RevisionCount += c.RevisionCount
		st.Cursors = append(st.Cursors, c)
	}
	sort.Slice(st.Cursors, func(i, j int) bool {
		return st.Cursors[i].ChatID < st.Cursors[j].ChatID
	})
	return st
}

// Prune removes daily Markdown files older than retentionDays.
func (a *Archiver) Prune(retentionDays int) (int, error) {
	if retentionDays <= 0 {
		retentionDays = 90
	}
	cutoff := time.Now().AddDate(0, 0, -retentionDays).Format("2006-01-02")
	removed := 0
	err := filepath.WalkDir(a.MarkdownDir(), func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		day := strings.TrimSuffix(d.Name(), ".md")
		if len(day) == 10 && day < cutoff {
			if os.Remove(p) == nil {
				removed++
			}
		}
		return nil
	})
	return removed, err
}

func (a *Archiver) renderMarkdownDayLocked(chatID, safeID, day string, msgs map[string]ArchivedMessage) error {
	var dayMsgs []ArchivedMessage
	for _, m := range msgs {
		if m.CreatedAt.In(time.Local).Format("2006-01-02") == day {
			dayMsgs = append(dayMsgs, m)
		}
	}
	if len(dayMsgs) == 0 {
		return nil
	}
	sort.Slice(dayMsgs, func(i, j int) bool {
		if !dayMsgs[i].CreatedAt.Equal(dayMsgs[j].CreatedAt) {
			return dayMsgs[i].CreatedAt.Before(dayMsgs[j].CreatedAt)
		}
		return dayMsgs[i].MessageID < dayMsgs[j].MessageID
	})
	var sb strings.Builder
	fmt.Fprintf(&sb, "# 群聊归档 %s · %s\n\n", day, safeID)
	for _, m := range dayMsgs {
		ts := m.CreatedAt.In(time.Local).Format("15:04:05")
		tag := ""
		if m.Deleted {
			tag = " [已撤回]"
		} else if len(m.Revisions) > 0 {
			tag = fmt.Sprintf(" [已编辑×%d]", len(m.Revisions))
		}
		sender := m.SenderID
		if sender == "" {
			sender = "member"
		}
		fmt.Fprintf(&sb, "## %s · %s%s\n\n%s\n\n", ts, sender, tag, m.Body)
	}
	target := filepath.Join(a.MarkdownDir(), safeID, day+".md")
	return writeAtomicBytes(target, []byte(sb.String()))
}

func normalizeRawMessage(chatID string, raw map[string]any, fallbackIdx int, now time.Time) ArchivedMessage {
	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := raw[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	mid := strField("message_id", "id")
	body := strField("content", "text")
	if body == "" {
		if bObj, ok := raw["body"].(map[string]any); ok {
			if c, ok := bObj["content"].(string); ok {
				body = strings.TrimSpace(c)
			}
		}
	}
	// If content is Lark JSON like {"text":"..."}, unwrap clean text.
	if strings.HasPrefix(body, "{") {
		var parsed map[string]any
		if json.Unmarshal([]byte(body), &parsed) == nil {
			if txt, ok := parsed["text"].(string); ok && strings.TrimSpace(txt) != "" {
				body = strings.TrimSpace(txt)
			}
		}
	}
	body = redact.Text(body)
	deleted, _ := raw["deleted"].(bool)
	sender := strField("sender_id")
	if sender == "" {
		if sObj, ok := raw["sender"].(map[string]any); ok {
			if sid, ok := sObj["id"].(string); ok {
				sender = strings.TrimSpace(sid)
			}
		}
	}
	msgType := strField("msg_type", "type")
	if msgType == "" {
		msgType = "text"
	}
	createdAt := parseAnyTime(raw["create_time"], raw["created_at"], now)
	if mid == "" {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d:%s", chatID, createdAt.Unix(), fallbackIdx, body)))
		mid = "gen_" + hex.EncodeToString(sum[:8])
	}
	return ArchivedMessage{
		MessageID:   mid,
		ChatID:      chatID,
		SenderID:    redact.Text(sender),
		MsgType:     msgType,
		Body:        body,
		ContentHash: contentHash(body, deleted),
		CreatedAt:   createdAt,
		UpdatedAt:   now,
		Deleted:     deleted,
	}
}

func parseAnyTime(vals ...any) time.Time {
	fallback := time.Now().UTC()
	for _, v := range vals {
		switch x := v.(type) {
		case time.Time:
			if !x.IsZero() {
				return x.UTC()
			}
		case string:
			s := strings.TrimSpace(x)
			if s == "" {
				continue
			}
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				return t.UTC()
			}
			if t, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
				return t.UTC()
			}
			if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
				if n > 1e12 {
					return time.UnixMilli(n).UTC()
				}
				return time.Unix(n, 0).UTC()
			}
		case float64:
			n := int64(x)
			if n > 1e12 {
				return time.UnixMilli(n).UTC()
			}
			if n > 0 {
				return time.Unix(n, 0).UTC()
			}
		}
	}
	return fallback
}
