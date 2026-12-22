// Author: xiaolicheng
package digest

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

// SafeCardByteLimit stays comfortably below Lark Card 2.0's ~30 KB envelope cap.
const SafeCardByteLimit = 26500

// InboxDigestSummary captures private DM drafts and open todos for the 4-in-1 digest.
type InboxDigestSummary struct {
	Enabled        bool     `json:"enabled"`
	Paused         bool     `json:"paused"`
	PendingDrafts  int      `json:"pending_drafts"`
	SnoozedDrafts  int      `json:"snoozed_drafts"`
	OpenTodos      int      `json:"open_todos"`
	TopTodoTitles  []string `json:"top_todo_titles,omitempty"`
}

// SystemDigestHealth summarizes model routing, real quota, Codex pool, and outbox health.
type SystemDigestHealth struct {
	RoutingMode        string `json:"routing_mode"`
	RemainingQuotaPct  int    `json:"remaining_quota_pct"` // -1 if unavailable
	QuotaWindowLabel   string `json:"quota_window_label,omitempty"`
	FailoverActive     bool   `json:"failover_active"`
	FailoverDwellUntil string `json:"failover_dwell_until,omitempty"`
	CodexPoolHealthy   int    `json:"codex_pool_healthy"`
	CodexPoolTotal     int    `json:"codex_pool_total"`
	AccountPoolSummary string `json:"account_pool_summary,omitempty"`
}

// Inputs bundles all 4 real-time sources for the unified morning/evening/weekly digest card.
type Inputs struct {
	Slot            string
	Title           string
	Window          time.Duration
	Now             time.Time
	Tasks           []store.TaskRecord
	TriageItems     []store.TriageItem
	Outbox          []store.OutboxItem
	PersonaSessions []persona.SessionSummary
	Inbox           *InboxDigestSummary
	Health          *SystemDigestHealth
	Yunxiao         *YunxiaoSummary
	HookSections    []HookSection
}

// Result contains the rendered Card 2.0 payload plus verification metrics.
type Result struct {
	Slot         string          `json:"slot"`
	Title        string          `json:"title"`
	Preview      string          `json:"preview"`
	ByteSize     int             `json:"byte_size"`
	CompactLevel int             `json:"compact_level"` // 0=full, 1=links_only, 2=counts_only
	ActiveTasks  int             `json:"active_tasks"`
	DoneTasks    int             `json:"done_tasks"`
	PendingDecs  int             `json:"pending_decisions"`
	OutboxAlerts int             `json:"outbox_alerts"`
	Yunxiao      *YunxiaoSummary `json:"yunxiao,omitempty"`
	Card         map[string]any  `json:"card"`
}

// BuildUnifiedCard builds a 4-in-1 Card 2.0 digest:
// 1) Persona + Bridge tasks & decisions
// 2) Read-only Yunxiao open Req/Bug (collapsible panels + escaped titles + deep links)
// 3) Private DM drafts & open todos
// 4) System health, quota, Codex pool & Outbox alerts
// Automatically compacts Yunxiao details in two safe stages if JSON size approaches 28 KB.
func BuildUnifiedCard(in Inputs) Result {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	window := in.Window
	if window <= 0 {
		window = 24 * time.Hour
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		switch in.Slot {
		case "morning":
			title = "每日早报"
		case "weekly":
			title = "每周工作周报"
		default:
			title = "每日晚报"
		}
	}

	cutoff := now.Add(-window)
	active, done := 0, 0
	var taskHighlights []string
	for _, t := range in.Tasks {
		if t.UpdatedAt.Before(cutoff) {
			continue
		}
		switch t.Status {
		case "done":
			done++
			if len(taskHighlights) < 6 {
				taskHighlights = append(taskHighlights, fmt.Sprintf("- [已完成] %s", EscapeLarkPlain(redact.Text(t.Title), 60)))
			}
		case "running", "queued", "waiting":
			active++
			if len(taskHighlights) < 6 {
				taskHighlights = append(taskHighlights, fmt.Sprintf("- [推进中] %s", EscapeLarkPlain(redact.Text(t.Title), 60)))
			}
		}
	}
	personaActive, personaPendingIx := 0, 0
	for _, ps := range in.PersonaSessions {
		st := strings.ToLower(strings.TrimSpace(ps.Status))
		if st == "running" || st == "active" || st == "working" {
			personaActive++
		}
		personaPendingIx += ps.PendingInteractions
	}

	pendingDec := 0
	for _, it := range in.TriageItems {
		if it.Category == "decision" && !it.Executed {
			pendingDec++
		}
	}

	outboxPending, outboxUnknown, outboxDead := 0, 0, 0
	for _, ob := range in.Outbox {
		switch ob.State {
		case "pending":
			outboxPending++
		case "unknown", "sending":
			outboxUnknown++
		case "dead":
			outboxDead++
		}
	}
	outboxAlerts := outboxUnknown + outboxDead

	previewParts := []string{
		fmt.Sprintf("任务 推进%d/结案%d", active+personaActive, done),
	}
	if in.Yunxiao != nil && in.Yunxiao.Enabled {
		if in.Yunxiao.Incomplete {
			previewParts = append(previewParts, "云效读取不完整")
		} else {
			previewParts = append(previewParts, fmt.Sprintf("云效未完结 %d（需求%d/缺陷%d）", in.Yunxiao.TotalOpen, in.Yunxiao.ReqCount, in.Yunxiao.BugCount))
		}
	}
	if in.Inbox != nil && in.Inbox.Enabled {
		previewParts = append(previewParts, fmt.Sprintf("草稿%d/待办%d", in.Inbox.PendingDrafts, in.Inbox.OpenTodos))
	}
	preview := strings.Join(previewParts, " ｜ ")

	buildWithLevel := func(compactLevel int) (map[string]any, int) {
		elems := make([]map[string]any, 0, 12)

		// Section 1: Executive summary + Persona/Bridge tasks
		summaryLines := []string{
			fmt.Sprintf("**任务总览**：推进中 **%d**（Studio %d / Persona %d） ｜ 已结案 **%d** ｜ 待拍板 **%d**",
				active+personaActive, active, personaActive, done, pendingDec+personaPendingIx),
		}
		if len(taskHighlights) > 0 {
			summaryLines = append(summaryLines, strings.Join(taskHighlights, "\n"))
		} else {
			summaryLines = append(summaryLines, "<font color='grey'>本时段暂无新推进或结案任务。</font>")
		}
		elems = append(elems, mdElem(strings.Join(summaryLines, "\n")))

		// Section 2: Read-only Yunxiao open Req & Bug
		if in.Yunxiao != nil && in.Yunxiao.Enabled {
			elems = append(elems, dividerElem())
			elems = append(elems, buildYunxiaoElements(in.Yunxiao, compactLevel)...)
		}

		// Section 3: Private DM drafts & Todos (Persona Lark Studio advantage)
		if in.Inbox != nil && in.Inbox.Enabled {
			elems = append(elems, dividerElem())
			inboxLines := []string{
				fmt.Sprintf("**私聊与待办**：待确认草稿 **%d** ｜ 稍后提醒 **%d** ｜ 未完成待办 **%d**",
					in.Inbox.PendingDrafts, in.Inbox.SnoozedDrafts, in.Inbox.OpenTodos),
			}
			if in.Inbox.Paused {
				inboxLines = append(inboxLines, "<font color='orange'>当前私聊监控已暂停。</font>")
			}
			for i, todo := range in.Inbox.TopTodoTitles {
				if i >= 5 {
					break
				}
				inboxLines = append(inboxLines, "- "+EscapeLarkPlain(redact.Text(todo), 60))
			}
			elems = append(elems, mdElem(strings.Join(inboxLines, "\n")))
		}

		// Optional external read-only hook sections
		for _, hs := range in.HookSections {
			elems = append(elems, dividerElem())
			head := "**" + EscapeLarkPlain(hs.Title, 40) + "**"
			if hs.Summary != "" {
				head += "　" + EscapeLarkPlain(hs.Summary, 100)
			}
			elems = append(elems, mdElem(head))
			if len(hs.Lines) > 0 {
				var safeLines []string
				for i, l := range hs.Lines {
					if i >= 20 {
						safeLines = append(safeLines, fmt.Sprintf("… 另有 %d 条", len(hs.Lines)-i))
						break
					}
					safeLines = append(safeLines, "- "+EscapeLarkPlain(l, 90))
				}
				if hs.Collapsed {
					elems = append(elems, collapsibleElem(hs.Title+"明细", []map[string]any{mdElem(strings.Join(safeLines, "\n"))}))
				} else {
					elems = append(elems, mdElem(strings.Join(safeLines, "\n")))
				}
			}
		}

		// Section 4: System Health, Quota, Codex Pool & Outbox Alerts
		var healthParts []string
		if in.Health != nil {
			mode := in.Health.RoutingMode
			if mode == "" {
				mode = "auto"
			}
			qStr := "未采到"
			if in.Health.RemainingQuotaPct >= 0 {
				qStr = fmt.Sprintf("%d%%", in.Health.RemainingQuotaPct)
				if in.Health.QuotaWindowLabel != "" {
					qStr += "（" + in.Health.QuotaWindowLabel + "）"
				}
			}
			healthParts = append(healthParts, fmt.Sprintf("路由 `%s` ｜ 配额 %s", mode, qStr))
			if in.Health.FailoverActive {
				healthParts = append(healthParts, "⚠️ 已触发配额自动熔断驻留")
			}
			if strings.TrimSpace(in.Health.AccountPoolSummary) != "" {
				healthParts = append(healthParts, "多模型号池 "+in.Health.AccountPoolSummary)
			} else if in.Health.CodexPoolTotal > 0 {
				healthParts = append(healthParts, fmt.Sprintf("Codex号池 %d/%d 可用", in.Health.CodexPoolHealthy, in.Health.CodexPoolTotal))
			}
		}
		if outboxPending > 0 || outboxUnknown > 0 || outboxDead > 0 {
			healthParts = append(healthParts, fmt.Sprintf("⚠️ Outbox 待发 %d / 未知 %d / 死信 %d", outboxPending, outboxUnknown, outboxDead))
		}
		if len(healthParts) > 0 {
			elems = append(elems, dividerElem())
			elems = append(elems, mdElem("<font color='grey'>系统状态："+strings.Join(healthParts, " ｜ ")+"</font>"))
		}

		template := "blue"
		if outboxAlerts > 0 || (in.Yunxiao != nil && in.Yunxiao.Incomplete) || (in.Health != nil && in.Health.FailoverActive) {
			template = "orange"
		}
		cardTitle := fmt.Sprintf("%s · %s", title, now.Format("01-02 15:04"))
		card := map[string]any{
			"schema": "2.0",
			"config": map[string]any{"update_multi": true},
			"header": map[string]any{
				"title":    map[string]any{"tag": "plain_text", "content": cardTitle},
				"template": template,
			},
			"body": map[string]any{"elements": elems},
		}
		b, _ := json.Marshal(card)
		return card, len(b)
	}

	level := 0
	card, size := buildWithLevel(0)
	if size > SafeCardByteLimit {
		level = 1
		card, size = buildWithLevel(1)
	}
	if size > SafeCardByteLimit {
		level = 2
		card, size = buildWithLevel(2)
	}

	return Result{
		Slot:         in.Slot,
		Title:        title,
		Preview:      preview,
		ByteSize:     size,
		CompactLevel: level,
		ActiveTasks:  active + personaActive,
		DoneTasks:    done,
		PendingDecs:  pendingDec + personaPendingIx,
		OutboxAlerts: outboxAlerts,
		Yunxiao:      in.Yunxiao,
		Card:         card,
	}
}

func buildYunxiaoElements(yx *YunxiaoSummary, compactLevel int) []map[string]any {
	if yx.Incomplete {
		warn := yx.Warning
		if warn == "" {
			warn = "云效读取不完整，本次不显示数量，请到云效核对。"
		}
		return []map[string]any{mdElem("**" + warn + "**")}
	}
	elems := []map[string]any{
		mdElem(fmt.Sprintf("**云效未完结 %d｜需求 %d｜缺陷 %d**", yx.TotalOpen, yx.ReqCount, yx.BugCount)),
	}
	renderCat := func(label string, total int, buckets []StatusBucket) {
		if total == 0 || len(buckets) == 0 {
			return
		}
		headings := make([]string, 0, len(buckets))
		details := make([]map[string]any, 0, len(buckets))
		for _, b := range buckets {
			h := fmt.Sprintf("%s %d", EscapeLarkPlain(b.Status, 20), len(b.Items))
			headings = append(headings, h)
			if compactLevel == 2 {
				continue
			}
			if compactLevel == 1 {
				links := make([]string, 0, len(b.Items))
				for _, it := range b.Items {
					links = append(links, fmt.Sprintf("[%s](%s)", it.SerialNumber, it.URL))
				}
				details = append(details, mdElem("**"+h+"**\n"+strings.Join(links, " · ")))
			} else {
				lines := make([]string, 0, len(b.Items))
				for _, it := range b.Items {
					lines = append(lines, fmt.Sprintf("[%s](%s) %s", it.SerialNumber, it.URL, it.Subject))
				}
				details = append(details, mdElem("**"+h+"**\n"+strings.Join(lines, "\n")))
			}
		}
		elems = append(elems, mdElem("**"+label+"**　"+strings.Join(headings, " · ")))
		if compactLevel == 2 {
			elems = append(elems, mdElem(fmt.Sprintf("<font color='grey'>%s明细共 %d 条，超出单卡容量上限已省略展开明细，请直接到云效查看。</font>", label, total)))
		} else {
			elems = append(elems, collapsibleElem(fmt.Sprintf("%s明细（%d）", label, total), details))
		}
	}
	renderCat("需求", yx.ReqCount, yx.ReqGroups)
	renderCat("缺陷", yx.BugCount, yx.BugGroups)
	return elems
}

func mdElem(content string) map[string]any {
	return map[string]any{"tag": "markdown", "content": content}
}

func dividerElem() map[string]any {
	return map[string]any{"tag": "hr"}
}

func collapsibleElem(title string, inner []map[string]any) map[string]any {
	return map[string]any{
		"tag":              "collapsible_panel",
		"expanded":         false,
		"background_color": "grey-50",
		"header": map[string]any{
			"title": map[string]any{"tag": "plain_text", "content": title},
			"width": "fill",
		},
		"elements": inner,
	}
}
