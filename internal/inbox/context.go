package inbox

import (
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/lark"
)

func within(newer, older lark.PrivateMessage, limit time.Duration) bool {
	const layout = "2006-01-02 15:04"
	n, e := time.Parse(layout, newer.Created)
	o, f := time.Parse(layout, older.Created)
	return e == nil && f == nil && !n.Before(o) && n.Sub(o) <= limit
}

// conversation slices up to 12 continuous recent messages within 30 minutes, stopping at gaps or unsafe items.
func conversation(h []lark.PrivateMessage) []lark.PrivateMessage {
	n := 1
	for ; n < len(h) && n < 12; n++ {
		m := h[n]
		if m.Chat != h[0].Chat || m.Deleted || m.Sender.Agent || m.Kind != "text" ||
			(m.Sender.Type != "" && m.Sender.Type != "user") ||
			!within(h[0], m, 30*time.Minute) || !within(h[n-1], m, 30*time.Minute) ||
			sensitive.MatchString(m.Content) || productionChange.MatchString(m.Content) || len(m.Content) > 5000 {
			break
		}
	}
	return h[:n]
}
