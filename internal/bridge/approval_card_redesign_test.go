// Author: xiaolicheng
package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

func marshalBridgeCardUnescaped(t *testing.T, card map[string]any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(card); err != nil {
		t.Fatalf("marshal card failed: %v", err)
	}
	return buf.String()
}

// TestApprovalCardRedesignEndToEndRestartPreservesContextAndOptionDescription verifies:
//  1. Persona question interaction with expires_at, recommend on option B, and 3 rich options
//     renders the new blue Card 2.0 layout with deadline subtitle, uniform A/B/C full-width buttons,
//     option B highlighted as primary_filled, and exact callback payloads.
//  2. After a simulated bridge restart, tapping Option B resolves Persona with the exact option label
//     and patches the card to green while preserving the original question summary, hr divider,
//     Option B's description inside the green decision box, and the Lark recorded timestamp footer.
func TestApprovalCardRedesignEndToEndRestartPreservesContextAndOptionDescription(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 4),
	}
	p := newGlobalApprovalPersona()
	expiresAt := time.Date(2026, 12, 28, 14, 26, 0, 0, time.Local).Format(time.RFC3339)
	optA := "财务看板按推荐改，四张历史旧报表全部下线"
	optB := "全按推荐方案推进，立刻启动财务看板与旧报表改造"
	optC := "单独调整其中几项（回复补充）"
	p.interactions = []persona.Interaction{
		{
			ID:        "ix_report_redesign_1",
			SessionID: "agy-sup-report",
			TaskTitle: "结算报表专项",
			CWD:       "/workspace/analytics",
			Kind:      "question",
			ExpiresAt: expiresAt,
			Questions: []map[string]any{
				{
					"header":    "报表口径确认",
					"question":  "请确认区域与合作方财务看板及四张旧表改造口径",
					"body":      "已立即推进（无需等待）：\n- 后台划款关联明细已排队开工。\n查出三项直接影响财务对账的口径：\n1. 区域汇总看板与门店榜导出：推荐按五列拆开。\n2. 合作方财务看板视角：推荐默认按主体归属汇总。",
					"recommend": optB,
					"options": []any{
						map[string]any{"label": optA, "description": "四张依赖历史旧表的看板与月报全部直接下线。"},
						map[string]any{"label": optB, "description": "区域看板拆五类归属并单列服务费，合作方看板按主体汇总，确认后立即开工。"},
						map[string]any{"label": optC, "description": "请直接回复需要调整的口径。"},
					},
				},
			},
		},
	}

	eng, st, cfg := newMonitorTestEngine(t, bot, p)
	now := time.Date(2026, 12, 27, 14, 26, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return now }

	if sent := eng.RunMonitorTick(t.Context(), now); sent != 1 {
		t.Fatalf("expected 1 redesigned approval card sent, got %d", sent)
	}
	sentEv := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "pending decision card")
	sentStr := marshalBridgeCardUnescaped(t, sentEv.card)

	for _, want := range []string{
		"请你决定 · 报表口径确认",
		"请选择一项 · 12/28 14:26 前有效",
		"任务：结算报表专项 · 目录：analytics",
		"**已立即推进（无需等待）：**",
		"1. **区域汇总看板与门店榜导出**：推荐按五列拆开。",
		"**A · " + optA + "**",
		"**B · " + optB + "** <text_tag color='blue'>推荐</text_tag>",
		"**C · " + optC + "**",
		"选择方案 A",
		"选择方案 B（推荐）",
		"选择方案 C",
	} {
		if !strings.Contains(sentStr, want) {
			t.Fatalf("pending redesigned card missing %q:\n%s", want, sentStr)
		}
	}

	btns := extractCardButtonActions(t, sentEv.card)
	if len(btns) != 3 {
		t.Fatalf("expected 3 interactive buttons, got %d", len(btns))
	}
	if btns[1].label != optB || btns[1].text != "选择方案 B（推荐）" {
		t.Fatalf("option B button mismatch: %+v", btns[1])
	}
	if btns[2].label != optC || btns[2].text != "选择方案 C" {
		t.Fatalf("option C button mismatch (must be uniform with A/B): %+v", btns[2])
	}

	// Simulate bridge restart before the owner taps Option B.
	engAfterRestart := NewEngine(cfg, st, p, bot, bot)
	answerAt := time.Date(2026, 12, 27, 14, 32, 0, 0, time.Local)
	engAfterRestart.nowFn = func() time.Time { return answerAt }

	if err := engAfterRestart.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_click_opt_b", MessageID: sentEv.msgID,
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		Kind:         "answer",
		QuestionID:   "ix_report_redesign_1",
		Label:        optB,
	}); err != nil {
		t.Fatalf("HandleCardAction after restart failed: %v", err)
	}

	// Verify Persona received the exact original option label (not "选择方案 B（推荐）").
	resolved := p.resolvedIx["ix_report_redesign_1"]
	answers, _ := resolved["answers"].(map[string]string)
	if answers["请确认区域与合作方财务看板及四张旧表改造口径"] != optB {
		t.Fatalf("expected exact option B label sent to Persona, got %#v", resolved)
	}

	patchEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "answered green card")
	if patchEv.msgID != sentEv.msgID {
		t.Fatalf("expected patch on %q, got %q", sentEv.msgID, patchEv.msgID)
	}
	patchRaw, _ := json.Marshal(patchEv.card)
	patchStr := string(patchRaw)
	for _, want := range []string{
		`"template":"green"`,
		"已选择 B · " + optB,
		"任务：结算报表专项 · 目录：analytics",
		"1. **区域汇总看板与门店榜导出**：推荐按五列拆开。",
		`"tag":"hr"`,
		"✅ **已选方案**：B · " + optB,
		"区域看板拆五类归属并单列服务费，合作方看板按主体汇总，确认后立即开工。",
		"Lark 卡片 · 12/27 14:32 已记录",
		"已确认",
	} {
		if !strings.Contains(patchStr, want) {
			t.Fatalf("patched answered card missing %q:\n%s", want, patchStr)
		}
	}
}

// TestApprovalCardExternalSyncPreservesOriginalQuestion verifies that when the owner answers
// directly inside Persona Client, the auto-synced Lark card still retains the original question context.
func TestApprovalCardExternalSyncPreservesOriginalQuestion(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 4),
	}
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{
		{
			ID:        "ix_ext_keep_ctx",
			SessionID: "agy-sup-ext",
			TaskTitle: "账务核对",
			CWD:       "/workspace/erp-core",
			Kind:      "question",
			Questions: []map[string]any{
				{
					"header":   "凭证冲销",
					"question": "是否按 12 月新口径补录两张调节凭证？",
					"options": []any{
						map[string]any{"label": "确认补录（推荐）", "description": "生成草稿凭证并等财务复核"},
						map[string]any{"label": "暂不处理", "description": "保留现状"},
					},
				},
			},
		},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	t0 := time.Date(2026, 12, 27, 15, 0, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return t0 }
	if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
		t.Fatalf("expected 1 card sent, got %d", sent)
	}
	_ = waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "initial card")

	// Owner resolves directly in Persona Client -> interaction disappears from ListInteractions.
	p.mu.Lock()
	p.interactions = nil
	p.mu.Unlock()

	t1 := t0.Add(2 * time.Minute)
	eng.nowFn = func() time.Time { return t1 }
	eng.RunMonitorTick(t.Context(), t1)
	patchEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "external sync patch")
	patchRaw, _ := json.Marshal(patchEv.card)
	patchStr := string(patchRaw)
	for _, want := range []string{
		`"template":"green"`,
		"任务：账务核对 · 目录：erp-core",
		"是否按 12 月新口径补录两张调节凭证？",
		"Persona 客户端 · 12/27 15:02 已同步",
		"已处理",
	} {
		if !strings.Contains(patchStr, want) {
			t.Fatalf("external sync patch missing %q:\n%s", want, patchStr)
		}
	}
}

// TestMultiQuestionFormEndToEndRestartAndAdversarialEdgeCases verifies:
//  1. 3-question interaction (single-select + multi-select with commas in option labels + neutral prod question)
//     renders an interactive Card 2.0 form (not degraded read-only alert).
//  2. Adversarial: incomplete submit & "__other__" without custom_note are rejected without calling Persona,
//     retain tracking record, and patch red retry form.
//  3. After simulated bridge restart, valid submit resolves Persona with exact ", "-joined multi-select labels,
//     exact comma-containing option values (no split corruption), custom_note forwarded as message,
//     and patches card green with all 3 choices.
//  4. Duplicate submit with same event_id does not double-resolve Persona.
func TestMultiQuestionFormEndToEndRestartAndAdversarialEdgeCases(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 8),
		patchedCh: make(chan fakeCardEvent, 8),
	}
	p := newGlobalApprovalPersona()
	optCommaA := "方案 A, 含灰度, 先不动旧表"
	optCommaB := "方案 B, 全量直切"
	p.interactions = []persona.Interaction{
		{
			ID:           "ix_form_adv_1",
			MachineID:    "mac_1",
			SessionID:    "agy-gate-demo",
			SessionTitle: "1227 原型闸门决策",
			CWD:          "/workspace/assistant",
			Kind:         "question",
			Questions: []map[string]any{
				{
					"header":    "原型闸门决策",
					"question":  "下一步如何推进？",
					"recommend": "冻结 UI 原型并直接开工（推荐）",
					"options": []any{
						map[string]any{"label": "冻结 UI 原型并直接开工（推荐）", "description": "真实数据库闭环"},
						map[string]any{"label": "继续第 5 轮返修", "description": "再耗 1-2 轮"},
					},
				},
				{
					"question":     "勾选需要同步开启的模块（多选）",
					"multi_select": true,
					"options": []any{
						map[string]any{"label": optCommaA},
						map[string]any{"label": optCommaB},
					},
				},
				{
					"question": "生产旧参数停用节奏（中性）",
					"options": []any{
						map[string]any{"label": "两阶段切换"},
						map[string]any{"label": "同窗口一次停旧"},
					},
				},
			},
		},
	}

	eng, st, cfg := newMonitorTestEngine(t, bot, p)
	t0 := time.Date(2026, 12, 27, 20, 0, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return t0 }

	if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
		t.Fatalf("expected 1 form card sent, got %d", sent)
	}
	sentEv := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "multi-question form card")

	// Adversarial 1: Missing q_2 -> rejected with errFormIncomplete, ZERO Persona writeback, red retry form retains all 3 fields!
	err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_adv_incomplete",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_adv_1",
		FormValues:   map[string]any{"q_0": "0", "q_1": []any{"0"}},
	})
	if err == nil || !strings.Contains(err.Error(), "必选") {
		t.Fatalf("expected errFormIncomplete, got %v", err)
	}
	if len(p.resolvedIx) != 0 {
		t.Fatalf("incomplete submit must NOT call Persona ResolveInteraction, got %#v", p.resolvedIx)
	}
	retryEv1 := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "incomplete red retry form")
	retryRaw1 := marshalBridgeCardUnescaped(t, retryEv1.card)
	if !strings.Contains(retryRaw1, `"template":"red"`) || !strings.Contains(retryRaw1, `"tag":"form"`) || !strings.Contains(retryRaw1, `"name":"q_2"`) {
		t.Fatalf("expected red retry form retaining all 3 inputs, got:\n%s", retryRaw1)
	}

	// Adversarial 2: Selecting "__other__" without filling custom_note -> rejected with errFormOtherMissingNote!
	err = eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_adv_other_empty",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_adv_1",
		FormValues:   map[string]any{"q_0": "__other__", "q_1": []any{"0"}, "q_2": "0", "custom_note": "   "},
	})
	if err == nil || !strings.Contains(err.Error(), "补充说明") {
		t.Fatalf("expected errFormOtherMissingNote, got %v", err)
	}
	if len(p.resolvedIx) != 0 {
		t.Fatalf("empty other note must NOT call Persona ResolveInteraction, got %#v", p.resolvedIx)
	}
	_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "other-missing red retry form")

	// Simulate bridge restart before valid submission (proves persisted Questions survive restart).
	engAfter := NewEngine(cfg, st, p, bot, bot)
	t1 := t0.Add(3 * time.Minute)
	engAfter.nowFn = func() time.Time { return t1 }

	if err := engAfter.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_adv_valid_submit",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "", // Also verify MessageID fallback resolves QuestionID when action_value is omitted!
		FormValues: map[string]any{
			"q_0":         "0",
			"q_1":         []any{"0", "__other__"},
			"q_2":         "1",
			"custom_note": "加一个灰度开关校验",
		},
	}); err != nil {
		t.Fatalf("valid form submit after restart failed: %v", err)
	}

	resolved := p.resolvedIx["ix_form_adv_1"]
	answers, _ := resolved["answers"].(map[string]string)
	if answers["下一步如何推进？"] != "冻结 UI 原型并直接开工（推荐）" {
		t.Fatalf("unexpected q_0 answer: %#v", answers)
	}
	// Multi-select with comma-containing label + "__other__" -> exact ", " separator preserving raw label!
	wantQ1 := optCommaA + ", 加一个灰度开关校验"
	if answers["勾选需要同步开启的模块（多选）"] != wantQ1 {
		t.Fatalf("expected q_1 %q, got %q", wantQ1, answers["勾选需要同步开启的模块（多选）"])
	}
	if answers["生产旧参数停用节奏（中性）"] != "同窗口一次停旧" {
		t.Fatalf("unexpected q_2 answer: %#v", answers)
	}
	if resolved["message"] != "加一个灰度开关校验" {
		t.Fatalf("expected custom_note forwarded in message, got %#v", resolved)
	}

	greenEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "green multi-question answered card")
	greenRaw := marshalBridgeCardUnescaped(t, greenEv.card)
	for _, want := range []string{
		`"template":"green"`,
		"已完成全部 3 题拍板",
		"A · 冻结 UI 原型并直接开工",
		"B · 同窗口一次停旧",
		"💬 **补充说明**：加一个灰度开关校验",
		"Lark 表单 · 12/27 20:03 已记录",
	} {
		if !strings.Contains(greenRaw, want) {
			t.Fatalf("green answered form card missing %q:\n%s", want, greenRaw)
		}
	}

	// Adversarial 3: Duplicate event_id MUST be ignored idempotently.
	if err := engAfter.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_adv_valid_submit",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_adv_1",
		FormValues:   map[string]any{"q_0": "1", "q_1": []any{"1"}, "q_2": "0"},
	}); err != nil {
		t.Fatalf("duplicate event_id should no-op cleanly, got %v", err)
	}
	if answers2, _ := p.resolvedIx["ix_form_adv_1"]["answers"].(map[string]string); answers2["下一步如何推进？"] != "冻结 UI 原型并直接开工（推荐）" {
		t.Fatalf("duplicate event overwrote resolved answer: %#v", answers2)
	}
}

// TestMultiQuestionFormPerQuestionOtherInputsAndIsolation verifies:
//  1. Each choice question has its own q_i_other input; selecting "__other__" on multiple questions
//     delivers independent answers per question without cross-contamination.
//  2. Leaving any "__other__" question's q_i_other empty fails with exact 1-based question numbers
//     and does NOT steal another question's input or a stale custom_note field.
//  3. Selecting a regular option AND filling that question's q_i_other preserves the exact option
//     value in answers and forwards the per-question tweak in message & green card.
func TestMultiQuestionFormPerQuestionOtherInputsAndIsolation(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 8),
		patchedCh: make(chan fakeCardEvent, 8),
	}
	p := newGlobalApprovalPersona()
	optCommaA := "方案 A, 含灰度, 先不动旧表"
	optCommaB := "方案 B, 全量直切"
	p.interactions = []persona.Interaction{
		{
			ID:           "ix_form_perq_1",
			MachineID:    "mac_1",
			SessionID:    "agy-perq-demo",
			SessionTitle: "1230 多题独立其他输入框",
			CWD:          "/workspace/assistant",
			Kind:         "question",
			Questions: []map[string]any{
				{
					"header":   "草稿外发",
					"question": "两条草稿怎么发？",
					"options": []any{
						map[string]any{"label": "两条都发"},
						map[string]any{"label": "暂不代发"},
					},
				},
				{
					"question":     "勾选需要同步开启的模块（多选）",
					"multi_select": true,
					"options": []any{
						map[string]any{"label": optCommaA},
						map[string]any{"label": optCommaB},
					},
				},
				{
					"question": "生产旧参数停用节奏（中性）",
					"options": []any{
						map[string]any{"label": "两阶段切换"},
						map[string]any{"label": "同窗口一次停旧"},
					},
				},
			},
		},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	t0 := time.Date(2026, 12, 30, 10, 10, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return t0 }

	if sent := eng.RunMonitorTick(t.Context(), t0); sent != 1 {
		t.Fatalf("expected 1 form card sent, got %d", sent)
	}
	sentEv := waitCardEvent(t, bot.sentCh, 300*time.Millisecond, "per-question form card")
	sentRaw := marshalBridgeCardUnescaped(t, sentEv.card)
	for _, want := range []string{`"name":"q_0_other"`, `"name":"q_1_other"`, `"name":"q_2_other"`} {
		if !strings.Contains(sentRaw, want) {
			t.Fatalf("sent form card missing %s", want)
		}
	}
	if strings.Contains(sentRaw, `"name":"custom_note"`) {
		t.Fatalf("sent form card must not contain legacy shared custom_note")
	}

	// Adversarial 1: Q0 filled q_0_other, but Q1 and Q2 both picked "__other__" with empty inputs -> reject naming 问题 2、3!
	err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_perq_missing_2_3",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_perq_1",
		FormValues: map[string]any{
			"q_0":       "__other__",
			"q_0_other": "只发给 Alice，Bob 我自己回",
			"q_1":       []any{"0", "__other__"},
			"q_1_other": "   ",
			"q_2":       "__other__",
			"q_2_other": "",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "问题 2、3") || !strings.Contains(err.Error(), "补充说明") {
		t.Fatalf("expected missing-note error naming 问题 2、3, got %v", err)
	}
	if len(p.resolvedIx) != 0 {
		t.Fatalf("missing per-question note must NOT call Persona, got %#v", p.resolvedIx)
	}
	retryEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "per-question missing note retry")
	retryRaw := marshalBridgeCardUnescaped(t, retryEv.card)
	if !strings.Contains(retryRaw, "问题 2、3") || !strings.Contains(retryRaw, `"name":"q_1_other"`) {
		t.Fatalf("retry card must show exact missing questions and keep q_i_other inputs:\n%s", retryRaw)
	}

	// Adversarial 2: When q_0_other is explicitly present and empty, must NOT fall back to a stale custom_note!
	err = eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_perq_no_legacy_leak",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_perq_1",
		FormValues: map[string]any{
			"q_0":         "__other__",
			"q_0_other":   "",
			"q_1":         []any{"0"},
			"q_1_other":   "",
			"q_2":         "0",
			"q_2_other":   "",
			"custom_note": "不该串台的旧备注",
		},
	})
	if err == nil || !strings.Contains(err.Error(), "问题 1") {
		t.Fatalf("explicit empty q_0_other must reject instead of stealing custom_note, got %v", err)
	}
	_ = waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "no-legacy-leak retry")

	// Valid submit: Q0="__other__", Q1=[A, "__other__"] with distinct text, Q2=B with inline tweak.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID:      "ev_perq_valid_submit",
		SenderOpenID: "ou_owner",
		ChatID:       "oc_owner",
		MessageID:    sentEv.msgID,
		Kind:         "answer_form",
		QuestionID:   "ix_form_perq_1",
		FormValues: map[string]any{
			"q_0":       "__other__",
			"q_0_other": "只发给 Alice，Bob 我自己回",
			"q_1":       []any{"0", "__other__"},
			"q_1_other": "追加渠道审计",
			"q_2":       "1",
			"q_2_other": "观察满24小时再停旧",
		},
	}); err != nil {
		t.Fatalf("valid per-question submit failed: %v", err)
	}

	resolved := p.resolvedIx["ix_form_perq_1"]
	answers, _ := resolved["answers"].(map[string]string)
	if answers["两条草稿怎么发？"] != "只发给 Alice，Bob 我自己回" {
		t.Fatalf("unexpected Q0 isolated other answer: %#v", answers)
	}
	wantQ1 := optCommaA + ", 追加渠道审计"
	if answers["勾选需要同步开启的模块（多选）"] != wantQ1 {
		t.Fatalf("expected Q1 %q, got %q", wantQ1, answers["勾选需要同步开启的模块（多选）"])
	}
	if answers["生产旧参数停用节奏（中性）"] != "同窗口一次停旧" {
		t.Fatalf("expected Q2 exact option preserved, got %#v", answers)
	}
	if resolved["message"] != "问题 3：观察满24小时再停旧" {
		t.Fatalf("expected Q2 inline tweak forwarded in message, got %#v", resolved["message"])
	}

	greenEv := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "per-question green answered card")
	greenRaw := marshalBridgeCardUnescaped(t, greenEv.card)
	for _, want := range []string{
		`"template":"green"`,
		"其他 · 只发给 Alice，Bob 我自己回",
		"A · " + optCommaA + "；其他 · 追加渠道审计",
		"B · 同窗口一次停旧",
		"💬 **补充说明**：问题 3：观察满24小时再停旧",
	} {
		if !strings.Contains(greenRaw, want) {
			t.Fatalf("green answered card missing %q:\n%s", want, greenRaw)
		}
	}
}

func TestMultiQuestionFormDualOtherNoRedundantMessage(t *testing.T) {
	questions := []cards.ApprovalQuestion{
		{Key: "Q1", Question: "Q1", Options: []cards.ApprovalOption{{Label: "A1", Value: "A1"}}},
		{Key: "Q2", Question: "Q2", Options: []cards.ApprovalOption{{Label: "A2", Value: "A2"}}},
	}
	answers, customNote, choices, hasFreeText, err := extractFormSubmissionAnswers(questions, map[string]any{
		"q_0":       "__other__",
		"q_0_other": "先做第一步",
		"q_1":       "__other__",
		"q_1_other": "延后到明天",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if answers["Q1"] != "先做第一步" || answers["Q2"] != "延后到明天" {
		t.Fatalf("unexpected answers: %#v", answers)
	}
	if customNote != "" {
		t.Fatalf("expected empty customNote when both inputs were consumed by __other__, got %q", customNote)
	}
	if !hasFreeText {
		t.Fatalf("expected hasFreeText=true whenever q_i_other carries user free text")
	}
	if len(choices) != 2 || choices[0].Choice != "其他 · 先做第一步" || choices[1].Choice != "其他 · 延后到明天" {
		t.Fatalf("unexpected choices: %#v", choices)
	}
}

// TestFocusClientActionSecurityAndURLValidation verifies:
//  1. Whitelisted client ("codex") triggers focusClientFn with server-validated PersonaURL.
//  2. Arbitrary/injected client names ("Terminal", "rm -rf /") and unauthorized actors are rejected.
//  3. ValidatePersonaSessionURL blocks javascript:/file:/foreign-origin URLs.
func TestFocusClientActionSecurityAndURLValidation(t *testing.T) {
	bot := &monitorFakeBot{}
	p := newGlobalApprovalPersona()
	eng, _, _ := newMonitorTestEngine(t, bot, p)

	var gotClient, gotURL string
	focusCalls := 0
	eng.focusClientFn = func(_ context.Context, client, validatedURL string) error {
		focusCalls++
		gotClient = client
		gotURL = validatedURL
		return nil
	}

	eng.commitGlobalApprovalSent("ix:cxq_focus_1", globalApprovalRecord{
		Key:                 "ix:cxq_focus_1",
		Kind:                "interaction",
		QuestionID:          "cxq_focus_1",
		Title:               "Codex 桌面端等待确认",
		ChatID:              "oc_owner",
		RequiresClientClick: true,
		ClientTarget:        "codex",
		SessionURL:          "http://127.0.0.1:18660/s/mac_1/01990000-0000-7000-8000-000000000001",
		SentAt:              time.Now(),
	})

	// Unauthorized actor rejected.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_focus_unauth", SenderOpenID: "ou_stranger", ChatID: "oc_owner",
		Kind: "focus_client", Client: "codex", QuestionID: "cxq_focus_1",
	}); err == nil {
		t.Fatalf("expected unauthorized focus_client rejected")
	}

	// Arbitrary/non-whitelisted client rejected.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_focus_bad_client", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "focus_client", Client: "Terminal; rm -rf /", QuestionID: "cxq_focus_1",
	}); err == nil {
		t.Fatalf("expected injected client rejected")
	}
	if focusCalls != 0 {
		t.Fatalf("rejected calls must never invoke focusClientFn, got %d", focusCalls)
	}

	// Valid owner + whitelisted client succeeds with validated URL.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_focus_ok", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		Kind: "focus_client", Client: "codex", QuestionID: "cxq_focus_1",
	}); err != nil {
		t.Fatalf("valid focus_client failed: %v", err)
	}
	if focusCalls != 1 || gotClient != "codex" || gotURL != "http://127.0.0.1:18660/s/mac_1/01990000-0000-7000-8000-000000000001" {
		t.Fatalf("unexpected focusClientFn args: calls=%d client=%q url=%q", focusCalls, gotClient, gotURL)
	}

	// URL validation boundary checks.
	if u := ValidatePersonaSessionURL("http://127.0.0.1:18660", "javascript:alert(1)"); u != "" {
		t.Fatalf("javascript URL must be rejected, got %q", u)
	}
	if u := ValidatePersonaSessionURL("http://127.0.0.1:18660", "file:///etc/passwd"); u != "" {
		t.Fatalf("file URL must be rejected, got %q", u)
	}
	if u := ValidatePersonaSessionURL("http://127.0.0.1:18660", "https://evil.example/s/mac/1"); u != "" {
		t.Fatalf("cross-origin URL must be rejected, got %q", u)
	}
	if u := ValidatePersonaSessionURL("http://127.0.0.1:18660", "http://127.0.0.1:18660/s/mac/1"); u == "" {
		t.Fatalf("same-origin Persona URL must be accepted")
	}
}

// TestActiveFormQuestionNotKilledByThreadTextReply verifies that a free-text thread message
// never silently deletes/deadlocks an active in-memory pending form question, and an incomplete
// form submit keeps pendingQ alive for immediate resubmission.
func TestActiveFormQuestionNotKilledByThreadTextReply(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 4),
	}
	p := newGlobalApprovalPersona()
	eng, _, _ := newMonitorTestEngine(t, bot, p)

	rec := store.TaskRecord{
		TaskID: "tsk_form_1",
		Title:  "多题原型闸门",
		ChatID: "oc_owner",
		Status: "running",
	}
	fa := formattedApproval{
		title:       "请你决定 · 原型闸门",
		template:    "blue",
		contextMeta: "会话：探索 · 目录：assistant",
		isForm:      true,
		questions: []cards.ApprovalQuestion{
			{
				Key:      "Q1",
				Question: "Q1",
				Options:  []cards.ApprovalOption{{Label: "选项一", Value: "选项一"}, {Label: "选项二", Value: "选项二"}},
			},
			{
				Key:      "Q2",
				Question: "Q2",
				Options:  []cards.ApprovalOption{{Label: "方案A", Value: "方案A"}, {Label: "方案B", Value: "方案B"}},
			},
		},
	}

	doneCh := make(chan formAnswerSubmission, 1)
	go func() {
		sub, ok, ext, wbCh := eng.askOwnerFormWithSpec(t.Context(), &rec, fa, "ix_active_form_1", "", "", true)
		if !ok || ext {
			return
		}
		if wbCh != nil {
			wbCh <- nil
		}
		doneCh <- sub
	}()

	sentEv := waitCardEvent(t, bot.sentCh, 500*time.Millisecond, "active form card sent")

	// Adversarial 1: Plain text reply in thread must NOT claim/delete the active form waiter.
	if eng.tryAnswerPendingByTask("tsk_form_1", "先等等") {
		t.Fatalf("thread text reply must NOT consume a multi-question form pendingQuestion")
	}
	if !eng.hasPendingQuestionForTask("tsk_form_1") {
		t.Fatalf("active form pendingQuestion must remain alive after thread text reply")
	}

	// Adversarial 2: Incomplete form submit must patch red retry form AND keep pendingQuestion alive.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_act_form_inc", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		MessageID: sentEv.msgID, Kind: "answer_form", QuestionID: "ix_active_form_1",
		FormValues: map[string]any{"q_0": "0"},
	}); err == nil {
		t.Fatalf("expected incomplete error")
	}
	_ = waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "active form red retry")
	if !eng.hasPendingQuestionForTask("tsk_form_1") {
		t.Fatalf("incomplete submit must keep active form pendingQuestion alive")
	}

	// Valid resubmit immediately resolves the waiter and patches green.
	if err := eng.HandleCardAction(t.Context(), CardAction{
		EventID: "ev_act_form_ok", SenderOpenID: "ou_owner", ChatID: "oc_owner",
		MessageID: sentEv.msgID, Kind: "answer_form", QuestionID: "ix_active_form_1",
		FormValues: map[string]any{"q_0": "1", "q_1": "0"},
	}); err != nil {
		t.Fatalf("valid active form resubmit failed: %v", err)
	}
	select {
	case got := <-doneCh:
		if got.answers["Q1"] != "选项二" || got.answers["Q2"] != "方案A" {
			t.Fatalf("unexpected active form answers: %#v", got.answers)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("active form waiter did not receive valid submission")
	}
	greenEv := waitCardEvent(t, bot.patchedCh, 500*time.Millisecond, "active form green patch")
	if !strings.Contains(marshalBridgeCardUnescaped(t, greenEv.card), `"template":"green"`) {
		t.Fatalf("expected green patch after active form submit")
	}
}

// TestLegacyTrackedCardsUpgradeInPlaceOnce verifies:
//  1. A legacy multi-question card persisted as RequiresClientClick=true is upgraded in-place to a Card 2.0 form once.
//  2. A legacy Codex Desktop card without ClientTarget is upgraded in-place to ClientHandoffCard once.
//  3. A loop-broken / queued card is NEVER re-upgraded back to clickable buttons (counter-example).
func TestLegacyTrackedCardsUpgradeInPlaceOnce(t *testing.T) {
	bot := &monitorFakeBot{
		sentCh:    make(chan fakeCardEvent, 4),
		patchedCh: make(chan fakeCardEvent, 8),
	}
	p := newGlobalApprovalPersona()
	p.interactions = []persona.Interaction{
		{
			ID:           "ix_legacy_multi",
			MachineID:    "mac_1",
			SessionID:    "agy-legacy-1",
			SessionTitle: "原型闸门决策",
			Kind:         "question",
			Questions: []map[string]any{
				{"question": "问题一", "options": []any{map[string]any{"label": "选A"}, map[string]any{"label": "选B"}}},
				{"question": "问题二", "options": []any{map[string]any{"label": "选C"}, map[string]any{"label": "选D"}}},
			},
		},
		{
			ID:           "cxq_legacy_desk",
			MachineID:    "mac_1",
			SessionID:    "01990000-0000-7000-8000-000000000001",
			SessionTitle: "示例核对任务",
			Kind:         "question",
			Agent:        "codex",
			Questions: []map[string]any{
				{"question": "放行到哪一步？", "options": []any{map[string]any{"label": "先补证"}}},
			},
		},
		{
			ID:        "ix_loop_stay_blocked",
			MachineID: "mac_1",
			SessionID: "agy-loop-1",
			Kind:      "question",
			Questions: []map[string]any{
				{"question": "已熔断问题", "options": []any{map[string]any{"label": "确认"}, map[string]any{"label": "取消"}}},
			},
		},
	}

	eng, _, _ := newMonitorTestEngine(t, bot, p)
	now := time.Date(2026, 12, 27, 20, 10, 0, 0, time.Local)
	eng.nowFn = func() time.Time { return now }

	eng.commitGlobalApprovalSent("ix:ix_legacy_multi", globalApprovalRecord{
		Key:                 "ix:ix_legacy_multi",
		Kind:                "interaction",
		QuestionID:          "ix_legacy_multi",
		Title:               "Persona 需要你拍板 · 原型闸门决策",
		ChatID:              "oc_owner",
		CardMsgID:           "om_legacy_multi",
		RequiresClientClick: true,
		ClientHint:          "⚠️ **多题 / 多选拍板**：旧提示",
		SentAt:              now,
	})
	eng.commitGlobalApprovalSent("ix:cxq_legacy_desk", globalApprovalRecord{
		Key:                 "ix:cxq_legacy_desk",
		Kind:                "interaction",
		QuestionID:          "cxq_legacy_desk",
		Title:               "Persona 需要你拍板",
		ChatID:              "oc_owner",
		CardMsgID:           "om_legacy_desk",
		RequiresClientClick: true,
		ClientHint:          "⚠️ **Codex 桌面端会话限制**：Codex 客户端原生拍板弹窗当前无法通过飞书直接回写（会卡在排队态）。",
		SentAt:              now,
	})
	eng.commitGlobalApprovalSent("ix:ix_loop_stay_blocked", globalApprovalRecord{
		Key:                 "ix:ix_loop_stay_blocked",
		Kind:                "interaction",
		QuestionID:          "ix_loop_stay_blocked",
		Title:               "已熔断卡片",
		ChatID:              "oc_owner",
		CardMsgID:           "om_loop_stay",
		RequiresClientClick: true,
		ClientHint:          "⚠️ **检测到重复弹出（已熔断）**：请回原客户端",
		SentAt:              now,
	})

	eng.RunMonitorTick(t.Context(), now)

	patch1 := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "legacy multi upgrade patch")
	patch2 := waitCardEvent(t, bot.patchedCh, 300*time.Millisecond, "legacy codex upgrade patch")
	byMsg := map[string]fakeCardEvent{patch1.msgID: patch1, patch2.msgID: patch2}

	multiPatch, ok := byMsg["om_legacy_multi"]
	if !ok {
		t.Fatalf("expected om_legacy_multi upgraded in-place, got msgs=%+v", byMsg)
	}
	if !strings.Contains(marshalBridgeCardUnescaped(t, multiPatch.card), `"tag":"form"`) {
		t.Fatalf("expected om_legacy_multi upgraded to interactive form")
	}
	deskPatch, ok := byMsg["om_legacy_desk"]
	if !ok {
		t.Fatalf("expected om_legacy_desk upgraded in-place, got msgs=%+v", byMsg)
	}
	if !strings.Contains(marshalBridgeCardUnescaped(t, deskPatch.card), "在 Mac 切到 Codex") {
		t.Fatalf("expected om_legacy_desk upgraded to ClientHandoffCard with Mac focus button")
	}

	// Counter-example: loop-broken card MUST NOT be upgraded; second tick MUST NOT re-patch anything!
	eng.RunMonitorTick(t.Context(), now.Add(30*time.Second))
	select {
	case extra := <-bot.patchedCh:
		t.Fatalf("unexpected extra patch (loop-broken or repeated upgrade): msg=%q", extra.msgID)
	case <-time.After(80 * time.Millisecond):
	}
}
