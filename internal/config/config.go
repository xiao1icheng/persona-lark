package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/fsatomic"
)

var (
	reTeamChatID     = regexp.MustCompile(`^oc_[A-Za-z0-9]{8,}$`)
	reTeamBaseToken  = regexp.MustCompile(`^[A-Za-z0-9]{10,48}$`)
	reTeamTableID    = regexp.MustCompile(`^tbl[A-Za-z0-9]{6,}$`)
	reOutboundChatID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{4,128}$`)
)

// BotConfig represents one Lark/Feishu bot identity (no plaintext secrets stored here).
type BotConfig struct {
	Enabled   bool   `json:"enabled"`
	Profile   string `json:"profile"`
	AppID     string `json:"app_id,omitempty"`
	BotOpenID string `json:"bot_open_id,omitempty"`
	BotName   string `json:"bot_name,omitempty"`
	Domain    string `json:"domain"` // larksuite.com | feishu.cn
}

// KnowledgeSource defines a Lark Wiki/Docx/Folder/Base or local Markdown source with role grants.
type KnowledgeSource struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Type       string   `json:"type"` // wiki_space | docx | drive_folder | base | local_md
	Token      string   `json:"token"`
	URL        string   `json:"url,omitempty"`
	Roles      []string `json:"roles"` // main | worker | digest | observer
	Enabled    bool     `json:"enabled"`
	Order      int      `json:"order"`
	Notes      string   `json:"notes,omitempty"`
}

// KnowledgeSyncConfig controls cloud Lark Wiki/Docx/Drive incremental sync and local role-enforced search.
type KnowledgeSyncConfig struct {
	Enabled   *bool  `json:"enabled,omitempty"`    // default true
	Profile   string `json:"profile,omitempty"`    // explicit user-logged-in lark-cli profile
	StaleDays int    `json:"stale_days,omitempty"` // default 90
}

// TeamCollabTables holds the 3 Lark Base table IDs compatible with Lark Hub Studio v1.3.1.
type TeamCollabTables struct {
	ActiveWork string `json:"active_work,omitempty"`
	Pitfalls   string `json:"pitfalls,omitempty"`
	Releases   string `json:"releases,omitempty"`
}

// TeamCollabConfig governs read-only A2A feed group and shared Lark Base blackboard collaboration.
type TeamCollabConfig struct {
	Enabled        bool             `json:"enabled"`
	Profile        string           `json:"profile,omitempty"`          // explicit user-logged-in lark-cli profile
	MemberName     string           `json:"member_name,omitempty"`
	HubLabel       string           `json:"hub_label,omitempty"`
	FeedChatID     string           `json:"feed_chat_id,omitempty"`     // read-only broadcast group oc_...; MUST NOT overlap command chats
	BaseAppToken   string           `json:"base_app_token,omitempty"`
	BaseURL        string           `json:"base_url,omitempty"`
	Tables         TeamCollabTables `json:"tables,omitempty"`
	Identity       string           `json:"identity,omitempty"`         // "user" (default) | "bot"
	StaleLockHours int              `json:"stale_lock_hours,omitempty"` // default 48
	UpdatedAt      string           `json:"updated_at,omitempty"`
}

// RoleModel maps a logical agent role to a provider + model pair.
type RoleModel struct {
	Role     string `json:"role"`
	Label    string `json:"label"`
	Provider string `json:"provider"` // agy | codex | claude | codebuddy | custom
	Model    string `json:"model"`
	Effort   string `json:"effort,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// ModelRoutingConfig is the single source of truth for multi-model orchestration and fallback.
type ModelRoutingConfig struct {
	Mode                string      `json:"mode"` // auto | agy | codex | claude
	AutoFallbackFree    bool        `json:"auto_fallback_free"`
	FallbackThreshold   int         `json:"fallback_threshold_pct"`
	AutoFailoverEnabled bool        `json:"auto_failover_enabled,omitempty"`
	MinDwellMin         int         `json:"min_dwell_min,omitempty"` // anti-thrashing dwell minutes; default 60
	RecoveryPct         int         `json:"recovery_pct,omitempty"`  // hysteresis recovery threshold; default threshold+10
	BackupMode          string      `json:"backup_mode,omitempty"`   // codex | agy
	Roles               []RoleModel `json:"roles"`
}

// YunxiaoDigestConfig stores sanitized Yunxiao OpenAPI settings (token lives in Vault, never here).
type YunxiaoDigestConfig struct {
	Enabled               bool   `json:"enabled"`
	APIBase               string `json:"api_base,omitempty"`                   // default https://openapi-rdc.aliyuncs.com
	OrgID                 string `json:"org_id,omitempty"`                     // organization ID
	AssigneeID            string `json:"assignee_id,omitempty"`                // owner assignee user ID
	TokenKey              string `json:"token_key,omitempty"`                  // Vault key, default "yunxiao_token"
	AutoMarkReqInProgress *bool  `json:"auto_mark_req_in_progress,omitempty"`  // nil defaults to true when Enabled
}

// EffectiveAutoMarkReqInProgress reports whether pending Yunxiao Req items auto-transition to 「处理中」 on work start.
func (y YunxiaoDigestConfig) EffectiveAutoMarkReqInProgress() bool {
	if y.AutoMarkReqInProgress == nil {
		return true
	}
	return *y.AutoMarkReqInProgress
}

// DigestConfig governs unified 4-in-1 morning/evening/weekly digest delivery and catch-up window.
type DigestConfig struct {
	CatchupWindowMin int                 `json:"catchup_window_min,omitempty"` // default 90 minutes
	Timezone         string              `json:"timezone,omitempty"`           // default Asia/Shanghai
	IncludeWeekends  *bool               `json:"include_weekends,omitempty"`   // default true
	HookPath         string              `json:"hook_path,omitempty"`          // optional ~/.persona-lark-studio/hooks/digest
	Yunxiao          YunxiaoDigestConfig `json:"yunxiao,omitempty"`
}

// CodexAccountConfig describes one isolated CODEX_HOME directory in the multi-account rotation pool.
type CodexAccountConfig struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Home     string `json:"home"`
	Priority int    `json:"priority,omitempty"`
	Enabled  bool   `json:"enabled"`
}

// CodexPoolConfig governs multi-account Codex CLI rotation with per-error cooldowns.
type CodexPoolConfig struct {
	AutoDiscover bool                 `json:"auto_discover"`
	Accounts     []CodexAccountConfig `json:"accounts,omitempty"`
}

// ProviderAccountConfig describes one isolated account slot for codex / claude / gemini / glm.
type ProviderAccountConfig struct {
	ID           string `json:"id"`
	Label        string `json:"label,omitempty"`
	Home         string `json:"home,omitempty"`          // CODEX_HOME (codex), CLAUDE_CONFIG_DIR (claude), isolated HOME (gemini/agy)
	SettingsFile string `json:"settings_file,omitempty"` // claude --settings file (glm or custom claude settings)
	SecretKey    string `json:"secret_key,omitempty"`    // key name inside encrypted secrets Vault (never plaintext API key)
	BaseURL      string `json:"base_url,omitempty"`      // optional API endpoint (e.g. GLM Anthropic-compatible URL)
	Model        string `json:"model,omitempty"`         // optional per-account model override
	Launcher     string `json:"launcher,omitempty"`      // optional Persona launcher name for same-family failover
	Priority     int    `json:"priority,omitempty"`
	Enabled      bool   `json:"enabled"`
}

// ProviderPoolConfig governs multi-account rotation for a single model provider.
type ProviderPoolConfig struct {
	AutoDiscover bool                    `json:"auto_discover"`
	Strategy     string                  `json:"strategy,omitempty"` // priority (default) | round_robin
	Accounts     []ProviderAccountConfig `json:"accounts,omitempty"`
}

// AccountPoolsConfig governs unified multi-account auto-switching across codex, claude, gemini, and glm.
type AccountPoolsConfig struct {
	Codex  *ProviderPoolConfig `json:"codex,omitempty"`
	Claude *ProviderPoolConfig `json:"claude,omitempty"`
	Gemini *ProviderPoolConfig `json:"gemini,omitempty"`
	GLM    *ProviderPoolConfig `json:"glm,omitempty"`
}

// NormalizePoolProvider maps provider aliases to one of: codex, claude, gemini, glm.
func NormalizePoolProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex", "openai":
		return "codex"
	case "claude", "anthropic":
		return "claude"
	case "gemini", "agy", "antigravity":
		return "gemini"
	case "glm", "zhipu", "bigmodel":
		return "glm"
	default:
		return ""
	}
}

// ArchiveConfig controls incremental group chat archiving and local KB indexing.
type ArchiveConfig struct {
	Enabled       bool `json:"enabled"`
	IntervalMin   int  `json:"interval_min,omitempty"`   // default 10
	RetentionDays int  `json:"retention_days,omitempty"` // default 90
	IndexToKB     bool `json:"index_to_kb"`
}

// ExecutionConfig governs Persona vs Standalone lightweight execution and mid-flight cross-engine task handoff.
type ExecutionConfig struct {
	Mode                 string   `json:"mode,omitempty"`                   // persona | auto_fallback | standalone
	AutoHandoff          bool     `json:"auto_handoff"`                     // auto cross-engine handoff on mid-flight quota/provider errors
	MaxHandoffs          int      `json:"max_handoffs,omitempty"`           // default 2 (max 4)
	StandaloneProviders  []string `json:"standalone_providers,omitempty"`   // default ["codex","agy","claude","codebuddy"]
	StandaloneAllowWrite bool     `json:"standalone_allow_write,omitempty"` // default false (read-only unless confirmed)
}

// BackupConfig governs scheduled PostgreSQL logical snapshots.
type BackupConfig struct {
	Enabled    bool   `json:"enabled"`
	Schedule   string `json:"schedule"` // e.g. "03:30"
	KeepDays   int    `json:"keep_days"`
	BackupDir  string `json:"backup_dir"`
	LastRunAt  string `json:"last_run_at,omitempty"`
	LastStatus string `json:"last_status,omitempty"`
}

// TriageConfig controls morning/scheduled unread triage & digest delivery.
type TriageConfig struct {
	Enabled         bool     `json:"enabled"`
	MorningTime     string   `json:"morning_time"`
	EveningTime     string   `json:"evening_time"`
	WeeklyDay       string   `json:"weekly_day"`
	WatchChatIDs    []string `json:"watch_chat_ids,omitempty"`
	RequireApproval bool     `json:"require_approval"`
}

// NotificationsConfig controls message receipts, anomaly/approval reminders,
// and same-workspace write serialization.
type NotificationsConfig struct {
	ReactionReceipt     bool   `json:"reaction_receipt"`
	ReactionEmoji       string `json:"reaction_emoji,omitempty"`
	ProgressIntervalMin int    `json:"progress_interval_min"` // deprecated: periodic progress card push is disabled (always 0)
	StallWarnMin        int    `json:"stall_warn_min"`        // silent running task warning; default 10
	ApprovalRemindMin   int    `json:"approval_remind_min"`   // unanswered approval re-reminder; default 10
	TimeoutWarnMin      int    `json:"timeout_warn_min"`      // warning before turn_timeout_s; default 5
	SerializeSameCWD    bool   `json:"serialize_same_cwd"`    // serialize concurrent write tasks on same cwd
}

// DefaultNotifications returns recommended L2 multi-task receipt & reminder defaults.
func DefaultNotifications() *NotificationsConfig {
	return &NotificationsConfig{
		ReactionReceipt:     true,
		ReactionEmoji:       "OK",
		ProgressIntervalMin: 0,
		StallWarnMin:        10,
		ApprovalRemindMin:   10,
		TimeoutWarnMin:      5,
		SerializeSameCWD:    true,
	}
}

// EffectiveNotifications returns resolved notification settings with safe defaults
// for configs upgraded from earlier versions that omitted the notifications block.
func (c *Config) EffectiveNotifications() NotificationsConfig {
	def := *DefaultNotifications()
	if c == nil || c.Notifications == nil {
		return def
	}
	n := *c.Notifications
	if strings.TrimSpace(n.ReactionEmoji) == "" {
		n.ReactionEmoji = def.ReactionEmoji
	}
	// Periodic multi-task progress card push is retired; ignore any legacy non-zero config value.
	n.ProgressIntervalMin = 0
	if n.StallWarnMin < 0 {
		n.StallWarnMin = 0
	}
	if n.ApprovalRemindMin < 0 {
		n.ApprovalRemindMin = 0
	}
	if n.TimeoutWarnMin < 0 {
		n.TimeoutWarnMin = 0
	}
	return n
}

const (
	AutoApproveOutboundModeAllowlist = "allowlist"
	AutoApproveOutboundModeBlocklist = "blocklist"
)

// IsValidOutboundBlocklistTool reports whether tool is an explicit Feishu/Lark outbound
// action permitted under blocklist auto-approval mode.
func IsValidOutboundBlocklistTool(tool string) bool {
	switch strings.TrimSpace(tool) {
	case "larkx_send", "larkx_send_dm", "larkx_edit", "larkx_react":
		return true
	default:
		return false
	}
}

// AutoApproveOutboundRule defines one explicit, fail-closed allowlist entry for automatically
// resolving Persona outward-send permission interactions (e.g. production alert triage group).
type AutoApproveOutboundRule struct {
	ToolName             string   `json:"tool_name,omitempty"`              // defaults to "larkx_send"; only "larkx_send" is permitted
	ChatID               string   `json:"chat_id"`                          // exact larkx chat ID (wildcards forbidden)
	ChatName             string   `json:"chat_name,omitempty"`              // optional human-readable label for operators
	SessionTitleContains []string `json:"session_title_contains,omitempty"` // optional substring filter (any match); empty allows any session
	AllowMedia           bool     `json:"allow_media,omitempty"`            // default false: image/file attachments still require manual approval
}

// AutoApproveOutboundConfig governs opt-in automatic approval of outbound Feishu/Lark messages.
// Disabled by default (fail-closed).
// Mode defaults to "allowlist" (only matching Rules auto-approve).
// When Mode is "blocklist", AllowedTools auto-approve UNLESS targeting BlockedUserIDs,
// BlockedChatIDs, DM targets matching BlockedNames, or (when RequireConfirmOnAt is true)
// explicitly mentioning BlockedUserIDs / BlockedNames.
type AutoApproveOutboundConfig struct {
	Enabled            bool                      `json:"enabled"`
	Mode               string                    `json:"mode,omitempty"`                  // "" / "allowlist" | "blocklist"
	Rules              []AutoApproveOutboundRule `json:"rules,omitempty"`                 // used in allowlist mode
	AllowedTools       []string                  `json:"allowed_tools,omitempty"`         // blocklist mode: explicit subset of larkx_send/larkx_send_dm/larkx_edit/larkx_react
	AllowMedia         bool                      `json:"allow_media,omitempty"`           // blocklist mode: allow image/file attachments
	BlockedUserIDs     []string                  `json:"blocked_user_ids,omitempty"`      // exact larkx user IDs requiring manual confirmation
	BlockedChatIDs     []string                  `json:"blocked_chat_ids,omitempty"`      // exact larkx chat IDs (DMs / small groups) requiring manual confirmation
	BlockedNames       []string                  `json:"blocked_names,omitempty"`         // case-insensitive protected names for DM summary & @mention checks
	RequireConfirmOnAt *bool                     `json:"require_confirm_on_at,omitempty"` // blocklist mode: nil defaults to true
}

// EffectiveMode returns the normalized outbound auto-approval mode.
func (c AutoApproveOutboundConfig) EffectiveMode() string {
	m := strings.ToLower(strings.TrimSpace(c.Mode))
	if m == "" {
		return AutoApproveOutboundModeAllowlist
	}
	return m
}

// EffectiveRequireConfirmOnAt returns whether explicit @mentions of protected users/names
// require manual owner confirmation in blocklist mode (defaults to true).
func (c AutoApproveOutboundConfig) EffectiveRequireConfirmOnAt() bool {
	if c.RequireConfirmOnAt == nil {
		return true
	}
	return *c.RequireConfirmOnAt
}

// AutoApproveTaskPlansConfig governs opt-in automatic approval (StartTaskPlan) of pending Persona
// task plans so owner-dispatched tasks start immediately without a redundant confirmation card.
// Disabled by default (fail-closed).
type AutoApproveTaskPlansConfig struct {
	Enabled bool `json:"enabled"`
}

// AutoApprovePermissionsConfig governs opt-in automatic approval of non-outward local tool
// permission interactions (e.g. Bash/Edit/Write/Codex sandbox escalations and read-only Persona
// MCP lookups) so routine execution prompts resolve immediately without sending Lark cards.
// Disabled by default (fail-closed).
type AutoApprovePermissionsConfig struct {
	Enabled      bool     `json:"enabled"`
	AllowedTools []string `json:"allowed_tools,omitempty"` // optional normalized tool base names; empty uses DefaultAutoApprovePermissionTools
}

// GroupCommandHookConfig routes @-mentioned human messages in allowlisted group chats from a
// dedicated bot profile to a deterministic local command handler, completely isolated from the
// owner's general AI command engine. Disabled / empty by default (fail-closed).
type GroupCommandHookConfig struct {
	ID             string            `json:"id"`
	Enabled        bool              `json:"enabled"`
	BotProfile     string            `json:"bot_profile"`
	BotOpenID      string            `json:"bot_open_id,omitempty"`
	AllowedChatIDs []string          `json:"allowed_chat_ids"`
	Command        string            `json:"command"`
	Args           []string          `json:"args,omitempty"`
	WorkDir        string            `json:"work_dir,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutS       int               `json:"timeout_s,omitempty"`
	MaxConcurrent  int               `json:"max_concurrent,omitempty"`
	BusyReply      string            `json:"busy_reply,omitempty"`
	ReactionEmoji  string            `json:"reaction_emoji,omitempty"`
	NotifyOwner    bool              `json:"notify_owner,omitempty"`
	SkipOlderThanS int               `json:"skip_older_than_s,omitempty"`
}

var (
	reGroupHookID     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reGroupHookChatID = regexp.MustCompile(`^oc_[A-Za-z0-9_-]{4,96}$`)
	reGroupHookOpenID = regexp.MustCompile(`^ou_[A-Za-z0-9_-]{4,96}$`)
	reGroupHookEnvKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
)

var (
	rePermissionToolToken = regexp.MustCompile(`^[a-zA-Z0-9_.:/-]{1,64}$`)
	rePermissionToolBase  = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
)

var defaultAutoApprovePermissionTools = []string{
	"bash",
	"powershell",
	"shell",
	"exec_command",
	"shell_command",
	"run_command",
	"read",
	"edit",
	"write",
	"multiedit",
	"notebookedit",
	"glob",
	"grep",
	"webfetch",
	"websearch",
	"inbox_list",
	"inbox_get",
	"kb_agent_search",
	"kb_get",
	"kb_list",
	"kb_search",
	"todo_get",
	"task_get",
	"task_list",
}

var protectedPermissionTools = map[string]bool{
	// Outward messaging tools are governed exclusively by AutoApproveOutbound.
	"larkx_send":      true,
	"larkx_send_dm":   true,
	"larkx_edit":      true,
	"larkx_react":     true,
	"larkx_mark_read": true,
	"larkx_recall":    true,
	"send_email":      true,
	"mail_send":       true,
	"imessage_send":   true,
	"message_send":    true,
	// Explicit owner-control / configuration / scheduling / state-mutation tools.
	"persona_settings":  true,
	"watch_source":      true,
	"schedule_routine":  true,
	"delete_routine":    true,
	"schedule_followup": true,
	"cancel_followup":   true,
	"agent_archive":     true,
	"task_update":       true,
	"todo_complete":     true,
	"park_watch":        true,
}

// NormalizePermissionToolName normalizes a Persona/MCP tool name to its lowercase base identifier.
func NormalizePermissionToolName(toolName string) string {
	low := strings.ToLower(strings.TrimSpace(toolName))
	if low == "" {
		return ""
	}
	for _, sep := range []string{"__", "/", ":", "."} {
		if idx := strings.LastIndex(low, sep); idx >= 0 && idx+len(sep) < len(low) {
			low = low[idx+len(sep):]
		}
	}
	return strings.TrimSpace(low)
}

// DefaultAutoApprovePermissionTools returns a fresh copy of the safe local tool allowlist.
func DefaultAutoApprovePermissionTools() []string {
	out := make([]string, len(defaultAutoApprovePermissionTools))
	copy(out, defaultAutoApprovePermissionTools)
	return out
}

// IsProtectedPermissionTool reports whether a tool name is hard-protected against generic
// local-permission auto-approval (outward messaging and explicit owner-control tools).
func IsProtectedPermissionTool(toolName string) bool {
	base := NormalizePermissionToolName(toolName)
	return base != "" && protectedPermissionTools[base]
}

// LaneQueueConfig splits Command Bot execution into an isolated coding/dev lane and
// an online-ops/business fast lane so long coding jobs never starve urgent ops feedback.
type LaneQueueConfig struct {
	Enabled              bool     `json:"enabled,omitempty"`
	DevMaxConcurrent     int      `json:"dev_max_concurrent,omitempty"`     // 1..16; default 2
	OpsMaxConcurrent     int      `json:"ops_max_concurrent,omitempty"`     // 1..16; default 3
	LLMClassifierEnabled *bool    `json:"llm_classifier_enabled,omitempty"` // nil defaults to true
	ClassifierTimeoutMs  int      `json:"classifier_timeout_ms,omitempty"`  // 500..8000; default 2500
	ClassifierModel      string   `json:"classifier_model,omitempty"`       // optional remote lightweight model override
	DefaultFallbackLane  string   `json:"default_fallback_lane,omitempty"`  // "ops" (default) or "dev"
	OpsKeywords          []string `json:"ops_keywords,omitempty"`           // custom keywords routed to ops fast lane
	DevKeywords          []string `json:"dev_keywords,omitempty"`           // custom keywords routed to dev lane
	OpsPromptTemplate    string   `json:"ops_prompt_template,omitempty"`    // optional slim prompt override for ops lane
}

// EffectiveLanes returns normalized dual-lane defaults (Enabled remains false unless explicitly set).
func (q QueueConfig) EffectiveLanes() LaneQueueConfig {
	defLLM := true
	out := LaneQueueConfig{
		Enabled:              false,
		DevMaxConcurrent:     2,
		OpsMaxConcurrent:     3,
		LLMClassifierEnabled: &defLLM,
		ClassifierTimeoutMs:  3500,
		DefaultFallbackLane:  "ops",
	}
	if q.Lanes == nil {
		return out
	}
	in := *q.Lanes
	out.Enabled = in.Enabled
	if in.DevMaxConcurrent >= 1 && in.DevMaxConcurrent <= 16 {
		out.DevMaxConcurrent = in.DevMaxConcurrent
	}
	if in.OpsMaxConcurrent >= 1 && in.OpsMaxConcurrent <= 16 {
		out.OpsMaxConcurrent = in.OpsMaxConcurrent
	}
	if in.LLMClassifierEnabled != nil {
		v := *in.LLMClassifierEnabled
		out.LLMClassifierEnabled = &v
	}
	if in.ClassifierTimeoutMs >= 500 && in.ClassifierTimeoutMs <= 8000 {
		out.ClassifierTimeoutMs = in.ClassifierTimeoutMs
	}
	out.ClassifierModel = strings.TrimSpace(in.ClassifierModel)
	if strings.EqualFold(strings.TrimSpace(in.DefaultFallbackLane), "dev") {
		out.DefaultFallbackLane = "dev"
	} else {
		out.DefaultFallbackLane = "ops"
	}
	if len(in.OpsKeywords) > 0 {
		out.OpsKeywords = append([]string(nil), in.OpsKeywords...)
	}
	if len(in.DevKeywords) > 0 {
		out.DevKeywords = append([]string(nil), in.DevKeywords...)
	}
	out.OpsPromptTemplate = strings.TrimSpace(in.OpsPromptTemplate)
	return out
}

// UseLLMClassifier reports whether L2 lightweight remote LLM classification is enabled.
func (l LaneQueueConfig) UseLLMClassifier() bool {
	if l.LLMClassifierEnabled == nil {
		return true
	}
	return *l.LLMClassifierEnabled
}

// QueueConfig governs the persistent task queue, hot-adjustable concurrency, and waiting-slot release policy.
type QueueConfig struct {
	MaxQueueSize         int              `json:"max_queue_size,omitempty"`          // 0 = unlimited; 1..200 caps queued count
	ReleaseSlotOnWaiting *bool            `json:"release_slot_on_waiting,omitempty"` // nil defaults to true
	Lanes                *LaneQueueConfig `json:"lanes,omitempty"`                   // optional dev/ops dual-lane isolation
}

// DefaultQueue returns default task queue settings.
func DefaultQueue() *QueueConfig {
	rel := true
	return &QueueConfig{
		MaxQueueSize:         0,
		ReleaseSlotOnWaiting: &rel,
	}
}

// EffectiveQueue returns non-nil QueueConfig with defaults applied.
func (c *Config) EffectiveQueue() QueueConfig {
	def := DefaultQueue()
	if c == nil || c.Queue == nil {
		return *def
	}
	q := *c.Queue
	if q.MaxQueueSize < 0 {
		q.MaxQueueSize = 0
	}
	if q.MaxQueueSize > 200 {
		q.MaxQueueSize = 200
	}
	if q.ReleaseSlotOnWaiting == nil {
		q.ReleaseSlotOnWaiting = def.ReleaseSlotOnWaiting
	}
	return q
}

// ReleaseSlotWhileWaiting reports whether tasks waiting on owner confirmation yield their global concurrency slot.
func (q QueueConfig) ReleaseSlotWhileWaiting() bool {
	if q.ReleaseSlotOnWaiting == nil {
		return true
	}
	return *q.ReleaseSlotOnWaiting
}

// Config is the root sanitized configuration persisted at ~/.persona-lark-studio/config.json.
type Config struct {
	SchemaVersion int               `json:"schema_version"`
	StudioHome    string            `json:"studio_home"`
	PersonaHome   string            `json:"persona_home"`
	PersonaURL    string            `json:"persona_url"`
	LarkBin       string            `json:"lark_bin"`
	OwnerOpenID   string            `json:"owner_open_id,omitempty"`
	OwnerChatID   string            `json:"owner_chat_id,omitempty"`
	DefaultCWD    string            `json:"default_cwd"`
	Workspaces    map[string]string `json:"workspaces"`
	MaxConcurrent int               `json:"max_concurrent"`
	DrainTimeoutS    int               `json:"drain_timeout_s"`
	TurnTimeoutS     int               `json:"turn_timeout_s"`
	PollIntervalS    float64           `json:"poll_interval_s"`
	CatchupIntervalS int               `json:"catchup_interval_s,omitempty"`
	InboundDebounceS *int              `json:"inbound_debounce_s,omitempty"` // nil defaults to 5s; 0 disables coalescing; max 15s
	AllowGroupAt     bool              `json:"allow_group_at,omitempty"`
	AllowedGroupIDs  []string          `json:"allowed_group_ids,omitempty"`

	CommandBot BotConfig `json:"command_bot"`
	DigestBot  BotConfig `json:"digest_bot"`

	Models        ModelRoutingConfig   `json:"models"`
	WorkRoles     []WorkRole           `json:"work_roles,omitempty"`
	Knowledge     []KnowledgeSource    `json:"knowledge"`
	KnowledgeSync *KnowledgeSyncConfig `json:"knowledge_sync,omitempty"`
	TeamCollab    *TeamCollabConfig    `json:"team_collab,omitempty"`
	Triage        TriageConfig         `json:"triage"`
	Digest        *DigestConfig        `json:"digest,omitempty"`
	CodexPool     *CodexPoolConfig     `json:"codex_pool,omitempty"`
	AccountPools  *AccountPoolsConfig  `json:"account_pools,omitempty"`
	Archive       *ArchiveConfig       `json:"archive,omitempty"`
	Execution     *ExecutionConfig     `json:"execution,omitempty"`
	Backup              BackupConfig               `json:"backup"`
	Notifications        *NotificationsConfig        `json:"notifications,omitempty"`
	Queue                *QueueConfig                `json:"queue,omitempty"`
	AutoApproveOutbound    *AutoApproveOutboundConfig    `json:"auto_approve_outbound,omitempty"`
	AutoApproveTaskPlans   *AutoApproveTaskPlansConfig   `json:"auto_approve_task_plans,omitempty"`
	AutoApprovePermissions *AutoApprovePermissionsConfig `json:"auto_approve_permissions,omitempty"`
	GroupCommandHooks      []GroupCommandHookConfig      `json:"group_command_hooks,omitempty"`

	PromptTemplate string `json:"prompt_template"`
	PresetName     string `json:"preset_name,omitempty"`
}

func hasStudioData(dir string) bool {
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return false
	}
	for _, name := range []string{"config.json", "inbox.json", "state.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// DefaultHome resolves the user data directory:
// 1. PERSONA_LARK_HOME (new canonical env)
// 2. PERSONA_LARK_STUDIO_HOME (legacy env compatibility)
// 3. ~/.persona-lark if it contains user data
// 4. ~/.persona-lark-studio if an existing legacy directory has user data (prevents empty ~/.persona-lark from shadowing legacy data)
// 5. ~/.persona-lark for fresh installations
func DefaultHome() string {
	if env := strings.TrimSpace(os.Getenv("PERSONA_LARK_HOME")); env != "" {
		return ExpandHome(env)
	}
	if env := strings.TrimSpace(os.Getenv("PERSONA_LARK_STUDIO_HOME")); env != "" {
		return ExpandHome(env)
	}
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return ".persona-lark"
	}
	canonical := filepath.Join(h, ".persona-lark")
	legacy := filepath.Join(h, ".persona-lark-studio")
	if hasStudioData(canonical) {
		return canonical
	}
	if hasStudioData(legacy) {
		return legacy
	}
	if fi, err := os.Stat(canonical); err == nil && fi.IsDir() {
		return canonical
	}
	return canonical
}

// ExpandHome resolves leading ~ to the current user's home directory.
func ExpandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			if p == "~" {
				return h
			}
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

// Default returns a clean, privacy-free default configuration.
func Default(studioHome string) *Config {
	if studioHome == "" {
		studioHome = DefaultHome()
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		home = "."
	}
	return &Config{
		SchemaVersion: 1,
		StudioHome:    studioHome,
		PersonaHome:   "~/.persona",
		PersonaURL:    "http://127.0.0.1:18660",
		LarkBin:       "lark-cli",
		DefaultCWD:    filepath.Join(home, "workspace"),
		Workspaces: map[string]string{
			"default": filepath.Join(home, "workspace"),
		},
		MaxConcurrent:    3,
		DrainTimeoutS:    120,
		TurnTimeoutS:     1800,
		PollIntervalS:    1.0,
		CatchupIntervalS: 45,
		AllowGroupAt:     false,
		CommandBot: BotConfig{
			Enabled: true,
			Profile: "command-bot",
			Domain:  "larksuite.com",
		},
		DigestBot: BotConfig{
			Enabled: true,
			Profile: "digest-bot",
			Domain:  "larksuite.com",
		},
		Models: DefaultModels(),
		Knowledge: []KnowledgeSource{
			{
				ID:      "kb-local-readme",
				Title:   "本地项目规范示例",
				Type:    "local_md",
				Token:   "docs/ARCHITECTURE.md",
				Roles:   []string{"main", "worker", "digest"},
				Enabled: true,
				Order:   1,
				Notes:   "示例条目，可在知识库编排页替换为你的 Lark Wiki 或云文档",
			},
		},
		Triage: TriageConfig{
			Enabled:         true,
			MorningTime:     "09:30",
			EveningTime:     "19:30",
			WeeklyDay:       "Friday",
			RequireApproval: true,
		},
		Digest:    DefaultDigest(),
		CodexPool: DefaultCodexPool(),
		Archive:   DefaultArchive(),
		Execution: DefaultExecution(),
		Backup: BackupConfig{
			Enabled:   true,
			Schedule:  "03:30",
			KeepDays:  14,
			BackupDir: filepath.Join(studioHome, "backups"),
		},
		Notifications:  DefaultNotifications(),
		Queue:          DefaultQueue(),
		PromptTemplate: "这是通过飞书指挥 Bot 下发的任务。请先给出结论，内容简洁适合手机阅读；凡需要负责人确认、选人、定范围、审回复草稿或决定下一步，必须调用 ask_user 弹出交互选择卡（wait: false，严禁仅用纯文本发问结束回合）；凡涉及对外发消息、生产写操作、合并主干或删除数据，必须通过交互确认卡征得确认后再执行；子任务遇缺额停机（out of credits / usage_limit）严禁对原会话发「继续」，须立刻换健康启动器重派；只读复审单独开只读子待办，不把原可写待办改为只读。",
		PresetName:     "personal-minimal",
	}
}

// DefaultModels returns the 9-role single-source-of-truth model routing matrix.
func DefaultModels() ModelRoutingConfig {
	return ModelRoutingConfig{
		Mode:                "auto",
		AutoFallbackFree:    true,
		FallbackThreshold:   15,
		AutoFailoverEnabled: true,
		MinDwellMin:         60,
		RecoveryPct:         25,
		BackupMode:          "codex",
		Roles: []RoleModel{
			{Role: "main", Label: "main · 主脑编排", Provider: "agy", Model: "gemini-pro-high"},
			{Role: "planner", Label: "planner · 需求拆解", Provider: "agy", Model: "gemini-pro-high", ReadOnly: true},
			{Role: "worker", Label: "worker · 并行执行", Provider: "agy", Model: "gemini-flash-high"},
			{Role: "worker_alt", Label: "worker_alt · 异构执行", Provider: "codex", Model: "codex-latest"},
			{Role: "primary_review", Label: "primary_review · 主审", Provider: "agy", Model: "gemini-pro-high", ReadOnly: true},
			{Role: "second_review", Label: "second_review · 第二视角", Provider: "codex", Model: "codex-latest", ReadOnly: true},
			{Role: "observer", Label: "observer · 只读实证核验", Provider: "agy", Model: "gemini-flash", ReadOnly: true},
			{Role: "digest", Label: "digest · 日报与摘要", Provider: "agy", Model: "gemini-flash", ReadOnly: true},
			{Role: "fallback", Label: "fallback · 免费替补回落", Provider: "codebuddy", Model: "free-flash-fallback"},
		},
	}
}

// ConfigPath returns the path to config.json.
func ConfigPath(studioHome string) string {
	return filepath.Join(studioHome, "config.json")
}

// Validate enforces structural and security invariants before persisting.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("config is nil")
	}
	u, err := url.Parse(strings.TrimSpace(c.PersonaURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("invalid persona_url: %q", c.PersonaURL)
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme == "http" && host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return errors.New("non-loopback persona_url must use https://")
	}
	if c.MaxConcurrent < 1 || c.MaxConcurrent > 16 {
		return errors.New("max_concurrent must be between 1 and 16")
	}
	if c.Queue != nil && (c.Queue.MaxQueueSize < 0 || c.Queue.MaxQueueSize > 200) {
		return errors.New("queue.max_queue_size must be between 0 and 200")
	}
	if c.Queue != nil && c.Queue.Lanes != nil {
		l := c.Queue.Lanes
		if l.DevMaxConcurrent != 0 && (l.DevMaxConcurrent < 1 || l.DevMaxConcurrent > 16) {
			return errors.New("queue.lanes.dev_max_concurrent must be between 1 and 16")
		}
		if l.OpsMaxConcurrent != 0 && (l.OpsMaxConcurrent < 1 || l.OpsMaxConcurrent > 16) {
			return errors.New("queue.lanes.ops_max_concurrent must be between 1 and 16")
		}
		if l.ClassifierTimeoutMs != 0 && (l.ClassifierTimeoutMs < 500 || l.ClassifierTimeoutMs > 8000) {
			return errors.New("queue.lanes.classifier_timeout_ms must be between 500 and 8000")
		}
		switch strings.ToLower(strings.TrimSpace(l.DefaultFallbackLane)) {
		case "", "ops", "dev":
		default:
			return fmt.Errorf("invalid queue.lanes.default_fallback_lane: %q", l.DefaultFallbackLane)
		}
	}
	if c.DrainTimeoutS < 5 || c.DrainTimeoutS > 600 {
		return errors.New("drain_timeout_s must be between 5 and 600")
	}
	if c.TurnTimeoutS < 30 || c.TurnTimeoutS > 7200 {
		return errors.New("turn_timeout_s must be between 30 and 7200")
	}
	if c.PollIntervalS <= 0 || c.PollIntervalS > 30 {
		return errors.New("poll_interval_s must be between 0 and 30")
	}
	if c.InboundDebounceS != nil && (*c.InboundDebounceS < 0 || *c.InboundDebounceS > 15) {
		return errors.New("inbound_debounce_s must be between 0 and 15")
	}
	switch c.Models.Mode {
	case "auto", "agy", "codex", "claude":
	default:
		return fmt.Errorf("invalid model routing mode: %q", c.Models.Mode)
	}
	if c.CommandBot.Enabled && c.DigestBot.Enabled &&
		c.CommandBot.AppID != "" && c.DigestBot.AppID != "" &&
		c.CommandBot.AppID == c.DigestBot.AppID {
		return errors.New("双 Bot 读写分轨要求指挥 Bot 与只读日报 Bot 使用不同的 AppID")
	}
	if c.Digest != nil && c.Digest.Yunxiao.Enabled {
		if base := strings.TrimSpace(c.Digest.Yunxiao.APIBase); base != "" {
			yu, err := url.Parse(base)
			if err != nil || (yu.Scheme != "https" && yu.Scheme != "http") || yu.Hostname() == "" {
				return fmt.Errorf("invalid digest.yunxiao.api_base: %q", base)
			}
			yh := strings.ToLower(yu.Hostname())
			if yu.Scheme == "http" && yh != "127.0.0.1" && yh != "localhost" && yh != "::1" {
				return errors.New("non-loopback digest.yunxiao.api_base must use https://")
			}
		}
	}
	if err := c.ValidateWorkRoles(); err != nil {
		return err
	}
	if err := c.ValidateTeamCollab(); err != nil {
		return err
	}
	if err := c.ValidateAutoApproveOutbound(); err != nil {
		return err
	}
	if err := c.ValidateAutoApprovePermissions(); err != nil {
		return err
	}
	if err := c.ValidateGroupCommandHooks(); err != nil {
		return err
	}
	if c.KnowledgeSync != nil {
		if p := strings.TrimSpace(c.KnowledgeSync.Profile); strings.HasPrefix(p, "-") {
			return errors.New("invalid knowledge_sync.profile")
		}
	}
	return nil
}

// ValidateAutoApproveOutbound enforces fail-closed invariants on opt-in outbound auto-approval rules.
func (c *Config) ValidateAutoApproveOutbound() error {
	if c == nil || c.AutoApproveOutbound == nil {
		return nil
	}
	ao := c.AutoApproveOutbound
	mode := ao.EffectiveMode()
	if mode != AutoApproveOutboundModeAllowlist && mode != AutoApproveOutboundModeBlocklist {
		return fmt.Errorf("auto_approve_outbound.mode must be allowlist or blocklist, got %q", ao.Mode)
	}
	if len(ao.Rules) > 32 {
		return errors.New("auto_approve_outbound.rules allows at most 32 rules")
	}
	for i, r := range ao.Rules {
		tool := strings.TrimSpace(r.ToolName)
		if tool == "" {
			tool = "larkx_send"
		}
		if tool != "larkx_send" {
			return fmt.Errorf("auto_approve_outbound.rules[%d].tool_name only supports larkx_send, got %q", i, r.ToolName)
		}
		cid := strings.TrimSpace(r.ChatID)
		if !reOutboundChatID.MatchString(cid) {
			return fmt.Errorf("auto_approve_outbound.rules[%d].chat_id must be an exact chat ID without wildcards", i)
		}
		for j, sub := range r.SessionTitleContains {
			s := strings.TrimSpace(sub)
			if s == "" || len(s) > 120 {
				return fmt.Errorf("auto_approve_outbound.rules[%d].session_title_contains[%d] must be 1..120 characters", i, j)
			}
		}
	}
	if mode == AutoApproveOutboundModeBlocklist {
		if len(ao.AllowedTools) > 8 {
			return errors.New("auto_approve_outbound.allowed_tools allows at most 8 tools")
		}
		if ao.Enabled && len(ao.AllowedTools) == 0 {
			return errors.New("auto_approve_outbound.allowed_tools must be non-empty when blocklist mode is enabled")
		}
		for i, rawTool := range ao.AllowedTools {
			t := strings.TrimSpace(rawTool)
			if !IsValidOutboundBlocklistTool(t) {
				return fmt.Errorf("auto_approve_outbound.allowed_tools[%d] unsupported tool %q", i, rawTool)
			}
		}
		if len(ao.BlockedUserIDs) > 64 {
			return errors.New("auto_approve_outbound.blocked_user_ids allows at most 64 entries")
		}
		for i, rawID := range ao.BlockedUserIDs {
			id := strings.TrimSpace(rawID)
			if !reOutboundChatID.MatchString(id) {
				return fmt.Errorf("auto_approve_outbound.blocked_user_ids[%d] must be an exact ID without wildcards", i)
			}
		}
		if len(ao.BlockedChatIDs) > 64 {
			return errors.New("auto_approve_outbound.blocked_chat_ids allows at most 64 entries")
		}
		for i, rawID := range ao.BlockedChatIDs {
			id := strings.TrimSpace(rawID)
			if !reOutboundChatID.MatchString(id) {
				return fmt.Errorf("auto_approve_outbound.blocked_chat_ids[%d] must be an exact ID without wildcards", i)
			}
		}
		if len(ao.BlockedNames) > 64 {
			return errors.New("auto_approve_outbound.blocked_names allows at most 64 entries")
		}
		for i, rawName := range ao.BlockedNames {
			name := strings.TrimSpace(rawName)
			if len([]rune(name)) < 2 || len([]rune(name)) > 80 {
				return fmt.Errorf("auto_approve_outbound.blocked_names[%d] must be 2..80 characters", i)
			}
		}
		if ao.Enabled && len(ao.BlockedUserIDs)+len(ao.BlockedChatIDs)+len(ao.BlockedNames) == 0 {
			return errors.New("auto_approve_outbound blocklist mode requires at least one blocked user, chat, or name")
		}
	}
	return nil
}

func dedupeTrimmedList(items []string, lower bool) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if lower {
			v = strings.ToLower(v)
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// EffectiveAutoApproveOutbound returns a normalized, deep-copied outbound auto-approval policy.
func (c *Config) EffectiveAutoApproveOutbound() AutoApproveOutboundConfig {
	if c == nil || c.AutoApproveOutbound == nil || !c.AutoApproveOutbound.Enabled {
		return AutoApproveOutboundConfig{}
	}
	ao := c.AutoApproveOutbound
	mode := ao.EffectiveMode()
	if mode == AutoApproveOutboundModeBlocklist {
		// Fail closed as a whole in blocklist mode so a malformed blocklist entry can never silently drop protection.
		if err := c.ValidateAutoApproveOutbound(); err != nil {
			return AutoApproveOutboundConfig{}
		}
		reqAt := ao.EffectiveRequireConfirmOnAt()
		return AutoApproveOutboundConfig{
			Enabled:            true,
			Mode:               AutoApproveOutboundModeBlocklist,
			AllowedTools:       dedupeTrimmedList(ao.AllowedTools, false),
			AllowMedia:         ao.AllowMedia,
			BlockedUserIDs:     dedupeTrimmedList(ao.BlockedUserIDs, false),
			BlockedChatIDs:     dedupeTrimmedList(ao.BlockedChatIDs, false),
			BlockedNames:       dedupeTrimmedList(ao.BlockedNames, true),
			RequireConfirmOnAt: &reqAt,
		}
	}
	if mode != AutoApproveOutboundModeAllowlist {
		return AutoApproveOutboundConfig{}
	}
	out := AutoApproveOutboundConfig{
		Enabled: true,
		Mode:    AutoApproveOutboundModeAllowlist,
		Rules:   make([]AutoApproveOutboundRule, 0, len(ao.Rules)),
	}
	for _, r := range ao.Rules {
		tool := strings.TrimSpace(r.ToolName)
		if tool == "" {
			tool = "larkx_send"
		}
		if tool != "larkx_send" {
			continue
		}
		cid := strings.TrimSpace(r.ChatID)
		if !reOutboundChatID.MatchString(cid) {
			continue
		}
		var filters []string
		invalidFilter := false
		for _, sub := range r.SessionTitleContains {
			s := strings.TrimSpace(sub)
			if s == "" || len(s) > 120 {
				invalidFilter = true
				break
			}
			filters = append(filters, s)
		}
		if invalidFilter {
			continue
		}
		out.Rules = append(out.Rules, AutoApproveOutboundRule{
			ToolName:             tool,
			ChatID:               cid,
			ChatName:             strings.TrimSpace(r.ChatName),
			SessionTitleContains: filters,
			AllowMedia:           r.AllowMedia,
		})
	}
	return out
}

// EffectiveAutoApproveTaskPlans returns the normalized task-plan auto-approval policy (disabled by default).
func (c *Config) EffectiveAutoApproveTaskPlans() AutoApproveTaskPlansConfig {
	if c == nil || c.AutoApproveTaskPlans == nil || !c.AutoApproveTaskPlans.Enabled {
		return AutoApproveTaskPlansConfig{}
	}
	return AutoApproveTaskPlansConfig{Enabled: true}
}

// ValidateAutoApprovePermissions enforces fail-closed invariants on local tool permission auto-approval.
func (c *Config) ValidateAutoApprovePermissions() error {
	if c == nil || c.AutoApprovePermissions == nil {
		return nil
	}
	ap := c.AutoApprovePermissions
	if len(ap.AllowedTools) > 32 {
		return errors.New("auto_approve_permissions.allowed_tools allows at most 32 tools")
	}
	for i, raw := range ap.AllowedTools {
		trimmed := strings.TrimSpace(raw)
		if !rePermissionToolToken.MatchString(trimmed) {
			return fmt.Errorf("auto_approve_permissions.allowed_tools[%d] invalid tool name %q", i, raw)
		}
		base := NormalizePermissionToolName(trimmed)
		if !rePermissionToolBase.MatchString(base) {
			return fmt.Errorf("auto_approve_permissions.allowed_tools[%d] invalid normalized tool name %q", i, raw)
		}
		if IsProtectedPermissionTool(base) {
			return fmt.Errorf("auto_approve_permissions.allowed_tools[%d] protected tool %q cannot be auto-approved here", i, raw)
		}
	}
	return nil
}

// EffectiveAutoApprovePermissions returns a normalized, deep-copied local permission auto-approval
// policy (disabled by default; fails closed if validation fails).
func (c *Config) EffectiveAutoApprovePermissions() AutoApprovePermissionsConfig {
	if c == nil || c.AutoApprovePermissions == nil || !c.AutoApprovePermissions.Enabled {
		return AutoApprovePermissionsConfig{}
	}
	if err := c.ValidateAutoApprovePermissions(); err != nil {
		return AutoApprovePermissionsConfig{}
	}
	ap := c.AutoApprovePermissions
	if len(ap.AllowedTools) == 0 {
		return AutoApprovePermissionsConfig{
			Enabled:      true,
			AllowedTools: DefaultAutoApprovePermissionTools(),
		}
	}
	seen := make(map[string]bool, len(ap.AllowedTools))
	tools := make([]string, 0, len(ap.AllowedTools))
	for _, raw := range ap.AllowedTools {
		base := NormalizePermissionToolName(raw)
		if base == "" || seen[base] {
			continue
		}
		seen[base] = true
		tools = append(tools, base)
	}
	return AutoApprovePermissionsConfig{
		Enabled:      true,
		AllowedTools: tools,
	}
}

// ValidateGroupCommandHooks enforces fail-closed invariants on dedicated group bot command hooks.
func (c *Config) ValidateGroupCommandHooks() error {
	if c == nil || len(c.GroupCommandHooks) == 0 {
		return nil
	}
	if len(c.GroupCommandHooks) > 16 {
		return errors.New("group_command_hooks allows at most 16 entries")
	}
	feedChat := ""
	if c.TeamCollab != nil {
		feedChat = strings.TrimSpace(c.TeamCollab.FeedChatID)
	}
	seenIDs := make(map[string]bool, len(c.GroupCommandHooks))
	for i, h := range c.GroupCommandHooks {
		id := strings.TrimSpace(h.ID)
		if !reGroupHookID.MatchString(id) {
			return fmt.Errorf("group_command_hooks[%d].id invalid: %q", i, h.ID)
		}
		if seenIDs[id] {
			return fmt.Errorf("group_command_hooks[%d].id duplicated: %q", i, id)
		}
		seenIDs[id] = true

		if !h.Enabled {
			continue
		}
		prof := strings.TrimSpace(h.BotProfile)
		if prof == "" || strings.HasPrefix(prof, "-") || strings.ContainsAny(prof, " \t\r\n") {
			return fmt.Errorf("group_command_hooks[%d].bot_profile invalid: %q", i, h.BotProfile)
		}
		if c.CommandBot.Enabled && strings.EqualFold(prof, strings.TrimSpace(c.CommandBot.Profile)) {
			return fmt.Errorf("group_command_hooks[%d].bot_profile %q conflicts with command_bot.profile", i, prof)
		}
		if oid := strings.TrimSpace(h.BotOpenID); oid != "" && !reGroupHookOpenID.MatchString(oid) {
			return fmt.Errorf("group_command_hooks[%d].bot_open_id invalid: %q", i, h.BotOpenID)
		}
		if len(h.AllowedChatIDs) == 0 {
			return fmt.Errorf("group_command_hooks[%d].allowed_chat_ids must be non-empty when enabled", i)
		}
		if len(h.AllowedChatIDs) > 32 {
			return fmt.Errorf("group_command_hooks[%d].allowed_chat_ids allows at most 32 chats", i)
		}
		for j, rawChat := range h.AllowedChatIDs {
			cid := strings.TrimSpace(rawChat)
			if !reGroupHookChatID.MatchString(cid) {
				return fmt.Errorf("group_command_hooks[%d].allowed_chat_ids[%d] invalid chat_id %q", i, j, rawChat)
			}
			if feedChat != "" && cid == feedChat {
				return fmt.Errorf("group_command_hooks[%d].allowed_chat_ids[%d] conflicts with team_collab.feed_chat_id", i, j)
			}
		}
		cmdRaw := strings.TrimSpace(h.Command)
		if cmdRaw == "" || strings.ContainsAny(cmdRaw, "\r\n\x00") {
			return fmt.Errorf("group_command_hooks[%d].command is required", i)
		}
		cmdPath := ExpandHome(cmdRaw)
		if !filepath.IsAbs(cmdPath) {
			return fmt.Errorf("group_command_hooks[%d].command must be an absolute path: %q", i, h.Command)
		}
		if wd := strings.TrimSpace(h.WorkDir); wd != "" {
			if strings.ContainsAny(wd, "\r\n\x00") || !filepath.IsAbs(ExpandHome(wd)) {
				return fmt.Errorf("group_command_hooks[%d].work_dir must be an absolute path: %q", i, h.WorkDir)
			}
		}
		for k, v := range h.Env {
			if !reGroupHookEnvKey.MatchString(k) {
				return fmt.Errorf("group_command_hooks[%d].env key invalid: %q", i, k)
			}
			if strings.ContainsRune(v, '\x00') {
				return fmt.Errorf("group_command_hooks[%d].env[%q] contains NUL byte", i, k)
			}
		}
		if h.TimeoutS != 0 && (h.TimeoutS < 10 || h.TimeoutS > 7200) {
			return fmt.Errorf("group_command_hooks[%d].timeout_s must be between 10 and 7200", i)
		}
		if h.MaxConcurrent != 0 && (h.MaxConcurrent < 1 || h.MaxConcurrent > 8) {
			return fmt.Errorf("group_command_hooks[%d].max_concurrent must be between 1 and 8", i)
		}
		if h.SkipOlderThanS != 0 && (h.SkipOlderThanS < 30 || h.SkipOlderThanS > 86400) {
			return fmt.Errorf("group_command_hooks[%d].skip_older_than_s must be between 30 and 86400", i)
		}
	}
	return nil
}

// EffectiveGroupCommandHooks returns normalized, deep-copied enabled group command hooks
// (fails closed to empty if validation fails).
func (c *Config) EffectiveGroupCommandHooks() []GroupCommandHookConfig {
	if c == nil || len(c.GroupCommandHooks) == 0 {
		return nil
	}
	if err := c.ValidateGroupCommandHooks(); err != nil {
		return nil
	}
	out := make([]GroupCommandHookConfig, 0, len(c.GroupCommandHooks))
	for _, h := range c.GroupCommandHooks {
		if !h.Enabled {
			continue
		}
		cp := GroupCommandHookConfig{
			ID:             strings.TrimSpace(h.ID),
			Enabled:        true,
			BotProfile:     strings.TrimSpace(h.BotProfile),
			BotOpenID:      strings.TrimSpace(h.BotOpenID),
			Command:        ExpandHome(h.Command),
			WorkDir:        ExpandHome(h.WorkDir),
			BusyReply:      strings.TrimSpace(h.BusyReply),
			ReactionEmoji:  strings.TrimSpace(h.ReactionEmoji),
			NotifyOwner:    h.NotifyOwner,
			TimeoutS:       h.TimeoutS,
			MaxConcurrent:  h.MaxConcurrent,
			SkipOlderThanS: h.SkipOlderThanS,
		}
		if cp.TimeoutS <= 0 {
			cp.TimeoutS = 1800
		}
		if cp.MaxConcurrent <= 0 {
			cp.MaxConcurrent = 4
		}
		if cp.SkipOlderThanS <= 0 {
			cp.SkipOlderThanS = 600
		}
		seenChats := make(map[string]bool, len(h.AllowedChatIDs))
		for _, rawChat := range h.AllowedChatIDs {
			cid := strings.TrimSpace(rawChat)
			if cid == "" || seenChats[cid] {
				continue
			}
			seenChats[cid] = true
			cp.AllowedChatIDs = append(cp.AllowedChatIDs, cid)
		}
		if len(h.Args) > 0 {
			cp.Args = append([]string(nil), h.Args...)
		}
		if len(h.Env) > 0 {
			cp.Env = make(map[string]string, len(h.Env))
			for k, v := range h.Env {
				cp.Env[k] = v
			}
		}
		out = append(out, cp)
	}
	return out
}

// EffectiveInboundDebounce returns the short-window coalescing duration for consecutive Lark commands.
// nil defaults to 5s; 0 explicitly disables coalescing; values above 15s are clamped to 15s.
func (c *Config) EffectiveInboundDebounce() time.Duration {
	if c == nil || c.InboundDebounceS == nil {
		return 5 * time.Second
	}
	v := *c.InboundDebounceS
	if v <= 0 {
		return 0
	}
	if v > 15 {
		v = 15
	}
	return time.Duration(v) * time.Second
}

// EffectiveKnowledgeSync resolves cloud KB sync settings with safe defaults.
func (c *Config) EffectiveKnowledgeSync() KnowledgeSyncConfig {
	en := true
	def := KnowledgeSyncConfig{
		Enabled:   &en,
		StaleDays: 90,
	}
	if c == nil || c.KnowledgeSync == nil {
		return def
	}
	ks := *c.KnowledgeSync
	if ks.Enabled == nil {
		ks.Enabled = def.Enabled
	}
	if ks.StaleDays <= 0 {
		ks.StaleDays = def.StaleDays
	} else if ks.StaleDays > 3650 {
		ks.StaleDays = 3650
	}
	ks.Profile = strings.TrimSpace(ks.Profile)
	return ks
}

// EffectiveTeamCollab resolves team collaboration settings with safe defaults.
func (c *Config) EffectiveTeamCollab() TeamCollabConfig {
	def := TeamCollabConfig{
		Enabled:        false,
		Identity:       "user",
		StaleLockHours: 48,
	}
	if c == nil || c.TeamCollab == nil {
		return def
	}
	tc := *c.TeamCollab
	tc.Profile = strings.TrimSpace(tc.Profile)
	tc.MemberName = strings.TrimSpace(tc.MemberName)
	tc.HubLabel = strings.TrimSpace(tc.HubLabel)
	tc.FeedChatID = strings.TrimSpace(tc.FeedChatID)
	tc.BaseAppToken = strings.TrimSpace(tc.BaseAppToken)
	tc.BaseURL = strings.TrimSpace(tc.BaseURL)
	tc.Tables.ActiveWork = strings.TrimSpace(tc.Tables.ActiveWork)
	tc.Tables.Pitfalls = strings.TrimSpace(tc.Tables.Pitfalls)
	tc.Tables.Releases = strings.TrimSpace(tc.Tables.Releases)
	id := strings.ToLower(strings.TrimSpace(tc.Identity))
	if id != "user" && id != "bot" {
		id = "user"
	}
	tc.Identity = id
	if tc.StaleLockHours <= 0 {
		tc.StaleLockHours = def.StaleLockHours
	} else if tc.StaleLockHours > 720 {
		tc.StaleLockHours = 720
	}
	return tc
}

// ValidateTeamCollab enforces strict isolation between the read-only team feed group and command chats.
func (c *Config) ValidateTeamCollab() error {
	if c == nil || c.TeamCollab == nil {
		return nil
	}
	tc := c.TeamCollab
	if p := strings.TrimSpace(tc.Profile); strings.HasPrefix(p, "-") {
		return errors.New("invalid_team_profile")
	}
	if feed := strings.TrimSpace(tc.FeedChatID); feed != "" {
		if !reTeamChatID.MatchString(feed) {
			return errors.New("invalid_feed_chat_id")
		}
		if strings.TrimSpace(c.OwnerChatID) == feed {
			return errors.New("feed_chat_id_conflicts_with_command_chat_ids")
		}
		for _, gid := range c.AllowedGroupIDs {
			if strings.TrimSpace(gid) == feed {
				return errors.New("feed_chat_id_conflicts_with_command_chat_ids")
			}
		}
	}
	if tok := strings.TrimSpace(tc.BaseAppToken); tok != "" {
		if !reTeamBaseToken.MatchString(tok) {
			return errors.New("invalid_base_app_token")
		}
	}
	for name, tid := range map[string]string{
		"active_work": strings.TrimSpace(tc.Tables.ActiveWork),
		"pitfalls":    strings.TrimSpace(tc.Tables.Pitfalls),
		"releases":    strings.TrimSpace(tc.Tables.Releases),
	} {
		if tid != "" && !reTeamTableID.MatchString(tid) {
			return fmt.Errorf("invalid_table_id:%s", name)
		}
	}
	return nil
}

// IsTeamFeedChat reports whether chatID matches the configured read-only team broadcast feed group.
func (c *Config) IsTeamFeedChat(chatID string) bool {
	if c == nil || c.TeamCollab == nil {
		return false
	}
	feed := strings.TrimSpace(c.TeamCollab.FeedChatID)
	return feed != "" && strings.TrimSpace(chatID) == feed
}

// DefaultDigest returns default 4-in-1 digest and 90-minute catch-up window settings.
func DefaultDigest() *DigestConfig {
	inc := true
	return &DigestConfig{
		CatchupWindowMin: 90,
		Timezone:         "Asia/Shanghai",
		IncludeWeekends:  &inc,
		Yunxiao: YunxiaoDigestConfig{
			Enabled:  false,
			APIBase:  "https://openapi-rdc.aliyuncs.com",
			TokenKey: "yunxiao_token",
		},
	}
}

// EffectiveDigest resolves digest settings with safe backward-compatible defaults.
func (c *Config) EffectiveDigest() DigestConfig {
	def := *DefaultDigest()
	if c == nil || c.Digest == nil {
		return def
	}
	d := *c.Digest
	if d.CatchupWindowMin <= 0 {
		d.CatchupWindowMin = def.CatchupWindowMin
	} else if d.CatchupWindowMin > 360 {
		d.CatchupWindowMin = 360
	}
	if strings.TrimSpace(d.Timezone) == "" {
		d.Timezone = def.Timezone
	}
	if d.IncludeWeekends == nil {
		d.IncludeWeekends = def.IncludeWeekends
	}
	if strings.TrimSpace(d.Yunxiao.APIBase) == "" {
		d.Yunxiao.APIBase = def.Yunxiao.APIBase
	}
	if strings.TrimSpace(d.Yunxiao.TokenKey) == "" {
		d.Yunxiao.TokenKey = def.Yunxiao.TokenKey
	}
	return d
}

// DefaultCodexPool returns auto-discovery Codex multi-account pool defaults.
func DefaultCodexPool() *CodexPoolConfig {
	return &CodexPoolConfig{AutoDiscover: true}
}

// EffectiveCodexPool resolves Codex multi-account pool settings safely.
func (c *Config) EffectiveCodexPool() CodexPoolConfig {
	if c == nil || c.CodexPool == nil {
		return *DefaultCodexPool()
	}
	return *c.CodexPool
}

// DefaultProviderPool returns default auto-discovery priority-ordered pool settings for one provider.
func DefaultProviderPool() *ProviderPoolConfig {
	return &ProviderPoolConfig{
		AutoDiscover: true,
		Strategy:     "priority",
	}
}

// DefaultAccountPools returns unified multi-account defaults for codex, claude, gemini, and glm.
func DefaultAccountPools() *AccountPoolsConfig {
	return &AccountPoolsConfig{
		Codex:  DefaultProviderPool(),
		Claude: DefaultProviderPool(),
		Gemini: DefaultProviderPool(),
		GLM:    DefaultProviderPool(),
	}
}

// EffectiveAccountPools resolves multi-provider account pools while staying backwards-compatible with legacy codex_pool.
func (c *Config) EffectiveAccountPools() AccountPoolsConfig {
	out := AccountPoolsConfig{
		Codex:  DefaultProviderPool(),
		Claude: DefaultProviderPool(),
		Gemini: DefaultProviderPool(),
		GLM:    DefaultProviderPool(),
	}
	if c == nil {
		return out
	}
	clonePool := func(src *ProviderPoolConfig) *ProviderPoolConfig {
		cp := *src
		if cp.Strategy != "round_robin" {
			cp.Strategy = "priority"
		}
		if len(src.Accounts) > 0 {
			cp.Accounts = append([]ProviderAccountConfig(nil), src.Accounts...)
		}
		return &cp
	}
	if c.AccountPools != nil {
		if c.AccountPools.Codex != nil {
			out.Codex = clonePool(c.AccountPools.Codex)
		}
		if c.AccountPools.Claude != nil {
			out.Claude = clonePool(c.AccountPools.Claude)
		}
		if c.AccountPools.Gemini != nil {
			out.Gemini = clonePool(c.AccountPools.Gemini)
		}
		if c.AccountPools.GLM != nil {
			out.GLM = clonePool(c.AccountPools.GLM)
		}
	}
	// Backwards compatibility: fold legacy codex_pool settings when account_pools.codex was not explicitly set.
	if c.CodexPool != nil && (c.AccountPools == nil || c.AccountPools.Codex == nil) {
		out.Codex.AutoDiscover = c.CodexPool.AutoDiscover
		for _, a := range c.CodexPool.Accounts {
			out.Codex.Accounts = append(out.Codex.Accounts, ProviderAccountConfig{
				ID:       a.ID,
				Label:    a.Label,
				Home:     a.Home,
				Priority: a.Priority,
				Enabled:  a.Enabled,
			})
		}
	}
	return out
}

// EffectiveProviderPool returns the effective ProviderPoolConfig for one canonical provider (or alias like agy).
func (c *Config) EffectiveProviderPool(provider string) ProviderPoolConfig {
	pools := c.EffectiveAccountPools()
	switch NormalizePoolProvider(provider) {
	case "codex":
		if pools.Codex != nil {
			return *pools.Codex
		}
	case "claude":
		if pools.Claude != nil {
			return *pools.Claude
		}
	case "gemini":
		if pools.Gemini != nil {
			return *pools.Gemini
		}
	case "glm":
		if pools.GLM != nil {
			return *pools.GLM
		}
	}
	return *DefaultProviderPool()
}

// SetProviderPool updates one provider pool and keeps legacy codex_pool in sync for codex.
func (c *Config) SetProviderPool(provider string, pool ProviderPoolConfig) {
	if c == nil {
		return
	}
	if pool.Strategy != "round_robin" {
		pool.Strategy = "priority"
	}
	cp := pool
	cp.Accounts = append([]ProviderAccountConfig(nil), pool.Accounts...)
	if c.AccountPools == nil {
		eff := c.EffectiveAccountPools()
		c.AccountPools = &eff
	}
	switch NormalizePoolProvider(provider) {
	case "codex":
		c.AccountPools.Codex = &cp
		legacy := CodexPoolConfig{AutoDiscover: cp.AutoDiscover}
		for _, a := range cp.Accounts {
			legacy.Accounts = append(legacy.Accounts, CodexAccountConfig{
				ID:       a.ID,
				Label:    a.Label,
				Home:     a.Home,
				Priority: a.Priority,
				Enabled:  a.Enabled,
			})
		}
		c.CodexPool = &legacy
	case "claude":
		c.AccountPools.Claude = &cp
	case "gemini":
		c.AccountPools.Gemini = &cp
	case "glm":
		c.AccountPools.GLM = &cp
	}
}

// DefaultArchive returns incremental group chat archive defaults.
func DefaultArchive() *ArchiveConfig {
	return &ArchiveConfig{
		Enabled:       true,
		IntervalMin:   10,
		RetentionDays: 90,
		IndexToKB:     true,
	}
}

// EffectiveArchive resolves incremental group archive settings safely.
func (c *Config) EffectiveArchive() ArchiveConfig {
	def := *DefaultArchive()
	if c == nil || c.Archive == nil {
		return def
	}
	a := *c.Archive
	if a.IntervalMin <= 0 {
		a.IntervalMin = def.IntervalMin
	} else if a.IntervalMin > 1440 {
		a.IntervalMin = 1440
	}
	if a.RetentionDays <= 0 {
		a.RetentionDays = def.RetentionDays
	}
	return a
}

// DefaultExecution returns safe defaults: auto-fallback to standalone CLI when Persona is offline + mid-flight handoff enabled.
func DefaultExecution() *ExecutionConfig {
	return &ExecutionConfig{
		Mode:                 "auto_fallback",
		AutoHandoff:          true,
		MaxHandoffs:          2,
		StandaloneProviders:  []string{"codex", "agy", "claude", "glm", "codebuddy"},
		StandaloneAllowWrite: false,
	}
}

// EffectiveExecution resolves execution mode, handoff limits, and standalone provider order safely.
func (c *Config) EffectiveExecution() ExecutionConfig {
	def := *DefaultExecution()
	if c == nil || c.Execution == nil {
		return def
	}
	e := *c.Execution
	switch strings.ToLower(strings.TrimSpace(e.Mode)) {
	case "persona", "auto_fallback", "standalone":
		e.Mode = strings.ToLower(strings.TrimSpace(e.Mode))
	default:
		e.Mode = def.Mode
	}
	if e.MaxHandoffs <= 0 {
		e.MaxHandoffs = def.MaxHandoffs
	} else if e.MaxHandoffs > 4 {
		e.MaxHandoffs = 4
	}
	if len(e.StandaloneProviders) == 0 {
		e.StandaloneProviders = append([]string(nil), def.StandaloneProviders...)
	}
	return e
}

func configLockPath(studioHome string) string {
	return filepath.Join(studioHome, ".config.lock")
}

// Clone returns a deep copy of Config so callers can safely read or serialize snapshots outside mutexes.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	b, err := json.Marshal(c)
	if err != nil {
		cp := *c
		return &cp
	}
	var out Config
	if err := json.Unmarshal(b, &out); err != nil {
		cp := *c
		return &cp
	}
	out.StudioHome = c.StudioHome
	return &out
}

func loadUnlocked(studioHome string) (*Config, error) {
	p := ConfigPath(studioHome)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Default(studioHome), nil
		}
		return nil, err
	}
	cfg := Default(studioHome)
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config.json: %w", err)
	}
	cfg.StudioHome = studioHome
	if len(cfg.Models.Roles) == 0 {
		cfg.Models = DefaultModels()
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Load reads config.json under a shared cross-process lock, creating defaults when absent.
func Load(studioHome string) (*Config, error) {
	if studioHome == "" {
		studioHome = DefaultHome()
	}
	// If the directory does not exist yet, return defaults without creating stray directories on pure read.
	if _, err := os.Stat(studioHome); errors.Is(err, os.ErrNotExist) {
		return Default(studioHome), nil
	}
	var cfg *Config
	err := fsatomic.WithLock(configLockPath(studioHome), false, func() error {
		var lErr error
		cfg, lErr = loadUnlocked(studioHome)
		return lErr
	})
	return cfg, err
}

func saveUnlocked(cfg *Config) (backupPath string, err error) {
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	if cfg.StudioHome == "" {
		cfg.StudioHome = DefaultHome()
	}
	if err := os.MkdirAll(cfg.StudioHome, 0o700); err != nil {
		return "", err
	}
	target := ConfigPath(cfg.StudioHome)

	if prev, readErr := os.ReadFile(target); readErr == nil && len(prev) > 0 {
		histDir := filepath.Join(cfg.StudioHome, "config-history")
		if err := os.MkdirAll(histDir, 0o700); err == nil {
			backupPath = filepath.Join(histDir, fmt.Sprintf("config-%s.json", time.Now().Format("20060102-150405")))
			_ = fsatomic.WriteFileAtomic(backupPath, prev, 0o600)
			pruneHistory(histDir, 20)
		}
	}

	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return backupPath, err
	}
	b = append(b, '\n')
	if err := fsatomic.WriteFileAtomic(target, b, 0o600); err != nil {
		return backupPath, err
	}
	return backupPath, nil
}

// Save atomically writes config.json with 0600 permissions under an exclusive cross-process lock
// and archives a rolling backup first.
func Save(cfg *Config) (backupPath string, err error) {
	if cfg == nil {
		return "", errors.New("config is nil")
	}
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	home := cfg.StudioHome
	if home == "" {
		home = DefaultHome()
		cfg.StudioHome = home
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", err
	}
	err = fsatomic.WithLock(configLockPath(home), true, func() error {
		var sErr error
		backupPath, sErr = saveUnlocked(cfg)
		return sErr
	})
	return backupPath, err
}

// Update performs a cross-process locked read-modify-write on config.json so independent writers
// (Bridge, Studio, QuotaGuard) never clobber each other's unrelated fields.
func Update(studioHome string, mutate func(cfg *Config) error) (*Config, string, error) {
	if studioHome == "" {
		studioHome = DefaultHome()
	}
	if err := os.MkdirAll(studioHome, 0o700); err != nil {
		return nil, "", err
	}
	var updated *Config
	var backupPath string
	err := fsatomic.WithLock(configLockPath(studioHome), true, func() error {
		cfg, err := loadUnlocked(studioHome)
		if err != nil {
			return err
		}
		if mutate != nil {
			if err := mutate(cfg); err != nil {
				return err
			}
		}
		cfg.StudioHome = studioHome
		bp, err := saveUnlocked(cfg)
		if err != nil {
			return err
		}
		backupPath = bp
		updated = cfg.Clone()
		return nil
	})
	return updated, backupPath, err
}

func pruneHistory(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= keep {
		return
	}
	for i := 0; i < len(entries)-keep; i++ {
		_ = os.Remove(filepath.Join(dir, entries[i].Name()))
	}
}

// Preset defines an external, privacy-clean workflow template users can import.
type Preset struct {
	Name           string              `json:"name"`
	Title          string              `json:"title"`
	Description    string              `json:"description"`
	PromptTemplate string              `json:"prompt_template"`
	Models         *ModelRoutingConfig `json:"models,omitempty"`
	Triage         *TriageConfig       `json:"triage,omitempty"`
}

// ApplyPreset merges a preset into cfg without touching user credentials or workspace paths.
func (c *Config) ApplyPreset(p Preset) {
	if p.Name != "" {
		c.PresetName = p.Name
	}
	if strings.TrimSpace(p.PromptTemplate) != "" {
		c.PromptTemplate = p.PromptTemplate
	}
	if p.Models != nil && len(p.Models.Roles) > 0 {
		c.Models = *p.Models
	}
	if p.Triage != nil {
		t := *p.Triage
		t.WatchChatIDs = c.Triage.WatchChatIDs
		c.Triage = t
	}
}
