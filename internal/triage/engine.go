package triage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/bridge"
	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

// RawInboxItem represents an unread message, doc comment, or alert gathered before verification.
type RawInboxItem struct {
	Source       string `json:"source"` // group | dm | docx | tracker | alert
	ChatID       string `json:"chat_id,omitempty"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	AlreadyDone  bool   `json:"already_done,omitempty"`
	EvidenceHint string `json:"evidence_hint,omitempty"`
}

// Report summarizes an executed triage run ("37 -> 2").
type Report struct {
	RunAt         time.Time          `json:"run_at"`
	TotalScanned  int                `json:"total_scanned"`
	ResolvedCount int                `json:"resolved_count"`
	ActiveCount   int                `json:"active_count"`
	Decisions     []store.TriageItem `json:"decisions"`
	CardMessageID string             `json:"card_message_id,omitempty"`
}

// EvidenceVerifier checks real landed state for each unread item so stale/resolved messages are filtered out.
type EvidenceVerifier func(ctx context.Context, item RawInboxItem) (category string, evidence string, proposedReply string)

// Runner executes morning/scheduled unread triage and pushes the decision Card 2.0 strictly through DigestBot.
type Runner struct {
	cfg       *config.Config
	store     *store.Store
	digestBot bridge.Messenger
	verifier  EvidenceVerifier
}

// NewRunner creates a triage runner.
func NewRunner(cfg *config.Config, st *store.Store, digestBot bridge.Messenger, verifier EvidenceVerifier) *Runner {
	if verifier == nil {
		verifier = DefaultHeuristicVerifier
	}
	return &Runner{
		cfg:       cfg,
		store:     st,
		digestBot: digestBot,
		verifier:  verifier,
	}
}

// DefaultHeuristicVerifier classifies obvious resolved vs active vs decision items locally when no LLM verifier is attached.
func DefaultHeuristicVerifier(_ context.Context, item RawInboxItem) (category, evidence, proposedReply string) {
	low := strings.ToLower(item.Body + " " + item.Title)
	if item.AlreadyDone || strings.Contains(low, "已解决") || strings.Contains(low, "已合入") || strings.Contains(low, "resolved") || strings.Contains(low, "closed") {
		ev := item.EvidenceHint
		if ev == "" {
			ev = "内容已标记解决/关闭"
		}
		return "resolved", ev, ""
	}
	if strings.Contains(low, "确认") || strings.Contains(low, "拍板") || strings.Contains(low, "审批") ||
		strings.Contains(low, "批准") || strings.Contains(low, "是否") || strings.Contains(low, "approve") ||
		item.Source == "alert" {
		reply := fmt.Sprintf("已确认【%s】，请按约定方案继续推进。", item.Title)
		return "decision", item.EvidenceHint, reply
	}
	return "active", item.EvidenceHint, ""
}

// Run filters raw inbox items into resolved/active/decision buckets, stores pending decisions,
// and optionally pushes the Card 2.0 digest via the read-only DigestBot.
func (r *Runner) Run(ctx context.Context, items []RawInboxItem, pushToChat bool) (*Report, error) {
	rep := &Report{
		RunAt:        time.Now(),
		TotalScanned: len(items),
	}

	for _, raw := range items {
		cat, ev, proposed := r.verifier(ctx, raw)
		switch cat {
		case "resolved":
			rep.ResolvedCount++
		case "decision":
			tid := "trg_" + randHex(5)
			ti := store.TriageItem{
				ID:            tid,
				Category:      "decision",
				Source:        raw.Source,
				Title:         redact.Text(raw.Title),
				Summary:       redact.Text(raw.Body),
				Evidence:      redact.Text(ev),
				ProposedReply: redact.Text(proposed),
				TargetChatID:  raw.ChatID,
				CreatedAt:     time.Now(),
			}
			_ = r.store.UpsertTriageItem(ti)
			rep.Decisions = append(rep.Decisions, ti)
		default:
			rep.ActiveCount++
		}
	}

	if pushToChat && r.digestBot != nil && strings.TrimSpace(r.cfg.OwnerChatID) != "" {
		card := cards.TriageCard(rep.TotalScanned, rep.ResolvedCount, rep.ActiveCount, rep.Decisions)
		mid, err := r.digestBot.SendCard(ctx, r.cfg.OwnerChatID, card)
		if err != nil {
			return rep, err
		}
		rep.CardMessageID = mid
	}
	_ = r.store.AddAudit("triage", fmt.Sprintf("实证分拣完成：扫描 %d 条 → 剔除已结案 %d，推进中 %d，待拍板 %d",
		rep.TotalScanned, rep.ResolvedCount, rep.ActiveCount, len(rep.Decisions)))
	return rep, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
