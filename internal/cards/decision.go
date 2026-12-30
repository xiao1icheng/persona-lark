// Author: xiaolicheng
package cards

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xiao1icheng/persona-lark/internal/redact"
)

// HeaderTag represents a Card 2.0 header text_tag pill.
type HeaderTag struct {
	Text  string
	Color string
}

// CardHeader defines a structured Lark Card 2.0 header with optional subtitle and status tags.
type CardHeader struct {
	Title          string
	Subtitle       string
	Template       string
	Tags           []HeaderTag
	SummaryPreview string
}

// ApprovalOption describes one interactive choice on a decision/approval card.
// Value carries the exact callback string expected by Persona Hub writeback; Label is the human-facing title.
type ApprovalOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
	Value       string `json:"value,omitempty"`
	Tone        string `json:"tone,omitempty"` // "" | "primary" | "default" | "danger"
}

// ApprovalFormOtherValue is the sentinel option value emitted in Card 2.0 decision forms
// when the owner wants to supply a custom answer via that question's dedicated q_<i>_other input
// (or legacy form-level custom_note for already-sent cards).
const ApprovalFormOtherValue = "__other__"

// ApprovalFormOtherInputName returns the Card 2.0 form field name for question idx's inline
// custom-answer / tweak input placed directly below its selector.
func ApprovalFormOtherInputName(idx int) string {
	return fmt.Sprintf("q_%d_other", idx)
}

// ApprovalQuestion describes one question inside a multi-question or multi-select decision form card.
type ApprovalQuestion struct {
	Key         string           `json:"key"`
	Header      string           `json:"header,omitempty"`
	Question    string           `json:"question"`
	Body        string           `json:"body,omitempty"`
	MultiSelect bool             `json:"multi_select,omitempty"`
	Options     []ApprovalOption `json:"options,omitempty"`
}

// ApprovalFormCardSpec configures a Card 2.0 interactive form decision card for multi-question,
// multi-select, or optionless free-text Persona interactions.
type ApprovalFormCardSpec struct {
	Title          string
	Subtitle       string
	Template       string
	Tag            *HeaderTag
	QuestionID     string
	ContextMeta    string
	Deadline       string
	Questions      []ApprovalQuestion
	ErrorBanner    string
	FooterHint     string
	SummaryPreview string
}

// AnsweredChoiceItem captures one resolved question/choice pair for multi-question answered cards.
type AnsweredChoiceItem struct {
	Question string
	Choice   string
}

// ClientHandoffCardSpec configures an honest, compact Card 2.0 reminder when an interaction
// genuinely cannot be written back from Lark (e.g. Codex/Antigravity desktop native dialogs,
// read-only -> execute permission escalations, or loop-broken prompts).
type ClientHandoffCardSpec struct {
	Version         string
	Title           string
	Subtitle        string
	Template        string // "orange" | "red" | "grey"
	Tag             *HeaderTag
	QuestionID      string
	ContextMeta     string
	Preview         string
	DetailBody      string
	ReadOnlyOptions []string
	ReasonNotice    string
	FocusClient     string // "" | "codex" | "antigravity" | "persona"
	FocusButtonText string
	SessionURL      string
	URLButtonText   string
	FooterHint      string
	SummaryPreview  string
}

// ApprovalCardSpec configures a rich Lark Card 2.0 pending decision/approval card.
type ApprovalCardSpec struct {
	Version, SessionURL string
	Restricted          []string
	Title               string
	Subtitle            string
	Template            string
	Tag                 *HeaderTag
	QuestionID          string
	ContextMeta         string
	Body                string
	Deadline            string
	Options             []ApprovalOption
	FooterHint          string
	SummaryPreview      string
}

// AnsweredCardSpec configures a rich Lark Card 2.0 resolved/voided decision card that preserves context.
type AnsweredCardSpec struct {
	Title             string
	Template          string
	Tag               *HeaderTag
	Choice            string
	ChoiceDescription string
	OptionKey         string // e.g. "A", "B", "C" when resolved from a lettered decision card
	MultiChoices      []AnsweredChoiceItem
	CustomNote        string
	ContextMeta       string
	PromptSummary     string
	SourceLabel       string // e.g. "Lark 卡片" | "Lark 表单" | "Lark 话题回复" | "Persona 客户端"
	RecordedAt        time.Time
	IsVoid            bool
	IsExternal        bool
}

// ApprovalReminderSpec configures a structured Lark Card 2.0 reminder for an unanswered decision card.
type ApprovalReminderSpec struct {
	Title         string
	QuestionID    string
	TaskTitle     string
	ContextMeta   string
	PromptSummary string
	Waited        time.Duration
	Options       []ApprovalOption
	QuestionCount int
	IsForm        bool
}

var (
	reOptionLetterPrefix = regexp.MustCompile(`^(?:方案\s*)?([A-Z])\s*[·.、:：\-]\s*`)
	reRecommendSuffix    = regexp.MustCompile(`\s*[（(\[]\s*(?:推荐|建议|Recommended|recommended)\s*[）)\]]$`)
	reListLeadIn         = regexp.MustCompile(`^(\s*(?:[-*•]|\d+[.、)])\s+)([^：\n*` + "`" + `\[\]]{2,80})：(.)`)
	reListParenLeadIn    = regexp.MustCompile(`^([^（(\n]{2,26})([（(][^）)\n]+[）)])$`)
	reAnsweredSuffix     = regexp.MustCompile(`\s*·\s*(?:已确认|已处理|已失效|已回复)$`)
)

func baseCardWithHeader(h CardHeader, elements []map[string]any) map[string]any {
	tpl := strings.TrimSpace(h.Template)
	if tpl == "" {
		tpl = "blue"
	}
	safeTitle := strings.TrimSpace(redact.Text(h.Title))
	safeSubtitle := strings.TrimSpace(redact.Text(h.Subtitle))
	header := map[string]any{
		"title":    map[string]any{"tag": "plain_text", "content": safeTitle},
		"template": tpl,
	}
	if safeSubtitle != "" {
		header["subtitle"] = map[string]any{"tag": "plain_text", "content": clip(safeSubtitle, 96)}
	}
	if len(h.Tags) > 0 {
		tags := make([]map[string]any, 0, min(len(h.Tags), 3))
		for _, t := range h.Tags {
			if len(tags) >= 3 {
				break
			}
			txt := strings.TrimSpace(t.Text)
			if txt == "" {
				continue
			}
			color := normalizeTagColor(t.Color, tpl)
			tags = append(tags, map[string]any{
				"tag":   "text_tag",
				"text":  map[string]any{"tag": "plain_text", "content": txt},
				"color": color,
			})
		}
		if len(tags) > 0 {
			header["text_tag_list"] = tags
		}
	}

	cfg := map[string]any{"update_multi": true}
	preview := strings.TrimSpace(redact.Text(h.SummaryPreview))
	if preview == "" {
		preview = safeTitle
		if safeSubtitle != "" {
			preview += " · " + safeSubtitle
		}
	}
	if preview != "" {
		cfg["summary"] = map[string]any{"content": clip(preview, 80)}
	}

	return map[string]any{
		"schema": "2.0",
		"config": cfg,
		"header": header,
		"body": map[string]any{
			"direction":        "vertical",
			"padding":          "12px 12px 16px 12px",
			"vertical_spacing": "10px",
			"elements":         elements,
		},
	}
}

func normalizeTagColor(color, template string) string {
	c := strings.ToLower(strings.TrimSpace(color))
	if c == "grey" || c == "gray" || c == "default" {
		return "neutral"
	}
	if c != "" {
		return c
	}
	switch strings.ToLower(strings.TrimSpace(template)) {
	case "green":
		return "green"
	case "orange":
		return "orange"
	case "red", "carmine":
		return "red"
	case "turquoise":
		return "turquoise"
	case "wathet":
		return "wathet"
	case "indigo":
		return "indigo"
	case "yellow":
		return "yellow"
	case "grey", "default":
		return "neutral"
	default:
		return "blue"
	}
}

func hrElem() map[string]any {
	return map[string]any{"tag": "hr", "margin": "4px 0px 4px 0px"}
}

func mdNotation(content string) map[string]any {
	return map[string]any{
		"tag":       "markdown",
		"content":   content,
		"text_size": "notation",
	}
}

func fullWidthButton(text string, value map[string]any, btnType string) map[string]any {
	if btnType == "" {
		btnType = "default"
	}
	return map[string]any{
		"tag":   "button",
		"text":  map[string]any{"tag": "plain_text", "content": clip(strings.TrimSpace(text), 96)},
		"type":  btnType,
		"size":  "medium",
		"width": "fill",
		"behaviors": []map[string]any{
			{"type": "callback", "value": value},
		},
	}
}

func highlightBox(bgStyle string, elements ...map[string]any) map[string]any {
	if strings.TrimSpace(bgStyle) == "" {
		bgStyle = "grey-50"
	}
	return map[string]any{
		"tag":       "column_set",
		"flex_mode": "none",
		"columns": []map[string]any{
			{
				"tag":              "column",
				"width":            "weighted",
				"weight":           1,
				"background_style": bgStyle,
				"padding":          "10px 12px 10px 12px",
				"vertical_spacing": "4px",
				"elements":         elements,
			},
		},
	}
}

// EnhanceDecisionMarkdown cleans up dense plain-text walls into scannable Lark Card 2.0 Markdown
// by promoting unformatted section headers and numbered/bulleted "标题：内容" lead-ins to bold text
// while preserving code fences, URLs, timestamps, and existing Markdown formatting untouched.
func EnhanceDecisionMarkdown(s string) string {
	sanitized := SanitizeLarkMarkdown(s)
	if strings.TrimSpace(sanitized) == "" {
		return ""
	}
	lines := strings.Split(sanitized, "\n")
	out := make([]string, 0, len(lines)+4)
	inCodeFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inCodeFence = !inCodeFence
			out = append(out, line)
			continue
		}
		if inCodeFence || trimmed == "" {
			out = append(out, line)
			continue
		}
		if strings.HasPrefix(trimmed, ">") || strings.HasPrefix(trimmed, "|") || strings.Contains(trimmed, "**") {
			out = append(out, line)
			continue
		}
		if m := reListLeadIn.FindStringSubmatch(line); len(m) == 4 {
			lead := strings.TrimSpace(m[2])
			if lead != "" && !strings.Contains(lead, "http://") && !strings.Contains(lead, "https://") {
				rest := line[len(m[1])+len(m[2])+len("："):]
				if utf8.RuneCountInString(lead) <= 26 {
					out = append(out, m[1]+"**"+m[2]+"**："+rest)
					continue
				}
				if pm := reListParenLeadIn.FindStringSubmatch(m[2]); len(pm) == 3 {
					core := strings.TrimSpace(pm[1])
					if core != "" {
						out = append(out, m[1]+"**"+pm[1]+"**"+pm[2]+"："+rest)
						continue
					}
				}
			}
		}
		if isPlainSectionHeading(trimmed) {
			if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
				out = append(out, "")
			}
			out = append(out, "**"+trimmed+"**")
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(reMultiBlank.ReplaceAllString(strings.Join(out, "\n"), "\n\n"))
}

func isPlainSectionHeading(trimmed string) bool {
	if !strings.HasSuffix(trimmed, "：") && !strings.HasSuffix(trimmed, ":") {
		return false
	}
	if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "•") || strings.HasPrefix(trimmed, "`") {
		return false
	}
	if len(trimmed) > 0 && trimmed[0] >= '0' && trimmed[0] <= '9' {
		return false
	}
	if strings.Contains(trimmed, "http://") || strings.Contains(trimmed, "https://") || strings.Contains(trimmed, "<") {
		return false
	}
	body := strings.TrimRight(trimmed, "：:")
	rc := utf8.RuneCountInString(body)
	if rc < 2 || rc > 42 {
		return false
	}
	// Avoid bolding full prose sentences that contain another colon or sentence-ending punctuation.
	if strings.ContainsAny(body, "。！？;；") {
		return false
	}
	return true
}

// OptionsFromStrings lifts plain option label strings into structured ApprovalOption entries,
// automatically recognizing recommendation suffixes such as "（推荐）" or "(Recommended)".
func OptionsFromStrings(labels []string) []ApprovalOption {
	if len(labels) == 0 {
		return nil
	}
	out := make([]ApprovalOption, 0, len(labels))
	for _, raw := range labels {
		lbl := strings.TrimSpace(raw)
		if lbl == "" {
			continue
		}
		out = append(out, ApprovalOption{
			Label:       lbl,
			Value:       lbl,
			Recommended: hasRecommendMarker(lbl),
		})
	}
	return out
}

func hasRecommendMarker(label string) bool {
	s := strings.TrimSpace(label)
	if s == "" {
		return false
	}
	if reRecommendSuffix.MatchString(s) {
		return true
	}
	low := strings.ToLower(s)
	return strings.Contains(s, "（推荐）") || strings.Contains(s, "(推荐)") || strings.Contains(low, "(recommended)")
}

func cleanOptionDisplayTitle(label string) string {
	s := strings.TrimSpace(label)
	s = reOptionLetterPrefix.ReplaceAllString(s, "")
	s = reRecommendSuffix.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func optionLetterKey(idx int) string {
	if idx >= 0 && idx < 26 {
		return string(rune('A' + idx))
	}
	return fmt.Sprintf("%d", idx+1)
}

// NormalizeApprovalOptions fills missing Value fields and detects recommendation markers consistently.
func NormalizeApprovalOptions(opts []ApprovalOption) []ApprovalOption {
	if len(opts) == 0 {
		return nil
	}
	out := make([]ApprovalOption, 0, len(opts))
	for _, o := range opts {
		lbl := strings.TrimSpace(o.Label)
		val := strings.TrimSpace(o.Value)
		if lbl == "" && val == "" {
			continue
		}
		if lbl == "" {
			lbl = val
		}
		if val == "" {
			val = lbl
		}
		rec := o.Recommended || hasRecommendMarker(lbl)
		out = append(out, ApprovalOption{
			Label:       lbl,
			Description: strings.TrimSpace(o.Description),
			Recommended: rec,
			Value:       val,
			Tone:        strings.TrimSpace(o.Tone),
		})
	}
	return out
}

// UseLetteredOptionLayout decides uniformly at the card level whether options should render in
// structured "A · 标题 -> 选择方案 A（推荐） -> 说明" blocks (for 3+ options or any long option title)
// or in compact direct-label full-width buttons (for 1-2 short action choices like 允许继续 / 拒绝).
func UseLetteredOptionLayout(opts []ApprovalOption) bool {
	if len(opts) >= 3 {
		return true
	}
	for _, o := range opts {
		if utf8.RuneCountInString(cleanOptionDisplayTitle(o.Label)) > 14 {
			return true
		}
	}
	return false
}

// IsOptionLabelMatch reports whether two option labels refer to the same logical option
// (ignoring letter prefixes like "A · " and recommendation suffixes like "（推荐）").
func IsOptionLabelMatch(a, b string) bool {
	sa, sb := strings.TrimSpace(a), strings.TrimSpace(b)
	if sa == "" || sb == "" {
		return false
	}
	if strings.EqualFold(sa, sb) {
		return true
	}
	ca, cb := cleanOptionDisplayTitle(sa), cleanOptionDisplayTitle(sb)
	return ca != "" && cb != "" && strings.EqualFold(ca, cb)
}

// MatchApprovalOption finds the option matching choice (by exact Value/Label, cleaned title, or letter key) and
// returns its letter key (when card used lettered layout), display title, and description.
func MatchApprovalOption(opts []ApprovalOption, choice string) (optKey, displayTitle, desc string, matched bool) {
	norm := NormalizeApprovalOptions(opts)
	want := strings.TrimSpace(choice)
	if want == "" || len(norm) == 0 {
		return "", "", "", false
	}
	lettered := UseLetteredOptionLayout(norm)
	wantLetter := ""
	if lettered {
		compact := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(want, "选择方案"), "方案")))
		compact = strings.TrimSpace(reRecommendSuffix.ReplaceAllString(compact, ""))
		if len(compact) == 1 && compact[0] >= 'A' && compact[0] <= 'Z' {
			wantLetter = compact
		}
	}
	for i, o := range norm {
		letter := optionLetterKey(i)
		if strings.EqualFold(want, o.Value) || strings.EqualFold(want, o.Label) ||
			IsOptionLabelMatch(want, o.Label) || (wantLetter != "" && wantLetter == letter) {
			key := ""
			if lettered {
				key = letter
			}
			title := cleanOptionDisplayTitle(o.Label)
			if !lettered || title == "" {
				title = o.Label
			}
			return key, title, o.Description, true
		}
	}
	return "", "", "", false
}

func appendApprovalOptionElements(elems []map[string]any, questionID, version string, rawOpts []ApprovalOption) []map[string]any {
	opts := NormalizeApprovalOptions(rawOpts)
	if len(opts) == 0 {
		return elems
	}
	hasExplicitRec := false
	for _, o := range opts {
		if o.Recommended {
			hasExplicitRec = true
			break
		}
	}
	lettered := UseLetteredOptionLayout(opts)
	for idx, opt := range opts {
		isPrimary := opt.Recommended || (!hasExplicitRec && idx == 0)
		btnType := "default"
		switch strings.ToLower(opt.Tone) {
		case "danger":
			btnType = "danger"
		case "primary":
			btnType = "primary_filled"
		case "default":
			btnType = "default"
		default:
			if isPrimary {
				btnType = "primary_filled"
			}
		}

		val := map[string]any{
			"kind":  "answer",
			"id":    questionID,
			"label": opt.Value,
		}

		if version != "" {
			val["ver"] = version
		}
		if lettered {
			letter := optionLetterKey(idx)
			title := cleanOptionDisplayTitle(opt.Label)
			if title == "" {
				title = opt.Label
			}
			heading := fmt.Sprintf("**%s · %s**", letter, redact.Text(title))
			if opt.Recommended {
				heading += " <text_tag color='blue'>推荐</text_tag>"
			}
			btnText := fmt.Sprintf("选择方案 %s", letter)
			if opt.Recommended {
				btnText = fmt.Sprintf("选择方案 %s（推荐）", letter)
			}
			elems = append(elems, md(heading))
			elems = append(elems, fullWidthButton(btnText, val, btnType))
		} else {
			elems = append(elems, fullWidthButton(redact.Text(opt.Label), val, btnType))
		}
		if opt.Description != "" {
			elems = append(elems, mdNotation("<font color='grey'>"+redact.Text(opt.Description)+"</font>"))
		}
	}
	return elems
}

func defaultApprovalTag(template string) HeaderTag {
	switch strings.ToLower(strings.TrimSpace(template)) {
	case "turquoise":
		return HeaderTag{Text: "待启动", Color: "turquoise"}
	case "orange":
		return HeaderTag{Text: "待审批", Color: "orange"}
	case "red":
		return HeaderTag{Text: "请重试", Color: "red"}
	default:
		return HeaderTag{Text: "待拍板", Color: "blue"}
	}
}

// Check the final wire size, including header, callback values and URLs.
func boundedDecision(card map[string]any) map[string]any {
	for {
		if raw, err := json.Marshal(card); err == nil && len(raw) <= MaxCardBytes {
			return card
		}
		card = baseCardWithHeader(CardHeader{Title: "请在 Persona 客户端查看", Template: "grey"}, []map[string]any{md("卡片内容过长。回环地址仅限电脑端本机使用，手机端请打开 Persona 客户端查看。")})
	}
}

// ApprovalCardWithSpec renders a clean, structured Lark Card 2.0 decision/approval card with
// header subtitle, status pill, compact context strip, scannable Markdown body, uniform full-width
// option blocks, and strict 28 KB byte-budget safety.
func ApprovalCardWithSpec(spec ApprovalCardSpec) map[string]any {
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		title = "请你决定"
	}
	tpl := strings.TrimSpace(spec.Template)
	if tpl == "" {
		tpl = "blue"
	}
	subtitle := strings.TrimSpace(spec.Subtitle)
	if subtitle == "" {
		parts := []string{"请选择一项"}
		if dl := strings.TrimSpace(spec.Deadline); dl != "" {
			parts = append(parts, dl)
		}
		subtitle = strings.Join(parts, " · ")
	} else if dl := strings.TrimSpace(spec.Deadline); dl != "" && !strings.Contains(subtitle, dl) {
		subtitle += " · " + dl
	}

	tag := defaultApprovalTag(tpl)
	if spec.Tag != nil && strings.TrimSpace(spec.Tag.Text) != "" {
		tag = *spec.Tag
	}

	opts := NormalizeApprovalOptions(spec.Options)
	metaText := strings.TrimSpace(redact.Text(spec.ContextMeta))
	bodyText := EnhanceDecisionMarkdown(redact.Text(spec.Body))
	footerText := strings.TrimSpace(spec.FooterHint)
	if footerText == "" {
		footerText = "点击按钮立即生效，也可直接在本话题回复文字补充说明。"
	}

	build := func(bodyBudget int) map[string]any {
		elems := make([]map[string]any, 0, len(opts)*3+6)
		if metaText != "" {
			elems = append(elems, highlightBox("grey-50", mdNotation("<font color='grey'>"+clip(metaText, 240)+"</font>")))
		}
		if bodyText != "" {
			elems = append(elems, md(ClipCardMarkdown(bodyText, bodyBudget)))
		}
		if len(opts) > 0 {
			if len(elems) > 0 {
				elems = append(elems, hrElem())
			}
			elems = appendApprovalOptionElements(elems, spec.QuestionID, spec.Version, opts)
		}
		if len(spec.Restricted) > 0 {
			elems = append(elems, hrElem(), md("**仅限 Persona 客户端授权（只读）**\n"+redact.Text(strings.Join(spec.Restricted, "\n"))))
			if spec.SessionURL != "" {
				elems = append(elems, fullWidthOpenURLButton("电脑端打开 Persona 待办页", spec.SessionURL, "default"))
			}
			elems = append(elems, mdNotation("手机端请使用 Persona 客户端。改派仅请求方案，不授予执行权。"), fullWidthButton("请督办拟定可执行任务改派方案", map[string]any{"kind": "taskask_reassign", "id": spec.QuestionID, "ver": spec.Version}, "default"))
		}
		elems = append(elems, mdNotation("<font color='grey'>"+footerText+"</font>"))

		return baseCardWithHeader(CardHeader{
			Title:          title,
			Subtitle:       subtitle,
			Template:       tpl,
			Tags:           []HeaderTag{tag},
			SummaryPreview: spec.SummaryPreview,
		}, elems)
	}

	card := build(12000)
	if raw, err := json.Marshal(card); err == nil && len(raw) > MaxCardBytes {
		over := len(raw) - MaxCardBytes + 1024
		nextBudget := len(bodyText) - over
		if nextBudget < 1200 {
			nextBudget = 1200
		}
		card = build(nextBudget)
	}
	return boundedDecision(card)
}

// AnsweredCardWithSpec replaces a pending decision card with a context-preserving final card
// (green for confirmed/synced, grey for voided) featuring a separated decision highlight block
// and a clean recorded timestamp footer.
func AnsweredCardWithSpec(spec AnsweredCardSpec) map[string]any {
	title := strings.TrimSpace(reAnsweredSuffix.ReplaceAllString(strings.TrimSpace(spec.Title), ""))
	if title == "" {
		if spec.IsVoid {
			title = "拍板已失效"
		} else {
			title = "请你决定"
		}
	}
	choice := clip(strings.TrimSpace(redact.Text(spec.Choice)), 400)
	choiceDesc := clip(strings.TrimSpace(redact.Text(spec.ChoiceDescription)), 800)
	optKey := strings.TrimSpace(spec.OptionKey)

	tpl := strings.TrimSpace(spec.Template)
	if tpl == "" {
		if spec.IsVoid {
			tpl = "grey"
		} else {
			tpl = "green"
		}
	}

	tag := HeaderTag{Text: "已确认", Color: "green"}
	if spec.IsVoid {
		tag = HeaderTag{Text: "已失效", Color: "neutral"}
	} else if spec.IsExternal {
		tag = HeaderTag{Text: "已处理", Color: "green"}
	}
	if spec.Tag != nil && strings.TrimSpace(spec.Tag.Text) != "" {
		tag = *spec.Tag
	}

	choiceDisplay := choice
	if optKey != "" && choice != "" {
		choiceDisplay = optKey + " · " + cleanOptionDisplayTitle(choice)
	}

	subtitle := ""
	switch {
	case spec.IsVoid:
		if choice != "" {
			subtitle = "已失效 · " + clip(choice, 60)
		} else {
			subtitle = "卡片已失效"
		}
	case spec.IsExternal:
		subtitle = "已在 Persona 客户端完成确认"
	case len(spec.MultiChoices) > 1:
		subtitle = fmt.Sprintf("已完成全部 %d 题拍板", len(spec.MultiChoices))
	case len(spec.MultiChoices) == 1 && strings.TrimSpace(spec.MultiChoices[0].Choice) != "":
		subtitle = "已选择 · " + clip(strings.TrimSpace(redact.Text(spec.MultiChoices[0].Choice)), 64)
	case optKey != "":
		subtitle = "已选择 " + clip(choiceDisplay, 64)
	case choice != "":
		subtitle = "已选择 · " + clip(choice, 64)
	default:
		subtitle = "已收到拍板结果"
	}

	recordedAt := spec.RecordedAt
	if recordedAt.IsZero() {
		recordedAt = time.Now()
	}
	stamp := recordedAt.Local().Format("01/02 15:04")
	srcLabel := strings.TrimSpace(spec.SourceLabel)
	actionVerb := "已记录"
	switch {
	case spec.IsVoid:
		if srcLabel == "" {
			srcLabel = "Lark 卡片"
		}
		actionVerb = "已失效"
	case spec.IsExternal:
		if srcLabel == "" {
			srcLabel = "Persona 客户端"
		}
		actionVerb = "已同步"
	default:
		if srcLabel == "" {
			srcLabel = "Lark 卡片"
		}
	}

	metaText := strings.TrimSpace(redact.Text(spec.ContextMeta))
	promptText := EnhanceDecisionMarkdown(redact.Text(clip(strings.TrimSpace(spec.PromptSummary), 2400)))

	build := func(promptBudget int) map[string]any {
		var elems []map[string]any
		if metaText != "" {
			elems = append(elems, highlightBox("grey-50", mdNotation("<font color='grey'>"+clip(metaText, 240)+"</font>")))
		}
		if promptText != "" {
			elems = append(elems, md(ClipCardMarkdown(promptText, promptBudget)))
		}
		if len(elems) > 0 {
			elems = append(elems, hrElem())
		}

		resultBg := "green-50"
		var resultElems []map[string]any
		switch {
		case spec.IsVoid:
			resultBg = "grey-50"
			resultElems = append(resultElems, md(fmt.Sprintf("**已失效**：%s", nonEmpty(choice, "所属任务状态已变更，原确认卡片已自动收口。"))))
		case spec.IsExternal:
			resultElems = append(resultElems,
				md(fmt.Sprintf("✅ **已确认**：%s", nonEmpty(choice, "已在 Persona 客户端完成确认"))),
				mdNotation("<font color='grey'>飞书卡片已自动同步收口，无需重复操作。</font>"),
			)
		default:
			if len(spec.MultiChoices) > 0 {
				var lines []string
				for i, item := range spec.MultiChoices {
					qTxt := clip(strings.TrimSpace(redact.Text(item.Question)), 96)
					cTxt := clip(strings.TrimSpace(redact.Text(item.Choice)), 260)
					if len(spec.MultiChoices) > 1 {
						if qTxt != "" {
							lines = append(lines, fmt.Sprintf("✅ **问题 %d**：%s\n　→ **%s**", i+1, qTxt, cTxt))
						} else {
							lines = append(lines, fmt.Sprintf("✅ **问题 %d**：%s", i+1, cTxt))
						}
					} else {
						lines = append(lines, fmt.Sprintf("✅ **已选方案**：%s", nonEmpty(cTxt, "已收到拍板结果")))
					}
				}
				if note := clip(strings.TrimSpace(redact.Text(spec.CustomNote)), 400); note != "" {
					lines = append(lines, fmt.Sprintf("💬 **补充说明**：%s", note))
				}
				resultElems = append(resultElems, md(strings.Join(lines, "\n\n")))
				resultElems = append(resultElems, mdNotation("<font color='grey'>已同步提交给 Persona 继续执行。</font>"))
			} else {
				heading := fmt.Sprintf("✅ **已确认**：%s", nonEmpty(choiceDisplay, "已收到拍板结果"))
				if optKey != "" {
					heading = fmt.Sprintf("✅ **已选方案**：%s", choiceDisplay)
				}
				resultElems = append(resultElems, md(heading))
				if choiceDesc != "" {
					resultElems = append(resultElems, md(choiceDesc))
				}
				if note := clip(strings.TrimSpace(redact.Text(spec.CustomNote)), 400); note != "" {
					resultElems = append(resultElems, md(fmt.Sprintf("💬 **补充说明**：%s", note)))
				}
				resultElems = append(resultElems, mdNotation("<font color='grey'>已同步提交给 Persona 继续执行。</font>"))
			}
		}
		elems = append(elems, highlightBox(resultBg, resultElems...))
		elems = append(elems, mdNotation(fmt.Sprintf("<font color='grey'>%s · %s %s</font>", srcLabel, stamp, actionVerb)))

		return baseCardWithHeader(CardHeader{
			Title:    title,
			Subtitle: subtitle,
			Template: tpl,
			Tags:     []HeaderTag{tag},
		}, elems)
	}

	card := build(8000)
	if raw, err := json.Marshal(card); err == nil && len(raw) > MaxCardBytes {
		over := len(raw) - MaxCardBytes + 1024
		nextBudget := len(promptText) - over
		if nextBudget < 1000 {
			nextBudget = 1000
		}
		card = build(nextBudget)
	}
	return boundedDecision(card)
}

// ApprovalReminderCardWithSpec renders a consistent orange reminder card with preserved context
// snippet and directs the owner back to the original decision.
func ApprovalReminderCardWithSpec(spec ApprovalReminderSpec) map[string]any {
	header := "待拍板催办"
	if t := strings.TrimSpace(spec.Title); t != "" {
		t = strings.TrimSpace(strings.TrimPrefix(t, "请你决定"))
		t = strings.TrimSpace(strings.TrimPrefix(t, "·"))
		if t != "" {
			header = "待拍板催办 · " + clip(t, 36)
		}
	}
	subtitle := fmt.Sprintf("已等待 %s · 请尽快拍板", fmtDurCN(spec.Waited))
	var elems []map[string]any
	metaParts := make([]string, 0, 2)
	if tt := strings.TrimSpace(redact.Text(spec.TaskTitle)); tt != "" {
		metaParts = append(metaParts, "任务："+clip(tt, 70))
	}
	if cm := strings.TrimSpace(redact.Text(spec.ContextMeta)); cm != "" && !strings.Contains(cm, strings.TrimSpace(spec.TaskTitle)) {
		metaParts = append(metaParts, clip(cm, 120))
	}
	if len(metaParts) > 0 {
		elems = append(elems, highlightBox("grey-50", mdNotation("<font color='grey'>"+strings.Join(metaParts, " · ")+"</font>")))
	}

	waitHint := fmt.Sprintf("已等你拍板 **%s**，请回到原拍板卡片或 Persona 客户端确认。", fmtDurCN(spec.Waited))
	if spec.IsForm {
		if spec.QuestionCount > 1 {
			waitHint = fmt.Sprintf("已等你拍板 **%s**（共 **%d** 题表单），请回到上方原拍板表单卡片完成选择并一次提交。", fmtDurCN(spec.Waited), spec.QuestionCount)
		} else {
			waitHint = fmt.Sprintf("已等你拍板 **%s**，请回到上方原拍板表单卡片完成选择并提交。", fmtDurCN(spec.Waited))
		}
	}
	bodyLines := []string{waitHint}
	if ps := strings.TrimSpace(redact.Text(spec.PromptSummary)); ps != "" {
		bodyLines = append(bodyLines, "", EnhanceDecisionMarkdown(clip(ps, 600)))
	}
	elems = append(elems, md(strings.Join(bodyLines, "\n")))
	elems = append(elems, mdNotation("<font color='grey'>Persona Lark 自动催办 · 若已在电脑端确认请忽略。</font>"))

	return boundedDecision(baseCardWithHeader(CardHeader{
		Title:    header,
		Subtitle: subtitle,
		Template: "orange",
		Tags:     []HeaderTag{{Text: "催办", Color: "orange"}},
	}, elems))
}

func collapsiblePanel(title string, elements ...map[string]any) map[string]any {
	return map[string]any{
		"tag":              "collapsible_panel",
		"expanded":         false,
		"background_color": "grey-50",
		"padding":          "8px 10px 8px 10px",
		"vertical_spacing": "6px",
		"header": map[string]any{
			"title": map[string]any{
				"tag":     "plain_text",
				"content": clip(strings.TrimSpace(title), 80),
			},
			"width": "fill",
		},
		"elements": elements,
	}
}

func splitLongDecisionBody(body string, previewMaxRunes int) (preview, full string, collapsed bool) {
	enhanced := EnhanceDecisionMarkdown(redact.Text(strings.TrimSpace(body)))
	if enhanced == "" {
		return "", "", false
	}
	lines := strings.Split(enhanced, "\n")
	if utf8.RuneCountInString(enhanced) <= previewMaxRunes && len(lines) <= 5 {
		return enhanced, enhanced, false
	}
	var kept []string
	runeCount := 0
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			if len(kept) > 0 && kept[len(kept)-1] != "" {
				kept = append(kept, "")
			}
			continue
		}
		kept = append(kept, ln)
		runeCount += utf8.RuneCountInString(t)
		if len(kept) >= 3 || runeCount >= previewMaxRunes {
			break
		}
	}
	preview = clip(strings.TrimSpace(strings.Join(kept, "\n")), previewMaxRunes)
	return preview, enhanced, true
}

func fullWidthOpenURLButton(text, targetURL, btnType string) map[string]any {
	if btnType == "" {
		btnType = "default"
	}
	return map[string]any{
		"tag":   "button",
		"text":  map[string]any{"tag": "plain_text", "content": clip(strings.TrimSpace(text), 96)},
		"type":  btnType,
		"size":  "medium",
		"width": "fill",
		"behaviors": []map[string]any{
			{"type": "open_url", "default_url": strings.TrimSpace(targetURL)},
		},
	}
}

func weightedButtonRow(buttons ...map[string]any) map[string]any {
	cols := make([]map[string]any, 0, len(buttons))
	for _, b := range buttons {
		cols = append(cols, map[string]any{
			"tag":            "column",
			"width":          "weighted",
			"weight":         1,
			"vertical_align": "center",
			"elements":       []map[string]any{b},
		})
	}
	return map[string]any{
		"tag":                "column_set",
		"flex_mode":          "none",
		"horizontal_spacing": "small",
		"columns":            cols,
	}
}

// ApprovalFormCardWithSpec renders a Lark Card 2.0 interactive form decision card so multi-question,
// multi-select, and free-text Persona interactions can be completed and submitted in one click inside Lark.
func ApprovalFormCardWithSpec(spec ApprovalFormCardSpec) map[string]any {
	title := strings.TrimSpace(spec.Title)
	if title == "" {
		title = "请你决定"
	}
	tpl := strings.TrimSpace(spec.Template)
	if tpl == "" {
		tpl = "blue"
	}
	qCount := len(spec.Questions)
	hasMulti := false
	for _, q := range spec.Questions {
		if q.MultiSelect {
			hasMulti = true
		}
	}

	subtitle := strings.TrimSpace(spec.Subtitle)
	if subtitle == "" {
		switch {
		case qCount > 1:
			subtitle = fmt.Sprintf("共 %d 题 · 全部选完后点击底部一次提交", qCount)
		case hasMulti:
			subtitle = "支持多选 · 勾选后点击提交"
		default:
			subtitle = "填写后点击提交"
		}
	}
	if dl := strings.TrimSpace(spec.Deadline); dl != "" && !strings.Contains(subtitle, dl) {
		subtitle += " · " + dl
	}

	tag := defaultApprovalTag(tpl)
	if spec.Tag != nil && strings.TrimSpace(spec.Tag.Text) != "" {
		tag = *spec.Tag
	} else if tpl == "blue" {
		if qCount > 1 {
			tag = HeaderTag{Text: fmt.Sprintf("共%d题待拍板", qCount), Color: "blue"}
		} else if hasMulti {
			tag = HeaderTag{Text: "多选待拍板", Color: "blue"}
		}
	}

	metaText := strings.TrimSpace(redact.Text(spec.ContextMeta))
	errBanner := strings.TrimSpace(redact.Text(spec.ErrorBanner))
	footerText := strings.TrimSpace(spec.FooterHint)
	if footerText == "" {
		if qCount > 1 {
			footerText = "每题选完后点击「提交全部拍板结果」一次性生效；某题选「其他」或需微调时，直接在该题下方输入框填写。"
		} else {
			footerText = "选择后点击底部提交立即生效；如需自定义意见或微调，直接在下方输入框填写。"
		}
	}

	build := func(bodyBudgetPerQ, descMaxRunes int) map[string]any {
		elems := make([]map[string]any, 0, 8)
		if metaText != "" {
			elems = append(elems, highlightBox("grey-50", mdNotation("<font color='grey'>"+clip(metaText, 240)+"</font>")))
		}
		if errBanner != "" {
			elems = append(elems, highlightBox("red-50", md(errBanner)))
		}

		formElems := make([]map[string]any, 0, qCount*6+2)
		for idx, q := range spec.Questions {
			if idx > 0 {
				formElems = append(formElems, hrElem())
			}
			qTitle := strings.TrimSpace(redact.Text(q.Question))
			if qTitle == "" {
				qTitle = strings.TrimSpace(redact.Text(q.Header))
			}
			if qTitle == "" {
				qTitle = fmt.Sprintf("请确认第 %d 项", idx+1)
			}
			var head string
			if qCount > 1 {
				head = fmt.Sprintf("**问题 %d/%d：%s**", idx+1, qCount, qTitle)
			} else {
				head = fmt.Sprintf("**%s**", qTitle)
			}
			if q.MultiSelect {
				head += " <text_tag color='indigo'>可多选</text_tag>"
			}
			formElems = append(formElems, md(head))

			if preview, full, collapsed := splitLongDecisionBody(q.Body, 220); full != "" {
				if collapsed {
					if preview != "" {
						formElems = append(formElems, md(preview))
					}
					formElems = append(formElems, collapsiblePanel("展开背景与细节说明", md(ClipCardMarkdown(full, bodyBudgetPerQ))))
				} else {
					formElems = append(formElems, md(ClipCardMarkdown(full, bodyBudgetPerQ)))
				}
			}

			opts := NormalizeApprovalOptions(q.Options)
			fieldName := fmt.Sprintf("q_%d", idx)
			if len(opts) > 0 {
				var optSummaryLines []string
				selectOpts := make([]map[string]any, 0, len(opts)+1)
				recHint := ""
				for optIdx, opt := range opts {
					letter := optionLetterKey(optIdx)
					cleanTitle := cleanOptionDisplayTitle(opt.Label)
					if cleanTitle == "" {
						cleanTitle = opt.Label
					}
					safeTitle := redact.Text(cleanTitle)
					recTag := ""
					optLabelSuffix := ""
					if opt.Recommended {
						recTag = " <text_tag color='blue'>推荐</text_tag>"
						optLabelSuffix = "（推荐）"
						if recHint == "" {
							recHint = fmt.Sprintf("%s · %s", letter, clip(safeTitle, 24))
						}
					}
					line := fmt.Sprintf("- **%s · %s**%s", letter, safeTitle, recTag)
					if opt.Description != "" && descMaxRunes > 0 {
						line += " — <font color='grey'>" + clip(redact.Text(opt.Description), descMaxRunes) + "</font>"
					}
					optSummaryLines = append(optSummaryLines, line)
					selectOpts = append(selectOpts, map[string]any{
						"text": map[string]any{
							"tag":     "plain_text",
							"content": clip(fmt.Sprintf("%s · %s%s", letter, safeTitle, optLabelSuffix), 72),
						},
						"value": fmt.Sprintf("%d", optIdx),
					})
				}
				selectOpts = append(selectOpts, map[string]any{
					"text": map[string]any{
						"tag":     "plain_text",
						"content": "其他 · 在下方本题输入框填写",
					},
					"value": ApprovalFormOtherValue,
				})

				if len(optSummaryLines) > 0 {
					formElems = append(formElems, md(strings.Join(optSummaryLines, "\n")))
				}

				if q.MultiSelect {
					formElems = append(formElems, map[string]any{
						"tag":         "multi_select_static",
						"name":        fieldName,
						"required":    true,
						"width":       "fill",
						"placeholder": map[string]any{"tag": "plain_text", "content": "可多选（点击勾选一个或多个方案）"},
						"options":     selectOpts,
					})
				} else {
					ph := "请选择一个方案"
					if recHint != "" {
						ph = clip("请选择（推荐："+recHint+"）", 72)
					}
					formElems = append(formElems, map[string]any{
						"tag":         "select_static",
						"name":        fieldName,
						"required":    true,
						"width":       "fill",
						"placeholder": map[string]any{"tag": "plain_text", "content": ph},
						"options":     selectOpts,
					})
				}
				otherPh := "选「其他」时在此填写具体决定（选已有方案可留空或补微调）"
				if qCount > 1 {
					otherPh = fmt.Sprintf("选「其他」时填问题 %d 具体决定（选已有方案可留空或补本题微调）", idx+1)
				}
				formElems = append(formElems, map[string]any{
					"tag":         "input",
					"name":        ApprovalFormOtherInputName(idx),
					"required":    false,
					"width":       "fill",
					"input_type":  "text",
					"max_length":  500,
					"placeholder": map[string]any{"tag": "plain_text", "content": otherPh},
				})
			} else {
				formElems = append(formElems, map[string]any{
					"tag":         "input",
					"name":        fieldName,
					"required":    true,
					"width":       "fill",
					"input_type":  "multiline_text",
					"rows":        2,
					"max_length":  1000,
					"placeholder": map[string]any{"tag": "plain_text", "content": "请输入你的拍板决定或补充要求"},
				})
			}
		}

		submitText := "提交拍板结果"
		if qCount > 1 {
			submitText = fmt.Sprintf("提交全部 %d 题拍板结果", qCount)
		}
		formElems = append(formElems, map[string]any{
			"tag":              "button",
			"name":             "btn_submit_decision",
			"text":             map[string]any{"tag": "plain_text", "content": submitText},
			"type":             "primary_filled",
			"size":             "medium",
			"width":            "fill",
			"form_action_type": "submit",
			"behaviors": []map[string]any{
				{
					"type": "callback",
					"value": map[string]any{
						"kind": "answer_form",
						"id":   spec.QuestionID,
					},
				},
			},
		})

		elems = append(elems, map[string]any{
			"tag":              "form",
			"name":             "decision_form",
			"vertical_spacing": "10px",
			"elements":         formElems,
		})
		elems = append(elems, mdNotation("<font color='grey'>"+footerText+"</font>"))

		return baseCardWithHeader(CardHeader{
			Title:          title,
			Subtitle:       subtitle,
			Template:       tpl,
			Tags:           []HeaderTag{tag},
			SummaryPreview: spec.SummaryPreview,
		}, elems)
	}

	budgets := [][2]int{
		{4500, 180},
		{2000, 100},
		{900, 60},
		{400, 0},
	}
	var card map[string]any
	for _, b := range budgets {
		card = build(b[0], b[1])
		if raw, err := json.Marshal(card); err == nil && len(raw) <= MaxCardBytes {
			return card
		}
	}
	return boundedDecision(card)
}

// ClientHandoffCardWithSpec renders a clean, honest, low-noise Card 2.0 reminder when an interaction
// genuinely must be completed in a native desktop client (Codex Desktop, Antigravity Desktop,
// read-only -> execute permission escalation, or loop-broken prompts).
func ClientHandoffCardWithSpec(spec ClientHandoffCardSpec) map[string]any {
	tpl := strings.TrimSpace(spec.Template)
	if tpl == "" {
		tpl = "orange"
	}
	title := strings.TrimSpace(redact.Text(spec.Title))
	if title == "" {
		title = "请回原客户端确认"
	}
	subtitle := strings.TrimSpace(redact.Text(spec.Subtitle))
	if subtitle == "" {
		subtitle = "此弹窗无法在飞书直接回写 · 请回原客户端处理"
	}
	tag := HeaderTag{Text: "需回客户端", Color: "orange"}
	if tpl == "red" {
		tag = HeaderTag{Text: "需客户端授权", Color: "red"}
	}
	if spec.Tag != nil && strings.TrimSpace(spec.Tag.Text) != "" {
		tag = *spec.Tag
	}

	metaText := strings.TrimSpace(redact.Text(spec.ContextMeta))
	previewText := EnhanceDecisionMarkdown(redact.Text(strings.TrimSpace(spec.Preview)))
	detailText := EnhanceDecisionMarkdown(redact.Text(strings.TrimSpace(spec.DetailBody)))
	reasonText := strings.TrimSpace(redact.Text(spec.ReasonNotice))
	footerText := strings.TrimSpace(spec.FooterHint)
	if footerText == "" {
		footerText = fmt.Sprintf("Persona Lark · %s · 在客户端处理后本卡片自动同步为已处理", time.Now().Format("01/02 15:04"))
	}

	var optLines []string
	for _, line := range spec.ReadOnlyOptions {
		if t := strings.TrimSpace(redact.Text(line)); t != "" {
			optLines = append(optLines, t)
		}
	}

	build := func(detailBudget int) map[string]any {
		elems := make([]map[string]any, 0, 8)
		if metaText != "" {
			elems = append(elems, highlightBox("grey-50", mdNotation("<font color='grey'>"+clip(metaText, 240)+"</font>")))
		}
		if previewText != "" {
			elems = append(elems, md(clip(previewText, 320)))
		}

		var panelElems []map[string]any
		if detailText != "" && detailText != previewText {
			panelElems = append(panelElems, md(ClipCardMarkdown(detailText, detailBudget)))
		}
		if len(optLines) > 0 {
			panelElems = append(panelElems, md("**只读选项参考（请回原客户端点选）：**\n"+strings.Join(optLines, "\n")))
		}
		if len(panelElems) > 0 {
			panelTitle := "查看完整问题详情"
			if len(optLines) > 0 {
				panelTitle = fmt.Sprintf("查看详情与只读选项（共 %d 项）", len(optLines))
			}
			elems = append(elems, collapsiblePanel(panelTitle, panelElems...))
		}

		if reasonText != "" {
			bg := "orange-50"
			if tpl == "red" {
				bg = "red-50"
			}
			elems = append(elems, highlightBox(bg, mdNotation(reasonText)))
		}

		var actionBtns []map[string]any
		if fc := strings.TrimSpace(spec.FocusClient); fc != "" {
			btnLabel := strings.TrimSpace(spec.FocusButtonText)
			if btnLabel == "" {
				btnLabel = "在 Mac 切到原客户端"
			}
			actionBtns = append(actionBtns, fullWidthButton(btnLabel, map[string]any{
				"kind": "focus_client", "ver": spec.Version,
				"client": fc,
				"id":     spec.QuestionID,
			}, "primary_filled"))
		}
		if u := strings.TrimSpace(spec.SessionURL); u != "" {
			urlLabel := strings.TrimSpace(spec.URLButtonText)
			if urlLabel == "" {
				urlLabel = "打开 Persona 会话页"
			}
			if parsed, err := url.Parse(u); err == nil && (strings.EqualFold(parsed.Hostname(), "localhost") || net.ParseIP(parsed.Hostname()).IsLoopback()) {
				urlLabel = "电脑端 · " + urlLabel
				elems = append(elems, mdNotation("手机端请打开 Persona 客户端查看。"))
			}
			btnType := "default"
			if len(actionBtns) == 0 {
				btnType = "primary_filled"
			}
			actionBtns = append(actionBtns, fullWidthOpenURLButton(urlLabel, u, btnType))
		}
		if len(actionBtns) == 1 {
			elems = append(elems, hrElem(), actionBtns[0])
		} else if len(actionBtns) >= 2 {
			elems = append(elems, hrElem(), weightedButtonRow(actionBtns...))
		}

		elems = append(elems, mdNotation("<font color='grey'>"+footerText+"</font>"))
		return baseCardWithHeader(CardHeader{
			Title:          title,
			Subtitle:       subtitle,
			Template:       tpl,
			Tags:           []HeaderTag{tag},
			SummaryPreview: spec.SummaryPreview,
		}, elems)
	}

	card := build(8000)
	if raw, err := json.Marshal(card); err == nil && len(raw) > MaxCardBytes {
		card = build(1800)
	}
	return boundedDecision(card)
}
