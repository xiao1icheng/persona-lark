package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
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
	Mode              string      `json:"mode"` // auto | agy | codex
	AutoFallbackFree  bool        `json:"auto_fallback_free"`
	FallbackThreshold int         `json:"fallback_threshold_pct"`
	Roles             []RoleModel `json:"roles"`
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

// NotificationsConfig controls message receipts, periodic multi-task progress cards,
// anomaly/approval reminders, and same-workspace write serialization.
type NotificationsConfig struct {
	ReactionReceipt     bool   `json:"reaction_receipt"`
	ReactionEmoji       string `json:"reaction_emoji,omitempty"`
	ProgressIntervalMin int    `json:"progress_interval_min"` // 0 disables periodic card; default 10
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
		ProgressIntervalMin: 10,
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
	if n.ProgressIntervalMin < 0 {
		n.ProgressIntervalMin = 0
	} else if n.ProgressIntervalMin > 120 {
		n.ProgressIntervalMin = 120
	}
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
	AllowGroupAt     bool              `json:"allow_group_at,omitempty"`
	AllowedGroupIDs  []string          `json:"allowed_group_ids,omitempty"`

	CommandBot BotConfig `json:"command_bot"`
	DigestBot  BotConfig `json:"digest_bot"`

	Models        ModelRoutingConfig   `json:"models"`
	Knowledge     []KnowledgeSource    `json:"knowledge"`
	Triage        TriageConfig         `json:"triage"`
	Backup        BackupConfig         `json:"backup"`
	Notifications *NotificationsConfig `json:"notifications,omitempty"`

	PromptTemplate string `json:"prompt_template"`
	PresetName     string `json:"preset_name,omitempty"`
}

// DefaultHome returns ~/.persona-lark-studio or PERSONA_LARK_STUDIO_HOME if set.
func DefaultHome() string {
	if env := strings.TrimSpace(os.Getenv("PERSONA_LARK_STUDIO_HOME")); env != "" {
		return ExpandHome(env)
	}
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return ".persona-lark-studio"
	}
	return filepath.Join(h, ".persona-lark-studio")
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
			MorningTime:     "09:00",
			EveningTime:     "20:00",
			WeeklyDay:       "Friday",
			RequireApproval: true,
		},
		Backup: BackupConfig{
			Enabled:   true,
			Schedule:  "03:30",
			KeepDays:  14,
			BackupDir: filepath.Join(studioHome, "backups"),
		},
		Notifications:  DefaultNotifications(),
		PromptTemplate: "这是通过飞书指挥 Bot 下发的任务。请先给出结论，内容简洁适合手机阅读；凡涉及对外发消息、生产写操作、合并主干或删除数据，必须通过交互确认卡征得确认后再执行。",
		PresetName:     "personal-minimal",
	}
}

// DefaultModels returns the 9-role single-source-of-truth model routing matrix.
func DefaultModels() ModelRoutingConfig {
	return ModelRoutingConfig{
		Mode:              "auto",
		AutoFallbackFree:  true,
		FallbackThreshold: 15,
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
	if c.DrainTimeoutS < 5 || c.DrainTimeoutS > 600 {
		return errors.New("drain_timeout_s must be between 5 and 600")
	}
	if c.TurnTimeoutS < 30 || c.TurnTimeoutS > 7200 {
		return errors.New("turn_timeout_s must be between 30 and 7200")
	}
	if c.PollIntervalS <= 0 || c.PollIntervalS > 30 {
		return errors.New("poll_interval_s must be between 0 and 30")
	}
	switch c.Models.Mode {
	case "auto", "agy", "codex":
	default:
		return fmt.Errorf("invalid model routing mode: %q", c.Models.Mode)
	}
	if c.CommandBot.Enabled && c.DigestBot.Enabled &&
		c.CommandBot.AppID != "" && c.DigestBot.AppID != "" &&
		c.CommandBot.AppID == c.DigestBot.AppID {
		return errors.New("双 Bot 读写分轨要求指挥 Bot 与只读日报 Bot 使用不同的 AppID")
	}
	return nil
}

// Load reads config.json, creating defaults when absent.
func Load(studioHome string) (*Config, error) {
	if studioHome == "" {
		studioHome = DefaultHome()
	}
	p := ConfigPath(studioHome)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg := Default(studioHome)
			return cfg, nil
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

// Save atomically writes config.json with 0600 permissions and archives a rolling backup first.
func Save(cfg *Config) (backupPath string, err error) {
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
			_ = os.WriteFile(backupPath, prev, 0o600)
			pruneHistory(histDir, 20)
		}
	}

	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return backupPath, err
	}
	b = append(b, '\n')
	tmp := target + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return backupPath, err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return backupPath, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return backupPath, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return backupPath, err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, target); err != nil {
		return backupPath, err
	}
	return backupPath, nil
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
