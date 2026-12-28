package triage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/bridge"
	"github.com/xiao1icheng/persona-lark/internal/cards"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/kb"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// RawInboxItem represents an unread message, doc comment, or alert gathered before verification.
type RawInboxItem struct {
	Source       string `json:"source"` // group | dm | docx | tracker | alert
	ChatID       string `json:"chat_id,omitempty"`
	MessageID    string `json:"message_id,omitempty"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	AlreadyDone  bool   `json:"already_done,omitempty"`
	EvidenceHint string `json:"evidence_hint,omitempty"`
}

// Report summarizes an executed triage run ("37 -> 2").
type Report struct {
	RunAt         time.Time          `json:"run_at"`
	VerifierMode  string             `json:"verifier_mode"` // persona_verified | heuristic_fallback | custom
	TotalScanned  int                `json:"total_scanned"`
	ResolvedCount int                `json:"resolved_count"`
	ActiveCount   int                `json:"active_count"`
	Decisions     []store.TriageItem `json:"decisions"`
	CardMessageID string             `json:"card_message_id,omitempty"`
}

// Verdict is the per-item decision produced by either Persona Hub or the local fallback classifier.
type Verdict struct {
	Category      string `json:"category"` // resolved | active | decision
	Evidence      string `json:"evidence"`
	ProposedReply string `json:"proposed_reply"`
}

// BatchVerifier classifies a batch of raw inbox items and reports which verifier mode was used.
type BatchVerifier func(ctx context.Context, items []RawInboxItem) (verdicts []Verdict, mode string)

// Runner executes morning/scheduled unread triage and pushes the interactive decision Card 2.0
// through CommandBot so card.action.trigger callbacks are handled by the active bridge stream.
type Runner struct {
	cfg        *config.Config
	store      *store.Store
	commandBot bridge.Messenger
	verifier   BatchVerifier
}

// NewRunner creates a triage runner. When verifier is nil, it uses HeuristicBatchVerifier.
func NewRunner(cfg *config.Config, st *store.Store, commandBot bridge.Messenger, verifier BatchVerifier) *Runner {
	if verifier == nil {
		verifier = HeuristicBatchVerifier
	}
	return &Runner{
		cfg:        cfg,
		store:      st,
		commandBot: commandBot,
		verifier:   verifier,
	}
}

// NewPersonaBatchVerifier sends unread items plus observer-authorized Lark knowledge references to
// Persona Hub for real evidence-based verification. If Persona is unreachable or returns malformed output,
// it transparently falls back to HeuristicBatchVerifier and marks verifier_mode="heuristic_fallback".
func NewPersonaBatchVerifier(pc bridge.PersonaAPI, cfg *config.Config, pollInterval time.Duration) BatchVerifier {
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	return func(ctx context.Context, items []RawInboxItem) ([]Verdict, string) {
		if pc == nil || len(items) == 0 {
			return HeuristicBatchVerifier(ctx, items)
		}
		var sb strings.Builder
		sb.WriteString(prompts.TriageSecurityPrefix)
		if authKB := kb.FilterForRole(cfg.Knowledge, "observer"); len(authKB) > 0 {
			sb.WriteString("可参考的已授权知识源：\n")
			for _, k := range authKB {
				sb.WriteString(fmt.Sprintf("- [%s] %s (%s)\n", k.Type, k.Title, k.Token))
			}
		}
		rawJSON, _ := json.Marshal(items)
		sb.WriteString("\n待核验条目 JSON：\n")
		sb.Write(rawJSON)
		sb.WriteString("\n\n请仅输出严格 JSON 数组（长度与输入一致，按原顺序），每项格式：{\"category\":\"resolved|active|decision\",\"evidence\":\"简短核验依据\",\"proposed_reply\":\"若需拍板则给出一句待确认代发草稿，否则为空\"}。")

		msgID := "triage-" + randHex(5)
		mid, sid, err := pc.StartConversation(ctx, sb.String(), msgID)
		if err != nil {
			return HeuristicBatchVerifier(ctx, items)
		}

		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			if ctx.Err() != nil {
				break
			}
			sessions, sErr := pc.ListSessions(ctx, 50)
			status := ""
			if sErr == nil {
				for _, s := range sessions {
					if s.ResolvedID() == sid {
						status = strings.ToLower(s.Status)
						break
					}
				}
			}
			if status == "idle" || status == "done" {
				snap, iErr := pc.GetLatestTurnItems(ctx, mid, sid)
				if iErr == nil {
					txt := persona.ExtractLatestTurnText(snap, msgID, "")
					if parsed, ok := parseVerdictArray(txt, len(items)); ok {
						return parsed, "persona_verified"
					}
				}
				break
			}
			if status == "error" {
				break
			}
			select {
			case <-ctx.Done():
				return HeuristicBatchVerifier(ctx, items)
			case <-time.After(pollInterval):
			}
		}
		return HeuristicBatchVerifier(ctx, items)
	}
}

func parseVerdictArray(text string, wantLen int) ([]Verdict, bool) {
	start := strings.Index(text, "[")
	end := strings.LastIndex(text, "]")
	if start < 0 || end <= start {
		return nil, false
	}
	var out []Verdict
	if err := json.Unmarshal([]byte(text[start:end+1]), &out); err != nil || len(out) != wantLen {
		return nil, false
	}
	return out, true
}

// HeuristicBatchVerifier classifies obvious resolved vs active vs decision items locally.
func HeuristicBatchVerifier(_ context.Context, items []RawInboxItem) ([]Verdict, string) {
	out := make([]Verdict, 0, len(items))
	for _, item := range items {
		low := strings.ToLower(item.Body + " " + item.Title)
		switch {
		case item.AlreadyDone || strings.Contains(low, "已解决") || strings.Contains(low, "已合入") || strings.Contains(low, "resolved") || strings.Contains(low, "closed"):
			ev := item.EvidenceHint
			if ev == "" {
				ev = "内容已标记解决/关闭"
			}
			out = append(out, Verdict{Category: "resolved", Evidence: ev})
		case strings.Contains(low, "确认") || strings.Contains(low, "拍板") || strings.Contains(low, "审批") ||
			strings.Contains(low, "批准") || strings.Contains(low, "是否") || strings.Contains(low, "approve") ||
			item.Source == "alert":
			// Local heuristic fallback never fabricates a blind-send reply draft.
			out = append(out, Verdict{
				Category:      "decision",
				Evidence:      item.EvidenceHint,
				ProposedReply: "",
			})
		default:
			out = append(out, Verdict{Category: "active", Evidence: item.EvidenceHint})
		}
	}
	return out, "heuristic_fallback"
}

// Run filters raw inbox items into resolved/active/decision buckets, stores pending decisions,
// and optionally pushes the interactive Card 2.0 via CommandBot.
func (r *Runner) Run(ctx context.Context, items []RawInboxItem, pushToChat bool) (*Report, error) {
	verdicts, mode := r.verifier(ctx, items)
	rep := &Report{
		RunAt:        time.Now(),
		VerifierMode: mode,
		TotalScanned: len(items),
	}

	for i, raw := range items {
		var v Verdict
		if i < len(verdicts) {
			v = verdicts[i]
		} else {
			v.Category = "active"
		}
		switch v.Category {
		case "resolved":
			rep.ResolvedCount++
		case "decision":
			tid := "trg_" + randHex(5)
			proposed := redact.Text(strings.TrimSpace(v.ProposedReply))
			if strings.EqualFold(strings.TrimSpace(mode), "heuristic_fallback") {
				proposed = ""
			}
			ti := store.TriageItem{
				ID:              tid,
				Category:        "decision",
				Source:          raw.Source,
				Title:           redact.Text(raw.Title),
				Summary:         redact.Text(raw.Body),
				Evidence:        redact.Text(v.Evidence),
				ProposedReply:   proposed,
				TargetChatID:    strings.TrimSpace(raw.ChatID),
				TargetMessageID: strings.TrimSpace(raw.MessageID),
				VerifierMode:    mode,
				CreatedAt:       time.Now(),
			}
			_ = r.store.UpsertTriageItem(ti)
			rep.Decisions = append(rep.Decisions, ti)
		default:
			rep.ActiveCount++
		}
	}

	if pushToChat && r.commandBot != nil && strings.TrimSpace(r.cfg.OwnerChatID) != "" {
		card := cards.TriageCard(rep.TotalScanned, rep.ResolvedCount, rep.ActiveCount, rep.Decisions)
		mid, err := r.commandBot.SendCard(ctx, r.cfg.OwnerChatID, card)
		if err != nil {
			return rep, err
		}
		rep.CardMessageID = mid
		if strings.TrimSpace(mid) != "" {
			itemIDs := make([]string, 0, len(rep.Decisions))
			for _, d := range rep.Decisions {
				itemIDs = append(itemIDs, d.ID)
			}
			if metaRaw, mErr := json.Marshal(store.TriageCardMeta{
				TotalScanned:  rep.TotalScanned,
				ResolvedCount: rep.ResolvedCount,
				ActiveCount:   rep.ActiveCount,
				ItemIDs:       itemIDs,
			}); mErr == nil {
				_ = r.store.SetKV(store.TriageCardMetaKey(mid), string(metaRaw))
			}
		}
	}
	_ = r.store.AddAudit("triage", fmt.Sprintf("实证分拣完成（%s）：扫描 %d 条 → 剔除已结案 %d，推进中 %d，待拍板 %d",
		mode, rep.TotalScanned, rep.ResolvedCount, rep.ActiveCount, len(rep.Decisions)))
	return rep, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
