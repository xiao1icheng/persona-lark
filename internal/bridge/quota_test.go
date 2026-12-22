// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/models"
	"github.com/xiao1icheng/persona-lark-studio/internal/persona"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

const quotaMessage = "API Error: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 115h32m5s."

const quotaWarning = "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 115h14m17s."

// Persona can report idle even when the last assistant item is an API failure.
type quotaPersona struct {
	handoffMockPersona
	status, first, backup string
	launchers             []string
	rejectBackup          bool
}

func (p *quotaPersona) ResolveRoleExecution(_ context.Context, role string) (string, string, string, bool) {
	if role == "dev3" {
		return "codex", "backup-model", "high", true
	}
	return "agy", "primary-model", "", true
}

func (p *quotaPersona) StartConversationWithOptions(ctx context.Context, prompt, cid string, opts persona.ConversationOptions) (string, string, error) {
	p.launchers = append(p.launchers, opts.Launcher)
	if p.rejectBackup {
		return "", "", errors.New("backup unavailable")
	}
	return p.StartConversation(ctx, prompt, cid)
}

func (p *quotaPersona) ListSessions(context.Context, int) ([]persona.SessionSummary, error) {
	sessions, _ := p.handoffMockPersona.ListSessions(context.Background(), 10)
	for i := range sessions {
		sessions[i].MachineID = "m1"
		sessions[i].Status = p.status
		sessions[i].Launcher = "agy"
		if sessions[i].SessionID == "sess-2" {
			sessions[i].Launcher = "codex"
		}
	}
	return sessions, nil
}

func (p *quotaPersona) GetItems(_ context.Context, _, sid string, _ int) (*persona.ItemsResponse, error) {
	text := p.first
	if sid != "sess-1" {
		text = p.backup
	}
	return &persona.ItemsResponse{ToSeq: 1, Items: []persona.Item{{Seq: 1, Role: "assistant", Kind: "text", Text: text}}}, nil
}

func (p *quotaPersona) GetLatestTurnItems(ctx context.Context, mid, sid string) (*persona.ItemsResponse, error) {
	return p.GetItems(ctx, mid, sid, 0)
}

func TestQuotaTerminalCardAndHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, status, text, backup string
		disable, reject            bool
		wantStatus, wantText       string
		attempts                   int
	}{
		{"idle quota", "idle", quotaMessage, "resolved", false, false, "done", "resolved", 1},
		{"live warning", "idle", quotaWarning, "resolved", false, false, "done", "resolved", 1},
		{"warning emoji", "done", "⚠️  Individual quota reached.", "resolved", false, false, "done", "resolved", 1},
		{"warning disabled", "idle", quotaWarning, "", true, false, "error", quotaWarning, 0},
		{"warning quoted", "idle", "⚠ Previous failure: " + quotaWarning, "", false, false, "done", "Previous failure", 0},
		{"disabled", "idle", quotaMessage, "", true, false, "error", quotaMessage, 0},
		{"exhausted", "done", quotaMessage, quotaMessage, false, false, "error", quotaMessage, 1},
		{"rejected", "idle", quotaMessage, "", false, true, "error", quotaMessage, 1},
		{"explicit error", "error", "aborted", "", false, false, "error", "aborted", 0},
		{"unknown API error", "idle", "API Error: invalid input", "", false, false, "error", "invalid input", 0},
		{"quoted diagnostic", "idle", "Previous error: " + quotaMessage, "", false, false, "done", "Previous error:", 0},
		{"normal answer", "done", "Ticket 1504 discusses HTTP 429", "", false, false, "done", "Ticket 1504", 0},
		{"larger number", "idle", "5048 rows", "unexpected", false, false, "done", "5048 rows", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bot := &monitorFakeBot{}
			p := &quotaPersona{status: tc.status, first: tc.text, backup: tc.backup, rejectBackup: tc.reject}
			eng, st, cfg := newMonitorTestEngine(t, bot, p)
			cfg.Execution.AutoHandoff = !tc.disable
			cfg.Execution.MaxHandoffs = 1
			id, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "m1", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "Did they reply?"})
			if err != nil {
				t.Fatal(err)
			}
			if err := eng.Drain(3 * time.Second); err != nil {
				t.Fatal(err)
			}
			rec, _ := st.GetTask(id)
			if rec.Status != tc.wantStatus || !strings.Contains(rec.LastSummary, tc.wantText) || rec.HandoffCount != tc.attempts || len(p.launchers) != tc.attempts {
				t.Fatalf("status=%s text=%q attempts=%d launchers=%v", rec.Status, rec.LastSummary, rec.HandoffCount, p.launchers)
			}
			if tc.attempts > 0 && p.launchers[0] != "codex" {
				t.Fatal(p.launchers)
			}
			card, _ := json.Marshal(bot.patchedCards[len(bot.patchedCards)-1])
			color, audit := "green", "task_done"
			if rec.Status == "error" {
				color, audit = "red", "task_error"
			}
			if !strings.Contains(string(card), color) || !strings.Contains(string(card), tc.wantText) {
				t.Fatal(string(card))
			}
			var terminal []string
			for _, a := range st.ListAudit(0) {
				if a.Kind == "task_error" || a.Kind == "task_done" {
					terminal = append(terminal, a.Kind)
				}
			}
			if len(terminal) != 1 || terminal[0] != audit {
				t.Fatal(terminal)
			}
		})
	}
}

func TestQuotaGuardRoutesNewTasksDuringUnsyncedFailover(t *testing.T) {
	for _, text := range []string{"Did they reply?", "Check reply"} {
		t.Run(text, func(t *testing.T) {
			p := &quotaPersona{status: "idle", first: "resolved"}
			eng, st, _ := newMonitorTestEngine(t, &monitorFakeBot{}, p)
			if err := models.SaveFailoverState(st, models.FailoverState{Active: true, CurrentMode: "codex", LastProvider: "agy"}); err != nil {
				t.Fatal(err)
			}
			id, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "m1", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: text})
			if err != nil {
				t.Fatal(err)
			}
			if err := eng.Drain(3 * time.Second); err != nil {
				t.Fatal(err)
			}
			rec, _ := st.GetTask(id)
			if len(p.launchers) != 1 || p.launchers[0] != "codex" || p.startCount != 1 || rec.ReadOnly != ShouldAutoRouteFast(text) {
				t.Fatalf("launchers=%v starts=%d readOnly=%v", p.launchers, p.startCount, rec.ReadOnly)
			}
		})
	}
}

func TestQuotaLookupFallsBackWithoutRequestingWriteAccess(t *testing.T) {
	p := &quotaPersona{status: "idle", first: quotaMessage, rejectBackup: true}
	eng, st, _ := newMonitorTestEngine(t, &monitorFakeBot{}, p)
	sa := &stubStandalone{}
	eng.SetStandaloneRunner(sa)
	id, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "m1", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "Did they reply?"})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.GetTask(id)
	if rec.Status != "done" || sa.calls != 1 || !sa.last.ReadOnly || !strings.Contains(sa.last.Prompt, "Did they reply?") {
		t.Fatalf("status=%s calls=%d readOnly=%v", rec.Status, sa.calls, sa.last.ReadOnly)
	}
}

type followupPersona struct {
	quotaPersona
	sent []string
}

func (p *followupPersona) SendMessage(_ context.Context, _, sid, _, _ string) error {
	p.sent = append(p.sent, sid)
	return nil
}

func TestQuotaGuardFollowup(t *testing.T) {
	for _, tc := range []struct {
		name, origin    string
		active, reroute bool
	}{
		{"blocked Gemini", "agy", true, true},
		{"already on backup", "codex", true, false},
		{"guard inactive", "agy", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &followupPersona{quotaPersona: quotaPersona{status: "idle", first: "old engine", backup: "resolved"}}
			p.startCount = 1
			sid := "sess-1"
			if tc.origin == "codex" {
				p.startCount, sid = 2, "sess-2"
			}
			eng, st, _ := newMonitorTestEngine(t, &monitorFakeBot{}, p)
			if err := models.SaveFailoverState(st, models.FailoverState{Active: tc.active, CurrentMode: "codex", LastProvider: "agy"}); err != nil {
				t.Fatal(err)
			}
			for i, summary := range []string{"useful context", quotaMessage, quotaWarning} {
				r := store.TaskRecord{RootMessageID: "root", ChatID: "c1", PersonaMachineID: "m1", PersonaSessionID: sid, TaskID: string(rune('a' + i)), CreatedAt: time.Now().Add(time.Duration(i-4) * time.Minute), Status: "done", LastSummary: summary}
				if err := st.UpsertTask(r); err != nil {
					t.Fatal(err)
				}
			}
			id, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "follow", RootMessageID: "root", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "follow-up token"})
			if err != nil {
				t.Fatal(err)
			}
			if err = eng.Drain(3 * time.Second); err != nil {
				t.Fatal(err)
			}
			r, _ := st.GetTask(id)
			if r.Status != "done" {
				t.Fatal(r)
			}
			if tc.reroute {
				if len(p.sent) != 0 || len(p.launchers) != 1 || p.launchers[0] != "codex" || r.PersonaSessionID != "sess-2" || r.LastSummary != "resolved" || !strings.Contains(p.prompts[0], "useful context") || strings.Contains(p.prompts[0], "Individual quota") || !strings.Contains(p.prompts[0], "follow-up token") {
					t.Fatalf("launchers=%v sent=%v result=%+v", p.launchers, p.sent, r)
				}
			} else if len(p.sent) != 1 || p.sent[0] != sid || len(p.launchers) != 0 {
				t.Fatalf("sent=%v started=%v", p.sent, p.launchers)
			}
		})
	}
}
