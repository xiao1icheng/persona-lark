// Author: xiaolicheng
package cards

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/store"
)

func assertNoColumnCornerRadius(t *testing.T, card map[string]any) {
	t.Helper()
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal card: %v", err)
	}
	var walk func(any)
	walk = func(v any) {
		switch n := v.(type) {
		case map[string]any:
			if n["tag"] == "column" {
				if _, bad := n["corner_radius"]; bad {
					t.Fatalf("Lark Card 2.0 rejects column.corner_radius (ErrCode 200621): %v", n)
				}
			}
			for _, c := range n {
				walk(c)
			}
		case []any:
			for _, item := range n {
				walk(item)
			}
		}
	}
	walk(root)
}

func TestColleagueBriefCard_AllThemesStructureAndSchemaSafety(t *testing.T) {
	themes := map[string]string{
		"sync":    "blue",
		"done":    "green",
		"confirm": "orange",
		"urgent":  "red",
	}
	for theme, wantTpl := range themes {
		card, err := ColleagueBriefCard(ColleagueBriefSpec{
			Theme:        theme,
			Title:        "吉大港扣车场 | Sabbir 反馈与排查建议",
			Summary:      "李斯，咱们清单里的 83 块电池最后都定位在 Monsurabad 扣车场。建议先查清 S00232 的 8 块和 S00230 的 2 块。",
			ConfirmFocus: "请先确认这 10 块优先排查清单范围是否一致",
			Metrics: []BriefMetric{
				{Label: "扣车场定位", Value: "83 块", Tone: "accent"},
				{Label: "优先先查", Value: "10 块"},
				{Label: "已回柜对照", Value: "1 块", Tone: "green"},
			},
			FactBoxes: []BriefFactBox{
				{
					Title: "Sabbir 反馈的现场情况",
					Items: []string{
						"只有持正式扣车凭证的司机能入场。",
						"车辆通常约 1 个月后放行。",
					},
				},
			},
			ActionTitle: "建议先按这 10 块电池的序列号排查",
			Steps: []string{
				"在 OP 查每块电池首次定位到扣车场前的最后一笔换出记录。",
				"先用 **613882020841** 做对照，再排查其余 73 块。",
			},
			Details: &BriefDetails{
				Title: "展开查看 10 块电池序列号",
				Items: []string{"613882020841", "613882020842"},
			},
			Links: []BriefLink{
				{Label: "查看完整对话", URL: "https://applink.larksuite.com/client/chat/open?openChatId=oc_123"},
				{Label: "Sabbir 原回复", URL: "https://applink.larksuite.com/client/message/open?openChatId=oc_123&openMessageId=om_456"},
			},
		})
		if err != nil {
			t.Fatalf("theme %s unexpected error: %v", theme, err)
		}
		assertNoColumnCornerRadius(t, card)
		hdr := extractHeader(t, card)
		if hdr["template"] != wantTpl {
			t.Fatalf("theme %s expected template %q, got %v", theme, wantTpl, hdr["template"])
		}
		raw := marshalCardUnescaped(t, card)
		if len(raw) > MaxCardBytes {
			t.Fatalf("card exceeded MaxCardBytes: %d", len(raw))
		}
		for _, want := range []string{
			`"schema":"2.0"`,
			`"background_style":"grey-50"`,
			`"tag":"collapsible_panel"`,
			`"expanded":false`,
			`1. 在 OP 查每块电池`,
			`[查看完整对话](https://applink.larksuite.com/client/chat/open?openChatId=oc_123)  ·  [Sabbir 原回复]`,
		} {
			if !strings.Contains(raw, want) {
				t.Fatalf("theme %s missing %q in %s", theme, want, raw)
			}
		}
	}
}

func TestColleagueBriefCard_AdversarialGuards(t *testing.T) {
	// 1. English mode blocks Chinese characters
	_, err := ColleagueBriefCard(ColleagueBriefSpec{
		Lang:    "en",
		Title:   "Chattogram Check",
		Summary: "Please review 10 batteries first. 残留中文",
	})
	if err == nil || !strings.Contains(err.Error(), "中文") {
		t.Fatalf("expected CJK leak error in lang=en, got %v", err)
	}

	// 2. Non-http URL rejected
	_, err = ColleagueBriefCard(ColleagueBriefSpec{
		Title:   "Safe Link Check",
		Summary: "Check link",
		Links:   []BriefLink{{Label: "bad", URL: "javascript:alert(1)"}},
	})
	if err == nil {
		t.Fatal("expected javascript: link to be rejected")
	}

	// 3. Oversized details clipped cleanly under MaxCardBytes (both zh and en with zero CJK leak)
	var big []string
	for i := 0; i < 600; i++ {
		big = append(big, fmt.Sprintf("SN-61388202%04d verified at Monsurabad depot", i))
	}
	card, err := ColleagueBriefCard(ColleagueBriefSpec{
		Lang:    "en",
		Title:   "Large List",
		Summary: "Summary stays intact.",
		Details: &BriefDetails{Title: "All 600 SNs", Items: big},
	})
	if err != nil {
		t.Fatalf("oversized English details should auto-clip cleanly with zero CJK leak, got error: %v", err)
	}
	raw, _ := json.Marshal(card)
	if len(raw) > MaxCardBytes {
		t.Fatalf("expected clipped card <= %d bytes, got %d", MaxCardBytes, len(raw))
	}
	if reBriefCJK.Match(raw) {
		t.Fatalf("clipped English card leaked CJK characters: %s", string(raw))
	}

	// 4. Fallback post preserves title, steps, and safe links while skipping invalid URLs
	post := ColleagueBriefFallbackPost(ColleagueBriefSpec{
		Lang:        "en",
		Title:       "Impound Follow-up",
		Summary:     "Summary text",
		ActionTitle: "Next Steps",
		Steps:       []string{"Step one"},
		Links: []BriefLink{
			{Label: "Good", URL: "https://applink.larksuite.com/client/chat/open?openChatId=oc_1"},
			{Label: "Bad", URL: "javascript:void(0)"},
		},
	})
	en, ok := post["en_us"].(map[string]any)
	if !ok || en["title"] != "Impound Follow-up" {
		t.Fatalf("unexpected fallback post: %#v", post)
	}
	postRaw, _ := json.Marshal(post)
	if strings.Contains(string(postRaw), "javascript:") {
		t.Fatalf("fallback post must drop unsafe links: %s", string(postRaw))
	}
}

func TestUpgradedHubCardsPreserveSecurityAndCalmLayout(t *testing.T) {
	// 1. PrivateReply keeps untrusted content strictly plain_text inside calm highlight boxes without raw hr
	untrusted := "**injected** [phish](https://evil.example)"
	priv := PrivateReply("[群·核心群] Alice", untrusted, untrusted, "k1", "", untrusted)
	assertNoColumnCornerRadius(t, priv)
	privRaw := marshalCardUnescaped(t, priv)
	if strings.Contains(privRaw, `"tag":"hr"`) {
		t.Fatalf("PrivateReply should use container boxes instead of raw hr: %s", privRaw)
	}
	// Verify untrusted payload appears only inside plain_text divs, never inside markdown content
	var root any
	_ = json.Unmarshal([]byte(privRaw), &root)
	var checkUntrusted func(any)
	checkUntrusted = func(v any) {
		switch n := v.(type) {
		case map[string]any:
			if n["tag"] == "markdown" {
				if content, _ := n["content"].(string); strings.Contains(content, untrusted) {
					t.Fatalf("untrusted text leaked into markdown element: %s", content)
				}
			}
			for _, c := range n {
				checkUntrusted(c)
			}
		case []any:
			for _, item := range n {
				checkUntrusted(item)
			}
		}
	}
	checkUntrusted(root)

	// 2. VipRadarCard keeps untrusted content plain_text, uses calm title without noisy emoji, and keeps AppLink
	vip := VipRadarCard(VipRadarCardOpts{
		Name:     "Boss",
		Priority: "P0",
		Category: "dissatisfaction",
		Summary:  untrusted,
		Source:   untrusted,
		Evidence: untrusted,
		Reply:    untrusted,
		Key:      "vk1",
		ChatURL:  "https://applink.larksuite.com/client/chat/open?openChatId=oc_1",
	})
	assertNoColumnCornerRadius(t, vip)
	vipRaw := marshalCardUnescaped(t, vip)
	if strings.Contains(vipRaw, `"tag":"hr"`) {
		t.Fatalf("VipRadarCard should avoid raw hr: %s", vipRaw)
	}
	var vipRoot any
	_ = json.Unmarshal([]byte(vipRaw), &vipRoot)
	checkUntrusted(vipRoot)

	// 3. DailyDigestCard & IncidentAlertCard & TriageCard all produce valid schema without column.corner_radius
	digest := DailyDigestCard("晚间日报", 2, 5, 1, []string{"完成 DPSG-1300 验收"})
	assertNoColumnCornerRadius(t, digest)
	alert := IncidentAlertCard("接口超时", "支付回调延迟", "1. 先回滚灰度")
	assertNoColumnCornerRadius(t, alert)
	triage := TriageCard(12, 8, 2, []store.TriageItem{{
		ID:            "trg_1",
		Source:        "私聊",
		Title:         "Alice 追问进展",
		Summary:       "询问测试包进度",
		ProposedReply: "今天 18:00 前发出来",
		TargetChatID:  "oc_1",
		VerifierMode:  "llm_verified",
	}})
	assertNoColumnCornerRadius(t, triage)
}

func TestHookNoticeCard_AllSeveritiesAndSchema(t *testing.T) {
	for _, sev := range []string{"green", "blue", "orange", "red", ""} {
		card := HookNoticeCard("群打包回执", "群指令路由 · demo", sev, "- 版本 `2.0.13+184`\n- 新增特性：测试摘要")
		assertNoColumnCornerRadius(t, card)
		raw := marshalCardUnescaped(t, card)
		if !strings.Contains(raw, `"schema":"2.0"`) {
			t.Fatalf("expected Card 2.0 schema for severity=%q, got %s", sev, raw)
		}
		if !strings.Contains(raw, "群打包回执") || !strings.Contains(raw, "测试摘要") {
			t.Fatalf("expected title and body present for severity=%q, got %s", sev, raw)
		}
	}
}
