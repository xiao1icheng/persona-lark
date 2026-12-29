// Author: xiaolicheng
package cards

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xiao1icheng/persona-lark/internal/redact"
)

// BriefMetric describes one compact KPI cell in a ColleagueBriefCard or hub summary card.
type BriefMetric struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Tone  string `json:"tone,omitempty"` // "" | "accent" | "blue" | "green" | "orange" | "red" | "grey"
}

// BriefFactBox groups objective background or field observations inside a soft grey-50 container.
type BriefFactBox struct {
	Title string   `json:"title,omitempty"`
	Items []string `json:"items,omitempty"`
	Body  string   `json:"body,omitempty"`
}

// BriefDetails holds long reference lists (SNs, order IDs, reconciliation rows) folded by default.
type BriefDetails struct {
	Title    string   `json:"title,omitempty"`
	Items    []string `json:"items,omitempty"`
	Body     string   `json:"body,omitempty"`
	Expanded bool     `json:"expanded,omitempty"`
}

// BriefLink represents one subtle footer reference link separated by ` · `.
type BriefLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// ColleagueBriefSpec configures a restrained Card 2.0 colleague communication brief card.
type ColleagueBriefSpec struct {
	Theme        string         `json:"theme,omitempty"` // "sync" (default/blue) | "done" (green) | "confirm" (orange) | "urgent" (red)
	Lang         string         `json:"lang,omitempty"`  // "zh" (default) | "en" | "auto"
	Title        string         `json:"title"`
	Subtitle     string         `json:"subtitle,omitempty"`
	Tags         []HeaderTag    `json:"tags,omitempty"`
	Summary      string         `json:"summary"`
	ConfirmFocus string         `json:"confirm_focus,omitempty"`
	Metrics      []BriefMetric  `json:"metrics,omitempty"`
	FactBoxes    []BriefFactBox `json:"fact_boxes,omitempty"`
	ActionTitle  string         `json:"action_title,omitempty"`
	Steps        []string       `json:"steps,omitempty"`
	Details      *BriefDetails  `json:"details,omitempty"`
	Links        []BriefLink    `json:"links,omitempty"`
	FooterNote   string         `json:"footer_note,omitempty"`
	ChatPreview  string         `json:"chat_preview,omitempty"`
}

var (
	reBriefCJK       = regexp.MustCompile(`[\p{Han}]`)
	briefFontColors  = map[string]bool{"blue": true, "green": true, "orange": true, "red": true, "grey": true, "wathet": true, "turquoise": true, "indigo": true, "purple": true, "violet": true, "yellow": true, "carmine": true, "lime": true}
	briefThemeLookup = map[string]struct {
		template string
		accent   string
		focusBg  string
	}{
		"sync":    {template: "blue", accent: "blue", focusBg: "blue-50"},
		"done":    {template: "green", accent: "green", focusBg: "green-50"},
		"confirm": {template: "orange", accent: "orange", focusBg: "orange-50"},
		"urgent":  {template: "red", accent: "red", focusBg: "red-50"},
	}
)

// compactMetricsRow renders 1-4 lightweight grey-50 metric cells with mobile-safe weighted flex_mode=none.
// Note: Lark Card 2.0 rejects `corner_radius` on `column` (ErrCode 200621), so columns omit it intentionally.
func compactMetricsRow(metrics []BriefMetric, accent string) map[string]any {
	cols := make([]map[string]any, 0, len(metrics))
	for _, m := range metrics {
		val := strings.TrimSpace(redact.Text(m.Value))
		lbl := strings.TrimSpace(redact.Text(m.Label))
		if val == "" && lbl == "" {
			continue
		}
		tone := strings.ToLower(strings.TrimSpace(m.Tone))
		valMD := "**" + val + "**"
		if tone == "accent" && briefFontColors[accent] {
			valMD = fmt.Sprintf("**<font color='%s'>%s</font>**", accent, val)
		} else if briefFontColors[tone] {
			valMD = fmt.Sprintf("**<font color='%s'>%s</font>**", tone, val)
		}
		cols = append(cols, map[string]any{
			"tag":              "column",
			"width":            "weighted",
			"weight":           1,
			"background_style": "grey-50",
			"padding":          "8px 10px 8px 10px",
			"vertical_spacing": "2px",
			"elements": []map[string]any{
				{"tag": "markdown", "content": valMD, "text_align": "center"},
				{"tag": "markdown", "content": "<font color='grey'>" + lbl + "</font>", "text_align": "center", "text_size": "notation"},
			},
		})
	}
	return map[string]any{
		"tag":                "column_set",
		"flex_mode":          "none",
		"horizontal_spacing": "8px",
		"columns":            cols,
	}
}

func clipBriefMarkdown(s string, maxBytes int, lang string) string {
	if maxBytes <= 0 {
		maxBytes = MaxCardBytes
	}
	if len(s) <= maxBytes {
		return s
	}
	suffix := "\n\n…（内容较长已按 Card 2.0 安全字节上限截断）"
	if lang == "en" {
		suffix = "\n\n... (truncated to stay within Card 2.0 size limit)"
	}
	budget := maxBytes - len(suffix)
	if budget <= 0 {
		cut := maxBytes
		for cut > 0 && !utf8.ValidString(s[:cut]) {
			cut--
		}
		return s[:cut]
	}
	cut := budget
	for cut > 0 && !utf8.ValidString(s[:cut]) {
		cut--
	}
	return s[:cut] + suffix
}

func validateBriefURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", errors.New("链接地址不能为空")
	}
	for _, r := range u {
		if unicode.IsSpace(r) || r < 32 || r == 127 {
			return "", fmt.Errorf("链接包含非法空白或控制字符: %q", u)
		}
	}
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("链接必须为合法 http/https 地址: %q", u)
	}
	return u, nil
}

func escapeBriefLinkLabel(label string) string {
	s := strings.NewReplacer("[", "［", "]", "］", "\r", " ", "\n", " ").Replace(strings.TrimSpace(label))
	return s
}

func escapeBriefLinkURL(raw string) string {
	return strings.NewReplacer("(", "%28", ")", "%29").Replace(raw)
}

func briefCollapsiblePanel(title, bodyMD string, expanded bool) map[string]any {
	return map[string]any{
		"tag":              "collapsible_panel",
		"expanded":         expanded,
		"background_color": "grey-50",
		"border": map[string]any{
			"color":         "grey-200",
			"corner_radius": "8px",
		},
		"padding":          "8px 12px 10px 12px",
		"vertical_spacing": "4px",
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": clip(strings.TrimSpace(title), 80),
			},
			"width": "fill",
			"icon": map[string]any{
				"tag":   "standard_icon",
				"token": "down-small-ccm_outlined",
				"color": "grey",
				"size":  "14px 14px",
			},
			"icon_position":       "right",
			"icon_expanded_angle": -180,
		},
		"elements": []map[string]any{
			md(bodyMD),
		},
	}
}

// ColleagueBriefCard renders a restrained Card 2.0 communication brief designed for personal-identity
// colleague/group messaging (tinted header -> concise summary -> optional metrics -> grey-50 fact box ->
// blue numbered steps -> optional collapsible details -> subtle footer links).
func ColleagueBriefCard(spec ColleagueBriefSpec) (map[string]any, error) {
	themeKey := strings.ToLower(strings.TrimSpace(spec.Theme))
	if themeKey == "" {
		themeKey = "sync"
	}
	theme, ok := briefThemeLookup[themeKey]
	if !ok {
		return nil, fmt.Errorf("不支持的卡片主题 %q（可选 sync / done / confirm / urgent）", spec.Theme)
	}

	lang := strings.ToLower(strings.TrimSpace(spec.Lang))
	if lang == "" {
		lang = "zh"
	}
	if lang != "zh" && lang != "en" && lang != "auto" {
		return nil, fmt.Errorf("不支持的语言模式 %q（可选 zh / en / auto）", spec.Lang)
	}

	title := strings.TrimSpace(redact.Text(spec.Title))
	if title == "" {
		return nil, errors.New("沟通卡片标题不能为空")
	}
	summary := SanitizeLarkMarkdown(redact.Text(strings.TrimSpace(spec.Summary)))
	if summary == "" {
		return nil, errors.New("沟通卡片开篇摘要不能为空")
	}
	if len(spec.Metrics) > 4 {
		return nil, fmt.Errorf("指标条最多 4 项（当前 %d）", len(spec.Metrics))
	}
	if len(spec.FactBoxes) > 3 {
		return nil, fmt.Errorf("事实盒最多 3 块（当前 %d）", len(spec.FactBoxes))
	}
	if len(spec.Links) > 4 {
		return nil, fmt.Errorf("底部溯源链接最多 4 条（当前 %d）", len(spec.Links))
	}

	// Validate metrics & links upfront.
	for _, m := range spec.Metrics {
		if strings.TrimSpace(m.Label) == "" || strings.TrimSpace(m.Value) == "" {
			return nil, errors.New("metrics 每项必须同时包含 label 和 value")
		}
	}
	linkParts := make([]string, 0, len(spec.Links))
	for _, lk := range spec.Links {
		lbl := escapeBriefLinkLabel(redact.Text(lk.Label))
		if lbl == "" {
			return nil, errors.New("links 每项必须包含 label")
		}
		validURL, err := validateBriefURL(lk.URL)
		if err != nil {
			return nil, err
		}
		linkParts = append(linkParts, fmt.Sprintf("[%s](%s)", lbl, escapeBriefLinkURL(validURL)))
	}

	// Prepare fact boxes & steps.
	type preparedFact struct {
		title string
		items []string
		body  string
	}
	facts := make([]preparedFact, 0, len(spec.FactBoxes))
	for _, fb := range spec.FactBoxes {
		ft := strings.TrimSpace(redact.Text(fb.Title))
		fbody := SanitizeLarkMarkdown(redact.Text(strings.TrimSpace(fb.Body)))
		fitems := make([]string, 0, len(fb.Items))
		for _, it := range fb.Items {
			cleaned := SanitizeLarkMarkdown(redact.Text(strings.TrimSpace(it)))
			if cleaned != "" {
				fitems = append(fitems, cleaned)
			}
		}
		if len(fitems) == 0 && fbody == "" {
			return nil, errors.New("fact_boxes 每项至少需要 items 或 body")
		}
		facts = append(facts, preparedFact{title: ft, items: fitems, body: fbody})
	}

	steps := make([]string, 0, len(spec.Steps))
	for _, st := range spec.Steps {
		cleaned := SanitizeLarkMarkdown(redact.Text(strings.TrimSpace(st)))
		if cleaned != "" {
			steps = append(steps, cleaned)
		}
	}

	var detailsTitle, detailsBody string
	var detailsExpanded bool
	if spec.Details != nil {
		detailsTitle = strings.TrimSpace(redact.Text(spec.Details.Title))
		if detailsTitle == "" {
			if lang == "en" {
				detailsTitle = "Show full details"
			} else {
				detailsTitle = "展开查看详细清单"
			}
		}
		var parts []string
		if b := SanitizeLarkMarkdown(redact.Text(strings.TrimSpace(spec.Details.Body))); b != "" {
			parts = append(parts, b)
		}
		var bullets []string
		for _, it := range spec.Details.Items {
			if cleaned := SanitizeLarkMarkdown(redact.Text(strings.TrimSpace(it))); cleaned != "" {
				bullets = append(bullets, "· "+cleaned)
			}
		}
		if len(bullets) > 0 {
			parts = append(parts, strings.Join(bullets, "\n"))
		}
		detailsBody = strings.Join(parts, "\n\n")
		if detailsBody == "" {
			return nil, errors.New("details 至少需要 items 或 body")
		}
		detailsExpanded = spec.Details.Expanded
	}

	confirmFocus := SanitizeLarkMarkdown(redact.Text(strings.TrimSpace(spec.ConfirmFocus)))
	actionTitle := strings.TrimSpace(redact.Text(spec.ActionTitle))
	footerNote := SanitizeLarkMarkdown(redact.Text(strings.TrimSpace(spec.FooterNote)))
	preview := strings.TrimSpace(redact.Text(spec.ChatPreview))
	if preview == "" {
		preview = title
	}

	build := func(detailsBudget, summaryBudget int) map[string]any {
		elems := make([]map[string]any, 0, 8)
		elems = append(elems, md(clipBriefMarkdown(summary, summaryBudget, lang)))

		if confirmFocus != "" {
			focusLabel := "本次仅需确认"
			if lang == "en" {
				focusLabel = "Action needed"
			}
			elems = append(elems, highlightBox(theme.focusBg, md(fmt.Sprintf("**<font color='%s'>%s</font>**\n%s", theme.accent, focusLabel, confirmFocus))))
		}

		if len(spec.Metrics) > 0 {
			elems = append(elems, compactMetricsRow(spec.Metrics, theme.accent))
		}

		for _, fb := range facts {
			var boxElems []map[string]any
			if fb.title != "" {
				boxElems = append(boxElems, md("**"+fb.title+"**"))
			}
			if len(fb.items) > 0 {
				lines := make([]string, len(fb.items))
				for i, it := range fb.items {
					lines[i] = "· " + it
				}
				boxElems = append(boxElems, md(strings.Join(lines, "\n")))
			}
			if fb.body != "" {
				boxElems = append(boxElems, md(fb.body))
			}
			elems = append(elems, highlightBox("grey-50", boxElems...))
		}

		if len(steps) > 0 {
			stepLines := make([]string, len(steps))
			for i, st := range steps {
				stepLines[i] = fmt.Sprintf("%d. %s", i+1, st)
			}
			content := strings.Join(stepLines, "\n")
			if actionTitle != "" {
				content = "**" + actionTitle + "**\n" + content
			}
			elems = append(elems, md(content))
		} else if actionTitle != "" {
			elems = append(elems, md("**"+actionTitle+"**"))
		}

		if detailsBody != "" {
			clippedDetails := clipBriefMarkdown(detailsBody, detailsBudget, lang)
			elems = append(elems, briefCollapsiblePanel(detailsTitle, clippedDetails, detailsExpanded))
		}

		if len(linkParts) > 0 {
			elems = append(elems, md(strings.Join(linkParts, "  ·  ")))
		}
		if footerNote != "" {
			elems = append(elems, mdNotation("<font color='grey'>"+footerNote+"</font>"))
		}

		card := baseCardWithHeader(CardHeader{
			Title:          title,
			Subtitle:       spec.Subtitle,
			Template:       theme.template,
			Tags:           spec.Tags,
			SummaryPreview: preview,
		}, elems)
		if cfg, ok := card["config"].(map[string]any); ok {
			cfg["width_mode"] = "default"
		}
		if body, ok := card["body"].(map[string]any); ok {
			body["padding"] = "12px 14px 16px 14px"
			body["vertical_spacing"] = "12px"
		}
		return card
	}

	card := build(12000, 8000)
	if raw, err := json.Marshal(card); err == nil && len(raw) > MaxCardBytes {
		over := len(raw) - MaxCardBytes + 1024
		if detailsBody != "" {
			nextDetails := len(detailsBody) - over
			if nextDetails < 600 {
				nextDetails = 600
			}
			card = build(nextDetails, 8000)
			raw, _ = json.Marshal(card)
		}
		if len(raw) > MaxCardBytes {
			over2 := len(raw) - MaxCardBytes + 1024
			nextSum := len(summary) - over2
			if nextSum < 800 {
				nextSum = 800
			}
			card = build(600, nextSum)
			raw, _ = json.Marshal(card)
		}
		if len(raw) > MaxCardBytes {
			return nil, fmt.Errorf("卡片体积 %d 字节超过安全上限 %d 字节，请精简正文或将明细移至云文档", len(raw), MaxCardBytes)
		}
	}

	if lang == "en" {
		raw, _ := json.Marshal(card)
		if reBriefCJK.Match(raw) {
			return nil, errors.New("英文沟通卡片（lang=en）检出中文字符残留，已阻断构造")
		}
	}

	return card, nil
}

// ColleagueBriefFallbackPost renders a clean Lark `post` rich-text payload preserving the brief's
// structure when an endpoint explicitly rejects interactive card payloads.
func ColleagueBriefFallbackPost(spec ColleagueBriefSpec) map[string]any {
	lang := strings.ToLower(strings.TrimSpace(spec.Lang))
	localeKey := "zh_cn"
	if lang == "en" {
		localeKey = "en_us"
	}
	var rows [][]map[string]any
	addLine := func(s string) {
		s = strings.TrimSpace(redact.Text(s))
		if s != "" {
			rows = append(rows, []map[string]any{{"tag": "text", "text": s}})
		}
	}
	addLine(spec.Summary)
	if cf := strings.TrimSpace(spec.ConfirmFocus); cf != "" {
		prefix := "【本次仅需确认】"
		if lang == "en" {
			prefix = "[Action Needed] "
		}
		addLine(prefix + cf)
	}
	if len(spec.Metrics) > 0 {
		parts := make([]string, 0, len(spec.Metrics))
		for _, m := range spec.Metrics {
			parts = append(parts, fmt.Sprintf("%s: %s", strings.TrimSpace(m.Label), strings.TrimSpace(m.Value)))
		}
		addLine(strings.Join(parts, " | "))
	}
	for _, fb := range spec.FactBoxes {
		if t := strings.TrimSpace(fb.Title); t != "" {
			addLine("【" + t + "】")
		}
		for _, it := range fb.Items {
			if s := strings.TrimSpace(it); s != "" {
				addLine("· " + s)
			}
		}
		addLine(fb.Body)
	}
	if t := strings.TrimSpace(spec.ActionTitle); t != "" {
		addLine("【" + t + "】")
	}
	for i, st := range spec.Steps {
		if s := strings.TrimSpace(st); s != "" {
			addLine(fmt.Sprintf("%d. %s", i+1, s))
		}
	}
	if len(spec.Links) > 0 {
		var linkRow []map[string]any
		for _, lk := range spec.Links {
			validURL, err := validateBriefURL(lk.URL)
			if err != nil {
				continue
			}
			lbl := strings.TrimSpace(redact.Text(lk.Label))
			if lbl == "" {
				continue
			}
			if len(linkRow) > 0 {
				linkRow = append(linkRow, map[string]any{"tag": "text", "text": "  ·  "})
			}
			linkRow = append(linkRow, map[string]any{"tag": "a", "text": lbl, "href": validURL})
		}
		if len(linkRow) > 0 {
			rows = append(rows, linkRow)
		}
	}
	return map[string]any{
		localeKey: map[string]any{
			"title":   strings.TrimSpace(redact.Text(spec.Title)),
			"content": rows,
		},
	}
}
