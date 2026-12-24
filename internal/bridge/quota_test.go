// Author: xiaolicheng
package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/store"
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

type sameFamilyMockPersona struct {
	quotaPersona
	registered    []persona.LauncherInfo
	usageAccounts []persona.UsageAccount
	failLaunchers map[string]bool
	sessLaunchers map[string]string
}

func (p *sameFamilyMockPersona) ListLaunchers(context.Context) ([]persona.LauncherInfo, error) {
	return p.registered, nil
}

func (p *sameFamilyMockPersona) GetUsageAccounts(context.Context) ([]persona.UsageAccount, error) {
	return p.usageAccounts, nil
}

func (p *sameFamilyMockPersona) StartConversationWithOptions(ctx context.Context, prompt, cid string, opts persona.ConversationOptions) (string, string, error) {
	p.mu.Lock()
	p.launchers = append(p.launchers, opts.Launcher)
	p.mu.Unlock()
	mid, sid, err := p.StartConversation(ctx, prompt, cid)
	if err == nil {
		p.mu.Lock()
		if p.sessLaunchers == nil {
			p.sessLaunchers = map[string]string{}
		}
		l := opts.Launcher
		if l == "" {
			l = "agy"
		}
		p.sessLaunchers[sid] = l
		p.mu.Unlock()
	}
	return mid, sid, err
}

func (p *sameFamilyMockPersona) ListSessions(context.Context, int) ([]persona.SessionSummary, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]persona.SessionSummary, 0, p.startCount)
	for i := 1; i <= p.startCount; i++ {
		sid := "sess-" + string(rune('0'+i))
		l := p.sessLaunchers[sid]
		if l == "" {
			l = "agy"
		}
		out = append(out, persona.SessionSummary{
			MachineID: "m1",
			SessionID: sid,
			Status:    "idle",
			Launcher:  l,
		})
	}
	return out, nil
}

func (p *sameFamilyMockPersona) GetItems(_ context.Context, _, sid string, _ int) (*persona.ItemsResponse, error) {
	p.mu.Lock()
	l := p.sessLaunchers[sid]
	p.mu.Unlock()
	if l == "" {
		l = "agy"
	}
	text := "resolved by " + l
	if p.failLaunchers[l] {
		text = quotaMessage
	}
	return &persona.ItemsResponse{ToSeq: 1, Items: []persona.Item{{Seq: 1, Role: "assistant", Kind: "text", Text: text}}}, nil
}

func (p *sameFamilyMockPersona) GetLatestTurnItems(ctx context.Context, mid, sid string) (*persona.ItemsResponse, error) {
	return p.GetItems(ctx, mid, sid, 0)
}

func TestLauncherFamilyMapping(t *testing.T) {
	cases := map[string]string{
		"agy":         "gemini",
		"agy@backup1": "gemini",
		"agy-2":       "gemini",
		"agy_work":    "gemini",
		"agybackup":   "",
		"gemini2":     "gemini",
		"codex":       "codex",
		"codex@2":     "codex",
		"codex-2":     "codex",
		"claude":      "claude",
		"claude_2":    "claude",
		"glm":         "glm",
		"glm-pro2":    "glm",
		"zhipu_alt":   "glm",
		"other":       "",
	}
	for in, want := range cases {
		if got := LauncherFamily(in, ""); got != want {
			t.Fatalf("LauncherFamily(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSameFamilyBackupLauncherBeforeCrossModelFailover(t *testing.T) {
	future := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)

	// 1. agy hits quota -> agy-2 is 100% exhausted in usage -> MUST pick healthy same-family agy-3 BEFORE touching codex!
	t.Run("prefers healthy same-family backup launcher", func(t *testing.T) {
		p := &sameFamilyMockPersona{
			registered: []persona.LauncherInfo{
				{Name: "agy", Agent: "agy"},
				{Name: "agy-2", Agent: "agy"},
				{Name: "agy-3", Agent: "agy"},
				{Name: "codex", Agent: "codex"},
			},
			usageAccounts: []persona.UsageAccount{
				{
					ID: "a2", Provider: "antigravity",
					MachineLaunchers: map[string][]string{"m1": {"agy-2"}},
					Windows:          []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 100, ResetsAt: future, Model: "Gemini Models"}},
				},
			},
			failLaunchers: map[string]bool{"agy": true},
		}
		eng, st, cfg := newMonitorTestEngine(t, &monitorFakeBot{}, p)
		cfg.Execution.AutoHandoff = true
		cfg.Execution.MaxHandoffs = 2
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "m1", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "check"})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Drain(3 * time.Second); err != nil {
			t.Fatal(err)
		}
		rec, _ := st.GetTask(tid)
		if rec.Status != "done" || rec.EngineUsed != "persona/agy-3" || !strings.Contains(rec.LastSummary, "resolved by agy-3") {
			t.Fatalf("expected same-family handoff to agy-3, got rec=%+v launchers=%v", rec, p.launchers)
		}
	})

	// 2. Both agy and agy-3 fail with quota -> cleanly falls back cross-model to codex!
	t.Run("falls back cross-model when all same-family launchers exhausted", func(t *testing.T) {
		p := &sameFamilyMockPersona{
			registered: []persona.LauncherInfo{
				{Name: "agy", Agent: "agy"},
				{Name: "agy-3", Agent: "agy"},
				{Name: "codex", Agent: "codex"},
			},
			failLaunchers: map[string]bool{"agy": true, "agy-3": true},
		}
		eng, st, cfg := newMonitorTestEngine(t, &monitorFakeBot{}, p)
		cfg.Execution.AutoHandoff = true
		cfg.Execution.MaxHandoffs = 2
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "m2", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "check"})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Drain(3 * time.Second); err != nil {
			t.Fatal(err)
		}
		rec, _ := st.GetTask(tid)
		if rec.Status != "done" || rec.HandoffCount != 2 || !strings.Contains(rec.LastSummary, "resolved by codex") {
			t.Fatalf("expected agy -> agy-3 -> codex failover, got rec=%+v launchers=%v", rec, p.launchers)
		}
	})
}

type agyProfileMockPersona struct {
	sameFamilyMockPersona
	machineID   string
	agyProfiles []persona.AgyProfileInfo
}

func (p *agyProfileMockPersona) Assistant(context.Context) (*persona.AssistantInfo, error) {
	mid := p.machineID
	if mid == "" {
		mid = "m1"
	}
	return &persona.AssistantInfo{MachineID: mid, Launcher: "agy"}, nil
}

func (p *agyProfileMockPersona) ListAgyProfiles(context.Context, string) ([]persona.AgyProfileInfo, error) {
	return p.agyProfiles, nil
}

func TestPersonaAgyProfileAtSyntaxAndUnsignedSkip(t *testing.T) {
	t.Run("skips unsigned-in and disabled agy@ profiles and picks signed-in agy@backup2", func(t *testing.T) {
		p := &agyProfileMockPersona{
			sameFamilyMockPersona: sameFamilyMockPersona{
				registered: []persona.LauncherInfo{
					{Name: "agy", Agent: "agy", Source: "agy"},
					{Name: "agy@backup1", Agent: "agy", Source: "agy-profile"},
					{Name: "agy@disabled", Agent: "agy", Source: "agy-profile"},
					{Name: "agy@backup2", Agent: "agy", Source: "agy-profile"},
					{Name: "codex", Agent: "codex"},
				},
				failLaunchers: map[string]bool{"agy": true},
			},
			agyProfiles: []persona.AgyProfileInfo{
				{Launcher: "agy", Enabled: true, SignedIn: true},
				{Launcher: "agy@backup1", Enabled: true, SignedIn: false},
				{Launcher: "agy@disabled", Enabled: false, SignedIn: true},
				{Launcher: "agy@backup2", Enabled: true, SignedIn: true},
			},
		}
		eng, st, cfg := newMonitorTestEngine(t, &monitorFakeBot{}, p)
		cfg.Execution.AutoHandoff = true
		cfg.Execution.MaxHandoffs = 2
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "p1", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "check"})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Drain(3 * time.Second); err != nil {
			t.Fatal(err)
		}
		rec, _ := st.GetTask(tid)
		if rec.Status != "done" || rec.EngineUsed != "persona/agy@backup2" || !strings.Contains(rec.LastSummary, "resolved by agy@backup2") {
			t.Fatalf("expected handoff to agy@backup2 skipping unsigned/disabled profiles, got rec=%+v launchers=%v", rec, p.launchers)
		}
	})

	t.Run("agy -> agy@backup2 -> codex cross-model failover never routes to unsigned agy@backup1", func(t *testing.T) {
		p := &agyProfileMockPersona{
			sameFamilyMockPersona: sameFamilyMockPersona{
				registered: []persona.LauncherInfo{
					{Name: "agy", Agent: "agy", Source: "agy"},
					{Name: "agy@backup1", Agent: "agy", Source: "agy-profile"},
					{Name: "agy@backup2", Agent: "agy", Source: "agy-profile"},
					{Name: "codex", Agent: "codex"},
				},
				failLaunchers: map[string]bool{"agy": true, "agy@backup2": true},
			},
			agyProfiles: []persona.AgyProfileInfo{
				{Launcher: "agy", Enabled: true, SignedIn: true},
				{Launcher: "agy@backup1", Enabled: true, SignedIn: false},
				{Launcher: "agy@backup2", Enabled: true, SignedIn: true},
			},
		}
		eng, st, cfg := newMonitorTestEngine(t, &monitorFakeBot{}, p)
		cfg.Execution.AutoHandoff = true
		cfg.Execution.MaxHandoffs = 2
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "p2", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "check"})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Drain(3 * time.Second); err != nil {
			t.Fatal(err)
		}
		rec, _ := st.GetTask(tid)
		if rec.Status != "done" || rec.HandoffCount != 2 || !strings.Contains(rec.LastSummary, "resolved by codex") {
			t.Fatalf("expected agy -> agy@backup2 -> codex, got rec=%+v launchers=%v", rec, p.launchers)
		}
		for _, l := range p.launchers {
			if l == "agy@backup1" {
				t.Fatalf("must never route to unsigned-in agy@backup1, launchers=%v", p.launchers)
			}
		}
	})

	t.Run("failover guard on new chat skips unsigned agy@backup1 and falls back to codex", func(t *testing.T) {
		p := &agyProfileMockPersona{
			sameFamilyMockPersona: sameFamilyMockPersona{
				registered: []persona.LauncherInfo{
					{Name: "agy", Agent: "agy", Source: "agy"},
					{Name: "agy@backup1", Agent: "agy", Source: "agy-profile"},
					{Name: "codex", Agent: "codex"},
				},
			},
			agyProfiles: []persona.AgyProfileInfo{
				{Launcher: "agy", Enabled: true, SignedIn: true},
				{Launcher: "agy@backup1", Enabled: true, SignedIn: false},
			},
		}
		eng, st, cfg := newMonitorTestEngine(t, &monitorFakeBot{}, p)
		cfg.Models.AutoFailoverEnabled = true
		if err := models.SaveFailoverState(st, models.FailoverState{Active: true, LastProvider: "agy", CurrentMode: "codex"}); err != nil {
			t.Fatal(err)
		}
		tid, err := eng.HandleMessage(t.Context(), InboundMessage{MessageID: "p3", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "check"})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Drain(3 * time.Second); err != nil {
			t.Fatal(err)
		}
		rec, _ := st.GetTask(tid)
		if rec.Status != "done" || rec.EngineUsed != "persona/codex" || !strings.Contains(rec.LastSummary, "resolved by codex") {
			t.Fatalf("expected guarded new chat to skip unsigned agy@backup1 and use codex, got rec=%+v launchers=%v", rec, p.launchers)
		}
	})
}

func TestAutoHandoffThreadAutoRecoversToDefaultRoleAfterQuotaReset(t *testing.T) {
	p := &sameFamilyMockPersona{
		registered: []persona.LauncherInfo{
			{Name: "agy", Agent: "agy"},
			{Name: "codex", Agent: "codex"},
		},
		failLaunchers: map[string]bool{"agy": true},
		usageAccounts: []persona.UsageAccount{
			{
				ID:               "agy-1",
				Provider:         "antigravity",
				MachineLaunchers: map[string][]string{"m1": {"agy"}},
				Windows:          []persona.UsageAccountWindow{{Label: "7d", UsedPercent: 100, Model: "Gemini Models"}},
			},
		},
	}
	eng, st, cfg := newMonitorTestEngine(t, &monitorFakeBot{}, p)
	cfg.Execution.AutoHandoff = true
	cfg.Execution.MaxHandoffs = 1

	// Turn 1: agy hits quota -> AutoHandoff moves thread to codex and records DegradedFromLauncher="agy".
	id1, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "m_rec_1", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "analyze module",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	eng.draining.Store(false)
	t1, _ := st.GetTask(id1)
	if t1.Status != "done" || t1.DegradedFromLauncher != "agy" || t1.PersonaSessionID == "" {
		t.Fatalf("expected degraded marker recorded after handoff, got %+v", t1)
	}

	// Turn 2 (while agy is STILL exhausted): follow-up stays on backup session AND propagates DegradedFromLauncher="agy".
	startsBefore := p.startCount
	id2, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "m_rec_2", RootMessageID: "m_rec_1", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "follow up while exhausted",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	eng.draining.Store(false)
	t2, _ := st.GetTask(id2)
	if t2.Status != "done" || p.startCount != startsBefore || t2.PersonaSessionID != t1.PersonaSessionID || t2.DegradedFromLauncher != "agy" {
		t.Fatalf("expected turn 2 to stay on backup while agy still exhausted and keep degraded marker, starts %d->%d t2=%+v", startsBefore, p.startCount, t2)
	}

	// Turn 3 (agy quota resets to 0% used!): follow-up MUST auto-recover back to default role on a fresh session and clear degraded marker.
	p.failLaunchers["agy"] = false
	p.usageAccounts[0].Windows[0].UsedPercent = 0
	id3, err := eng.HandleMessage(t.Context(), InboundMessage{
		MessageID: "m_rec_3", RootMessageID: "m_rec_1", ChatID: "c1", ChatType: "p2p", SenderOpenID: "ou_owner", Text: "follow up after reset",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Drain(3 * time.Second); err != nil {
		t.Fatal(err)
	}
	t3, _ := st.GetTask(id3)
	if t3.Status != "done" || t3.PersonaSessionID == t2.PersonaSessionID || t3.DegradedFromLauncher != "" || t3.Role != "main" {
		t.Fatalf("expected turn 3 to auto-recover back to default role on new session, got t3=%+v t2_sid=%s", t3, t2.PersonaSessionID)
	}
	foundAudit := false
	for _, a := range st.ListAudit(0) {
		if a.Kind == "handoff_auto_recover" {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected handoff_auto_recover audit recorded after automatic recovery")
	}
}
