package cards

import (
	"fmt"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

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

// ProgressCard renders a live Command Bot task progress Card 2.0.
func ProgressCard(title, status, current, body, taskID string, elapsed time.Duration) map[string]any {
	statusLabel := status
	color := "blue"
	switch status {
	case "queued":
		statusLabel, color = "排队中", "grey"
	case "running":
		statusLabel, color = "进行中", "blue"
	case "waiting":
		statusLabel, color = "等你拍板", "orange"
	case "done":
		statusLabel, color = "已完成", "green"
	case "error":
		statusLabel, color = "出错了", "red"
	case "stopped", "drained":
		statusLabel, color = "已安全停止", "grey"
	}

	sec := int(elapsed.Seconds())
	if sec < 0 {
		sec = 0
	}
	lines := []string{fmt.Sprintf("**状态**：%s（%d 分 %d 秒）", statusLabel, sec/60, sec%60)}
	if current != "" && (status == "running" || status == "waiting") {
		lines = append(lines, "**正在**："+clip(redact.Text(current), 200))
	}
	elems := []map[string]any{md(strings.Join(lines, "\n"))}
	if strings.TrimSpace(body) != "" {
		elems = append(elems, md(clip(redact.Text(body), 2400)))
	}
	if taskID != "" && (status == "queued" || status == "running" || status == "waiting") {
		elems = append(elems, button("停止任务", map[string]any{"kind": "stop", "task_id": taskID}, "danger"))
	}
	return baseCard(title, color, elems)
}

// ApprovalCard builds a Card 2.0 asking the owner to confirm an action, question, or plan.
func ApprovalCard(cardTitle, template, questionID, prompt string, options []string) map[string]any {
	elems := []map[string]any{md(clip(redact.Text(prompt), 1200))}
	for idx, opt := range options {
		bt := "default"
		if idx == 0 {
			bt = "primary"
		}
		elems = append(elems, button(opt, map[string]any{
			"kind":  "answer",
			"id":    questionID,
			"label": opt,
		}, bt))
	}
	elems = append(elems, md("<font color='grey'>点按钮即可拍板，也可直接在本话题回复文字。</font>"))
	return baseCard(cardTitle, template, elems)
}

// TriageCard renders the signature "37 -> 2" morning/scheduled decision digest via Digest Bot.
func TriageCard(totalScanned, resolvedCount, activeCount int, decisions []store.TriageItem) map[string]any {
	header := fmt.Sprintf("早间实证分拣 · %d → %d 项待拍板", totalScanned, len(decisions))
	summary := fmt.Sprintf("**已结案剔除**：%d　｜　**推进中**：%d　｜　**需拍板**：%d", resolvedCount, activeCount, len(decisions))
	elems := []map[string]any{md(summary)}

	if len(decisions) == 0 {
		elems = append(elems, md("当前没有需要人工拍板的阻塞项，所有在途事项均在正常推进。"))
		return baseCard(header, "green", elems)
	}

	for i, it := range decisions {
		if i >= 8 {
			elems = append(elems, md(fmt.Sprintf("… 另有 %d 项待拍板，请打开 Studio 控制台查看。", len(decisions)-i)))
			break
		}
		block := fmt.Sprintf("**%d. [%s] %s**\n%s", i+1, it.Source, redact.Text(it.Title), clip(redact.Text(it.Summary), 320))
		if it.Evidence != "" {
			block += "\n<font color='grey'>核验依据：" + clip(redact.Text(it.Evidence), 160) + "</font>"
		}
		elems = append(elems, md(block))
		elems = append(elems, button("确认授权代发", map[string]any{
			"kind":      "triage_approve",
			"triage_id": it.ID,
		}, "primary"))
		elems = append(elems, button("暂不处理", map[string]any{
			"kind":      "triage_dismiss",
			"triage_id": it.ID,
		}, "default"))
	}
	return baseCard(header, "turquoise", elems)
}

// DailyDigestCard renders a clean read-only daily/weekly digest pushed by Digest Bot.
func DailyDigestCard(periodLabel string, active, done, needDecision int, highlights []string) map[string]any {
	title := fmt.Sprintf("%s · %s", periodLabel, time.Now().Format("15:04"))
	lines := []string{
		fmt.Sprintf("**推进中**：%d　｜　**已结案**：%d　｜　**需拍板**：%d", active, done, needDecision),
	}
	if len(highlights) > 0 {
		lines = append(lines, "")
		for _, h := range highlights {
			lines = append(lines, "- "+clip(redact.Text(h), 240))
		}
	}
	return baseCard(title, "blue", []map[string]any{md(strings.Join(lines, "\n"))})
}

// IncidentAlertCard renders an urgent read-only P0 incident stream alert.
func IncidentAlertCard(title, scope, rollbackPlan string) map[string]any {
	body := fmt.Sprintf(
		"**发现时间**：%s\n**影响范围**：%s\n**止血与回滚建议**：\n%s\n\n<font color='grey'>当前仅执行只读排查，等待你确认后再推进修复。</font>",
		time.Now().Format("15:04:05"),
		clip(redact.Text(scope), 300),
		clip(redact.Text(rollbackPlan), 800),
	)
	return baseCard("紧急告警 · "+clip(title, 60), "red", []map[string]any{md(body)})
}

// SmokeTestCard is sent in Wizard Step 6 to prove full dual-bot Card 2.0 connectivity.
func SmokeTestCard(botRole, version string) map[string]any {
	body := fmt.Sprintf(
		"Persona Lark Studio **%s** 端到端体检验收卡。\n\n- **通道**：%s\n- **时间**：%s\n- **状态**：所有自检项已通过，可开始使用手机 Lark 派活与收报。",
		version, botRole, time.Now().Format("2006-01-02 15:04:05"),
	)
	return baseCard("Persona Lark Studio · 验收通过", "green", []map[string]any{md(body)})
}

// PrivateReply renders untrusted message content as plain text only.
func PrivateReply(name, source, reply, key, status string, evidence ...string) map[string]any {
	plain := func(s string) map[string]any {
		return map[string]any{"tag": "div", "text": map[string]string{"tag": "plain_text", "content": s}}
	}
	if status != "" {
		return baseCard("私聊 · "+name, "grey", []map[string]any{plain(status), plain(reply)})
	}
	note := ""
	if len(evidence) > 0 {
		note = evidence[0]
	}
	return baseCard("私聊待确认 · "+name, "blue", []map[string]any{
		plain("对方消息\n" + source), plain("仅你可见 · 核对依据\n" + note), {"tag": "hr"}, plain("确认发送仅发送文字，不授权其他操作\n" + reply),
		button("确认发送", map[string]any{"inbox": key, "choice": "send"}, "primary"),
		button("忽略", map[string]any{"inbox": key, "choice": "skip"}, "default"),
	})
}
