// Author: xiaolicheng
package persona

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestAskInvalidAndConflictingEvidence(t *testing.T) {
	const opts = `"options":[{"value":"v","label":"A","leads_to":"wait"}]`
	for _, extra := range []string{`"grants_execute":null`, `"question":"other"`, `"options":[{"value":"v","label":"A","leads_to":"run"}]`, `"options":[{"value":"v","label":"A","leads_to":"wait","grants_execute":null}]`, `"grants_execute":"false"`, `"grants_execute":1`, `"options":[{"value":"v","label":"A","leads_to":"wait","grants_execute":false}]`} {
		var s TaskSummary
		var d TaskDetail
		for raw, dst := range map[string]any{
			fmt.Sprintf(`{"id":"t","phase":"needs_you","ask":{"id":"a","round":1,"question":"Q",%s},"asks":[{"id":"a","round":1,"options":[{"value":"v","label":"A","leads_to":"wait","grants_execute":true}]}]}`, opts): &s,
			fmt.Sprintf(`{"task":{"id":"t","phase":"needs_you","ask":{"id":"a","round":1,%s}}}`, extra):                                                                                                                  &d,
		} {
			if err := json.Unmarshal([]byte(raw), dst); err != nil {
				t.Error(err)
				continue
			}
		}
		x := ResolveLiveTaskAsk(s, &d, time.Now())
		if x.Reason != "unconfirmed_round" || x.Block != "conflict" || x.Closed {
			t.Errorf("%s → %q, closed=%t", extra, x.Reason, x.Closed)
		}
	}
}

func TestGrantWireAndInheritance(t *testing.T) {
	for _, tc := range []struct {
		wire string
		want GrantFlag
	}{
		{"", GrantAbsent}, {"false", GrantNo}, {"true", GrantYes},
		{"null", GrantInvalid}, {"[]", GrantInvalid}, {"{}", GrantInvalid}, {"0", GrantInvalid},
	} {
		t.Run("grant-"+tc.wire, func(t *testing.T) {
			field := ""
			if tc.wire != "" {
				field = `,"grants_execute":` + tc.wire
			}
			var item TaskAsk
			if err := json.Unmarshal([]byte(`{"id":"a","round":1,"options":[{"value":"x"`+field+`}]`+field+`}`), &item); err != nil {
				t.Fatal(err)
			}
			if item.GrantsExecute != tc.want || item.Options[0].GrantsExecute != tc.want {
				t.Fatal(item)
			}
			item.GrantsExecute = GrantAbsent
			var s TaskSummary
			var d TaskDetail
			s.ID, d.Task.ID, s.Phase, d.Task.Phase = "t", "t", "needs_you", "needs_you"
			s.Ask = &TaskAsk{ID: "a", Round: 1, Options: []TaskReviewOption{{Value: "x", GrantsExecute: GrantYes}}}
			d.Task.Ask = &item
			for range 2 {
				x := ResolveLiveTaskAsk(s, &d, time.Now())
				if tc.want == GrantNo || tc.want == GrantInvalid {
					if x.Block != "conflict" {
						t.Fatal(x)
					}
				} else if x.Reason != "grants_execute" || x.Review.Options[0].GrantsExecute != GrantYes {
					t.Fatal(x)
				}
				s.Ask, d.Task.Ask = d.Task.Ask, s.Ask
			}
		})
	}
}
