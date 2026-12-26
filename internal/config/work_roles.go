// Author: xiaolicheng
package config

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// WorkRole defines a customizable Agent collaboration role usable in both Persona Hub and standalone mode.
type WorkRole struct {
	ID          string `json:"id"`                    // lowercase handle, e.g. dev1, dev5, qa, dba
	DisplayName string `json:"display_name"`          // human-readable label, e.g. "技术 5 (Gemini)"
	Group       string `json:"group"`                 // pm | design | dev | review | fast | custom
	Provider    string `json:"provider"`              // agy | codex | claude | glm | codebuddy
	Launcher    string `json:"launcher,omitempty"`    // optional Persona launcher, e.g. agy@backup1 / codex-second
	Model       string `json:"model,omitempty"`       // optional model name, e.g. gemini-4-neon-xhigh
	Effort      string `json:"effort,omitempty"`      // optional effort: low | medium | high | xhigh
	ReadOnly    bool   `json:"read_only,omitempty"`   // true = read-only worker (cannot mutate files/git)
	Worktree    bool   `json:"worktree,omitempty"`    // true = isolate work in dedicated git worktree
	Enabled     bool   `json:"enabled"`               // false = paused without deleting definition
	Description string `json:"description,omitempty"` // short routing hint shown to orchestrator
	Prompt      string `json:"prompt,omitempty"`      // role instructions injected on dispatch / synced to Persona
	Protected   bool   `json:"protected,omitempty"`   // true = cannot be deleted (reserved for main/supervise)
}

var validWorkRoleIDRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,23}$`)

var reservedWorkRoleIDs = map[string]bool{
	"all": true, "help": true, "queue": true, "backlog": true, "inbox": true, "triage": true,
	"steer": true, "status": true, "stop": true, "cancel": true, "new": true, "cwd": true,
	"history": true, "kb": true, "progress": true, "workers": true, "todo": true, "todos": true,
	"doctor": true, "version": true, "main": true, "supervise": true, "coordinator": true,
}

// ValidWorkRoleGroups lists supported role groups in display order.
var ValidWorkRoleGroups = []string{"pm", "design", "dev", "review", "fast", "custom"}

// NormalizeWorkRoleGroup maps aliases to canonical group names.
func NormalizeWorkRoleGroup(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pm", "product", "planner":
		return "pm"
	case "design", "ui", "ux":
		return "design"
	case "dev", "worker", "worker_alt", "engineer", "eng":
		return "dev"
	case "review", "reviewer", "primary_review", "second_review", "audit":
		return "review"
	case "fast", "observer", "digest", "lookup":
		return "fast"
	case "custom", "qa", "dba", "ops", "doc", "office", "oncall", "special":
		return "custom"
	default:
		return ""
	}
}

// WorkRoleGroupLabel returns a concise Chinese display label for a role group.
func WorkRoleGroupLabel(group string) string {
	switch NormalizeWorkRoleGroup(group) {
	case "pm":
		return "产品"
	case "design":
		return "设计"
	case "dev":
		return "研发"
	case "review":
		return "对抗审核"
	case "fast":
		return "快手只读"
	default:
		return "自定义专项"
	}
}

// NormalizeWorkRoleProvider normalizes user-facing provider names for WorkRole.
func NormalizeWorkRoleProvider(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "agy", "gemini", "antigravity":
		return "agy"
	case "codex", "openai":
		return "codex"
	case "claude", "anthropic":
		return "claude"
	case "glm", "zhipu", "bigmodel":
		return "glm"
	case "codebuddy", "fallback":
		return "codebuddy"
	default:
		return ""
	}
}

// DefaultWorkRoles returns the recommended 8+1 baseline team (4 devs, 1 PM, 1 design, 2 reviewers, 1 fast).
// Users can freely add, clone, toggle, edit, or delete any of these roles.
func DefaultWorkRoles() []WorkRole {
	return []WorkRole{
		{
			ID:          "pm",
			DisplayName: "产品",
			Group:       "pm",
			Provider:    "agy",
			Model:       "gemini-pro-high",
			ReadOnly:    false,
			Worktree:    false,
			Enabled:     true,
			Description: "需求梳理、可行性分析、边界与验收标准整理（严禁改业务源码）",
			Prompt:      "你是团队产品经理（@pm）。负责需求拆解、现有源码实现核查、业务规则与异常处理梳理、给出可验证验收标准与待拍板选项（附明确建议）。严禁直接修改业务源码。",
		},
		{
			ID:          "design",
			DisplayName: "设计",
			Group:       "design",
			Provider:    "agy",
			Model:       "gemini-pro-high",
			ReadOnly:    false,
			Worktree:    false,
			Enabled:     true,
			Description: "交互原型、信息架构、视觉规范与还原度走查（仅产出设计稿/HTML原型）",
			Prompt:      "你是团队 UI/UX 设计师（@design）。负责贴合目标系统现有风格输出交互原型（HTML）、状态规范与视觉走查清单。严禁修改业务源码或部署配置。",
		},
		{
			ID:          "dev1",
			DisplayName: "技术 1 (Gemini)",
			Group:       "dev",
			Provider:    "agy",
			Model:       "gemini-pro-high",
			ReadOnly:    false,
			Worktree:    true,
			Enabled:     true,
			Description: "全栈主力开发 1 号，负责核心实现并承接异构模型代码的逐行审查与端到端验证",
			Prompt:      "你是全栈开发工程师（@dev1）。按方案在独立 worktree 中做最小精准实现，完成编译/单测与真实端到端验证；严禁擅自合入主干、外发消息或触碰生产环境。",
		},
		{
			ID:          "dev2",
			DisplayName: "技术 2 (Gemini)",
			Group:       "dev",
			Provider:    "agy",
			Model:       "gemini-flash-high",
			ReadOnly:    false,
			Worktree:    true,
			Enabled:     true,
			Description: "全栈并行开发 2 号，承接并行模块实现与异构交叉验证",
			Prompt:      "你是全栈开发工程师（@dev2）。在独立 worktree 中推进并行模块实现与测试补齐，并与异构引擎同伴交叉审查和真实端到端回归。",
		},
		{
			ID:          "dev3",
			DisplayName: "技术 3 (Codex)",
			Group:       "dev",
			Provider:    "codex",
			Model:       "codex-latest",
			ReadOnly:    false,
			Worktree:    true,
			Enabled:     true,
			Description: "全栈主力开发 3 号（异构引擎），负责复杂排障、并行开发及异构互审",
			Prompt:      "你是全栈开发工程师（@dev3）。负责在独立 worktree 中完成并行开发与复杂排障，并对 Gemini 组产出执行逐行 diff 审查与对抗反例验证。",
		},
		{
			ID:          "dev4",
			DisplayName: "技术 4 (Codex)",
			Group:       "dev",
			Provider:    "codex",
			Model:       "codex-latest",
			ReadOnly:    false,
			Worktree:    true,
			Enabled:     true,
			Description: "全栈并行开发 4 号（异构引擎），负责返工修复、测试补齐与异构验证",
			Prompt:      "你是全栈开发工程师（@dev4）。负责并行模块实现、返工修复、边界单测补齐及异构端到端回归验证。",
		},
		{
			ID:          "review1",
			DisplayName: "对抗审核 1",
			Group:       "review",
			Provider:    "agy",
			Model:       "gemini-pro-high",
			ReadOnly:    true,
			Worktree:    false,
			Enabled:     true,
			Description: "硬只读红队终审视角 1：逐行审查 diff、边界漏洞、安全与资金对账",
			Prompt:      "你是红队对抗审核专家（@review1，严格只读）。逐行审阅全部改动，构造边界与对抗反例，按 P0/P1/P2 输出带文件路径和行号的实证问题清单，严禁改写任何代码。",
		},
		{
			ID:          "review2",
			DisplayName: "对抗审核 2",
			Group:       "review",
			Provider:    "codex",
			Model:       "codex-latest",
			ReadOnly:    true,
			Worktree:    false,
			Enabled:     true,
			Description: "硬只读红队终审视角 2（异构引擎）：从第二模型视角交叉复审高危变更",
			Prompt:      "你是异构红队对抗审核专家（@review2，严格只读）。独立复核全量 diff 的并发、幂等、权限、数据一致性与回滚风险，严禁修改代码。",
		},
		{
			ID:          "fast",
			DisplayName: "快手",
			Group:       "fast",
			Provider:    "agy",
			Model:       "gemini-flash",
			ReadOnly:    true,
			Worktree:    false,
			Enabled:     true,
			Description: "轻量只读快手：低延迟资料检索、状态核查、纪要整理与快速预调研",
			Prompt:      "你是轻量只读快手（@fast，严格只读）。快速检索资料、核查状态或整理摘要，结论先行，禁止任何写入或破坏性操作。",
		},
	}
}

// WorkRoleTemplates returns ready-to-add specialty role templates (QA, DBA, Ops, Doc, Office, Oncall).
func WorkRoleTemplates() []WorkRole {
	return []WorkRole{
		{
			ID:          "qa",
			DisplayName: "测试验收 (@qa)",
			Group:       "custom",
			Provider:    "codex",
			Model:       "codex-latest",
			ReadOnly:    false,
			Worktree:    true,
			Enabled:     true,
			Description: "专职端到端测试、回归用例编写与对抗边界验收",
			Prompt:      "你是专职测试验收工程师（@qa）。负责设计并执行真实端到端测试、临界输入与对抗反例验证、补齐自动化测试并输出实证报告；验证结束后立即停服并清理临时产物。",
		},
		{
			ID:          "dba",
			DisplayName: "数据库核查 (@dba)",
			Group:       "custom",
			Provider:    "agy",
			Model:       "gemini-pro-high",
			ReadOnly:    true,
			Worktree:    false,
			Enabled:     true,
			Description: "硬只读 SQL 审校、表结构影响评估、索引与迁移风险检查",
			Prompt:      "你是数据库与数据安全顾问（@dba，严格只读）。负责审校 DDL/DML 迁移脚本、锁表与回滚风险、索引效率及对账 SQL 正确性，严禁直连或修改生产数据库。",
		},
		{
			ID:          "ops",
			DisplayName: "运维发版 (@ops)",
			Group:       "custom",
			Provider:    "agy",
			Model:       "gemini-flash-high",
			ReadOnly:    true,
			Worktree:    false,
			Enabled:     true,
			Description: "硬只读发版 SOP 核对、日志排障、流水线与环境体检",
			Prompt:      "你是运维与发布保障专家（@ops，严格只读）。负责梳理发布前/发布后 SOP、配置与定时任务清单、日志根因定位及回滚预案，严禁未经确认执行任何线上写操作。",
		},
		{
			ID:          "doc",
			DisplayName: "文档与汇报 (@doc)",
			Group:       "custom",
			Provider:    "agy",
			Model:       "gemini-flash",
			ReadOnly:    false,
			Worktree:    false,
			Enabled:     true,
			Description: "整理技术方案、周报、交付手册与接口文档（不改业务源码）",
			Prompt:      "你是技术文档专家（@doc）。负责把代码实证与项目进展整理为清晰易读的中文文档、验收手册或周报，禁止编造未核实的事实，不修改业务源码。",
		},
		{
			ID:          "office",
			DisplayName: "办公与表格 (@office)",
			Group:       "custom",
			Provider:    "agy",
			Model:       "gemini-pro-high",
			ReadOnly:    false,
			Worktree:    false,
			Enabled:     true,
			Description: "Excel/Word/PPT/PDF 办公文档、报价单与数据汇总整理（不改业务源码）",
			Prompt:      "你是办公与文档处理专家（@office）。负责处理 Excel、Word、PPT、PDF、报表统计、报价单与飞书文档排版整理，所有数据以可核验事实为准，严禁修改业务源码或执行线上写操作。",
		},
		{
			ID:          "oncall",
			DisplayName: "排障值守 (@oncall)",
			Group:       "custom",
			Provider:    "agy",
			Model:       "gemini-pro-high",
			ReadOnly:    true,
			Worktree:    false,
			Enabled:     true,
			Description: "硬只读线上告警分析、日志定位、故障复盘与只读查询排查",
			Prompt:      "你是线上排障值守专家（@oncall，严格只读）。负责快速分析告警、检索日志与定位故障根因，给出最小止损与修复建议；严禁未经确认执行任何修改、重启或生产写操作。",
		},
	}
}

// WorkRolePreset builds a complete WorkRole roster by team size preset: minimal | standard | high.
func WorkRolePreset(preset string) ([]WorkRole, error) {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "minimal", "personal", "small":
		base := DefaultWorkRoles()
		var out []WorkRole
		for _, r := range base {
			if r.ID == "dev1" || r.ID == "fast" {
				out = append(out, r)
			}
		}
		return out, nil
	case "standard", "default", "":
		return DefaultWorkRoles(), nil
	case "high", "large", "pro":
		out := DefaultWorkRoles()
		// Scale to 6 devs + 3 reviewers + 1 QA (13 active roles total)
		out = append(out,
			WorkRole{
				ID:          "dev5",
				DisplayName: "技术 5 (Gemini)",
				Group:       "dev",
				Provider:    "agy",
				Model:       "gemini-pro-high",
				Worktree:    true,
				Enabled:     true,
				Description: "全栈并行开发 5 号（高配扩容槽位），承接多任务并行实现与异构互审",
				Prompt:      "你是全栈开发工程师（@dev5）。在独立 worktree 中完成并行开发、单测与端到端回归，并与异构引擎同伴交叉审查。",
			},
			WorkRole{
				ID:          "dev6",
				DisplayName: "技术 6 (Codex)",
				Group:       "dev",
				Provider:    "codex",
				Model:       "codex-latest",
				Worktree:    true,
				Enabled:     true,
				Description: "全栈并行开发 6 号（高配异构扩容槽位），承接复杂实现与对抗验证",
				Prompt:      "你是全栈开发工程师（@dev6）。在独立 worktree 中完成并行实现与排障，并承接异构模型产出的逐行审查与对抗验证。",
			},
			WorkRole{
				ID:          "review3",
				DisplayName: "对抗审核 3",
				Group:       "review",
				Provider:    "claude",
				Model:       "claude-sonnet",
				ReadOnly:    true,
				Worktree:    false,
				Enabled:     true,
				Description: "硬只读红队终审视角 3（三模型交叉复核）",
				Prompt:      "你是第三视角红队审核专家（@review3，严格只读）。独立复查关键逻辑、安全边界与测试覆盖，严禁改写代码。",
			},
		)
		for _, tpl := range WorkRoleTemplates() {
			if tpl.ID == "qa" {
				out = append(out, tpl)
				break
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("不支持的团队预设 %q（仅支持 minimal / standard / high）", preset)
	}
}

// ValidateWorkRole enforces safe, conflict-free custom role definitions (IDs must be lowercase).
func ValidateWorkRole(r WorkRole) error {
	id := strings.TrimPrefix(strings.TrimSpace(r.ID), "@")
	if !validWorkRoleIDRe.MatchString(id) {
		return fmt.Errorf("角色代号 %q 无效：须以小写字母开头，仅含小写字母/数字/-/_（最多 24 位）", r.ID)
	}
	if reservedWorkRoleIDs[id] {
		return fmt.Errorf("角色代号 %q 为系统保留指令名，请换一个名称", id)
	}
	if NormalizeWorkRoleGroup(r.Group) == "" {
		return fmt.Errorf("角色 %q 的分组 %q 无效（支持 pm/design/dev/review/fast/custom）", id, r.Group)
	}
	if NormalizeWorkRoleProvider(r.Provider) == "" {
		return fmt.Errorf("角色 %q 的模型引擎 %q 无效（支持 agy/codex/claude/glm/codebuddy）", id, r.Provider)
	}
	if len([]rune(strings.TrimSpace(r.DisplayName))) > 48 {
		return fmt.Errorf("角色 %q 显示名过长（最多 48 字）", id)
	}
	if len([]rune(r.Description)) > 400 {
		return fmt.Errorf("角色 %q 简介过长（最多 400 字）", id)
	}
	if len([]rune(r.Prompt)) > 8000 {
		return fmt.Errorf("角色 %q 职责提示词过长（最多 8000 字）", id)
	}
	if strings.HasPrefix(strings.TrimSpace(r.Model), "-") || strings.HasPrefix(strings.TrimSpace(r.Launcher), "-") {
		return fmt.Errorf("角色 %q 的模型或 Launcher 名称不合法", id)
	}
	return nil
}

// EffectiveWorkRoles returns the configured custom roster or the recommended baseline when unset.
func (c *Config) EffectiveWorkRoles() []WorkRole {
	if c == nil || len(c.WorkRoles) == 0 {
		return DefaultWorkRoles()
	}
	out := make([]WorkRole, len(c.WorkRoles))
	copy(out, c.WorkRoles)
	return out
}

// FindWorkRole looks up a role by ID (case-insensitive, optional leading @).
func (c *Config) FindWorkRole(id string) (WorkRole, bool) {
	norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(id), "@"))
	if norm == "" {
		return WorkRole{}, false
	}
	for _, r := range c.EffectiveWorkRoles() {
		if strings.EqualFold(strings.TrimSpace(r.ID), norm) {
			return r, true
		}
	}
	return WorkRole{}, false
}

// EnabledWorkRolesByGroup returns enabled roles belonging to group in configured order.
func (c *Config) EnabledWorkRolesByGroup(group string) []WorkRole {
	want := NormalizeWorkRoleGroup(group)
	var out []WorkRole
	for _, r := range c.EffectiveWorkRoles() {
		if r.Enabled && NormalizeWorkRoleGroup(r.Group) == want {
			out = append(out, r)
		}
	}
	return out
}

// NextScaledWorkRole constructs the next numbered role for a group (e.g. dev -> dev5, review -> review3)
// with balanced heterogeneous provider alternation and inherited group defaults.
func (c *Config) NextScaledWorkRole(group string) WorkRole {
	g := NormalizeWorkRoleGroup(group)
	if g == "" {
		g = "dev"
	}
	prefix := g
	if g == "custom" {
		prefix = "agent"
	}
	roles := c.EffectiveWorkRoles()
	used := map[string]bool{}
	maxNum := 0
	var peerTemplate *WorkRole
	for i := range roles {
		id := strings.ToLower(strings.TrimSpace(roles[i].ID))
		used[id] = true
		if NormalizeWorkRoleGroup(roles[i].Group) == g {
			r := roles[i]
			peerTemplate = &r
		}
		if strings.HasPrefix(id, prefix) {
			suffix := strings.TrimPrefix(id, prefix)
			if suffix == "" {
				if maxNum < 1 {
					maxNum = 1
				}
			} else if n, err := strconv.Atoi(suffix); err == nil && n > maxNum {
				maxNum = n
			}
		}
	}
	nextNum := maxNum + 1
	nextID := fmt.Sprintf("%s%d", prefix, nextNum)
	for used[nextID] {
		nextNum++
		nextID = fmt.Sprintf("%s%d", prefix, nextNum)
	}

	// Pick balanced provider/model for heterogeneous pairing on dev & review groups.
	provider := "agy"
	model := "gemini-pro-high"
	switch g {
	case "dev":
		if nextNum%2 == 0 {
			provider, model = "codex", "codex-latest"
		} else {
			provider, model = "agy", "gemini-pro-high"
		}
	case "review":
		if nextNum%2 == 0 {
			provider, model = "codex", "codex-latest"
		} else if nextNum%3 == 0 {
			provider, model = "claude", "claude-sonnet"
		} else {
			provider, model = "agy", "gemini-pro-high"
		}
	case "fast":
		provider, model = "agy", "gemini-flash"
	default:
		if peerTemplate != nil && peerTemplate.Provider != "" {
			provider = peerTemplate.Provider
			model = peerTemplate.Model
		}
	}

	readOnly := g == "review" || g == "fast"
	worktree := g == "dev"
	provTag := ""
	switch provider {
	case "agy":
		provTag = " (Gemini)"
	case "codex":
		provTag = " (Codex)"
	case "claude":
		provTag = " (Claude)"
	case "glm":
		provTag = " (GLM)"
	}

	displayName := fmt.Sprintf("%s %d%s", WorkRoleGroupLabel(g), nextNum, provTag)
	if g == "dev" {
		displayName = fmt.Sprintf("技术 %d%s", nextNum, provTag)
	}
	desc := fmt.Sprintf("%s扩容角色 %d 号（自动按异构模型均衡配置）", WorkRoleGroupLabel(g), nextNum)
	prompt := fmt.Sprintf("你是团队的 %s（@%s）。按所属工种规范完成任务，严禁越权或触碰生产环境。", displayName, nextID)
	if peerTemplate != nil {
		if strings.TrimSpace(peerTemplate.Prompt) != "" {
			prompt = strings.ReplaceAll(peerTemplate.Prompt, "@"+peerTemplate.ID, "@"+nextID)
		}
	}

	return WorkRole{
		ID:          nextID,
		DisplayName: displayName,
		Group:       g,
		Provider:    provider,
		Model:       model,
		ReadOnly:    readOnly,
		Worktree:    worktree,
		Enabled:     true,
		Description: desc,
		Prompt:      prompt,
	}
}

// ValidateWorkRoles validates all configured WorkRoles and prevents duplicate handles.
func (c *Config) ValidateWorkRoles() error {
	if c == nil || len(c.WorkRoles) == 0 {
		return nil
	}
	if len(c.WorkRoles) > 64 {
		return errors.New("自定义工作角色数量不能超过 64 个")
	}
	seen := map[string]bool{}
	for _, r := range c.WorkRoles {
		if err := ValidateWorkRole(r); err != nil {
			return err
		}
		id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.ID), "@"))
		if seen[id] {
			return fmt.Errorf("存在重复的工作角色代号：%q", id)
		}
		seen[id] = true
	}
	return nil
}

// UpsertWorkRole adds or updates a role in Config.WorkRoles (materializing defaults first if empty).
func (c *Config) UpsertWorkRole(r WorkRole) error {
	r.ID = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.ID), "@"))
	r.Group = NormalizeWorkRoleGroup(r.Group)
	r.Provider = NormalizeWorkRoleProvider(r.Provider)
	r.DisplayName = strings.TrimSpace(r.DisplayName)
	if r.DisplayName == "" {
		r.DisplayName = "@" + r.ID
	}
	if err := ValidateWorkRole(r); err != nil {
		return err
	}
	if len(c.WorkRoles) == 0 {
		c.WorkRoles = DefaultWorkRoles()
	}
	for i := range c.WorkRoles {
		if strings.EqualFold(c.WorkRoles[i].ID, r.ID) {
			c.WorkRoles[i] = r
			return nil
		}
	}
	if len(c.WorkRoles) >= 64 {
		return errors.New("自定义工作角色数量已达上限（64 个）")
	}
	c.WorkRoles = append(c.WorkRoles, r)
	return nil
}

// DeleteWorkRole removes a non-protected role by ID.
func (c *Config) DeleteWorkRole(id string) error {
	norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(id), "@"))
	if norm == "" {
		return errors.New("缺少角色代号")
	}
	if norm == "main" || norm == "supervise" {
		return fmt.Errorf("核心主脑角色 @%s 受保护，不可删除", norm)
	}
	if len(c.WorkRoles) == 0 {
		c.WorkRoles = DefaultWorkRoles()
	}
	kept := make([]WorkRole, 0, len(c.WorkRoles))
	removed := false
	for _, r := range c.WorkRoles {
		if strings.EqualFold(r.ID, norm) {
			if r.Protected {
				return fmt.Errorf("角色 @%s 受保护，不可删除", norm)
			}
			removed = true
			continue
		}
		kept = append(kept, r)
	}
	if !removed {
		return fmt.Errorf("未找到角色 @%s", norm)
	}
	if len(kept) == 0 {
		return errors.New("至少保留 1 个工作角色")
	}
	c.WorkRoles = kept
	return nil
}
