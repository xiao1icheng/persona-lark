// Author: xiaolicheng
package cards

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func marshalCardUnescaped(t *testing.T, card map[string]any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(card); err != nil {
		t.Fatalf("marshal card failed: %v", err)
	}
	return buf.String()
}

func extractHeader(t *testing.T, card map[string]any) map[string]any {
	t.Helper()
	h, ok := card["header"].(map[string]any)
	if !ok {
		t.Fatalf("missing card header: %#v", card)
	}
	return h
}

func extractElements(t *testing.T, card map[string]any) []map[string]any {
	t.Helper()
	body, ok := card["body"].(map[string]any)
	if !ok {
		t.Fatalf("missing card body: %#v", card)
	}
	elems, ok := body["elements"].([]map[string]any)
	if !ok {
		t.Fatalf("unexpected elements type: %T", body["elements"])
	}
	return elems
}

func collectButtons(card map[string]any) []map[string]any {
	raw, _ := json.Marshal(card)
	var root any
	_ = json.Unmarshal(raw, &root)
	var out []map[string]any
	var walk func(any)
	walk = func(v any) {
		switch n := v.(type) {
		case map[string]any:
			if n["tag"] == "button" {
				out = append(out, n)
			}
			for _, child := range n {
				walk(child)
			}
		case []any:
			for _, item := range n {
				walk(item)
			}
		}
	}
	walk(root)
	return out
}

func TestEnhanceDecisionMarkdownFormatsWallOfTextSafely(t *testing.T) {
	raw := strings.Join([]string{
		"《【报表专项】结算拆分（50:50）》已完成全仓扫描。核心结论如下：",
		"",
		"已立即推进（无需等待）：",
		"- 运营后台划款明细与导出，已排队开工。",
		"查出三项直接影响财务对账的口径，请你拍板后立刻开工区域与合作方财务看板：",
		"1. 区域汇总看板与门店榜导出：当前把设备收益与服务费全混在一列。",
		"2. 合作方财务看板视角：当前按门店站点过滤而非按主体过滤。",
		"3. 四张仍查历史旧流水表的营收报表（旧表早已无新现金流水，拆分双腿还会放大错行）：推荐三张切新口径。",
		"```text",
		"1. 保持原样：不应在代码块内加粗",
		"状态：",
		"```",
		"参考链接 https://example.com/path?a=1 时间 14:26",
	}, "\n")

	got := EnhanceDecisionMarkdown(raw)
	for _, want := range []string{
		"**已立即推进（无需等待）：**",
		"**查出三项直接影响财务对账的口径，请你拍板后立刻开工区域与合作方财务看板：**",
		"1. **区域汇总看板与门店榜导出**：当前把设备收益与服务费全混在一列。",
		"2. **合作方财务看板视角**：当前按门店站点过滤而非按主体过滤。",
		"3. **四张仍查历史旧流水表的营收报表**（旧表早已无新现金流水，拆分双腿还会放大错行）：推荐三张切新口径。",
		"1. 保持原样：不应在代码块内加粗",
		"参考链接 https://example.com/path?a=1 时间 14:26",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected enhanced markdown to contain %q, got:\n%s", want, got)
		}
	}
	if strings.Contains(got, "**《【报表专项】") {
		t.Fatalf("multi-sentence intro paragraph must not be auto-bolded as heading:\n%s", got)
	}
	if strings.Contains(got, "**状态：**") {
		t.Fatalf("code fence content must not be auto-bolded:\n%s", got)
	}
}

func TestApprovalCardLetteredUniformOptionsAndNonFirstRecommendation(t *testing.T) {
	card := ApprovalCardWithSpec(ApprovalCardSpec{
		Title:       "请你决定",
		Template:    "blue",
		QuestionID:  "ix_report_split",
		ContextMeta: "任务：结算报表专项 · 目录：analytics",
		Deadline:    "12/28 14:26 前有效",
		Body:        "查出三项直接影响财务对账的口径：\n1. 区域汇总看板：建议拆出五列。\n2. 合作方财务看板：建议按主体汇总。",
		Options: []ApprovalOption{
			{
				Label:       "A · 仅改造财务看板，旧报表先不动",
				Description: "先上线区域与合作方财务看板，四张旧表留待二期。",
				Value:       "A · 仅改造财务看板，旧报表先不动",
			},
			{
				Label:       "B · 全按推荐方案推进，立刻启动财务看板与旧报表改造（推荐）",
				Description: "区域看板拆出五类归属并单列服务费，合作方看板按主体汇总。",
				Recommended: true,
				Value:       "B · 全按推荐方案推进，立刻启动财务看板与旧报表改造（推荐）",
			},
			{
				Label:       "单独调整其中几项（回复补充）",
				Description: "请直接回复需要调整的口径。",
				Value:       "单独调整其中几项（回复补充）",
			},
		},
	})

	if card["schema"] != "2.0" {
		t.Fatalf("expected schema 2.0, got %v", card["schema"])
	}
	hdr := extractHeader(t, card)
	if hdr["template"] != "blue" {
		t.Fatalf("expected blue header template, got %v", hdr["template"])
	}
	sub, _ := hdr["subtitle"].(map[string]any)
	if sub["content"] != "请选择一项 · 12/28 14:26 前有效" {
		t.Fatalf("unexpected header subtitle: %#v", sub)
	}
	tags, _ := hdr["text_tag_list"].([]map[string]any)
	if len(tags) != 1 {
		t.Fatalf("expected 1 header text_tag, got %#v", hdr["text_tag_list"])
	}

	s := marshalCardUnescaped(t, card)

	// Uniform A/B/C headings without doubled letter or recommend suffix.
	for _, want := range []string{
		"**A · 仅改造财务看板，旧报表先不动**",
		"**B · 全按推荐方案推进，立刻启动财务看板与旧报表改造** <text_tag color='blue'>推荐</text_tag>",
		"**C · 单独调整其中几项（回复补充）**",
		"请直接回复需要调整的口径。",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("expected card JSON to contain %q, got:\n%s", want, s)
		}
	}
	for _, forbid := range []string{"A · A ·", "B · B ·", "（推荐） <text_tag"} {
		if strings.Contains(s, forbid) {
			t.Fatalf("card JSON must not contain doubled prefix/suffix %q, got:\n%s", forbid, s)
		}
	}

	btns := collectButtons(card)
	if len(btns) != 3 {
		t.Fatalf("expected 3 full-width option buttons, got %d", len(btns))
	}
	wantTexts := []string{"选择方案 A", "选择方案 B（推荐）", "选择方案 C"}
	wantTypes := []string{"default", "primary_filled", "default"}
	wantValues := []string{
		"A · 仅改造财务看板，旧报表先不动",
		"B · 全按推荐方案推进，立刻启动财务看板与旧报表改造（推荐）",
		"单独调整其中几项（回复补充）",
	}
	for i, b := range btns {
		if b["width"] != "fill" {
			t.Fatalf("button %d expected width=fill, got %v", i, b["width"])
		}
		if b["type"] != wantTypes[i] {
			t.Fatalf("button %d expected type=%q, got %v", i, wantTypes[i], b["type"])
		}
		txt, _ := b["text"].(map[string]any)
		if txt["content"] != wantTexts[i] {
			t.Fatalf("button %d expected text=%q, got %v", i, wantTexts[i], txt["content"])
		}
		behs, _ := b["behaviors"].([]any)
		val, _ := behs[0].(map[string]any)["value"].(map[string]any)
		if val["label"] != wantValues[i] {
			t.Fatalf("button %d callback value.label must preserve exact raw value %q, got %v", i, wantValues[i], val["label"])
		}
	}
}

func TestApprovalCardCompactTwoOptionModePreservesDirectLabels(t *testing.T) {
	card := ApprovalCardWithSpec(ApprovalCardSpec{
		Title:      "计划待启动 · 导出优化",
		Template:   "turquoise",
		QuestionID: "plan:pl_1",
		Body:       "1. **后端接口开发**",
		Options: []ApprovalOption{
			{Label: "确认启动（推荐）", Value: "确认启动（推荐）", Recommended: true},
			{Label: "暂不启动", Value: "暂不启动"},
		},
	})
	btns := collectButtons(card)
	if len(btns) != 2 {
		t.Fatalf("expected 2 buttons, got %d", len(btns))
	}
	if btns[0]["type"] != "primary_filled" || btns[1]["type"] != "default" {
		t.Fatalf("unexpected button types: %v, %v", btns[0]["type"], btns[1]["type"])
	}
	if btns[0]["text"].(map[string]any)["content"] != "确认启动（推荐）" || btns[1]["text"].(map[string]any)["content"] != "暂不启动" {
		t.Fatalf("compact 2-option card must preserve crisp direct button labels, got %#v", btns)
	}
}

func TestAnsweredCardPreservesContextSeparatesDecisionAndFormatsFooter(t *testing.T) {
	ts := time.Date(2026, 12, 27, 14, 32, 0, 0, time.Local)
	card := AnsweredCardWithSpec(AnsweredCardSpec{
		Title:             "请你决定 · 已确认",
		Choice:            "全按推荐方案推进，立刻启动财务看板与旧报表改造",
		ChoiceDescription: "区域看板拆出五类归属并单列服务费，确认后立即开工。",
		OptionKey:         "A",
		ContextMeta:       "任务：结算报表专项 · 目录：analytics",
		PromptSummary:     "1. 区域汇总看板：建议拆出五列。\n2. 合作方财务看板：建议按主体汇总。",
		SourceLabel:       "Lark 卡片",
		RecordedAt:        ts,
	})

	hdr := extractHeader(t, card)
	if hdr["template"] != "green" {
		t.Fatalf("expected green template, got %v", hdr["template"])
	}
	// Redundant " · 已确认" suffix stripped from title because tag + subtitle already express state.
	if hdr["title"].(map[string]any)["content"] != "请你决定" {
		t.Fatalf("expected clean title without redundant suffix, got %v", hdr["title"])
	}
	sub := hdr["subtitle"].(map[string]any)["content"].(string)
	if !strings.HasPrefix(sub, "已选择 A · 全按推荐方案推进") {
		t.Fatalf("unexpected answered subtitle: %q", sub)
	}

	elems := extractElements(t, card)
	hasHR := false
	for _, el := range elems {
		if el["tag"] == "hr" {
			hasHR = true
			break
		}
	}
	if !hasHR {
		t.Fatalf("answered card with preserved prompt must separate decision block with hr")
	}

	raw, _ := json.Marshal(card)
	s := string(raw)
	for _, want := range []string{
		"结算报表专项",
		"1. **区域汇总看板**：建议拆出五列。",
		"✅ **已选方案**：A · 全按推荐方案推进，立刻启动财务看板与旧报表改造",
		"区域看板拆出五类归属并单列服务费，确认后立即开工。",
		"green-50",
		"Lark 卡片 · 12/27 14:32 已记录",
		"已确认",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("answered card missing %q, got:\n%s", want, s)
		}
	}
}

func TestAnsweredCardExternalAndVoidVariants(t *testing.T) {
	ts := time.Date(2026, 12, 27, 15, 10, 0, 0, time.Local)

	extCard := AnsweredCardWithSpec(AnsweredCardSpec{
		Title:         "请你决定",
		Choice:        "已在 Persona 客户端完成确认",
		PromptSummary: "是否继续推送？",
		RecordedAt:    ts,
		IsExternal:    true,
	})
	extRaw, _ := json.Marshal(extCard)
	if !strings.Contains(string(extRaw), "Persona 客户端 · 12/27 15:10 已同步") || !strings.Contains(string(extRaw), "已处理") {
		t.Fatalf("external answered card missing expected sync markers: %s", extRaw)
	}

	voidCard := AnsweredCardWithSpec(AnsweredCardSpec{
		Title:         "计划待启动 · 已失效",
		Choice:        "所属任务已停止，该确认卡片已失效",
		PromptSummary: "1. 子任务一",
		RecordedAt:    ts,
		IsVoid:        true,
	})
	if extractHeader(t, voidCard)["template"] != "grey" {
		t.Fatalf("void card must use grey template")
	}
	voidRaw, _ := json.Marshal(voidCard)
	if strings.Contains(string(voidRaw), "已同步提交给 Persona") {
		t.Fatalf("void card must NEVER claim submitted to Persona: %s", voidRaw)
	}
	if !strings.Contains(string(voidRaw), "Lark 卡片 · 12/27 15:10 已失效") {
		t.Fatalf("void card missing footer stamp: %s", voidRaw)
	}
}

func TestApprovalCardAdversarialOversizedAndSecretRedaction(t *testing.T) {
	hugeBody := strings.Repeat("这是一段非常长的中文上下文描述，用于验证超长正文不会突破卡片字节上限且保持 UTF-8 合法。", 450)
	secret := "sk-live-super-secret-token-1234567890abcdef"
	card := ApprovalCardWithSpec(ApprovalCardSpec{
		Title:       "请你决定 " + secret,
		QuestionID:  "ix_huge",
		ContextMeta: "目录：op · token=" + secret,
		Body:        hugeBody + "\nBearer " + secret,
		Options: []ApprovalOption{
			{Label: "方案一：保留完整对账并拆分五列展示", Description: "附带密钥 " + secret, Recommended: true, Value: "opt1"},
			{Label: "方案二：仅改区域财务看板并暂缓旧表", Description: "分阶段交付", Value: "opt2"},
			{Label: "方案三：单独调整其中几项（回复补充）", Description: "手动补充", Value: "opt3"},
		},
	})
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if !utf8.Valid(raw) {
		t.Fatalf("oversized card produced invalid UTF-8")
	}
	if len(raw) > MaxCardBytes {
		t.Fatalf("oversized card exceeded MaxCardBytes (%d > %d)", len(raw), MaxCardBytes)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("secret leaked in card JSON: %s", string(raw))
	}
	if btns := collectButtons(card); len(btns) != 3 {
		t.Fatalf("oversized body truncation must never drop interactive buttons, got %d", len(btns))
	}
}

func TestProgressAlertAndReminderCardsAlignedHeaderStyle(t *testing.T) {
	prog := ProgressCard("报表导出需求推进", "running", "正在核对前端表单校验", "已完成后端接口联调", "tsk_1", 95*time.Second)
	pHdr := extractHeader(t, prog)
	if pHdr["subtitle"].(map[string]any)["content"] != "进行中 · 已用 1 分 35 秒" {
		t.Fatalf("unexpected progress subtitle: %#v", pHdr["subtitle"])
	}
	pBtns := collectButtons(prog)
	if len(pBtns) != 1 || pBtns[0]["width"] != "fill" || pBtns[0]["type"] != "danger" {
		t.Fatalf("expected full-width danger stop button on active progress card, got %#v", pBtns)
	}

	alert := TaskAlertCard("任务长时间无进展提醒", "warn", []string{"**任务**：`tsk_1` 核查对账"}, "tsk_1")
	aHdr := extractHeader(t, alert)
	if aHdr["subtitle"] == nil || aHdr["text_tag_list"] == nil {
		t.Fatalf("alert card missing aligned subtitle/tag: %#v", aHdr)
	}

	rem := ApprovalReminderCardWithSpec(ApprovalReminderSpec{
		Title:         "请你决定 · 结算口径",
		QuestionID:    "ix_rem_1",
		TaskTitle:     "结算报表专项",
		PromptSummary: "1. 区域汇总看板：建议拆出五列。",
		Waited:        15 * time.Minute,
		Options: []ApprovalOption{
			{Label: "全按推荐方案推进，立刻启动财务看板与旧报表改造", Description: "五列拆开 + 主体汇总", Recommended: true, Value: "A"},
			{Label: "财务看板按推荐改，四张历史旧报表全部下线", Description: "旧表直接下线", Value: "B"},
			{Label: "单独调整其中几项（回复补充）", Description: "直接回复调整项", Value: "C"},
		},
	})
	rHdr := extractHeader(t, rem)
	if rHdr["template"] != "orange" {
		t.Fatalf("expected orange reminder header, got %v", rHdr["template"])
	}
	if rHdr["title"].(map[string]any)["content"] != "待拍板催办 · 结算口径" {
		t.Fatalf("reminder title must dedupe leading 请你决定 prefix, got %v", rHdr["title"])
	}
	if len(collectButtons(rem)) != 0 {
		t.Fatal("reminder must not carry independent answer actions")
	}
	rRaw, _ := json.Marshal(rem)
	for _, want := range []string{"已等待 15 分钟", "请回到原拍板卡片", "1. **区域汇总看板**：建议拆出五列。"} {
		if !strings.Contains(string(rRaw), want) {
			t.Fatalf("reminder card missing %q, got: %s", want, rRaw)
		}
	}
}

func TestApprovalFormCardMultiQuestionMultiSelectAndByteBudget(t *testing.T) {
	longBody := strings.Repeat("- 审验背景：已通过全部桌面与移动端主链路验证，剩余边界需在真实数据库闭环。\n", 18)
	card := ApprovalFormCardWithSpec(ApprovalFormCardSpec{
		Title:       "请你决定 · 原型闸门决策",
		QuestionID:  "ix_gate_3q",
		ContextMeta: "会话：探索任务 · 目录：assistant",
		Deadline:    "12/28 18:00 前有效",
		Questions: []ApprovalQuestion{
			{
				Key:      "原型与主链路已过审，下一步如何推进？",
				Question: "原型与主链路已过审，下一步如何推进？",
				Body:     longBody,
				Options: []ApprovalOption{
					{Label: "冻结 UI 原型，PRD 封口后直接开工（推荐）", Description: "在真实数据库闭环验证", Recommended: true, Value: "冻结 UI 原型，PRD 封口后直接开工（推荐）"},
					{Label: "继续第 5 轮全量返修", Description: "再耗 1-2 轮复验", Value: "继续第 5 轮全量返修"},
				},
			},
			{
				Key:         "勾选需同步开启的能力模块",
				Question:    "勾选需同步开启的能力模块",
				MultiSelect: true,
				Options: []ApprovalOption{
					{Label: "回执去重", Value: "回执去重"},
					{Label: "渠道授权审计", Value: "渠道授权审计"},
					{Label: "超时告警", Value: "超时告警"},
				},
			},
			{
				Key:      "生产参数停用节奏（中性）",
				Question: "生产参数停用节奏（中性）",
				Options: []ApprovalOption{
					{Label: "方案 A：两阶段切换", Description: "观察稳定后再停旧", Value: "方案 A：两阶段切换"},
					{Label: "方案 B：同窗口一次停旧", Description: "当次发布直接停用", Value: "方案 B：同窗口一次停旧"},
				},
			},
		},
	})

	if card["schema"] != "2.0" {
		t.Fatalf("expected schema 2.0, got %v", card["schema"])
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal form card failed: %v", err)
	}
	if len(raw) > MaxCardBytes {
		t.Fatalf("form card exceeded %d byte budget: %d", MaxCardBytes, len(raw))
	}

	s := marshalCardUnescaped(t, card)
	for _, want := range []string{
		"共 3 题 · 全部选完后点击底部一次提交 · 12/28 18:00 前有效",
		`"tag":"form"`,
		`"name":"decision_form"`,
		`"tag":"collapsible_panel"`,
		`"tag":"select_static"`,
		`"tag":"multi_select_static"`,
		`"name":"q_0"`,
		`"name":"q_0_other"`,
		`"name":"q_1"`,
		`"name":"q_1_other"`,
		`"name":"q_2"`,
		`"name":"q_2_other"`,
		`"name":"btn_submit_decision"`,
		`"form_action_type":"submit"`,
		`"kind":"answer_form"`,
		`"id":"ix_gate_3q"`,
		`"value":"__other__"`,
		"其他 · 在下方本题输入框填写",
		"提交全部 3 题拍板结果",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("form card missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, `"name":"custom_note"`) {
		t.Fatalf("form card must not emit shared bottom custom_note when per-question inputs are rendered:\n%s", s)
	}
	// Verify every choice selector q_i is immediately followed by its own optional q_i_other input.
	bodyElems := card["body"].(map[string]any)["elements"].([]map[string]any)
	var formElems []map[string]any
	for _, el := range bodyElems {
		if el["tag"] == "form" {
			formElems = el["elements"].([]map[string]any)
			break
		}
	}
	for i := 0; i < 3; i++ {
		qName := fmt.Sprintf("q_%d", i)
		otherName := ApprovalFormOtherInputName(i)
		found := false
		for j := 0; j+1 < len(formElems); j++ {
			if formElems[j]["name"] == qName {
				next := formElems[j+1]
				if next["tag"] != "input" || next["name"] != otherName || next["required"] != false || next["input_type"] != "text" {
					t.Fatalf("expected optional text input %s immediately after %s, got %#v", otherName, qName, next)
				}
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("selector %s not found in form elements", qName)
		}
	}
	// Optionless free-text question must NOT emit a redundant q_0_other input.
	freeCard := ApprovalFormCardWithSpec(ApprovalFormCardSpec{
		QuestionID: "ix_free_1",
		Questions:  []ApprovalQuestion{{Key: "请直接输入方案", Question: "请直接输入方案"}},
	})
	freeStr := marshalCardUnescaped(t, freeCard)
	if !strings.Contains(freeStr, `"name":"q_0"`) || strings.Contains(freeStr, `"name":"q_0_other"`) || strings.Contains(freeStr, `"name":"custom_note"`) {
		t.Fatalf("optionless form question should only emit q_0 input, got:\n%s", freeStr)
	}
	// Neutral question must NOT pre-select initial_option.
	if strings.Contains(s, `"initial_option"`) || strings.Contains(s, `"initial_index"`) {
		t.Fatalf("form card must not auto-preselect options to prevent accidental submissions:\n%s", s)
	}

	// Verify form submit button carries Card 2.0 callback behavior alongside form_action_type=submit.
	btns := collectButtons(card)
	if len(btns) != 1 {
		t.Fatalf("expected 1 form submit button, got %d", len(btns))
	}
	if btns[0]["behaviors"] == nil {
		t.Fatalf("form submit button must include Card 2.0 callback behaviors: %#v", btns[0])
	}
	if btns[0]["form_action_type"] != "submit" || btns[0]["width"] != "fill" || btns[0]["type"] != "primary_filled" {
		t.Fatalf("unexpected form submit button config: %#v", btns[0])
	}
}

func TestAnsweredCardMultiChoicesAndCustomNote(t *testing.T) {
	ts := time.Date(2026, 12, 27, 20, 15, 0, 0, time.Local)
	card := AnsweredCardWithSpec(AnsweredCardSpec{
		Title: "请你决定 · 原型闸门决策",
		MultiChoices: []AnsweredChoiceItem{
			{Question: "下一步如何推进？", Choice: "A · 冻结 UI 原型"},
			{Question: "同步开启能力", Choice: "A · 回执去重；C · 超时告警"},
			{Question: "生产参数停用节奏", Choice: "A · 方案 A：两阶段切换"},
		},
		CustomNote:  "发版前群里同步下时间窗口",
		ContextMeta: "会话：探索任务 · 目录：assistant",
		SourceLabel: "Lark 表单",
		RecordedAt:  ts,
	})
	hdr := extractHeader(t, card)
	if hdr["template"] != "green" {
		t.Fatalf("expected green header, got %v", hdr["template"])
	}
	if sub := hdr["subtitle"].(map[string]any)["content"]; sub != "已完成全部 3 题拍板" {
		t.Fatalf("unexpected multi-choice answered subtitle: %v", sub)
	}
	s := marshalCardUnescaped(t, card)
	for _, want := range []string{
		"✅ **问题 1**：下一步如何推进？",
		"A · 冻结 UI 原型",
		"A · 回执去重；C · 超时告警",
		"💬 **补充说明**：发版前群里同步下时间窗口",
		"Lark 表单 · 12/27 20:15 已记录",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("multi-choice answered card missing %q:\n%s", want, s)
		}
	}
}

func TestClientHandoffCardHonestHeaderCollapsibleDetailsAndClickableActions(t *testing.T) {
	card := ClientHandoffCardWithSpec(ClientHandoffCardSpec{
		Title:           "Codex 桌面端等待确认",
		Subtitle:        "此弹窗无法在飞书直接点选 · 请回 Codex 桌面端处理",
		Template:        "orange",
		Tag:             &HeaderTag{Text: "需回 Codex 桌面端", Color: "orange"},
		QuestionID:      "cxq_desk_1",
		ContextMeta:     "会话：示例核对任务 · 目录：workspace",
		Preview:         "**本次放行具体放到哪一步？**",
		DetailBody:      "完整背景：上次仅放行只读，需先确认财务口径后再切换。",
		ReadOnlyOptions: []string{"- **先核现有资料（推荐）**", "- **本次放行只读复核**"},
		ReasonNotice:    "Codex 桌面端原生弹窗无法从飞书直接回写，请回 Codex 桌面端完成选择，处理后本卡片会自动同步。",
		FocusClient:     "codex",
		FocusButtonText: "在 Mac 切到 Codex",
		SessionURL:      "http://127.0.0.1:18660/s/mac/sess-1",
		URLButtonText:   "打开 Persona 会话页",
	})

	hdr := extractHeader(t, card)
	if hdr["template"] != "orange" || hdr["title"].(map[string]any)["content"] != "Codex 桌面端等待确认" {
		t.Fatalf("unexpected handoff header: %#v", hdr)
	}
	s := marshalCardUnescaped(t, card)
	for _, want := range []string{
		"需回 Codex 桌面端",
		`"tag":"collapsible_panel"`,
		"查看详情与只读选项（共 2 项）",
		"在 Mac 切到 Codex",
		`"kind":"focus_client"`,
		`"client":"codex"`,
		"打开 Persona 会话页",
		`"type":"open_url"`,
		"http://127.0.0.1:18660/s/mac/sess-1",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("client handoff card missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "直达路径：`") {
		t.Fatalf("client handoff card must not render unclickable raw code URL text:\n%s", s)
	}
}

func TestHandoffMixedCaseLoopback(t *testing.T) {
	const u = "http://LocalHost:1234/todos/t"
	raw := marshalCardUnescaped(t, ClientHandoffCardWithSpec(ClientHandoffCardSpec{SessionURL: u}))
	for _, want := range []string{"电脑端", "手机端", u} {
		if !strings.Contains(raw, want) {
			t.Errorf("missing %q", want)
		}
	}
}
