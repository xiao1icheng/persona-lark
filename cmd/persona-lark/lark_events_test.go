// Author: xiaolicheng
package main

import (
	"testing"
)

func TestParseCardActionFormValuesAndFocusClient(t *testing.T) {
	// 1. lark-cli flat JSON with stringified form_value (single-select + multi-select + custom note)
	evFlat := map[string]any{
		"type":              "card.action.trigger",
		"event_id":          "ev_form_flat_1",
		"operator_id":       "ou_owner",
		"operator_union_id": "on_owner",
		"message_id":        "om_form_1",
		"chat_id":           "oc_owner",
		"action_tag":        "button",
		"action_value":      `{"kind":"answer_form","id":"ix_multi_3"}`,
		"form_value":        `{"q_0":"0","q_1":["0","2"],"q_2":"1","custom_note":"发布前知会一声"}`,
	}
	act, ok := parseCardAction(evFlat)
	if !ok {
		t.Fatalf("expected parseCardAction ok for flat form submit")
	}
	if act.Kind != "answer_form" || act.QuestionID != "ix_multi_3" || act.MessageID != "om_form_1" {
		t.Fatalf("unexpected parsed action: %+v", act)
	}
	if act.FormValues["q_0"] != "0" || act.FormValues["custom_note"] != "发布前知会一声" {
		t.Fatalf("unexpected form_value map: %#v", act.FormValues)
	}
	arr, ok := act.FormValues["q_1"].([]any)
	if !ok || len(arr) != 2 || arr[0] != "0" || arr[1] != "2" {
		t.Fatalf("expected q_1 slice ['0','2'], got %#v", act.FormValues["q_1"])
	}

	// 2. focus_client callback in lark-cli flat JSON
	evFocus := map[string]any{
		"type":         "card.action.trigger",
		"event_id":     "ev_focus_1",
		"operator_id":  "ou_owner",
		"message_id":   "om_handoff_1",
		"chat_id":      "oc_owner",
		"action_tag":   "button",
		"action_value": `{"kind":"focus_client","client":"codex","id":"cxq_1"}`,
	}
	focusAct, ok := parseCardAction(evFocus)
	if !ok || focusAct.Kind != "focus_client" || focusAct.Client != "codex" || focusAct.QuestionID != "cxq_1" {
		t.Fatalf("unexpected focus_client action: ok=%v act=%+v", ok, focusAct)
	}

	// 3. Raw nested Lark webhook envelope with map form_value
	evNested := map[string]any{
		"header": map[string]any{"event_id": "ev_nested_form"},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_owner"},
			"context":  map[string]any{"open_message_id": "om_nested_1", "open_chat_id": "oc_owner"},
			"action": map[string]any{
				"value":      map[string]any{"kind": "answer_form", "id": "ix_nested_2"},
				"form_value": map[string]any{"q_0": "1", "q_1": "0"},
			},
		},
	}
	nestedAct, ok := parseCardAction(evNested)
	if !ok || nestedAct.Kind != "answer_form" || nestedAct.QuestionID != "ix_nested_2" || nestedAct.FormValues["q_0"] != "1" {
		t.Fatalf("unexpected nested form action: ok=%v act=%+v", ok, nestedAct)
	}

	// 4. Card 2.0 form submit where Lark omits action_value and nests form_value under form container name ("decision_form")
	evOmittedVal := map[string]any{
		"type":         "card.action.trigger",
		"event_id":     "ev_form_omitted_val",
		"operator_id":  "ou_owner",
		"message_id":   "om_form_fallback",
		"chat_id":      "oc_owner",
		"action_tag":   "button",
		"action_name":  "btn_submit_decision",
		"action_value": "",
		"form_value":   `{"decision_form":{"q_0":"0","q_1":"0","q_2":["0","1","2"],"custom_note":""}}`,
	}
	fbAct, ok := parseCardAction(evOmittedVal)
	if !ok || fbAct.Kind != "answer_form" || fbAct.MessageID != "om_form_fallback" || fbAct.FormValues["q_0"] != "0" {
		t.Fatalf("expected fallback answer_form parsed with unwrapped decision_form values, got ok=%v act=%+v", ok, fbAct)
	}
	q2Arr, ok := fbAct.FormValues["q_2"].([]any)
	if !ok || len(q2Arr) != 3 {
		t.Fatalf("expected unwrapped q_2 array of len 3, got %#v", fbAct.FormValues["q_2"])
	}

	// 5. Card 2.0 form submit with per-question q_<i>_other fields nested under decision_form
	evPerQOther := map[string]any{
		"type":         "card.action.trigger",
		"event_id":     "ev_form_per_q_other",
		"operator_id":  "ou_owner",
		"message_id":   "om_form_per_q",
		"chat_id":      "oc_owner",
		"action_tag":   "button",
		"action_name":  "btn_submit_decision",
		"action_value": "",
		"form_value":   `{"decision_form":{"q_0":"__other__","q_0_other":"先发给 Alice","q_1":"__other__","q_1_other":"延后到周五"}}`,
	}
	pqAct, ok := parseCardAction(evPerQOther)
	if !ok || pqAct.Kind != "answer_form" || pqAct.FormValues["q_0_other"] != "先发给 Alice" || pqAct.FormValues["q_1_other"] != "延后到周五" {
		t.Fatalf("expected per-question other fields unwrapped cleanly, got ok=%v act=%+v", ok, pqAct)
	}
}

func TestTaskAskVersionSurvivesBothEnvelopes(t *testing.T) {
	for _, ev := range []map[string]any{
		{"type": "card.action.trigger", "operator_id": "ou_owner", "message_id": "om_task", "chat_id": "oc_dm", "action_value": `{"kind":"taskask_reassign","id":"taskask:t@a#1","ver":"v"}`},
		{"event": map[string]any{"operator": map[string]any{"open_id": "ou_owner"}, "context": map[string]any{"open_message_id": "om_task", "open_chat_id": "oc_dm"}, "action": map[string]any{"value": map[string]any{"kind": "answer", "id": "taskask:t@a#1", "ver": "v", "label": "opt:a"}}}},
	} {
		a, ok := parseCardAction(ev)
		if !ok || a.Version != "v" || a.ChatID != "oc_dm" || a.MessageID != "om_task" || a.QuestionID != "taskask:t@a#1" {
			t.Fatal(a, ok)
		}
	}
}

func TestParseCardActionSwitchLaneBothEnvelopes(t *testing.T) {
	for _, ev := range []map[string]any{
		{
			"type":         "card.action.trigger",
			"event_id":     "ev_sw_flat",
			"operator_id":  "ou_owner",
			"message_id":   "om_sw",
			"chat_id":      "oc_dm",
			"action_value": `{"kind":"switch_lane","task_id":"tsk_abc123","target_lane":"ops"}`,
		},
		{
			"header": map[string]any{"event_id": "ev_sw_nested"},
			"event": map[string]any{
				"operator": map[string]any{"open_id": "ou_owner"},
				"context":  map[string]any{"open_message_id": "om_sw", "open_chat_id": "oc_dm"},
				"action": map[string]any{
					"value": map[string]any{"kind": "switch_lane", "task_id": "tsk_abc123", "target_lane": "ops"},
				},
			},
		},
	} {
		a, ok := parseCardAction(ev)
		if !ok || a.Kind != "switch_lane" || a.TaskID != "tsk_abc123" || a.TargetLane != "ops" {
			t.Fatalf("unexpected parsed switch_lane action: ok=%v act=%+v", ok, a)
		}
	}
}
