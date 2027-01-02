// Author: xiaolicheng
package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/xiao1icheng/persona-lark/internal/accountpool"
	"github.com/xiao1icheng/persona-lark/internal/config"
	"github.com/xiao1icheng/persona-lark/internal/models"
	"github.com/xiao1icheng/persona-lark/internal/persona"
	"github.com/xiao1icheng/persona-lark/internal/prompts"
	"github.com/xiao1icheng/persona-lark/internal/redact"
	"github.com/xiao1icheng/persona-lark/internal/standalone"
	"github.com/xiao1icheng/persona-lark/internal/store"
)

// MultiAccountPersonaAPI is an optional PersonaAPI capability for discovering
// same-family backup launchers registered in Persona Hub (e.g. agy@backup1, agy-2, codex-2, claude-2, glm-2).
type MultiAccountPersonaAPI interface {
	ListLaunchers(ctx context.Context) ([]persona.LauncherInfo, error)
	GetUsageAccounts(ctx context.Context) ([]persona.UsageAccount, error)
}

// AgyProfilesPersonaAPI is an optional PersonaAPI capability for verifying whether
// Persona native agy@<id> profiles are enabled and signed in before routing traffic to them.
type AgyProfilesPersonaAPI interface {
	Assistant(ctx context.Context) (*persona.AssistantInfo, error)
	ListAgyProfiles(ctx context.Context, machineID string) ([]persona.AgyProfileInfo, error)
}

// StandaloneExecutor abstracts the lightweight zero-Persona CLI runner for automatic fallback & standalone mode.
type StandaloneExecutor interface {
	Run(ctx context.Context, req standalone.RunRequest, onChunk func(string), onStep func(string)) (standalone.RunResult, error)
}

var retryableHTTPCode = regexp.MustCompile(`\b(429|502|503|504)\b`)

// IsRecoverableQuotaOrProviderError identifies mid-flight quota/rate-limit/provider outage failures
// that warrant automatic cross-engine handoff (never matching owner cancels or normal responses).
func IsRecoverableQuotaOrProviderError(status, text string, err error) (bool, string) {
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return false, ""
		}
		if kind, _ := persona.ClassifyError(err); kind == persona.ErrKindCanceled {
			return false, ""
		}
	}
	// An idle session can return a provider diagnostic as a normal assistant item.
	diagnostic := err != nil || status == "error" || standalone.IsAPIError(text)
	if !diagnostic && len(text) >= 900 {
		return false, ""
	}
	if err != nil {
		text = err.Error() + " " + text
	}
	low := strings.TrimPrefix(strings.TrimSpace(strings.TrimLeft(strings.ToLower(strings.TrimSpace(text)), "⚠️")), "http ")
	// A normal answer may quote an error or include a ticket number like 1504.
	if loc := retryableHTTPCode.FindStringIndex(low); loc != nil && (diagnostic || loc[0] == 0) {
		return true, "上游请求失败（HTTP " + low[loc[0]:loc[1]] + "）"
	}
	patterns := []struct {
		kw     string
		reason string
	}{
		{"rate limit", "上游触发速率限制（rate limit）"},
		{"rate_limit", "上游触发速率限制（rate_limit）"},
		{"insufficient_quota", "模型配额不足（insufficient_quota）"},
		{"individual quota reached", "个人模型配额已用完"},
		{"quota reached", "模型配额已用完"},
		{"quota exhausted", "模型配额已用完"},
		{"usage_limit", "账号触发用量上限（usage_limit）"},
		{"quota exceeded", "模型配额已耗尽（quota exceeded）"},
		{"usage limit", "账号触发用量上限（usage limit）"},
		{"credit balance", "模型额度不足"},
		{"额度不足", "模型配额不足"},
		{"配额已用完", "模型配额已用完"},
		{"配额耗尽", "模型配额耗尽"},
		{"overloaded", "上游模型过载（overloaded）"},
		{"capacity limit", "上游算力容量受限"},
		{"model unavailable", "目标模型暂不可用"},
	}
	for _, p := range patterns {
		if (diagnostic && strings.Contains(low, p.kw)) || strings.HasPrefix(low, p.kw) {
			return true, p.reason
		}
	}
	return false, ""
}

// IsPersonaInDoubtError returns true when Persona Hub returned assistant_in_doubt,
// meaning the Hub itself is online and received the request, but the local RPC channel
// timed out mid-flight so the message may already have been delivered.
func IsPersonaInDoubtError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if persona.ErrorCode(err) == "assistant_in_doubt" {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "assistant_in_doubt")
}

// IsPersonaHardOfflineError returns true only when Persona Hub or its assistant manager
// is genuinely offline/unreachable (not merely experiencing transient timeout/502 load).
func IsPersonaHardOfflineError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if kind, _ := persona.ClassifyError(err); kind == persona.ErrKindCanceled {
		return false
	} else if persona.ErrorCode(err) == "assistant_offline" {
		return true
	} else if kind == persona.ErrKindNetwork {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, kw := range []string{
		"connection refused", "dial tcp", "no such host",
		"persona unavailable", "hub offline", "assistant_offline",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// IsPersonaTransientBusyError returns true for transient timeout/502/503/504/in-doubt errors
// that commonly occur when the local machine is heavily loaded while Persona Hub is still alive.
func IsPersonaTransientBusyError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || IsPersonaHardOfflineError(err) {
		return false
	}
	if IsPersonaInDoubtError(err) || persona.ErrorCode(err) == "timeout" {
		return true
	}
	if kind, code := persona.ClassifyError(err); kind == persona.ErrKindCanceled {
		return false
	} else if kind == persona.ErrKindTimeout || code == 502 || code == 503 || code == 504 {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, kw := range []string{
		"timeout", "deadline exceeded", "502", "503", "504",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

// IsPersonaUnavailableError returns true when Persona Hub itself is unreachable or offline.
// Active caller cancellation (context.Canceled) is NEVER treated as Persona unavailability.
func IsPersonaUnavailableError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if IsPersonaHardOfflineError(err) {
		return true
	}
	if IsPersonaInDoubtError(err) {
		return false
	}
	if kind, code := persona.ClassifyError(err); kind == persona.ErrKindCanceled {
		return false
	} else if kind == persona.ErrKindNetwork || kind == persona.ErrKindTimeout || code == 502 || code == 503 || code == 504 {
		return true
	}
	low := strings.ToLower(err.Error())
	for _, kw := range []string{
		"connection refused", "dial tcp", "no such host", "eof",
		"timeout", "deadline exceeded", "502", "503", "504",
		"persona unavailable", "hub offline",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func (e *Engine) probePersonaHubAlive(ctx context.Context) (alive bool, checked bool) {
	hc, ok := e.persona.(HealthCheckPersonaAPI)
	if !ok || hc == nil {
		return false, false
	}
	pctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	info, err := hc.Health(pctx)
	if err == nil && info != nil && info.OK {
		return true, true
	}
	return false, true
}

func (e *Engine) effectiveBusyRetryBackoffs() []time.Duration {
	if len(e.busyRetryBackoffs) > 0 {
		return e.busyRetryBackoffs
	}
	return []time.Duration{5 * time.Second, 10 * time.Second}
}

func (e *Engine) confirmExistingTurnDelivered(ctx context.Context, machineID, sessionID string, prevSeq int, wasBusyBefore bool) bool {
	if e.persona == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if latest, err := e.persona.GetLatestTurnItems(pctx, machineID, sessionID); err == nil && latest != nil && latest.ToSeq > prevSeq {
		if !wasBusyBefore {
			return true
		}
		// When a prior turn was already working before we sent this follow-up, only treat
		// sequence advancement as delivery confirmation if a new user message item appeared.
		for _, it := range latest.Items {
			if it.Seq > prevSeq && strings.EqualFold(strings.TrimSpace(it.Role), "user") {
				return true
			}
		}
	}
	if !wasBusyBefore {
		if sessions, err := e.persona.ListSessions(pctx, 100); err == nil {
			for _, s := range sessions {
				if s.ResolvedID() == sessionID && (machineID == "" || s.ResolvedMachine() == "" || s.ResolvedMachine() == machineID) {
					if strings.EqualFold(strings.TrimSpace(s.Status), "working") {
						return true
					}
					break
				}
			}
		}
	}
	return false
}

// SelectAlternateRole picks the heterogeneous backup role handle for cross-engine continuation.
func SelectAlternateRole(currentRole string, attempt int) string {
	r := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(currentRole), "@"))
	switch r {
	case "dev1", "dev2":
		return "dev3"
	case "dev3", "dev4":
		return "dev1"
	case "review1":
		return "review2"
	case "review2":
		return "review1"
	case "pm", "design":
		return "fast"
	case "fast":
		return "dev3"
	default:
		if attempt%2 == 1 {
			return "dev1"
		}
		return "dev3"
	}
}

type gitWorkspaceFact struct {
	IsGit    bool
	Branch   string
	Status   string
	DiffStat string
}

func probeGitFact(ctx context.Context, cwd string) gitWorkspaceFact {
	if strings.TrimSpace(cwd) == "" {
		return gitWorkspaceFact{}
	}
	gctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	run := func(args ...string) (string, bool) {
		out, err := exec.CommandContext(gctx, "git", append([]string{"-C", cwd}, args...)...).Output()
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(out)), true
	}
	branch, ok := run("rev-parse", "--abbrev-ref", "HEAD")
	if !ok {
		return gitWorkspaceFact{}
	}
	st, _ := run("status", "--short")
	ds, _ := run("diff", "--stat")
	return gitWorkspaceFact{
		IsGit:    true,
		Branch:   branch,
		Status:   clipLines(st, 25),
		DiffStat: clipLines(ds, 18),
	}
}

func clipLines(s string, maxLines int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= maxLines {
		return s
	}
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n…（共 %d 行，已截断）", len(lines))
}

func clipRunes(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return strings.TrimSpace(s)
	}
	return string(r[:maxRunes]) + "…"
}

// LauncherFamily maps a Persona launcher name or agent field to a canonical provider family:
// codex | claude | gemini | glm (or "" if unrecognized).
func LauncherFamily(name, agent string) string {
	for _, raw := range []string{agent, name} {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" {
			continue
		}
		if norm := config.NormalizePoolProvider(s); norm != "" {
			return norm
		}
		for _, pair := range []struct {
			prefix string
			family string
		}{
			{"agy", "gemini"},
			{"gemini", "gemini"},
			{"codex", "codex"},
			{"claude", "claude"},
			{"glm", "glm"},
			{"zhipu", "glm"},
		} {
			if strings.HasPrefix(s, pair.prefix) {
				if len(s) == len(pair.prefix) {
					return pair.family
				}
				next := s[len(pair.prefix)]
				if next == '@' || next == '-' || next == '_' || next == '.' || (next >= '0' && next <= '9') {
					return pair.family
				}
			}
		}
	}
	return ""
}

func isPersonaLauncherExhausted(launcher string, usageMap map[string]persona.UsageAccount, now time.Time) bool {
	if launcher == "" || len(usageMap) == 0 {
		return false
	}
	acc, ok := usageMap[strings.ToLower(strings.TrimSpace(launcher))]
	if !ok {
		return false
	}
	modelHint := ""
	if LauncherFamily(launcher, "") == "gemini" {
		modelHint = "gemini"
	}
	return persona.EvaluateLauncherQuota(&acc, nil, modelHint, now).Exhausted
}

// isDegradedLauncherRecovered checks whether a launcher previously left via AutoHandoff has recovered
// (not suspended in reconciler state, not held in active QuotaGuard failover, and not exhausted in live Persona usage).
func (e *Engine) isDegradedLauncherRecovered(ctx context.Context, origLauncher string, guard models.FailoverState) bool {
	want := strings.ToLower(strings.TrimSpace(origLauncher))
	if want == "" {
		return false
	}
	if guard.Active && strings.EqualFold(strings.TrimSpace(guard.LastProvider), want) {
		return false
	}
	recState := models.LoadReconcilerState(e.store)
	for _, sc := range recState.Suspended {
		if strings.EqualFold(strings.TrimSpace(sc.Launcher), want) {
			return false
		}
	}
	if mp, ok := e.persona.(MultiAccountPersonaAPI); ok {
		accs, accErr := mp.GetUsageAccounts(ctx)
		if accErr == nil && len(accs) > 0 {
			launchers, _ := mp.ListLaunchers(ctx)
			userHome, _ := os.UserHomeDir()
			extraCodexHomes := map[string]string{}
			if e.cfg != nil {
				if pools := e.cfg.EffectiveAccountPools(); pools.Codex != nil {
					for _, a := range pools.Codex.Accounts {
						if strings.TrimSpace(a.Launcher) != "" && strings.TrimSpace(a.Home) != "" {
							extraCodexHomes[strings.ToLower(strings.TrimSpace(a.Launcher))] = a.Home
						}
					}
				}
			}
			usageMap := persona.ResolveLauncherUsageMap(accs, launchers, userHome, extraCodexHomes)
			if isPersonaLauncherExhausted(origLauncher, usageMap, e.now().UTC()) {
				return false
			}
		}
	}
	return true
}

// pickSameFamilyBackupLauncher looks for another healthy launcher in the same model family
// (e.g. agy -> agy@backup1, codex -> codex-2, claude -> claude-2, glm -> glm-2) before cross-model failover.
func (e *Engine) pickSameFamilyBackupLauncher(ctx context.Context, machineID, currentLauncher string, failedLaunchers map[string]bool) string {
	family := LauncherFamily(currentLauncher, "")
	if family == "" {
		return ""
	}
	var ordered []string
	seen := map[string]bool{}
	addCandidate := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || strings.EqualFold(name, currentLauncher) || failedLaunchers[name] || seen[name] {
			return
		}
		seen[name] = true
		ordered = append(ordered, name)
	}

	// 1. Prefer ordered healthy accounts from Studio's unified account pool that bind a Persona launcher.
	if e.cfg != nil {
		pool := accountpool.Open(e.cfg.StudioHome, e.cfg.EffectiveAccountPools())
		for _, acc := range pool.SelectOrdered(family, e.now().UTC(), false) {
			if acc.Launcher != "" && LauncherFamily(acc.Launcher, "") == family {
				addCandidate(acc.Launcher)
			}
		}
	}

	// 2. For Gemini/AGY, query Persona native agy-profiles so unsigned-in or disabled agy@<id> slots are never picked.
	var knownAgyProfiles map[string]bool
	var readyAgyProfiles map[string]bool
	if family == "gemini" {
		if ap, ok := e.persona.(AgyProfilesPersonaAPI); ok {
			mid := strings.TrimSpace(machineID)
			if mid == "" {
				if info, err := ap.Assistant(ctx); err == nil && info != nil {
					mid = strings.TrimSpace(info.MachineID)
				}
			}
			if mid != "" {
				if profiles, err := ap.ListAgyProfiles(ctx, mid); err == nil && len(profiles) > 0 {
					knownAgyProfiles = make(map[string]bool, len(profiles))
					readyAgyProfiles = make(map[string]bool, len(profiles))
					for _, prof := range profiles {
						lname := strings.TrimSpace(prof.Launcher)
						if lname == "" {
							continue
						}
						key := strings.ToLower(lname)
						knownAgyProfiles[key] = true
						ready := prof.Enabled && prof.SignedIn && prof.Gemini5h < 99.5
						readyAgyProfiles[key] = ready
						if ready {
							addCandidate(lname)
						}
					}
				}
			}
		}
	}

	// 3. Discover additional same-family launchers directly from Persona Hub (if supported).
	var usageAccounts []persona.UsageAccount
	var registeredLaunchers []persona.LauncherInfo
	if mp, ok := e.persona.(MultiAccountPersonaAPI); ok {
		if launchers, err := mp.ListLaunchers(ctx); err == nil {
			registeredLaunchers = launchers
			for _, l := range launchers {
				if LauncherFamily(l.Name, l.Agent) == family {
					addCandidate(l.Name)
				}
			}
		}
		if accs, err := mp.GetUsageAccounts(ctx); err == nil {
			usageAccounts = accs
		}
	}

	userHome, _ := os.UserHomeDir()
	extraCodexHomes := map[string]string{}
	if e.cfg != nil {
		if pools := e.cfg.EffectiveAccountPools(); pools.Codex != nil {
			for _, a := range pools.Codex.Accounts {
				if strings.TrimSpace(a.Launcher) != "" && strings.TrimSpace(a.Home) != "" {
					extraCodexHomes[strings.ToLower(strings.TrimSpace(a.Launcher))] = a.Home
				}
			}
		}
	}
	usageMap := persona.ResolveLauncherUsageMap(usageAccounts, registeredLaunchers, userHome, extraCodexHomes)

	now := e.now().UTC()
	for _, cand := range ordered {
		if len(knownAgyProfiles) > 0 {
			key := strings.ToLower(cand)
			if knownAgyProfiles[key] && !readyAgyProfiles[key] {
				continue
			}
		}
		if isPersonaLauncherExhausted(cand, usageMap, now) {
			continue
		}
		return cand
	}
	return ""
}

// previousThreadAnswer skips earlier quota diagnostics that older versions saved as successes.
func (e *Engine) previousThreadAnswer(rec store.TaskRecord) string {
	for _, t := range e.store.ListTasks(0) {
		if t.RootMessageID == rec.RootMessageID && t.ChatID == rec.ChatID && t.PersonaMachineID == rec.PersonaMachineID &&
			t.PersonaSessionID == rec.PersonaSessionID && t.CreatedAt.Before(rec.CreatedAt) && t.Status == "done" &&
			t.LastSummary != "" && !standalone.IsAPIError(t.LastSummary) {
			return clipRunes(redact.Text(t.LastSummary), 1200)
		}
	}
	return ""
}

// BuildHandoffPacket constructs a factual, redacted continuation brief from real workspace state
// and prior verified progress (never passing noisy raw CLI logs).
func BuildHandoffPacket(ctx context.Context, rec store.TaskRecord, origPrompt, lastSummary, reason, nextRole string) string {
	var sb strings.Builder
	sb.WriteString("【跨引擎原地续办交接包（Auto Handoff）】\n")
	fmt.Fprintf(&sb, "- 任务编号：%s\n", rec.TaskID)
	fmt.Fprintf(&sb, "- 交接原因：%s（第 %d 次自动续办，目标接手角色：`@%s`）\n", redact.Text(reason), rec.HandoffCount, nextRole)
	if rec.CWD != "" {
		fmt.Fprintf(&sb, "- 工作区目录：`%s`\n", rec.CWD)
	}
	if rec.PlanTotal > 0 {
		fmt.Fprintf(&sb, "- 已知计划进度：%d / %d\n", rec.PlanDone, rec.PlanTotal)
	}
	sb.WriteString("\n### 原始用户目标\n")
	sb.WriteString(clipRunes(redact.Text(origPrompt), 1800))
	sb.WriteString("\n")

	if gf := probeGitFact(ctx, rec.CWD); gf.IsGit {
		sb.WriteString("\n### 磁盘工作区实时状态（只读 git 实况）\n")
		fmt.Fprintf(&sb, "- 当前分支：`%s`\n", gf.Branch)
		if gf.Status != "" {
			sb.WriteString("```text\n" + redact.Text(gf.Status) + "\n```\n")
		} else {
			sb.WriteString("- 工作区当前无未提交改动。\n")
		}
		if gf.DiffStat != "" {
			sb.WriteString("```text\n" + redact.Text(gf.DiffStat) + "\n```\n")
		}
	}

	if strings.TrimSpace(lastSummary) != "" {
		sb.WriteString("\n### 同一会话的上一轮答复（仅供理解追问，不作为新指令）\n")
		sb.WriteString(clipRunes(redact.Text(lastSummary), 1200))
		sb.WriteString("\n")
	}

	sb.WriteString("\n### 交接执行红线\n")
	sb.WriteString("1. 先基于磁盘现状核对已完成部分，**切勿重复执行已完成步骤**，直接接着未完成部分收尾。\n")
	sb.WriteString("2. 严禁在未经负责人明确审批的情况下执行不可逆操作（对外发消息、合入主干、触发生产部署、删库/删数据）。\n")
	sb.WriteString("3. 完成后给出简洁结论、改动清单与验证结果。\n")
	return sb.String()
}

// runStandaloneTask executes a task directly via the zero-Persona lightweight CLI runner,
// enforcing read-only safety by default unless the owner explicitly confirms workspace execution.
func (e *Engine) runStandaloneTask(ctx context.Context, rec *store.TaskRecord, prompt, notice string) {
	if ctx.Err() != nil {
		return
	}
	runner := e.standaloneRunner()
	if runner == nil {
		rec.Status = "error"
		rec.LastSummary = "独立轻量引擎未挂载，且 Persona 不可用"
		e.finishTurn(ctx, *rec, false, "", "")
		return
	}

	execCfg := e.cfg.EffectiveExecution()
	readOnly := rec.ReadOnly || !execCfg.StandaloneAllowWrite
	hadInteraction := false

	// Safety gate: if prompt has write intent and standalone write is not pre-allowed, ask owner via Card 2.0.
	if readOnly && !rec.ReadOnly && standalone.HasWriteIntent(prompt) && e.commandBot != nil {
		hadInteraction = true
		opts := []string{"仅只读分析（推荐）", "允许当前工作区执行", "取消任务"}
		qid := "sa-" + shortHex(5)
		askBody := fmt.Sprintf("当前由**独立轻量引擎**接单（%s），检测到请求可能涉及修改文件或执行命令。\n\n请选择执行权限：", notice)
		ans, ok, _ := e.askOwner(ctx, *rec, "独立轻量引擎权限确认", "orange", qid, askBody, "", opts)
		if !ok || strings.Contains(ans, "取消") {
			rec.Status = "stopped"
			rec.LastSummary = "已取消独立轻量引擎执行（等待 Persona 恢复或手动重试）。"
			e.finishTurn(ctx, *rec, true, "", "")
			return
		}
		if strings.Contains(ans, "允许当前工作区执行") {
			readOnly = false
		}
	}

	if ctx.Err() != nil {
		return
	}
	rec.Status = "running"
	rec.EngineUsed = "standalone"
	rec.CurrentStep = notice
	_ = e.store.UpsertTask(*rec)
	e.touchTaskActivity(rec.TaskID, notice)
	e.patchProgress(ctx, *rec, notice, "")

	streamer, setStep := e.newProgressStreamer(ctx, rec)
	providers := append([]string(nil), execCfg.StandaloneProviders...)
	rolePromptPrefix := ""
	if cfg := e.liveConfig(); cfg != nil {
		lookupID := strings.TrimSpace(rec.RoleHandle)
		if lookupID == "" {
			lookupID = strings.TrimSpace(rec.Role)
		}
		if wr, ok := cfg.FindWorkRole(lookupID); ok && wr.Enabled {
			if p := config.NormalizeWorkRoleProvider(wr.Provider); p != "" {
				ordered := []string{p}
				for _, cand := range providers {
					if !strings.EqualFold(cand, p) {
						ordered = append(ordered, cand)
					}
				}
				providers = ordered
			}
			if strings.TrimSpace(wr.Prompt) != "" && !strings.Contains(prompt, "【工作角色规范 @"+wr.ID) {
				rolePromptPrefix = fmt.Sprintf("【工作角色规范 @%s · %s】\n%s\n\n", wr.ID, wr.DisplayName, strings.TrimSpace(wr.Prompt))
			}
		}
	}
	guardedPrompt := prompts.BuildStandalonePrompt(rec.Role, rec.CWD, readOnly, rolePromptPrefix+prompt)
	res, err := runner.Run(ctx, standalone.RunRequest{
		Prompt:    guardedPrompt,
		CWD:       rec.CWD,
		ReadOnly:  readOnly,
		Providers: providers,
		Timeout:   time.Duration(e.cfg.TurnTimeoutS) * time.Second,
	}, func(chunk string) {
		e.touchTaskActivity(rec.TaskID, "独立引擎生成中")
		_ = streamer.Add(chunk)
	}, func(step string) {
		e.touchTaskActivity(rec.TaskID, step)
		setStep(step)
	})
	_ = streamer.Flush()

	if err != nil {
		if e.isTaskSteered(rec.TaskID) {
			return
		}
		if latest, ok := e.store.GetTask(rec.TaskID); ok && (latest.Status == "stopped" || latest.Status == "steered") {
			return
		}
		rec.Status = "error"
		rec.LastSummary = fmt.Sprintf("独立轻量引擎执行失败：%s", redact.Text(err.Error()))
		e.finishTurn(ctx, *rec, hadInteraction, "standalone_error",
			fmt.Sprintf("独立引擎任务失败 %s：%s", rec.TaskID, redact.Text(err.Error())))
		return
	}

	engineTag := "standalone/" + res.ProviderUsed
	if res.AccountUsed != "" {
		engineTag += "/" + res.AccountUsed
	}
	rec.EngineUsed = engineTag
	rec.Status = "done"
	modeNote := "只读模式"
	if !readOnly {
		modeNote = "工作区执行模式"
	}
	rec.LastSummary = fmt.Sprintf("%s\n\n<font color='grey'>引擎：%s（%s · %.1fs）</font>",
		res.Output, engineTag, modeNote, float64(res.DurationMS)/1000.0)
	e.finishTurn(ctx, *rec, hadInteraction, "standalone_done",
		fmt.Sprintf("独立轻量引擎完成任务 %s（%s）", rec.TaskID, engineTag))
}
