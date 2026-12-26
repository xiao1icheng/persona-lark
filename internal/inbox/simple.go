package inbox

import (
	"context"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/lark"
)

// Only literal, non-committal replies. Never authorize generated text.
func courtesy(s string) string {
	switch strings.TrimRight(strings.ToLower(strings.TrimSpace(s)), "!！。.") {
	case "谢谢", "谢谢你", "多谢", "感谢", "辛苦了":
		return "不客气！"
	case "你好", "您好":
		return "你好！"
	case "早", "早上好", "早安":
		return "早上好！"
	case "thanks", "thank you":
		return "You're welcome!"
	case "hi", "hello":
		return "Hi!"
	}
	return ""
}

func simpleReply(h []lark.PrivateMessage, owner string) string {
	last := h[0]
	reply := courtesy(last.Content)
	if reply == "" || last.Sender.ID == owner || last.Updated || last.ReplyTo != "" || last.Kind != "text" || last.Deleted || last.Sender.Agent || last.Sender.Type != "user" {
		return ""
	}
	const layout = "2006-01-02 15:04"
	start, err := time.Parse(layout, last.Created)
	if err != nil {
		return ""
	}
	for _, prev := range h[1:] {
		t, err := time.Parse(layout, prev.Created)
		if err != nil || t.After(start) {
			return ""
		}
		if start.Sub(t) > 30*time.Minute {
			break
		}
		if prev.Chat != last.Chat || prev.Deleted || prev.Updated || prev.Sender.Agent || prev.Sender.Type != "user" || prev.Kind != "text" || prev.ReplyTo != "" || prev.Sender.ID != owner && prev.Sender.ID != last.Sender.ID || courtesy(prev.Content) == "" || prev.Sender.ID == owner && courtesy(prev.Content) == reply {
			return ""
		}
	}
	return reply
}

// canConsiderSimpleLocked runs pure in-memory checks under m.mu without any external I/O.
func (m *Monitor) canConsiderSimpleLocked(h []lark.PrivateMessage) (last lark.PrivateMessage, since time.Time, owner string, ok bool) {
	if m.simpleSince.IsZero() || len(h) == 0 {
		return lark.PrivateMessage{}, time.Time{}, "", false
	}
	last = h[0]
	// Never bypass always-review or VIP boss protection even when STUDIO_INBOX_SIMPLE=1 is enabled.
	if isAlwaysReviewSender(last.Sender.ID, last.Sender.Name, m.data.AlwaysReviewSenders) ||
		isAlwaysReviewSender(last.Sender.ID, last.Sender.Name, m.data.VipWatchSenders) {
		return lark.PrivateMessage{}, time.Time{}, "", false
	}
	for _, d := range m.data.Drafts {
		if d.Chat == last.Chat && (d.Status == "pending" || d.Status == "sending" || strings.Contains(d.Status, "结果未知") || d.Status == "已自动回复" && time.Since(d.Created) < 30*time.Minute) {
			return lark.PrivateMessage{}, time.Time{}, "", false
		}
	}
	since = time.Now().Add(-2 * time.Minute)
	if since.Before(m.simpleSince) {
		since = m.simpleSince
	}
	return last, since, m.data.Owner, true
}

// allowSimpleOffLock performs memory checks under m.mu and all external lark-cli checks outside m.mu.
func (m *Monitor) allowSimpleOffLock(ctx context.Context, h []lark.PrivateMessage, reply string) bool {
	m.mu.Lock()
	last, since, owner, ok := m.canConsiderSimpleLocked(h)
	m.mu.Unlock()
	if !ok {
		return false
	}
	fresh, err := m.cli.FreshPrivate(ctx, last, owner, since)
	if err != nil || !fresh {
		return false
	}
	current, err := m.cli.Recent(ctx, last.Chat)
	return err == nil && len(current) > 0 && fingerprint(current[0]) == fingerprint(last) && simpleReply(current, owner) == reply
}

// Called under m.mu by direct callers/tests. A pending decision or an uncertain send prevents automation.
func (m *Monitor) allowSimple(ctx context.Context, h []lark.PrivateMessage, reply string) bool {
	last, since, owner, ok := m.canConsiderSimpleLocked(h)
	if !ok {
		return false
	}
	fresh, err := m.cli.FreshPrivate(ctx, last, owner, since)
	if err != nil || !fresh {
		return false
	}
	current, err := m.cli.Recent(ctx, last.Chat)
	return err == nil && len(current) > 0 && fingerprint(current[0]) == fingerprint(last) && simpleReply(current, owner) == reply
}

// sendDraftOffLock persists the crash-safe "unknown" state under m.mu, releases m.mu BEFORE invoking
// external ReplyAsUser network I/O, and re-acquires m.mu to persist the final success status.
func (m *Monitor) sendDraftOffLock(ctx context.Context, d *Draft, success string) error {
	m.mu.Lock()
	d.Status = "发送结果未知，请核对原聊天，系统不会重发"
	m.data.Drafts[d.Source] = *d
	if err := m.save(); err != nil {
		m.mu.Unlock()
		return err
	}
	sourceID := d.Source
	replyText := d.Reply
	idemKey := "reply-" + d.Key
	m.mu.Unlock()

	if err := m.cli.ReplyAsUser(ctx, sourceID, replyText, idemKey); err == nil {
		m.mu.Lock()
		d.Status = success
		m.data.Drafts[sourceID] = *d
		saveErr := m.save()
		m.mu.Unlock()
		return saveErr
	}
	return nil
}

// Persist the terminal state before attempting either kind of reply (legacy locked helper).
func (m *Monitor) sendLocked(ctx context.Context, d *Draft, success string) error {
	d.Status = "发送结果未知，请核对原聊天，系统不会重发"
	m.data.Drafts[d.Source] = *d
	if err := m.save(); err != nil {
		return err
	}
	if err := m.cli.ReplyAsUser(ctx, d.Source, d.Reply, "reply-"+d.Key); err == nil {
		d.Status = success
		m.data.Drafts[d.Source] = *d
		return m.save()
	}
	return nil
}
