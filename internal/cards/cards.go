package cards

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

var (
	reMDHeading   = regexp.MustCompile(`^#{1,6}\s+(.+?)\s*#*\s*$`)
	reLocalMDLink = regexp.MustCompile(`\[([^\]]+)\]\(((?:file://)?/(?:Users|home|tmp|var|opt|etc|private)/[^)\s]+)\)`)
	reMultiBlank  = regexp.MustCompile(`\n{3,}`)
)

// SanitizeLarkMarkdown converts CommonMark patterns that render poorly in Lark Card 2.0
// (such as ATX ### headings collapsing inline and unclickable local filesystem links) into clean mobile-friendly Markdown.
func SanitizeLarkMarkdown(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines)+4)
	inCodeFence := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inCodeFence = !inCodeFence
			out = append(out, line)
			continue
		}
		if inCodeFence {
			out = append(out, line)
			continue
		}
		if m := reMDHeading.FindStringSubmatch(trimmed); len(m) == 2 {
			heading := strings.TrimSpace(m[1])
			if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
				out = append(out, "")
			}
			out = append(out, "**"+heading+"**")
			continue
		}
		cleaned := reLocalMDLink.ReplaceAllStringFunc(line, func(match string) string {
			sub := reLocalMDLink.FindStringSubmatch(match)
			if len(sub) != 3 {
				return match
			}
			label := strings.TrimSpace(sub[1])
			rawPath := strings.TrimPrefix(sub[2], "file://")
			// If the raw path already appears elsewhere on the same line, keep just `label` to avoid duplicating the path.
			withoutMatch := strings.Replace(line, match, "", 1)
			if strings.Contains(withoutMatch, rawPath) {
				return "`" + label + "`"
			}
			return "`" + label + "` (`" + rawPath + "`)"
		})
		out = append(out, cleaned)
	}
	joined := strings.Join(out, "\n")
	return strings.TrimSpace(reMultiBlank.ReplaceAllString(joined, "\n\n"))
}

func baseCard(title, template string, elements []map[string]any) map[string]any {
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": title},
			"template": template,
		},
		"body": map[string]any{"elements": elements},
	}
}

func md(content string) map[string]any {
	return map[string]any{"tag": "markdown", "content": content}
}

func button(text string, value map[string]any, btnType string) map[string]any {
	if btnType == "" {
		btnType = "default"
	}
	return map[string]any{
		"tag":  "button",
		"text": map[string]any{"tag": "plain_text", "content": text},
		"type": btnType,
		"behaviors": []map[string]any{
			{"type": "callback", "value": value},
		},
	}
}

func clip(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

// ProgressCardOptions configures optional lane badges and interactive actions on task progress cards.
type ProgressCardOptions struct {
	Lane            string // "" | "dev" | "ops"
	RouteReason     string
	AllowLaneSwitch bool
}

// ProgressCard renders a live Command Bot task progress Card 2.0.
func ProgressCard(title, status, current, body, taskID string, elapsed time.Duration) map[string]any {
	return ProgressCardWithOptions(title, status, current, body, taskID, elapsed, ProgressCardOptions{})
}

// ProgressCardWithOptions renders a task progress Card 2.0 with optional dual-lane header tags and switch button.
func ProgressCardWithOptions(title, status, current, body, taskID string, elapsed time.Duration, opts ProgressCardOptions) map[string]any {
	statusLabel := status
	color := "blue"
	tagColor := "blue"
	switch status {
	case "queued":
		statusLabel, color, tagColor = "排队中", "grey", "neutral"
	case "running":
		statusLabel, color, tagColor = "进行中", "blue", "blue"
	case "waiting":
		statusLabel, color, tagColor = "等你拍板", "orange", "orange"
	case "done":
		statusLabel, color, tagColor = "已完成", "green", "green"
	case "error":
		statusLabel, color, tagColor = "出错了", "red", "red"
	case "stopped", "drained":
		statusLabel, color, tagColor = "已安全停止", "grey", "neutral"
	case "steered":
		statusLabel, color, tagColor = "已转入纠偏", "turquoise", "turquoise"
	case "interrupted":
		statusLabel, color, tagColor = "已中断（重启收口）", "orange", "orange"
	}

	sec := int(elapsed.Seconds())
	if sec < 0 {
		sec = 0
	}
	durStr := fmt.Sprintf("%d 分 %d 秒", sec/60, sec%60)
	lines := []string{fmt.Sprintf("**状态**：%s（%s）", statusLabel, durStr)}
	lane := strings.ToLower(strings.TrimSpace(opts.Lane))
	if lane == "ops" || lane == "dev" {
		laneLabel := "研发编码"
		if lane == "ops" {
			laneLabel = "业务快车道"
		}
		if reason := strings.TrimSpace(opts.RouteReason); reason != "" {
			lines = append(lines, fmt.Sprintf("**跑道**：%s（`%s`）", laneLabel, clip(redact.Text(reason), 60)))
		} else {
			lines = append(lines, fmt.Sprintf("**跑道**：%s", laneLabel))
		}
	}
	if current != "" && (status == "queued" || status == "running" || status == "waiting") {
		lines = append(lines, "**正在**："+clip(redact.Text(current), 200))
	}
	elems := []map[string]any{
		highlightBox("grey-50", md(strings.Join(lines, "\n"))),
	}
	if strings.TrimSpace(body) != "" {
		elems = append(elems, hrElem(), md(ClipCardMarkdown(SanitizeLarkMarkdown(redact.Text(body)), MaxCardBytes-4000)))
	}
	isActive := status == "queued" || status == "running" || status == "waiting"
	canSwitch := opts.AllowLaneSwitch && taskID != "" && (lane == "ops" || lane == "dev") &&
		(isActive || status == "done" || status == "error")
	if isActive && taskID != "" {
		elems = append(elems, hrElem())
		if canSwitch {
			targetLane, switchLabel := "dev", "切到研发编码"
			if lane == "dev" {
				targetLane, switchLabel = "ops", "切到业务快车道"
			}
			elems = append(elems, weightedButtonRow(
				fullWidthButton("停止任务", map[string]any{"kind": "stop", "task_id": taskID}, "danger"),
				fullWidthButton(switchLabel, map[string]any{"kind": "switch_lane", "task_id": taskID, "target_lane": targetLane}, "default"),
			))
		} else {
			elems = append(elems, fullWidthButton("停止任务", map[string]any{"kind": "stop", "task_id": taskID}, "danger"))
		}
	} else if canSwitch {
		targetLane, switchLabel := "dev", "改派至研发编码"
		if lane == "dev" {
			targetLane, switchLabel = "ops", "改派至业务快车道"
		}
		elems = append(elems, hrElem(), fullWidthButton(switchLabel, map[string]any{"kind": "switch_lane", "task_id": taskID, "target_lane": targetLane}, "default"))
	}
	elems = append(elems, mdNotation(fmt.Sprintf("<font color='grey'>Persona Lark · %s</font>", time.Now().Format("01/02 15:04"))))
	tags := []HeaderTag{{Text: statusLabel, Color: tagColor}}
	if lane == "ops" {
		tags = append(tags, HeaderTag{Text: "业务快车道", Color: "turquoise"})
		if status == "running" {
			color = "turquoise"
		}
	} else if lane == "dev" {
		tags = append(tags, HeaderTag{Text: "研发编码", Color: "indigo"})
	}
	return baseCardWithHeader(CardHeader{
		Title:    title,
		Subtitle: fmt.Sprintf("%s · 已用 %s", statusLabel, durStr),
		Template: color,
		Tags:     tags,
	}, elems)
}

// ApprovalCard builds a Card 2.0 asking the owner to confirm an action, question, or plan.
func ApprovalCard(cardTitle, template, questionID, prompt string, options []string) map[string]any {
	return ApprovalCardWithSpec(ApprovalCardSpec{
		Title:      cardTitle,
		Template:   template,
		QuestionID: questionID,
		Body:       prompt,
		Options:    OptionsFromStrings(options),
	})
}

// AnsweredCard replaces an interactive ApprovalCard after the owner clicks a button or resolves it externally.
func AnsweredCard(cardTitle, choice string) map[string]any {
	isVoid := strings.Contains(cardTitle, "已失效")
	isExternal := strings.Contains(choice, "已在 Persona 客户端")
	return AnsweredCardWithSpec(AnsweredCardSpec{
		Title:      cardTitle,
		Choice:     choice,
		IsVoid:     isVoid,
		IsExternal: isExternal,
	})
}

// TriageCard renders the signature "37 -> 2" morning/scheduled decision card via Command Bot
// so interactive callbacks (triage_approve / triage_dismiss) are handled and patched in place.
func TriageCard(totalScanned, resolvedCount, activeCount int, decisions []store.TriageItem) map[string]any {
	pendingCount := 0
	for _, it := range decisions {
		if !it.Executed && !it.Dismissed && it.Category != "resolved" {
			pendingCount++
		}
	}
	handledCount := len(decisions) - pendingCount

	header := fmt.Sprintf("早间实证分拣 · %d → %d 项待拍板", totalScanned, pendingCount)
	color := "turquoise"
	tag := HeaderTag{Text: fmt.Sprintf("%d 项待拍板", pendingCount), Color: "turquoise"}
	if len(decisions) == 0 {
		header = fmt.Sprintf("早间实证分拣 · %d → 0 项待拍板", totalScanned)
		color = "green"
		tag = HeaderTag{Text: "全部清零", Color: "green"}
	} else if pendingCount == 0 {
		header = fmt.Sprintf("早间实证分拣 · %d → 全部 %d 项已处理", totalScanned, len(decisions))
		color = "green"
		tag = HeaderTag{Text: "已全部处理", Color: "green"}
	}

	metrics := []BriefMetric{
		{Label: "已结案剔除", Value: fmt.Sprintf("%d", resolvedCount), Tone: "green"},
		{Label: "推进中", Value: fmt.Sprintf("%d", activeCount), Tone: "blue"},
		{Label: "待拍板", Value: fmt.Sprintf("%d", pendingCount), Tone: "orange"},
	}
	if handledCount > 0 {
		metrics = append(metrics, BriefMetric{Label: "本次已处理", Value: fmt.Sprintf("%d", handledCount), Tone: "turquoise"})
	}
	elems := []map[string]any{compactMetricsRow(metrics, color)}

	if len(decisions) == 0 {
		elems = append(elems, highlightBox("grey-50", md("当前没有需要人工拍板的阻塞项，所有在途事项均在正常推进。")))
		return baseCardWithHeader(CardHeader{
			Title:    header,
			Subtitle: fmt.Sprintf("扫描 %d 项 · 无待拍板阻塞", totalScanned),
			Template: color,
			Tags:     []HeaderTag{tag},
		}, elems)
	}

	formatQuote := func(raw string) string {
		cleaned := clip(redact.Text(strings.TrimSpace(raw)), 1200)
		cleaned = strings.ReplaceAll(cleaned, "\r\n", "\n")
		lines := strings.Split(cleaned, "\n")
		for i, ln := range lines {
			lines[i] = "> " + ln
		}
		return strings.Join(lines, "\n")
	}

	for i, it := range decisions {
		if i >= 8 {
			elems = append(elems, mdNotation(fmt.Sprintf("<font color='grey'>… 另有 %d 项待拍板，请打开 Studio 控制台查看。</font>", len(decisions)-i)))
			break
		}
		block := fmt.Sprintf("**%d. [%s] %s**\n%s", i+1, it.Source, redact.Text(it.Title), clip(redact.Text(it.Summary), 320))
		if it.Evidence != "" {
			block += "\n<font color='grey'>核验依据：" + clip(redact.Text(it.Evidence), 160) + "</font>"
		}

		sendState := strings.ToLower(strings.TrimSpace(it.SendState))
		switch {
		case it.Executed:
			if strings.TrimSpace(it.ProposedReply) != "" {
				block += "\n**已以本人身份代发**：\n" + formatQuote(it.ProposedReply)
			}
			block += "\n<font color='green'>✅ 已授权并以本人身份代发</font>"
			elems = append(elems, highlightBox("green-50", md(block)))

		case it.Dismissed || it.Category == "resolved":
			block += "\n<font color='grey'>已标记暂不处理</font>"
			elems = append(elems, highlightBox("grey-50", md(block)))

		case sendState == "unknown":
			if strings.TrimSpace(it.ProposedReply) != "" {
				block += "\n**拟代发内容**：\n" + formatQuote(it.ProposedReply)
			}
			errHint := clip(redact.Text(strings.TrimSpace(it.LastError)), 140)
			if errHint == "" {
				errHint = "请核对原聊天，系统已禁止自动重发"
			}
			block += "\n<font color='red'>⚠️ 代发结果未知：" + errHint + "</font>"
			elems = append(elems, highlightBox("red-50", md(block), buttonRow(button("暂不处理", map[string]any{
				"kind":      "triage_dismiss",
				"triage_id": it.ID,
			}, "default"))))

		case sendState == "sending":
			block += "\n<font color='grey'>⏳ 正在以本人身份代发中…</font>"
			elems = append(elems, highlightBox("grey-50", md(block)))

		case it.CanApproveSend():
			block += "\n**拟代发内容（将以本人身份发送）**：\n" + formatQuote(it.ProposedReply)
			if strings.TrimSpace(it.LastError) != "" {
				block += "\n<font color='red'>⚠️ 上次未发出：" + clip(redact.Text(strings.TrimSpace(it.LastError)), 140) + "</font>"
			}
			elems = append(elems, highlightBox("grey-50", md(block), buttonRow(
				button("确认授权代发", map[string]any{
					"kind":      "triage_approve",
					"triage_id": it.ID,
				}, "primary"),
				button("暂不处理", map[string]any{
					"kind":      "triage_dismiss",
					"triage_id": it.ID,
				}, "default"),
			)))

		default:
			reason := "未生成可确认的代发草稿，请回原会话回复或点「暂不处理」。"
			if strings.EqualFold(strings.TrimSpace(it.VerifierMode), "heuristic_fallback") {
				reason = "未生成可确认的代发草稿（本地兜底核验不提供盲发），请回原会话回复或点「暂不处理」。"
			} else if strings.TrimSpace(it.TargetMessageID) == "" && strings.TrimSpace(it.TargetChatID) == "" {
				reason = "缺少目标会话信息，无法一键代发，请直接回原会话处理或点「暂不处理」。"
			}
			block += "\n<font color='grey'>" + reason + "</font>"
			if strings.TrimSpace(it.LastError) != "" {
				block += "\n<font color='red'>⚠️ " + clip(redact.Text(strings.TrimSpace(it.LastError)), 140) + "</font>"
			}
			elems = append(elems, highlightBox("grey-50", md(block), buttonRow(button("暂不处理", map[string]any{
				"kind":      "triage_dismiss",
				"triage_id": it.ID,
			}, "default"))))
		}
	}
	return baseCardWithHeader(CardHeader{
		Title:    header,
		Subtitle: fmt.Sprintf("扫描 %d 项 · 已结案 %d · 推进中 %d", totalScanned, resolvedCount, activeCount),
		Template: color,
		Tags:     []HeaderTag{tag},
	}, elems)
}

// DailyDigestCard renders a clean read-only daily/weekly digest pushed by Digest Bot.
func DailyDigestCard(periodLabel string, active, done, needDecision int, highlights []string) map[string]any {
	stamp := time.Now().Format("15:04")
	title := fmt.Sprintf("%s · %s", periodLabel, stamp)
	metrics := []BriefMetric{
		{Label: "推进中", Value: fmt.Sprintf("%d", active), Tone: "blue"},
		{Label: "已结案", Value: fmt.Sprintf("%d", done), Tone: "green"},
		{Label: "需拍板", Value: fmt.Sprintf("%d", needDecision), Tone: "orange"},
	}
	elems := []map[string]any{compactMetricsRow(metrics, "blue")}
	if len(highlights) > 0 {
		lines := make([]string, 0, len(highlights))
		for _, h := range highlights {
			if cleaned := clip(redact.Text(strings.TrimSpace(h)), 240); cleaned != "" {
				lines = append(lines, "· "+cleaned)
			}
		}
		if len(lines) > 0 {
			elems = append(elems, highlightBox("grey-50", md("**重点进展与事项**"), md(strings.Join(lines, "\n"))))
		}
	} else {
		elems = append(elems, highlightBox("grey-50", md("本周期无新增重点异常，全部在途事项正常推进。")))
	}
	elems = append(elems, mdNotation(fmt.Sprintf("<font color='grey'>Persona Lark 定时汇总 · %s</font>", time.Now().Format("01/02 15:04"))))
	return baseCardWithHeader(CardHeader{
		Title:    title,
		Subtitle: fmt.Sprintf("推进中 %d · 已结案 %d · 需拍板 %d", active, done, needDecision),
		Template: "blue",
		Tags:     []HeaderTag{{Text: "周期简报", Color: "blue"}},
	}, elems)
}

// IncidentAlertCard renders an urgent read-only P0 incident stream alert.
func IncidentAlertCard(title, scope, rollbackPlan string) map[string]any {
	stamp := time.Now().Format("15:04:05")
	elems := []map[string]any{
		highlightBox("red-50",
			md("**影响范围与发现时间**"),
			md(fmt.Sprintf("· **发现时间**：%s\n· **影响范围**：%s", stamp, clip(redact.Text(scope), 300))),
		),
		md("**止血与回滚建议**\n" + clip(redact.Text(rollbackPlan), 800)),
		mdNotation("<font color='grey'>当前仅执行只读排查，等待你确认后再推进修复。</font>"),
	}
	return baseCardWithHeader(CardHeader{
		Title:    "紧急告警 · " + clip(title, 60),
		Subtitle: "P0 只读告警 · " + stamp,
		Template: "red",
		Tags:     []HeaderTag{{Text: "P0 告警", Color: "red"}},
	}, elems)
}

// SmokeTestCard is sent in Wizard Step 6 to prove full dual-bot Card 2.0 connectivity.
func SmokeTestCard(botRole, version string) map[string]any {
	body := fmt.Sprintf(
		"Persona Lark Studio **%s** 端到端体检验收卡。\n\n- **通道**：%s\n- **时间**：%s\n- **状态**：所有自检项已通过，可开始使用手机 Lark 派活与收报。",
		version, botRole, time.Now().Format("2006-01-02 15:04:05"),
	)
	return baseCard("Persona Lark Studio · 验收通过", "green", []map[string]any{md(body)})
}

func buttonRow(buttons ...map[string]any) map[string]any {
	cols := make([]map[string]any, 0, len(buttons))
	for _, b := range buttons {
		cols = append(cols, map[string]any{
			"tag":            "column",
			"width":          "auto",
			"vertical_align": "center",
			"elements":       []map[string]any{b},
		})
	}
	return map[string]any{
		"tag":                "column_set",
		"horizontal_spacing": "small",
		"columns":            cols,
	}
}

// VipRadarCardOpts carries display fields for a VIP/boss group feedback radar Card 2.0.
type VipRadarCardOpts struct {
	Name        string
	Priority    string // P0 | P1
	Category    string // dissatisfaction | requirement | question | attachment | mention
	Summary     string
	Source      string
	Reply       string
	Evidence    string
	Key         string
	Status      string
	ChatURL     string
	UrgentNote  string
}

func vipCategoryLabel(cat string) string {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "dissatisfaction":
		return "需求/实现不满"
	case "requirement":
		return "需求/改动诉求"
	case "question":
		return "关键追问/核查"
	case "attachment":
		return "含截图/附件反馈"
	case "mention":
		return "群内直接点名"
	default:
		return "重点关注反馈"
	}
}

func openURLButton(text, url, btnType string) map[string]any {
	if btnType == "" {
		btnType = "default"
	}
	return map[string]any{
		"tag":  "button",
		"text": map[string]any{"tag": "plain_text", "content": text},
		"type": btnType,
		"behaviors": []map[string]any{
			{"type": "open_url", "default_url": url},
		},
	}
}

// VipRadarCard renders a high-visibility red (P0) or orange (P1) Card 2.0 for VIP/boss group messages
// (including non-@me dissatisfaction or requirement feedback). Untrusted message content stays plain text.
func VipRadarCard(o VipRadarCardOpts) map[string]any {
	plain := func(s string) map[string]any {
		return map[string]any{"tag": "div", "text": map[string]string{"tag": "plain_text", "content": s}}
	}
	prio := strings.ToUpper(strings.TrimSpace(o.Priority))
	if prio != "P0" {
		prio = "P1"
	}
	if o.Status != "" {
		doneElems := []map[string]any{plain(o.Status)}
		if strings.TrimSpace(o.Reply) != "" {
			doneElems = append(doneElems, plain(o.Reply))
		}
		return baseCardWithHeader(CardHeader{
			Title:    "老板雷达 · " + o.Name,
			Subtitle: o.Status,
			Template: "grey",
			Tags:     []HeaderTag{{Text: "已处理", Color: "neutral"}},
		}, []map[string]any{
			highlightBox("grey-50", doneElems...),
		})
	}
	template := "orange"
	title := fmt.Sprintf("老板动态[P1] · %s", o.Name)
	focusBg := "orange-50"
	tag := HeaderTag{Text: "P1 关注", Color: "orange"}
	if prio == "P0" {
		template = "red"
		title = fmt.Sprintf("老板反馈[P0] · %s", o.Name)
		focusBg = "red-50"
		tag = HeaderTag{Text: "P0 急", Color: "red"}
	}
	catLabel := vipCategoryLabel(o.Category)
	summaryText := strings.TrimSpace(o.Summary)
	if summaryText == "" {
		summaryText = "检测到重点联系人群内发言，建议尽快查看上下文确认是否需跟进。"
	}
	factElems := []map[string]any{
		md("**原话摘要**"),
		plain(o.Source),
	}
	if strings.TrimSpace(o.Evidence) != "" {
		factElems = append(factElems, mdNotation("<font color='grey'>仅你可见 · 核对依据</font>"), plain(o.Evidence))
	}
	elems := []map[string]any{
		highlightBox(focusBg,
			md(fmt.Sprintf("**研判提炼（%s · %s）**", prio, catLabel)),
			plain(summaryText),
		),
		highlightBox("grey-50", factElems...),
	}
	if strings.TrimSpace(o.UrgentNote) != "" {
		elems = append(elems, highlightBox("orange-50", plain(strings.TrimSpace(o.UrgentNote))))
	}
	if strings.TrimSpace(o.Reply) != "" {
		elems = append(elems,
			highlightBox("blue-50",
				md("**拟发送群回复** <font color='grey'>（确认发送仅以你身份引用回复原群消息，不授权其他操作）</font>"),
				plain(o.Reply),
			),
			buttonRow(
				button("确认发送", map[string]any{"inbox": o.Key, "choice": "send"}, "primary"),
				button("精简重拟", map[string]any{"inbox": o.Key, "choice": "redraft_short"}, "default"),
				button("换档重拟", map[string]any{"inbox": o.Key, "choice": "redraft_alt"}, "default"),
			),
		)
	} else {
		elems = append(elems, highlightBox("grey-50", plain("暂未自动拟定群回复，如需接话可在下方输入框手写后点「修改并发送」。")))
	}
	elems = append(elems, map[string]any{
		"tag":  "form",
		"name": "reply_edit_form",
		"elements": []map[string]any{
			{
				"tag":           "input",
				"name":          "custom_reply",
				"required":      true,
				"input_type":    "multiline_text",
				"rows":          3,
				"width":         "fill",
				"max_length":    1000,
				"default_value": clip(o.Reply, 1000),
				"label":         map[string]string{"tag": "plain_text", "content": "微调或手写群内回复（可选）"},
				"placeholder":   map[string]string{"tag": "plain_text", "content": "例如：收到，我马上排查这块逻辑，一会儿同步进展"},
			},
			{
				"tag":              "button",
				"name":             "btn_send_edited",
				"text":             map[string]string{"tag": "plain_text", "content": "修改并发送"},
				"type":             "primary",
				"form_action_type": "submit",
				"value":            map[string]any{"inbox": o.Key, "choice": "send_edited"},
			},
		},
	})
	var tail []map[string]any
	if strings.TrimSpace(o.ChatURL) != "" {
		tail = append(tail, openURLButton("打开原群", o.ChatURL, "default"))
	}
	tail = append(tail,
		button("转 @fast 查证", map[string]any{"inbox": o.Key, "choice": "investigate"}, "default"),
		button("建待办", map[string]any{"inbox": o.Key, "choice": "todo"}, "default"),
		button("30分后提醒", map[string]any{"inbox": o.Key, "choice": "snooze_30m"}, "default"),
		button("忽略(非我负责)", map[string]any{"inbox": o.Key, "choice": "skip"}, "default"),
		button("屏蔽此群雷达", map[string]any{"inbox": o.Key, "choice": "mute_vip_chat"}, "default"),
	)
	elems = append(elems, buttonRow(tail...))
	return baseCardWithHeader(CardHeader{
		Title:    title,
		Subtitle: fmt.Sprintf("%s · %s", prio, catLabel),
		Template: template,
		Tags:     []HeaderTag{tag},
	}, elems)
}

// PrivateReply renders untrusted message content as plain text only.
func PrivateReply(name, source, reply, key, status string, evidence ...string) map[string]any {
	plain := func(s string) map[string]any {
		return map[string]any{"tag": "div", "text": map[string]string{"tag": "plain_text", "content": s}}
	}
	isGroup := strings.HasPrefix(name, "[群")
	donePrefix, waitPrefix := "私聊 · ", "私聊待确认 · "
	subtitlePending := "仅发送文字 · 不授权其他操作"
	if isGroup {
		donePrefix, waitPrefix = "群聊 · ", "群聊待确认 · "
		subtitlePending = "群内引用回复 · 仅发送文字"
	}
	if status != "" {
		doneElems := []map[string]any{plain(status)}
		if strings.TrimSpace(reply) != "" {
			doneElems = append(doneElems, plain(reply))
		}
		return baseCardWithHeader(CardHeader{
			Title:    donePrefix + name,
			Subtitle: status,
			Template: "grey",
			Tags:     []HeaderTag{{Text: "已处理", Color: "neutral"}},
		}, []map[string]any{
			highlightBox("grey-50", doneElems...),
		})
	}
	note := ""
	if len(evidence) > 0 {
		note = evidence[0]
	}
	tailButtons := []map[string]any{
		button("转 @fast 查证", map[string]any{"inbox": key, "choice": "investigate"}, "default"),
		button("建待办", map[string]any{"inbox": key, "choice": "todo"}, "default"),
		button("30分后提醒", map[string]any{"inbox": key, "choice": "snooze_30m"}, "default"),
		button("忽略", map[string]any{"inbox": key, "choice": "skip"}, "default"),
	}
	if isGroup {
		tailButtons = append(tailButtons, button("静音此群", map[string]any{"inbox": key, "choice": "mute_chat"}, "default"))
	}
	sourceElems := []map[string]any{
		md("**对方消息**"),
		plain(source),
	}
	if strings.TrimSpace(note) != "" {
		sourceElems = append(sourceElems, mdNotation("<font color='grey'>仅你可见 · 核对依据</font>"), plain(note))
	}
	elems := []map[string]any{
		highlightBox("grey-50", sourceElems...),
		highlightBox("blue-50",
			md("**拟发送回复** <font color='grey'>（确认发送仅发送文字，不授权其他操作）</font>"),
			plain(reply),
		),
		buttonRow(
			button("确认发送", map[string]any{"inbox": key, "choice": "send"}, "primary"),
			button("精简重拟", map[string]any{"inbox": key, "choice": "redraft_short"}, "default"),
			button("换档重拟", map[string]any{"inbox": key, "choice": "redraft_alt"}, "default"),
		),
		{
			"tag":  "form",
			"name": "reply_edit_form",
			"elements": []map[string]any{
				{
					"tag":           "input",
					"name":          "custom_reply",
					"required":      true,
					"input_type":    "multiline_text",
					"rows":          3,
					"width":         "fill",
					"max_length":    1000,
					"default_value": clip(reply, 1000),
					"label":         map[string]string{"tag": "plain_text", "content": "微调后直接发送（可选）"},
					"placeholder":   map[string]string{"tag": "plain_text", "content": "如需修改文字，编辑后点下方「修改并发送」"},
				},
				{
					"tag":              "button",
					"name":             "btn_send_edited",
					"text":             map[string]string{"tag": "plain_text", "content": "修改并发送"},
					"type":             "primary",
					"form_action_type": "submit",
					"value":            map[string]any{"inbox": key, "choice": "send_edited"},
				},
			},
		},
		buttonRow(tailButtons...),
	}
	return baseCardWithHeader(CardHeader{
		Title:    waitPrefix + name,
		Subtitle: subtitlePending,
		Template: "blue",
		Tags:     []HeaderTag{{Text: "待确认", Color: "blue"}},
	}, elems)
}

// TodoCardItem represents a single open todo entry for Card 2.0 display.
type TodoCardItem struct {
	ID      string
	Summary string
	Source  string // "lark" | "local"
	Due     string
}

// TodoListCard renders open todos with one-click completion buttons.
func TodoListCard(title string, items []TodoCardItem, activeBridgeTasks int, note string) map[string]any {
	elems := []map[string]any{
		md(fmt.Sprintf("当前待办 **%d** 项 · 指挥 Bot 在途任务 **%d** 个", len(items), activeBridgeTasks)),
	}
	if note != "" {
		elems = append(elems, md(note))
	}
	if len(items) == 0 {
		elems = append(elems, md("暂无未完成待办。"))
	} else {
		elems = append(elems, map[string]any{"tag": "hr"})
		for i, it := range items {
			if i >= 8 {
				elems = append(elems, md(fmt.Sprintf("_还有 %d 项未展示，可在 Studio 面板查看全部_", len(items)-8)))
				break
			}
			tag := "本机"
			if it.Source == "lark" {
				tag = "飞书"
			}
			line := fmt.Sprintf("**%d. [%s]** %s", i+1, tag, clip(redact.Text(it.Summary), 70))
			if it.Due != "" {
				line += " · 截止 `" + it.Due + "`"
			}
			elems = append(elems, md(line))
			elems = append(elems, button("标记完成 #"+fmt.Sprintf("%d", i+1), map[string]any{
				"action":  "complete_todo",
				"todo_id": it.ID,
				"source":  it.Source,
			}, "default"))
		}
	}
	return baseCard(title, "indigo", elems)
}

// InboxStatusMeta carries full live inbox telemetry for Card 2.0 display.
type InboxStatusMeta struct {
	Paused            bool
	Pending           int
	Snoozed           int
	DebounceSec       int
	Coalesced         int
	Samples           int
	AdoptionPct       float64
	GroupAtMe         bool
	GroupSkipAtAll    bool
	GroupFocusMode    bool
	GroupAckMode      string
	FocusChatsCount   int
	AutoReply         bool
	AutoReplyNotice   bool
	AlwaysReviewCount int
	VipWatchEnabled   bool
	VipWatchCount     int
	VipUrgentAfterMin int
	VipFoldedCount    int
}

// InboxStatusCard renders live private-inbox stats with pause/resume toggles.
func InboxStatusCard(paused bool, pending, snoozed, debounceSec, coalesced, samples int, adoptionPct float64) map[string]any {
	return InboxStatusCardEx(InboxStatusMeta{
		Paused:      paused,
		Pending:     pending,
		Snoozed:     snoozed,
		DebounceSec: debounceSec,
		Coalesced:   coalesced,
		Samples:     samples,
		AdoptionPct: adoptionPct,
	})
}

// InboxStatusCardEx renders live inbox status including group @me and smart auto-reply controls.
func InboxStatusCardEx(m InboxStatusMeta) map[string]any {
	stateLabel := "运行中"
	color := "green"
	toggleBtn := button("暂停监控", map[string]any{"action": "inbox_pause"}, "danger")
	if m.Paused {
		stateLabel = "已暂停"
		color = "orange"
		toggleBtn = button("恢复监控", map[string]any{"action": "inbox_resume"}, "primary")
	}
	groupLabel := "未开启"
	groupBtn := button("开启群聊@我", map[string]any{"action": "inbox_group_on"}, "default")
	if m.GroupAtMe {
		scope := "全部未静音群"
		if m.GroupFocusMode {
			scope = fmt.Sprintf("仅核心群（%d 个）", m.FocusChatsCount)
		}
		atAll := "含@所有人"
		if m.GroupSkipAtAll {
			atAll = "过滤@所有人"
		}
		ackDesc := ""
		switch m.GroupAckMode {
		case "react":
			ackDesc = " · 纯确认点OK"
		case "reply":
			ackDesc = " · 纯确认极短直回"
		case "manual":
			ackDesc = " · 纯确认人工审"
		}
		groupLabel = fmt.Sprintf("已开启（%s · %s%s）", scope, atAll, ackDesc)
		groupBtn = button("关闭群聊@我", map[string]any{"action": "inbox_group_off"}, "default")
	}
	autoLabel := "未开启（全人工确认）"
	autoBtn := button("开启私聊直回", map[string]any{"action": "inbox_auto_on"}, "default")
	if m.AutoReply {
		notice := "静默留痕"
		if m.AutoReplyNotice {
			notice = "发极简回执"
		}
		autoLabel = fmt.Sprintf("已开启（红线兜底 · 必审 %d 人 · %s）", m.AlwaysReviewCount, notice)
		autoBtn = button("关闭私聊直回", map[string]any{"action": "inbox_auto_off"}, "default")
	}
	vipLabel := "未开启"
	vipBtn := button("开启老板雷达", map[string]any{"action": "inbox_vip_on"}, "default")
	if m.VipWatchEnabled {
		urgDesc := "不自动加急"
		if m.VipUrgentAfterMin > 0 {
			urgDesc = fmt.Sprintf("P0 超时 %d 分加急", m.VipUrgentAfterMin)
		}
		vipLabel = fmt.Sprintf("已开启（盯 %d 人 · %s · 已折叠闲聊 %d 条）", m.VipWatchCount, urgDesc, m.VipFoldedCount)
		vipBtn = button("关闭老板雷达", map[string]any{"action": "inbox_vip_off"}, "default")
	}
	body := fmt.Sprintf(
		"- **监控状态**：%s\n- **老板全群雷达**：%s\n- **群聊 @我**：%s\n- **私聊智能直回**：%s\n- **待确认草稿**：%d 条（已延后提醒 %d 条）\n- **防抖窗口**：%ds（已合并省调用 %d 次）\n- **本地风格自学习**：已积累 **%d** 条脱敏样本 · 综合采纳率 **%.1f%%**",
		stateLabel, vipLabel, groupLabel, autoLabel, m.Pending, m.Snoozed, m.DebounceSec, m.Coalesced, m.Samples, m.AdoptionPct,
	)
	return baseCard("消息智能回复中枢状态", color, []map[string]any{md(body), buttonRow(toggleBtn, vipBtn, groupBtn, autoBtn)})
}

// TaskHistoryItem summarizes one recent Bridge task for Lark /history cards.
type TaskHistoryItem struct {
	TaskID    string
	Title     string
	Status    string
	CWD       string
	UpdatedAt string
	Summary   string
}

// TaskHistoryCard renders the recent delegated task history inside Lark.
func TaskHistoryCard(items []TaskHistoryItem, activeCWD string) map[string]any {
	header := fmt.Sprintf("当前会话工作目录：`%s`\n最近 **%d** 条飞书派活记录：", nonEmpty(activeCWD, "(默认)"), len(items))
	elems := []map[string]any{md(header)}
	if len(items) == 0 {
		elems = append(elems, md("暂无历史任务记录。发送任意需求或 `/fast <问题>` 即可开始。"))
		return baseCard("最近任务历史", "blue", elems)
	}
	elems = append(elems, map[string]any{"tag": "hr"})
	for i, it := range items {
		if i >= 8 {
			break
		}
		summary := clip(redact.Text(strings.ReplaceAll(it.Summary, "\n", " ")), 90)
		line := fmt.Sprintf("**%d. [%s]** %s\n目录：`%s` · 时间 `%s`", i+1, it.Status, clip(redact.Text(it.Title), 60), nonEmpty(it.CWD, "-"), it.UpdatedAt)
		if summary != "" {
			line += "\n> " + summary
		}
		elems = append(elems, md(line))
	}
	return baseCard("最近任务历史", "blue", elems)
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// ShortcutHelpCard lists Lark quick commands supported by Command Bot.
func ShortcutHelpCard() map[string]any {
	body := strings.Join([]string{
		"**角色直派（手机一句话指定 Persona 角色）**",
		"- `/fast <问题>` — 硬只读快手，极速查资料/状态/日志",
		"- `/pm <需求>` — 产品梳理边界、输出 PRD 与流程图",
		"- `/design <界面>` — 设计交互原型与状态规范",
		"- `/dev <任务>` — 技术研发实现（独立 worktree）",
		"- `/review <范围>` — 硬只读红队审查",
		"",
		"**会话与工作区控制（免占并发槽、秒回卡片）**",
		"- `/steer <改动内容>`（别名 `/纠偏` / `/改向`）— 免排队中途纠偏：从任意多个在途任务中自动归因受影响项，立即中断掉头止损、不打扰无关任务",
		"- `/steer <任务ID> <新指令>` — 定向中断并调整指定在途任务（排队中任务则原地无损更新并置顶 P0）",
		"- `/cwd` 或 `/cwd <别名或路径>` — 查看或切换本聊天默认工作目录",
		"- `/new` — 开启干净新会话（清空上一轮上下文续聊）",
		"- `/history [条数]` — 查看最近飞书任务记录与摘要",
		"- `/todo`（或 `待办`）— 查看未完待办与在途任务，支持卡片点完成",
		"- `/inbox`（`/inbox pause|resume` · `/inbox vip on|off` · `/inbox group on|off` · `/inbox auto on|off`）— 查看/切换老板全群雷达、私聊与群聊 `@我` 监控",
		"- `/triage`（或 `未读分拣`）— 立即扫描未回私聊与群聊 `@我` 并推送集中拍板卡",
		"- `/progress`（或 `进度`）— 秒查所有在途与排队任务的实时进度、心跳和子计划步数",
		"- `/queue`（或 `队列` / `看板`）— 查看任务队列看板；支持 `/queue size <1-16>` 热调并发、`/queue cap <0-200>` 设队列上限、`/queue pause|resume`、`/queue add <内容>` 存入暂存区",
		"- `/status`（或 `状态`）— 卡片化查看引擎并发、目录锁、Outbox 与待拍板状态",
		"",
		"**团队知识库与 A2A 防撞车协同**",
		"- `/kb <关键词>` — 跨云端缓存与本地知识库按角色授权检索（支持 `/kb team <词>` / `/kb local <词>`）",
		"- `/team`（或 `/team refresh`）— 查看最近 24h 团队在改分支锁、踩坑速记与发版通告",
		"- `/conflicts <仓库> [分支]` — 改共用仓库前实时检查是否与其他同事撞车",
		"",
		"**多模态支持**：直接发送截图、文件或合并转发消息，自动下载落盘到本机临时目录供模型查看。",
	}, "\n")
	return baseCard("Lark 智能快捷指令手册", "blue", []map[string]any{md(body)})
}

// MultiTaskItem summarizes one active/queued/waiting task for multi-task progress cards.
type MultiTaskItem struct {
	TaskID       string
	Title        string
	Status       string // running | queued | waiting
	Role         string
	DirName      string
	CurrentStep  string
	Elapsed      time.Duration
	LastActive   time.Duration // negative if unknown
	QueuePos     int
	PlanDone     int
	PlanTotal    int
	SameCWDWait  bool
	StallWarning bool
}

// MultiTaskSummary carries engine-wide concurrency and queue metrics for progress/status cards.
type MultiTaskSummary struct {
	ActiveTasks    int
	MaxConcurrent  int
	PendingAnswers int
	PendingOutbox  int
	Draining       bool
	LockedDirs     []string
}

func fmtDurCN(d time.Duration) string {
	sec := int(d.Seconds())
	if sec < 0 {
		sec = 0
	}
	if sec < 60 {
		return fmt.Sprintf("%d 秒", sec)
	}
	mins, rem := sec/60, sec%60
	if mins < 60 {
		if rem == 0 || mins >= 10 {
			return fmt.Sprintf("%d 分钟", mins)
		}
		return fmt.Sprintf("%d 分 %d 秒", mins, rem)
	}
	hours, rmin := mins/60, mins%60
	if rmin == 0 {
		return fmt.Sprintf("%d 小时", hours)
	}
	return fmt.Sprintf("%d 小时 %d 分", hours, rmin)
}

// MultiTaskProgressCard renders the blue periodic / on-demand multi-task progress Card 2.0.
func MultiTaskProgressCard(stamp string, items []MultiTaskItem, st MultiTaskSummary, manual bool, intervalMin int) map[string]any {
	if stamp == "" {
		stamp = time.Now().Format("01-02 15:04")
	}
	if intervalMin <= 0 {
		intervalMin = 10
	}
	runningCnt, queuedCnt, waitingCnt := 0, 0, 0
	hasWarn := false
	for _, it := range items {
		switch it.Status {
		case "running":
			runningCnt++
		case "queued":
			queuedCnt++
		case "waiting":
			waitingCnt++
		}
		if it.StallWarning || it.SameCWDWait {
			hasWarn = true
		}
	}

	var lines []string
	if len(items) == 0 {
		lines = append(lines, fmt.Sprintf("**运行中任务：0 个**（空闲，并发槽位 0/%d）", st.MaxConcurrent))
	} else {
		head := fmt.Sprintf("**运行中任务：%d 个**", runningCnt)
		if waitingCnt > 0 {
			head += fmt.Sprintf("　｜　**等你拍板：%d 个**", waitingCnt)
		}
		if queuedCnt > 0 {
			head += fmt.Sprintf("　｜　**排队中：%d 个**", queuedCnt)
		}
		head += fmt.Sprintf("（名额 %d/%d）", st.ActiveTasks, st.MaxConcurrent)
		lines = append(lines, head)

		for i, it := range items {
			if i >= 12 {
				lines = append(lines, fmt.Sprintf("- … 另有 %d 个任务未展开", len(items)-12))
				break
			}
			shortID := it.TaskID
			if len(shortID) > 10 {
				shortID = shortID[:10]
			}
			line1 := fmt.Sprintf("- **Task `%s`** · `%s` · %s", shortID, it.Status, clip(redact.Text(it.Title), 70))
			if it.StallWarning {
				line1 += " · ⚠️ 长时间静默"
			}
			if it.SameCWDWait {
				line1 += " · ⏳ 同目录串行排队"
			}
			meta := []string{fmt.Sprintf("目录：`%s`", nonEmpty(it.DirName, "-"))}
			if it.Role != "" {
				meta = append(meta, "角色："+it.Role)
			}
			meta = append(meta, "已运行 "+fmtDurCN(it.Elapsed))
			if it.Status == "running" && it.LastActive >= 0 {
				meta = append(meta, "最近活跃 "+fmtDurCN(it.LastActive)+"前")
			}
			if it.Status == "queued" && it.QueuePos > 0 {
				meta = append(meta, fmt.Sprintf("队列第 %d 位", it.QueuePos))
			}
			if it.PlanTotal > 0 {
				meta = append(meta, fmt.Sprintf("子计划 %d/%d 步", it.PlanDone, it.PlanTotal))
			}
			if strings.TrimSpace(it.CurrentStep) != "" {
				meta = append(meta, "正在："+clip(redact.Text(it.CurrentStep), 60))
			}
			lines = append(lines, line1+"\n  "+strings.Join(meta, " · "))
		}
	}

	if st.PendingAnswers > 0 || st.PendingOutbox > 0 || st.Draining {
		lines = append(lines, "")
		lines = append(lines, fmt.Sprintf("待拍板确认：**%d**　｜　Outbox 待重发：**%d**　｜　排空状态：%v", st.PendingAnswers, st.PendingOutbox, st.Draining))
	}

	footer := "PersonaHub 实时进度查询 · 秒回不占并发槽，不触发或取消任务"
	_ = manual
	_ = intervalMin
	elems := []map[string]any{
		md(ClipCardMarkdown(strings.Join(lines, "\n"), MaxCardBytes-2000)),
		md("<font color='grey'>" + footer + "</font>"),
	}
	color := "blue"
	if hasWarn && runningCnt == 0 {
		color = "orange"
	}
	return baseCard("任务进度 · "+stamp, color, elems)
}

// EngineStatusCard renders the structured /status Card 2.0 replacing plain text status replies.
func EngineStatusCard(st MultiTaskSummary, items []MultiTaskItem) map[string]any {
	lines := []string{
		fmt.Sprintf("- **在途任务**：%d / %d", st.ActiveTasks, st.MaxConcurrent),
		fmt.Sprintf("- **待拍板确认**：%d", st.PendingAnswers),
		fmt.Sprintf("- **Outbox 待重发**：%d", st.PendingOutbox),
		fmt.Sprintf("- **排空状态**：%v", st.Draining),
	}
	if len(st.LockedDirs) > 0 {
		lines = append(lines, fmt.Sprintf("- **写任务占用目录**：`%s`", strings.Join(st.LockedDirs, "`, `")))
	}
	if len(items) > 0 {
		lines = append(lines, "", "**当前在途与排队任务**")
		for i, it := range items {
			if i >= 6 {
				lines = append(lines, fmt.Sprintf("- … 共 %d 个任务，发 `/progress` 查看完整详情", len(items)))
				break
			}
			lines = append(lines, fmt.Sprintf("- `%s` [%s] %s（`%s` · %s）", it.TaskID, it.Status, clip(redact.Text(it.Title), 50), nonEmpty(it.DirName, "-"), fmtDurCN(it.Elapsed)))
		}
	}
	lines = append(lines, "", "<font color='grey'>发送 /progress 查看详细心跳与子计划进度，发送 /help 查看全部快捷指令。</font>")
	color := "green"
	if st.Draining || st.PendingOutbox > 0 {
		color = "orange"
	}
	return baseCard("PersonaHubStudio 运行状态", color, []map[string]any{md(strings.Join(lines, "\n"))})
}

// TaskAlertCard renders an orange/red proactive alert card for stalled tasks, timeout warnings, or restart recovery.
func TaskAlertCard(title, severity string, lines []string, taskID string) map[string]any {
	color := "orange"
	tag := HeaderTag{Text: "状态提醒", Color: "orange"}
	subtitle := "请关注当前状态"
	if severity == "critical" || severity == "red" {
		color = "red"
		tag = HeaderTag{Text: "需处理", Color: "red"}
		subtitle = "请尽快核对并处理"
	}
	elems := []map[string]any{
		md(ClipCardMarkdown(SanitizeLarkMarkdown(strings.Join(lines, "\n")), MaxCardBytes-2000)),
	}
	if taskID != "" {
		elems = append(elems, hrElem(), fullWidthButton("停止任务", map[string]any{"kind": "stop", "task_id": taskID}, "danger"))
	}
	elems = append(elems, mdNotation(fmt.Sprintf("<font color='grey'>Persona Lark · %s · 随时发「进度」查全局状态</font>", time.Now().Format("01/02 15:04"))))
	return boundedDecision(baseCardWithHeader(CardHeader{
		Title:    title,
		Subtitle: subtitle,
		Template: color,
		Tags:     []HeaderTag{tag},
	}, elems))
}

// HookNoticeCard renders a concise owner notification card for isolated group command hooks.
func HookNoticeCard(title, subtitle, severity, body string) map[string]any {
	color := "blue"
	tag := HeaderTag{Text: "群指令同步", Color: "blue"}
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "green", "ok", "success":
		color = "green"
		tag = HeaderTag{Text: "已完成", Color: "green"}
	case "orange", "warn", "warning", "blocked":
		color = "orange"
		tag = HeaderTag{Text: "需确认", Color: "orange"}
	case "red", "error", "critical":
		color = "red"
		tag = HeaderTag{Text: "异常", Color: "red"}
	}
	if strings.TrimSpace(title) == "" {
		title = "群指令通知"
	}
	if strings.TrimSpace(subtitle) == "" {
		subtitle = "独立群指令路由"
	}
	elems := []map[string]any{
		md(ClipCardMarkdown(SanitizeLarkMarkdown(strings.TrimSpace(body)), MaxCardBytes-2000)),
		mdNotation(fmt.Sprintf("<font color='grey'>Persona Lark · %s</font>", time.Now().Format("01/02 15:04"))),
	}
	return boundedDecision(baseCardWithHeader(CardHeader{
		Title:    title,
		Subtitle: subtitle,
		Template: color,
		Tags:     []HeaderTag{tag},
	}, elems))
}

// QueueBoardMeta carries live queue concurrency and pending items for Lark /queue cards.
type QueueBoardMeta struct {
	ActiveSlots        int
	MaxSlots           int
	DualLaneEnabled    bool
	DevActiveSlots     int
	DevMaxSlots        int
	OpsActiveSlots     int
	OpsMaxSlots        int
	Shrinking          bool
	MaxQueueSize       int
	Paused             bool
	SerializeSameCWD   bool
	RunningCount       int
	PersonaRunning     int
	WaitingCount       int
	PersonaWaiting     int
	PersonaQueued      int
	PersonaError       string
	PersonaActiveLines []string
	PersonaQueuedLines []string
	Queued             []store.TaskRecord
	Backlog            []store.TaskRecord
}

// QueueBoardCard renders an interactive Lark Card 2.0 snapshot of the task queue and slot controls.
func QueueBoardCard(m QueueBoardMeta) map[string]any {
	tpl := "blue"
	stateLabel := "自动派发运行中"
	if m.Paused {
		tpl = "orange"
		stateLabel = "已暂停派发（在途任务照常收尾）"
	} else if m.Shrinking {
		tpl = "wathet"
		stateLabel = fmt.Sprintf("缩容收敛中（当前 %d / 目标 %d）", m.ActiveSlots, m.MaxSlots)
	}
	capText := "不限"
	if m.MaxQueueSize > 0 {
		capText = fmt.Sprintf("%d 条", m.MaxQueueSize)
	}
	var slotsBar strings.Builder
	totalShow := m.MaxSlots
	if m.ActiveSlots > totalShow {
		totalShow = m.ActiveSlots
	}
	if totalShow > 16 {
		totalShow = 16
	}
	for i := 0; i < totalShow; i++ {
		if i < m.ActiveSlots {
			slotsBar.WriteString("■")
		} else {
			slotsBar.WriteString("□")
		}
	}
	totalRunning := m.RunningCount + m.PersonaRunning
	totalWaiting := m.WaitingCount + m.PersonaWaiting
	totalQueued := len(m.Queued) + m.PersonaQueued
	queuedPart := fmt.Sprintf("排队待执行 `%d`", totalQueued)
	if m.PersonaQueued > 0 {
		queuedPart = fmt.Sprintf("排队待执行 `%d`（桥接 `%d` · Persona 准入排队 `%d`）", totalQueued, len(m.Queued), m.PersonaQueued)
	}
	distLine := fmt.Sprintf("**看板分布**：执行中 `%d` · 待拍板 `%d` · %s · 暂存区 `%d`", totalRunning, totalWaiting, queuedPart, len(m.Backlog))
	if m.PersonaRunning > 0 {
		distLine = fmt.Sprintf("**看板分布**：执行中 `%d`（桥接 `%d` · Persona 后台 `%d`）· 待拍板 `%d` · %s · 暂存区 `%d`",
			totalRunning, m.RunningCount, m.PersonaRunning, totalWaiting, queuedPart, len(m.Backlog))
	}
	cwdLockText := "已关闭（允许同目录真并发）"
	if m.SerializeSameCWD {
		cwdLockText = "已开启（同目录写任务串行）"
	}
	slotLine := fmt.Sprintf("**桥接并发槽位**：`%s` **%d / %d**　｜　**等待上限**：%s", slotsBar.String(), m.ActiveSlots, m.MaxSlots, capText)
	if m.DualLaneEnabled {
		slotLine = fmt.Sprintf("**双轨隔离槽位**：研发 `%d/%d` · 业务快车道 `%d/%d`　｜　**等待上限**：%s",
			m.DevActiveSlots, m.DevMaxSlots, m.OpsActiveSlots, m.OpsMaxSlots, capText)
	}
	lines := []string{
		fmt.Sprintf("**派发状态**：%s　｜　**同目录写锁**：%s", stateLabel, cwdLockText),
		slotLine,
		distLine,
	}
	if strings.TrimSpace(m.PersonaError) != "" {
		lines = append(lines, "⚠️ **Persona 状态提醒**："+SanitizeLarkMarkdown(strings.TrimSpace(m.PersonaError)))
	}
	if len(m.PersonaActiveLines) > 0 {
		lines = append(lines, "", "**Persona 后台执行中**：")
		for i, item := range m.PersonaActiveLines {
			if i >= 5 {
				lines = append(lines, fmt.Sprintf("- …其余 %d 项请在侧边栏看板查看", len(m.PersonaActiveLines)-5))
				break
			}
			lines = append(lines, "- "+SanitizeLarkMarkdown(item))
		}
	}
	if len(m.PersonaQueuedLines) > 0 {
		lines = append(lines, "", "**Persona 准入排队中（未启动）**：")
		for i, item := range m.PersonaQueuedLines {
			if i >= 5 {
				lines = append(lines, fmt.Sprintf("- …其余 %d 项请在侧边栏看板查看", len(m.PersonaQueuedLines)-5))
				break
			}
			lines = append(lines, "- "+SanitizeLarkMarkdown(item))
		}
	}
	if len(m.Queued) > 0 {
		lines = append(lines, "", "**排队待执行（按优先级/顺序）**：")
		for i, t := range m.Queued {
			if i >= 6 {
				lines = append(lines, fmt.Sprintf("- …其余 %d 条请在看板页面查看", len(m.Queued)-6))
				break
			}
			pri := store.NormalizePriority(t.Priority)
			lines = append(lines, fmt.Sprintf("%d. `[%s]` %s（`%s`）", i+1, pri, SanitizeLarkMarkdown(t.Title), t.TaskID))
		}
	}
	if len(m.Backlog) > 0 {
		lines = append(lines, "", "**暂存区（未入队）**：")
		for i, t := range m.Backlog {
			if i >= 4 {
				lines = append(lines, fmt.Sprintf("- …其余 %d 条请在看板页面查看", len(m.Backlog)-4))
				break
			}
			pri := store.NormalizePriority(t.Priority)
			lines = append(lines, fmt.Sprintf("- `[%s]` %s（`%s`）", pri, SanitizeLarkMarkdown(t.Title), t.TaskID))
		}
	}
	if m.DualLaneEnabled {
		lines = append(lines, "", "快捷调参：`/queue dev <1-16>` · `/queue ops <1-16>` · `/queue cap <0-200>` · `/ops <任务>` · `/code <任务>`")
	} else {
		lines = append(lines, "", "快捷调参：`/queue size <1-16>` · `/queue cap <0-200>` · `/queue cwdlock on|off` · `/queue add <任务>`")
	}

	elems := []map[string]any{md(strings.Join(lines, "\n"))}
	if m.Paused {
		elems = append(elems, button("恢复自动派发", map[string]any{"kind": "queue_resume"}, "primary"))
	} else {
		elems = append(elems, button("暂停自动派发", map[string]any{"kind": "queue_pause"}, "danger"))
	}
	return baseCard("任务队列与并发看板", tpl, elems)
}

// ApprovalReminderCard re-reminds the owner about an unanswered decision and points back to its original card.
func ApprovalReminderCard(title, questionID, taskTitle string, waited time.Duration, options []string) map[string]any {
	return ApprovalReminderCardWithSpec(ApprovalReminderSpec{
		Title:      title,
		QuestionID: questionID,
		TaskTitle:  taskTitle,
		Waited:     waited,
		Options:    OptionsFromStrings(options),
	})
}
