package alerts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark-studio/internal/bridge"
	"github.com/xiao1icheng/persona-lark-studio/internal/cards"
	"github.com/xiao1icheng/persona-lark-studio/internal/config"
	"github.com/xiao1icheng/persona-lark-studio/internal/redact"
	"github.com/xiao1icheng/persona-lark-studio/internal/store"
)

// IncidentPayload is the JSON schema accepted by POST /api/alerts/incident from external monitors/scripts.
type IncidentPayload struct {
	Severity     string `json:"severity"` // P0 | P1 | warn
	Title        string `json:"title"`
	Scope        string `json:"scope"`
	RollbackPlan string `json:"rollback_plan,omitempty"`
	PushToLark   bool   `json:"push_to_lark"`
}

// DispatchResult records the audited outcome of handling an incoming incident alert.
type DispatchResult struct {
	OK            bool      `json:"ok"`
	Severity      string    `json:"severity"`
	Title         string    `json:"title"`
	Pushed        bool      `json:"pushed"`
	CardMessageID string    `json:"card_message_id,omitempty"`
	ReceivedAt    time.Time `json:"received_at"`
	Message       string    `json:"message"`
}

// HandleIncident records an incoming P0/P1 alert in audit logs (read-only triage only)
// and pushes an IncidentAlertCard strictly through the read-only DigestBot when requested.
func HandleIncident(ctx context.Context, cfg *config.Config, st *store.Store, digestBot bridge.Messenger, p IncidentPayload) (DispatchResult, error) {
	title := strings.TrimSpace(p.Title)
	if title == "" {
		return DispatchResult{}, errors.New("告警标题 title 不能为空")
	}
	sev := strings.ToUpper(strings.TrimSpace(p.Severity))
	if sev == "" {
		sev = "P0"
	}
	scope := strings.TrimSpace(p.Scope)
	if scope == "" {
		scope = "待只读日志排查确认影响面"
	}
	plan := strings.TrimSpace(p.RollbackPlan)
	if plan == "" {
		plan = "已限制为只读排查模式，等待负责人确认止血或回滚方案。"
	}

	res := DispatchResult{
		OK:         true,
		Severity:   sev,
		Title:      redact.Text(title),
		ReceivedAt: time.Now(),
	}

	_ = st.AddAudit("incident_"+strings.ToLower(sev), fmt.Sprintf("[%s] %s | 范围：%s", sev, redact.Text(title), redact.Text(scope)))

	if p.PushToLark {
		if digestBot == nil {
			return res, errors.New("只读日报 Bot 未启用，拒绝混用指挥 Bot 发送告警")
		}
		if strings.TrimSpace(cfg.OwnerChatID) == "" {
			return res, errors.New("未配置 owner_chat_id，无法推送飞书告警卡")
		}
		card := cards.IncidentAlertCard(fmt.Sprintf("[%s] %s", sev, title), scope, plan)
		mid, err := digestBot.SendCard(ctx, cfg.OwnerChatID, card)
		if err != nil {
			return res, err
		}
		res.Pushed = true
		res.CardMessageID = mid
		res.Message = "已通过只读日报 Bot 推送紧急告警卡"
		return res, nil
	}
	res.Message = "已记录只读告警事件（未开启 push_to_lark）"
	return res, nil
}
