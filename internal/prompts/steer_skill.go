// Author: xiaolicheng
package prompts

import (
	"os"
	"path/filepath"
	"strings"
)

// PersonaSteerSkillName is the canonical Persona assistant skill directory name.
const PersonaSteerSkillName = "mid-flight-steer"

// PersonaSteerSkillMarkdown is the single source of truth for the built-in SuperAgent
// mid-flight steering skill. It is mirrored identically in
// extensions/lark-studio/skills/mid-flight-steer/SKILL.md (enforced by unit tests) and
// synced automatically into ~/.persona/assistant/.claude/skills/ when Persona is present
// and the lark-studio extension has not already claimed ownership.
const PersonaSteerSkillMarkdown = `---
name: mid-flight-steer
description: 并行任务中途纠偏与及时止损铁律。当同时有多个在途任务或 WorkAgent（如 A、B、C、D）正在执行，用户中途发来新想法、需求改动、补充说明、方向调整或叫停其中部分活（如「B 改用方案 2」「C 顺便加上字段 X」「刚派的那个别按老思路做了」）时立即触发。用于先精准归因受影响项，立刻先 agent_interrupt 止损再 agent_send 掉头，绝不打扰无关任务。
---

# 并行任务中途纠偏铁律（Mid-Flight Steer）

当同时推进多个并行任务或 WorkAgent（如 A / B / C / D），用户中途发来新想法或修改意见时，**不要等在途 WorkAgent 跑完烧光 token 才返工**，严格按以下 4 条立即止损调度：

1. **先归因再动手**：立即调用 ` + "`agents_list`" + `（必要时 ` + "`agent_read`" + ` 看最近进展），结合对话上下文与在途快照，精准判定用户这条消息只影响哪几个 WorkAgent（例如只影响 B 和 C）；**无关任务（如 A、D）严禁中断、严禁发消息打扰**。
2. **方向/方案有变 → 立刻中断再改向**：若改动会让当前回合继续跑出废代码/废方案，立刻对受影响的 WorkAgent 先调 ` + "`agent_interrupt`" + ` 停掉当前回合，再紧接着 ` + "`agent_send`" + ` 发送更新后的目标与约束，明确要求**复用已有 worktree 和已完成部分、只改差异点**（避免重头来过）。若受影响项在独立对话中，使用 ` + "`conversation_send`" + ` 通知。
3. **不冲突的小补充 → 直接追加**：若新要求与当前步骤不冲突、不会造成废工，直接 ` + "`agent_send`" + ` 追加说明即可，无需中断当前回合。
4. **归属模糊先弹卡，调度完给清单**：拿不准消息属于哪个在途任务时，立刻用 ` + "`ask_user`" + ` 弹卡列候选让用户拍板，绝不瞎猜乱停；调度完成后用简洁清单回报「已掉头 / 已补充 / 未打扰」结果。
`

// EnsurePersonaSteerSkill idempotently installs the built-in mid-flight steering skill
// into <personaHome>/assistant/.claude/skills/mid-flight-steer/SKILL.md so every user who
// installs Persona Lark Studio immediately equips SuperAgent with mid-flight parallel
// steering even in direct Persona App conversations.
//
// Safety guarantees:
//   - Never creates <personaHome> if Persona is not installed on this machine.
//   - Never touches Persona's auto-generated assistant/CLAUDE.md or .persona-extension-skills.
//   - Yields gracefully if the lark-studio Persona extension already manages this skill.
func EnsurePersonaSteerSkill(personaHome string) (updated bool, skillPath string, err error) {
	home := strings.TrimSpace(personaHome)
	if home == "" {
		home = "~/.persona"
	}
	if home == "~" || strings.HasPrefix(home, "~/") {
		if uh, uErr := os.UserHomeDir(); uErr == nil && uh != "" {
			if home == "~" {
				home = uh
			} else {
				home = filepath.Join(uh, home[2:])
			}
		}
	}
	if fi, statErr := os.Stat(home); statErr != nil || !fi.IsDir() {
		return false, "", nil
	}

	skillsRoot := filepath.Join(home, "assistant", ".claude", "skills")
	skillDir := filepath.Join(skillsRoot, PersonaSteerSkillName)
	skillPath = filepath.Join(skillDir, "SKILL.md")

	// Respect Persona extension manager if it already tracks this skill.
	if rawExt, rErr := os.ReadFile(filepath.Join(skillsRoot, ".persona-extension-skills")); rErr == nil {
		if strings.Contains(string(rawExt), PersonaSteerSkillName+"=") {
			return false, skillPath, nil
		}
	}

	if existing, rErr := os.ReadFile(skillPath); rErr == nil && string(existing) == PersonaSteerSkillMarkdown {
		return false, skillPath, nil
	}

	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return false, skillPath, err
	}
	tmpPath := skillPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(PersonaSteerSkillMarkdown), 0o644); err != nil {
		return false, skillPath, err
	}
	if err := os.Rename(tmpPath, skillPath); err != nil {
		_ = os.Remove(tmpPath)
		return false, skillPath, err
	}
	return true, skillPath, nil
}
