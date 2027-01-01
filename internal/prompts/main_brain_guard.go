// Author: xiaolicheng
package prompts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// MainBrainGuardHookKey is the top-level hook name in assistant/.agents/hooks.json.
	MainBrainGuardHookKey = "persona-main-brain-guard"
	// MainBrainGuardScriptName is the shared PreToolUse guard script for AGY & Claude Code.
	MainBrainGuardScriptName = "main-brain-guard.mjs"
	// MainBrainRuleFileName is the always-on assistant workspace rule file (non-Persona-managed name).
	MainBrainRuleFileName = "main-brain-dispatcher.md"
	// agyPreToolMatcher matches native subagent/workflow/swarm/schedule, write/edit, and shell tools.
	agyPreToolMatcher = "invoke_subagent|define_subagent|run_workflow|swarm|send_message|schedule|browser_subagent|edit_file|write_file|write_to_file|replace_file_content|multi_replace_file_content|file_change|code_action|run_command|shell_exec"
	// claudePreToolMatcher matches Claude Code native subagent, edit/write, and bash tools.
	claudePreToolMatcher = "Agent|Task|Edit|Write|MultiEdit|NotebookEdit|Bash"
)

// MainBrainRuleMarkdownAGY is the always_on rule installed into <personaHome>/assistant/.agents/rules/.
const MainBrainRuleMarkdownAGY = `---
trigger: always_on
---
# 主脑轻量化分工铁律（只做决策、判断、分发与督办）

1. **职责边界**：主脑只负责理解意图、快速只读核查、决策判断、拆解任务、通过 Persona ` + "`task_plan`" + ` 异步分发给 WorkAgent、跟进督办、组织拍板与简洁汇报。
2. **严禁占线**：
   - 严禁调用原生 ` + "`invoke_subagent`" + ` / ` + "`define_subagent`" + ` / ` + "`run_workflow`" + ` / ` + "`swarm`" + ` / ` + "`send_message`" + ` / ` + "`schedule`" + `（原生子代理与定时器会把主脑会话锁死在 ` + "`working`" + `，导致飞书消息排队超时）。
   - 严禁在主脑会话直接修改业务仓或工作树文件，严禁执行编译、测试、lint、E2E、Docker/部署、Git 写操作、常驻服务或 ` + "`sleep`" + ` 阻塞等待。
3. **派完即回 ` + "`idle`" + `**：需要执行的具体活一律调 ` + "`task_plan`" + ` 派发独立 WorkAgent，派发后立即在当前轮给出简洁回复并结束本轮，依赖 Persona 监督机制异步唤醒，保证主脑随时响应用户。
4. **异常不绕路**：遇到确认卡异常、权限或外部阻塞时，绝不为了绕过流程在主脑硬干或拉原生子代理，直接用 ` + "`ask_user`" + ` 或明确同步用户。
5. **待拍板必弹 ` + "`ask_user`" + ` 选择卡（全局生效，严禁纯文本绕过）**：
   - 适用于**全部场景**（研发、Odoo/OP 运维排查、飞书转发/附件分析、私聊/群回复草稿审核、人选/范围/节奏确认）：只要本轮需要负责人确认、选择或拍板，**必须在结束回合前调用 ` + "`ask_user`" + ` 弹交互选择卡**，严禁仅在正文末尾用纯文本发问（如“您看这几项怎么定？”）就结束回合。
   - 勿将 ` + "`larkx_send`" + ` 事后的发送审批卡当成决策选择卡：决定“发不发/发哪几条/选谁/范围怎么定”本身就须先调用 ` + "`ask_user`" + ` 弹选择卡。
   - **防 ` + "`ask_user.json`" + ` 丢失兜底**：若读取 ` + "`mcp/persona/ask_user.json`" + ` 报 ` + "`file does not exist`" + `，**绝不降级纯文本**；直接调用 ` + "`call_mcp_tool(ServerName=\"persona\", ToolName=\"ask_user\", Arguments={...})`" + `，参数契约如下：
     - ` + "`decision_scope`" + `：固定 ` + "`\"owner\"`" + `
     - ` + "`why_owner`" + `：枚举 ` + "`\"priority\" | \"acceptance\" | \"only_owner_knows\" | \"visible_to_others\" | \"irreversible\"`" + `
     - ` + "`prior_decision`" + `：先前口径与日期（无则填 ` + "`\"none\"`" + `）；` + "`new_context`" + `：本次新增事实或待决点
     - ` + "`reversible`" + `：外发消息/生产写/删除/花钱一律填 ` + "`false`" + `
     - ` + "`wait`" + `：优先填 ` + "`false`" + `（立即返回并在本轮输出完整结论与草稿，飞书/Persona 客户端同步渲染交互表单卡等待拍板，避免锁死主脑）
     - ` + "`questions`" + `：1–4 题数组，每题含 ` + "`header`" + `（≤12字）、` + "`question`" + `（1–2句答案键）、` + "`body`" + `（≤16KiB草稿或理由）+ ` + "`body_format: \"markdown\"`" + `、可选 ` + "`multiSelect`" + `、可选 ` + "`recommend`" + `（须精确匹配某选项 ` + "`label`" + `；**生产写/发版题禁设 ` + "`recommend`" + `，保持中性**）、` + "`options`" + `（2–4 项对象数组 ` + "`{\"label\":\"...\",\"description\":\"...\"}`" + `，严禁传纯字符串数组）
6. **严禁拿 ` + "`task_plan`" + `（含 ` + "`owner_step: \"irreversible\"`" + `）充当暂停/待择机确认卡**：开启执行计划自动启动（` + "`auto_approve_task_plans`" + `）后，任何发出的 ` + "`task_plan`" + ` 都会在约 1.5 秒内自动开工。凡需负责人先确认、择机、审批或拍板后再执行的事项（含生产写操作、不可逆清理、未决改动或挂起待选清单），**一律先调用 ` + "`ask_user`" + ` 弹选择卡**，仅在负责人明确同意后才调用 ` + "`task_plan`" + ` 立即派发执行。
`

// MainBrainRuleMarkdownClaude is the rule installed into <personaHome>/assistant/.claude/rules/.
const MainBrainRuleMarkdownClaude = `# 主脑轻量化分工铁律（只做决策、判断、分发与督办）

1. **职责边界**：主脑只负责理解意图、快速只读核查、决策判断、拆解任务、通过 Persona ` + "`task_plan`" + ` 异步分发给 WorkAgent、跟进督办、组织拍板与简洁汇报。
2. **严禁占线**：
   - 严禁调用原生 ` + "`Agent`" + ` / ` + "`Task`" + ` 后台子代理（会把主脑会话锁死在 ` + "`working`" + `，导致飞书消息排队超时）。
   - 严禁在主脑会话直接修改业务仓或工作树文件，严禁执行编译、测试、lint、E2E、Docker/部署、Git 写操作、常驻服务或 ` + "`sleep`" + ` 阻塞等待。
3. **派完即回 ` + "`idle`" + `**：需要执行的具体活一律调 ` + "`task_plan`" + ` 派发独立 WorkAgent，派发后立即在当前轮给出简洁回复并结束本轮，保证主脑随时响应用户。
4. **异常不绕路**：遇到确认卡异常或外部阻塞时，绝不为了绕过流程在主脑硬干，直接用 ` + "`ask_user`" + ` 或明确同步用户。
5. **待拍板必弹 ` + "`ask_user`" + ` 选择卡（全局生效，严禁纯文本绕过）**：
   - 适用于**全部场景**（研发、Odoo/OP 运维排查、飞书转发/附件分析、私聊/群回复草稿审核、人选/范围/节奏确认）：只要本轮需要负责人确认、选择或拍板，**必须在结束回合前调用 ` + "`ask_user`" + `（` + "`mcp__persona__ask_user`" + `）弹交互选择卡**，严禁仅在正文末尾用纯文本发问就结束回合，也勿以 ` + "`larkx_send`" + ` 事后确认卡为由跳过决策选择卡。
   - 参数契约：` + "`decision_scope: \"owner\"`" + `、` + "`why_owner`" + `（` + "`priority|acceptance|only_owner_knows|visible_to_others|irreversible`" + `）、` + "`prior_decision`" + `、` + "`new_context`" + `、` + "`reversible`" + `（外发/生产/删改填 ` + "`false`" + `）、` + "`wait: false`" + `（输出完整结论与草稿并由飞书/客户端交互卡等待拍板）、` + "`questions`" + `（1–4 题，每题含 ` + "`header`" + `、` + "`question`" + `、` + "`body`" + ` + ` + "`body_format: \"markdown\"`" + `、2–4 个 ` + "`{\"label\",\"description\"}`" + ` 选项对象，普通决策附 ` + "`recommend`" + `，生产写/发版题禁设 ` + "`recommend`" + `）。
6. **严禁拿 ` + "`task_plan`" + `（含 ` + "`owner_step: \"irreversible\"`" + `）充当暂停/待择机确认卡**：开启执行计划自动启动（` + "`auto_approve_task_plans`" + `）后，任何发出的 ` + "`task_plan`" + ` 都会在约 1.5 秒内自动开工。凡需负责人先确认、择机、审批或拍板后再执行的事项（含生产写操作、不可逆清理、未决改动或挂起待选清单），**一律先调用 ` + "`ask_user`" + ` 弹选择卡**，仅在负责人明确同意后才调用 ` + "`task_plan`" + ` 立即派发执行。
`

// MainBrainGuardScript is a zero-dependency Node.js PreToolUse hook enforcing that the Persona
// assistant (main brain) never blocks itself with native subagents, heavy builds/tests, or direct
// business-repo edits. Supports both Antigravity (--engine agy) and Claude Code (--engine claude).
const MainBrainGuardScript = `#!/usr/bin/env node
// Author: xiaolicheng
// Hard PreToolUse guardrail for Persona assistant (main brain) sessions.
// Keeps the main brain strictly focused on deciding, judging, dispatching (task_plan), and supervising.
import { readFileSync, realpathSync, existsSync } from "node:fs";
import { basename, dirname, isAbsolute, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const SCRIPT_PATH = fileURLToPath(import.meta.url);
// Script lives in <personaHome>/assistant/.agents/main-brain-guard.mjs
const ASSISTANT_DIR = resolve(dirname(SCRIPT_PATH), "..");
const PERSONA_HOME = resolve(ASSISTANT_DIR, "..");

const BLOCKED_NATIVE_TOOLS = new Set([
  "invoke_subagent",
  "define_subagent",
  "run_workflow",
  "swarm",
  "send_message",
  "browser_subagent",
  "agent",
  "task",
]);

const WRITE_TOOLS = new Set([
  "edit_file",
  "write_file",
  "write_to_file",
  "replace_file_content",
  "multi_replace_file_content",
  "file_change",
  "code_action",
  "edit",
  "write",
  "multiedit",
  "notebookedit",
]);

const SHELL_TOOLS = new Set(["run_command", "shell_exec", "bash"]);

const ALWAYS_HEAVY_BINS = new Set([
  "mvn", "mvnw", "gradle", "gradlew",
  "cargo", "rustc", "make", "cmake", "ninja", "xcodebuild", "pod",
  "flutter", "playwright", "pytest", "vitest", "jest", "npx",
  "tsc", "eslint", "prettier", "next", "vite",
  "docker", "docker-compose", "podman", "kubectl", "helm", "terraform", "ansible",
]);

const GO_HEAVY_SUBS = new Set(["build", "test", "vet", "run", "install", "generate", "mod", "fmt"]);
const JS_PM_BINS = new Set(["pnpm", "npm", "yarn", "bun"]);
const JS_PM_HEAVY_SUBS = new Set([
  "build", "test", "dev", "start", "lint", "install", "i", "ci",
  "add", "remove", "rm", "exec", "dlx", "run", "prettier", "generate", "i18n:check",
]);
const DART_HEAVY_SUBS = new Set(["test", "analyze", "run", "compile", "pub", "build"]);

const GIT_MUTATING_SUBS = new Set([
  "commit", "push", "merge", "rebase", "cherry-pick", "reset", "checkout", "switch",
  "pull", "fetch", "clone", "am", "apply", "stash", "tag", "clean", "gc", "init",
  "rm", "mv", "add", "restore", "revert", "bisect", "submodule",
]);
const GIT_GLOBAL_VALUE_FLAGS = new Set([
  "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env",
]);
const GIT_BRANCH_READONLY_FLAGS = new Set([
  "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose", "--list", "-l",
  "--show-current", "--contains", "--no-contains", "--merged", "--no-merged",
  "--no-color", "--color", "--abbrev", "--no-abbrev", "--points-at",
]);
const GIT_REMOTE_READONLY_SUBS = new Set(["show", "get-url"]);

const PROTECTED_PATTERNS = [
  "main-brain-guard.mjs",
  "main-brain-dispatcher.md",
  ".agents/hooks.json",
  ".claude/settings.local.json",
];

function canonicalize(p) {
  const abs = resolve(p);
  const tail = [];
  let cur = abs;
  while (cur && cur !== dirname(cur)) {
    if (existsSync(cur)) {
      try {
        const real = realpathSync(cur);
        return tail.length ? join(real, ...tail.reverse()) : real;
      } catch {
        break;
      }
    }
    tail.push(basename(cur));
    cur = dirname(cur);
  }
  return abs;
}

function isWithin(target, root) {
  if (!target || !root) return false;
  const t = canonicalize(target);
  const r = canonicalize(root);
  return t === r || t.startsWith(r + "/");
}

function isProtectedPath(target) {
  const norm = canonicalize(target).replace(/\\/g, "/");
  for (const pat of PROTECTED_PATTERNS) {
    if (norm.endsWith("/" + pat) || norm.includes("/assistant/" + pat)) {
      return true;
    }
  }
  return false;
}

function parseEngine(argv) {
  for (let i = 2; i < argv.length; i++) {
    if (argv[i] === "--engine" && argv[i + 1]) {
      return argv[i + 1].toLowerCase();
    }
  }
  return "agy";
}

function emit(engine, decision, reason) {
  if (engine === "claude") {
    if (decision === "deny") {
      process.stdout.write(JSON.stringify({
        hookSpecificOutput: {
          hookEventName: "PreToolUse",
          permissionDecision: "deny",
          permissionDecisionReason: reason,
        },
      }) + "\n");
    } else {
      process.stdout.write("{}\n");
    }
    return;
  }
  if (decision === "deny") {
    process.stdout.write(JSON.stringify({ decision: "deny", reason }) + "\n");
  } else {
    process.stdout.write(JSON.stringify({ decision: "allow" }) + "\n");
  }
}

function splitShellSegments(cmd) {
  const segments = [];
  let cur = "";
  let inSingle = false;
  let inDouble = false;
  let escaped = false;
  for (let i = 0; i < cmd.length; i++) {
    const ch = cmd[i];
    if (escaped) {
      cur += ch;
      escaped = false;
      continue;
    }
    if (ch === "\\" && !inSingle) {
      cur += ch;
      escaped = true;
      continue;
    }
    if (ch === "'" && !inDouble) {
      inSingle = !inSingle;
      cur += ch;
      continue;
    }
    if (ch === '"' && !inSingle) {
      inDouble = !inDouble;
      cur += ch;
      continue;
    }
    if (!inSingle && !inDouble) {
      const two = cmd.slice(i, i + 2);
      if (two === "&&" || two === "||") {
        if (cur.trim()) segments.push(cur.trim());
        cur = "";
        i++;
        continue;
      }
      if (ch === ";" || ch === "\n" || ch === "|") {
        if (cur.trim()) segments.push(cur.trim());
        cur = "";
        continue;
      }
    }
    cur += ch;
  }
  if (cur.trim()) segments.push(cur.trim());
  return segments;
}

function extractCommandSubstitutions(cmd) {
  const nested = [];
  let inSingle = false;
  let escaped = false;
  for (let i = 0; i < cmd.length; i++) {
    const ch = cmd[i];
    if (escaped) { escaped = false; continue; }
    if (ch === "\\" && !inSingle) { escaped = true; continue; }
    if (ch === "'") { inSingle = !inSingle; continue; }
    if (!inSingle && ch === "` + "`" + `") {
      let j = i + 1;
      let innerEsc = false;
      for (; j < cmd.length; j++) {
        if (innerEsc) { innerEsc = false; continue; }
        if (cmd[j] === "\\") { innerEsc = true; continue; }
        if (cmd[j] === "` + "`" + `") break;
      }
      if (j < cmd.length) {
        nested.push(cmd.slice(i + 1, j));
        i = j;
      }
      continue;
    }
    if (!inSingle && ch === "$" && cmd[i + 1] === "(") {
      let depth = 1;
      let j = i + 2;
      let innerSingle = false;
      let innerEsc = false;
      for (; j < cmd.length && depth > 0; j++) {
        const c = cmd[j];
        if (innerEsc) { innerEsc = false; continue; }
        if (c === "\\" && !innerSingle) { innerEsc = true; continue; }
        if (c === "'") { innerSingle = !innerSingle; continue; }
        if (!innerSingle) {
          if (c === "(") depth++;
          else if (c === ")") depth--;
        }
      }
      if (depth === 0) {
        nested.push(cmd.slice(i + 2, j - 1));
        i = j - 1;
      }
    }
  }
  return nested;
}

function tokenizeSegment(seg) {
  const tokens = [];
  let cur = "";
  let inSingle = false;
  let inDouble = false;
  let escaped = false;
  let hasToken = false;
  for (let i = 0; i < seg.length; i++) {
    const ch = seg[i];
    if (escaped) {
      cur += ch;
      escaped = false;
      hasToken = true;
      continue;
    }
    if (ch === "\\" && !inSingle) {
      escaped = true;
      hasToken = true;
      continue;
    }
    if (ch === "'" && !inDouble) {
      inSingle = !inSingle;
      hasToken = true;
      continue;
    }
    if (ch === '"' && !inSingle) {
      inDouble = !inDouble;
      hasToken = true;
      continue;
    }
    if (!inSingle && !inDouble && /\s/.test(ch)) {
      if (hasToken) {
        tokens.push(cur);
        cur = "";
        hasToken = false;
      }
      continue;
    }
    cur += ch;
    hasToken = true;
  }
  if (hasToken) tokens.push(cur);
  return tokens;
}

function stripLeadingWrappers(tokens) {
  let i = 0;
  while (i < tokens.length) {
    const t = tokens[i];
    // Leading env assignment KEY=VAL
    if (/^[A-Za-z_][A-Za-z0-9_]*=/.test(t)) {
      i++;
      continue;
    }
    const b = basename(t);
    if (b === "env" || b === "command" || b === "builtin" || b === "exec" || b === "time") {
      i++;
      while (i < tokens.length && tokens[i].startsWith("-")) i++;
      continue;
    }
    if (b === "sudo" || b === "nice" || b === "caffeinate") {
      i++;
      while (i < tokens.length && tokens[i].startsWith("-")) {
        if ((b === "nice" && tokens[i] === "-n") || (b === "sudo" && tokens[i] === "-u")) i++;
        i++;
      }
      continue;
    }
    if (b === "timeout" || b === "gtimeout") {
      i++;
      while (i < tokens.length && tokens[i].startsWith("-")) {
        if (tokens[i] === "-k" || tokens[i] === "-s") i++;
        i++;
      }
      if (i < tokens.length) i++; // duration arg
      continue;
    }
    if (b === "jenv" && tokens[i + 1] === "exec") {
      i += 2;
      continue;
    }
    break;
  }
  return tokens.slice(i);
}

function checkGitTokens(args) {
  let i = 0;
  while (i < args.length) {
    const t = args[i];
    if (!t.startsWith("-")) break;
    if (GIT_GLOBAL_VALUE_FLAGS.has(t)) {
      i += 2;
      continue;
    }
    i++;
  }
  const sub = args[i] || "";
  const rest = args.slice(i + 1);
  if (!sub) return null;
  if (GIT_MUTATING_SUBS.has(sub)) {
    return "git " + sub;
  }
  if (sub === "worktree") {
    const act = rest.find((x) => !x.startsWith("-")) || "";
    if (act && act !== "list") return "git worktree " + act;
  }
  if (sub === "branch") {
    for (let k = 0; k < rest.length; k++) {
      const r = rest[k];
      if (r.startsWith("--sort=") || r.startsWith("--format=") || r.startsWith("--color=")) continue;
      if (r.startsWith("-")) {
        if (!GIT_BRANCH_READONLY_FLAGS.has(r)) return "git branch " + r;
      } else {
        const prev = k > 0 ? rest[k - 1] : "";
        if (!["--contains", "--no-contains", "--merged", "--no-merged", "--points-at", "--list", "-l"].includes(prev)) {
          return "git branch create";
        }
      }
    }
  }
  if (sub === "remote") {
    const act = rest.find((x) => !x.startsWith("-")) || "";
    if (act && !GIT_REMOTE_READONLY_SUBS.has(act)) return "git remote " + act;
  }
  if (sub === "config") {
    const readOnly = rest.some((r) => ["--get", "--get-all", "--list", "-l", "--show-origin"].includes(r));
    if (!readOnly) return "git config write";
  }
  return null;
}

function getAllowedWriteRoots(payload) {
  const roots = [
    ASSISTANT_DIR,
    join(PERSONA_HOME, "data"),
    "/tmp",
    "/private/tmp",
  ];
  if (typeof payload?.artifactDirectoryPath === "string" && payload.artifactDirectoryPath.trim()) {
    roots.push(payload.artifactDirectoryPath.trim());
  }
  return roots;
}

function isAllowedWriteTarget(rawPath, cwd, allowedRoots) {
  let t = String(rawPath || "").trim().replace(/^['"]|['"]$/g, "");
  if (!t || t === "/dev/null" || t === "-" || t.startsWith("&")) return true;
  if (t.startsWith("~/")) {
    t = join(dirname(PERSONA_HOME), t.slice(2));
  } else if (!isAbsolute(t)) {
    t = resolve(cwd || ASSISTANT_DIR, t);
  }
  if (isProtectedPath(t)) return false;
  return allowedRoots.some((root) => isWithin(t, root));
}

function checkCommandRecursive(cmd, depth = 0, baseCwd = ASSISTANT_DIR, allowedRoots = null) {
  if (!cmd || depth > 4) return null;
  if (!allowedRoots) {
    allowedRoots = getAllowedWriteRoots(null);
  }
  // Self-guard tamper protection
  const touchesProtected = PROTECTED_PATTERNS.some((p) => cmd.includes(p));
  if (touchesProtected) {
    const looksMutating = /(?:^|[\s;|&])(?:rm|mv|cp|tee|chmod|chown|truncate|unlink|install|ln)\b|\bsed\s+-i\b|>{1,2}\s*[^\s&]|python3?\s+-c|node\s+-e/i.test(cmd);
    if (looksMutating) {
      return "禁止修改或删除主脑硬拦截守卫文件";
    }
  }

  // Block piping or here-string injection directly into interactive/subshell interpreters (e.g. echo ... | sh, bash <<< ...)
  if (/\|\s*(?:[A-Za-z0-9_./-]*\/)?(?:sh|bash|zsh|dash)\b/.test(cmd)) {
    return "通过管道向 Shell 注入任意执行命令";
  }
  if (/\b(?:sh|bash|zsh|dash)\b[^;|&]*<<</.test(cmd)) {
    return "通过 here-string 向 Shell 注入任意执行命令";
  }

  for (const subCmd of extractCommandSubstitutions(cmd)) {
    const hit = checkCommandRecursive(subCmd, depth + 1, baseCwd, allowedRoots);
    if (hit) return hit;
  }

  let curCwd = baseCwd || ASSISTANT_DIR;
  for (const seg of splitShellSegments(cmd)) {
    const rawTokens = tokenizeSegment(seg);
    if (!rawTokens.length) continue;
    // Detect nohup immediately before stripping wrappers
    if (rawTokens.some((t) => basename(t) === "nohup")) {
      return "nohup 后台常驻进程";
    }
    const tokens = stripLeadingWrappers(rawTokens);
    if (!tokens.length) continue;

    const bin = basename(tokens[0]).toLowerCase();
    const rest = tokens.slice(1);

    // Track cd <dir> across chained segments so relative redirections (cd /repo && echo x > a.go) resolve accurately.
    if (bin === "cd") {
      const dest = rest.find((x) => !x.startsWith("-")) || "";
      if (dest) {
        if (dest.startsWith("~/")) {
          curCwd = join(dirname(PERSONA_HOME), dest.slice(2));
        } else if (isAbsolute(dest)) {
          curCwd = dest;
        } else {
          curCwd = resolve(curCwd, dest);
        }
      }
      continue;
    }

    // Check output redirection targets in this segment (> file, >> file, 1>file, 2>>file) against allowed write roots.
    for (let i = 0; i < rawTokens.length; i++) {
      const tok = rawTokens[i];
      if (/^(?:[0-9]*)>>?$/.test(tok)) {
        const target = rawTokens[i + 1] || "";
        if (target && !isAllowedWriteTarget(target, curCwd, allowedRoots)) {
          return "通过 Shell 重定向直接改写外部目录文件 [" + target + "]";
        }
      } else {
        const m = tok.match(/^(?:[0-9]*)>>?(.+)$/);
        if (m && m[1] && !m[1].startsWith("&") && !isAllowedWriteTarget(m[1], curCwd, allowedRoots)) {
          return "通过 Shell 重定向直接改写外部目录文件 [" + m[1] + "]";
        }
      }
    }

    if (bin === "sleep") {
      return "sleep 阻塞等待（主脑严禁死等，请立即结束本轮或用 schedule_followup / watch_source）";
    }
    if (ALWAYS_HEAVY_BINS.has(bin)) {
      return "重型构建/测试/部署命令 [" + bin + "]";
    }
    if (bin === "go") {
      // Skip leading global flags (e.g. go -C /repo test) to find the actual Go subcommand.
      let gi = 0;
      while (gi < rest.length && rest[gi].startsWith("-")) {
        if (rest[gi] === "-C") {
          gi += 2;
        } else {
          gi++;
        }
      }
      const sub = (rest[gi] || "").toLowerCase();
      if (GO_HEAVY_SUBS.has(sub)) return "Go 构建/测试命令 [go " + sub + "]";
    }
    if (JS_PM_BINS.has(bin)) {
      const sub = (rest.find((x) => !x.startsWith("-")) || "").toLowerCase();
      if (JS_PM_HEAVY_SUBS.has(sub)) return "前端构建/测试命令 [" + bin + " " + sub + "]";
    }
    if (bin === "dart") {
      const sub = (rest[0] || "").toLowerCase();
      if (DART_HEAVY_SUBS.has(sub)) return "Dart 构建/测试命令 [dart " + sub + "]";
    }
    if (bin === "xargs") {
      // Inspect the command executed by xargs (skipping xargs flags).
      let xi = 0;
      const xargsValFlags = new Set(["-I", "-L", "-n", "-P", "-s", "-d", "-E", "-J", "-R"]);
      while (xi < rest.length && rest[xi].startsWith("-")) {
        if (xargsValFlags.has(rest[xi])) {
          xi += 2;
        } else {
          xi++;
        }
      }
      if (xi < rest.length) {
        const hit = checkCommandRecursive(rest.slice(xi).join(" "), depth + 1, curCwd, allowedRoots);
        if (hit) return "xargs 派发受禁命令 [" + hit + "]";
      }
    }
    if (bin === "tee") {
      const targets = rest.filter((x) => !x.startsWith("-"));
      for (const target of targets) {
        if (!isAllowedWriteTarget(target, curCwd, allowedRoots)) {
          return "通过 tee 写入外部目录文件 [" + target + "]";
        }
      }
    }
    if (bin === "cp" || bin === "mv" || bin === "install") {
      const nonFlags = rest.filter((x) => !x.startsWith("-"));
      const dest = nonFlags.length >= 2 ? nonFlags[nonFlags.length - 1] : "";
      if (dest && !isAllowedWriteTarget(dest, curCwd, allowedRoots)) {
        return "通过 " + bin + " 修改外部目录文件 [" + dest + "]";
      }
    }
    if (bin === "sed" && rest.some((x) => x === "-i" || /^-[a-zA-Z]*i/.test(x) || x.startsWith("--in-place"))) {
      const paths = rest.filter((x) => !x.startsWith("-") && (x.includes("/") || x.includes(".")));
      if (paths.length === 0 || paths.some((p) => !isAllowedWriteTarget(p, curCwd, allowedRoots))) {
        return "通过 sed -i 原地改写文件";
      }
    }
    if (bin === "perl" && rest.some((x) => /^-[a-zA-Z]*i/.test(x))) {
      return "通过 perl -i 原地改写文件";
    }
    if (bin === "python" || bin === "python3") {
      const mIdx = rest.indexOf("-m");
      if (mIdx >= 0 && ["pytest", "unittest", "http.server", "uvicorn", "gunicorn", "flask"].includes((rest[mIdx + 1] || "").toLowerCase())) {
        return "Python 测试/服务命令 [python -m " + rest[mIdx + 1] + "]";
      }
      if (rest.some((x) => x === "runserver" || x.endsWith("pytest"))) {
        return "Python 测试/服务命令";
      }
      const cIdx = rest.indexOf("-c");
      if (cIdx >= 0 && rest[cIdx + 1]) {
        const code = rest[cIdx + 1];
        if (/\bopen\s*\([^)]*['"][wax+]|write_text\s*\(|write_bytes\s*\(|shutil\.(?:copy|move|rmtree)|os\.(?:remove|unlink|rename|replace)\b|subprocess\.(?:run|Popen|call|check_output)\b/.test(code)) {
          return "通过 python -c 改写文件或执行外部写操作";
        }
      }
    }
    if (bin === "node") {
      const eIdx = rest.findIndex((x) => x === "-e" || x === "--eval");
      if (eIdx >= 0 && rest[eIdx + 1]) {
        const code = rest[eIdx + 1];
        if (/writeFile|appendFile|rmSync|unlinkSync|renameSync|copyFile|execSync|spawnSync/.test(code)) {
          return "通过 node -e 改写文件或执行外部写操作";
        }
      }
    }
    if (bin === "git") {
      const gitHit = checkGitTokens(rest);
      if (gitHit) return "Git 写仓操作 [" + gitHit + "]";
    }
    if (bin === "sh" || bin === "bash" || bin === "zsh" || bin === "dash") {
      const cIdx = rest.findIndex((x) => x === "-c" || /^-[a-zA-Z]*c[a-zA-Z]*$/.test(x));
      if (cIdx >= 0 && rest[cIdx + 1]) {
        const hit = checkCommandRecursive(rest[cIdx + 1], depth + 1, curCwd, allowedRoots);
        if (hit) return hit;
      }
    }
    if (bin === "eval" && rest.length) {
      const hit = checkCommandRecursive(rest.join(" "), depth + 1, curCwd, allowedRoots);
      if (hit) return hit;
    }
  }
  return null;
}

function decide(payload) {
  const toolNameRaw = payload?.toolCall?.name || payload?.tool_name || "";
  const toolName = String(toolNameRaw).trim().toLowerCase();
  const args = payload?.toolCall?.args || payload?.tool_input || {};

  if (!toolName) return { decision: "allow" };

  if (toolName === "schedule") {
    return {
      decision: "deny",
      reason: "【主脑硬约束拦截】主脑禁止使用原生 schedule 挂起当前回合，请改用 Persona MCP 工具 schedule_followup / schedule_routine / watch_source，并立即结束本轮回复用户。",
    };
  }

  if (BLOCKED_NATIVE_TOOLS.has(toolName)) {
    return {
      decision: "deny",
      reason: "【主脑硬约束拦截】主脑只负责决策、判断、分发与督办，严禁调用原生 " + toolNameRaw + "（会把主脑会话锁死在 working 导致飞书消息排队超时）。请一律改用 Persona MCP 工具 task_plan 异步派发独立 WorkAgent（派完立刻结束本轮回复用户），或用 agent_send / conversation_send 跨会话沟通。",
    };
  }

  if (WRITE_TOOLS.has(toolName)) {
    const rawTarget = args.Path || args.AbsolutePath || args.TargetFile || args.file_path || args.path || args.notebook_path || args.target_path || args.filename || "";
    if (typeof rawTarget !== "string" || !rawTarget.trim()) {
      // Fail-closed: if a write tool is invoked with an unrecognized path argument key, block it instead of allowing bypass.
      return {
        decision: "deny",
        reason: "【主脑硬约束拦截】写文件工具（" + toolNameRaw + "）缺少可校验的目标路径参数，已按 fail-closed 原则拦截。如需改代码请调 Persona MCP 工具 task_plan 派发独立 WorkAgent。",
      };
    }
    const cwd = typeof payload?.cwd === "string" && payload.cwd ? payload.cwd : ASSISTANT_DIR;
    let target = rawTarget.trim();
    if (target.startsWith("~/")) {
      target = join(dirname(PERSONA_HOME), target.slice(2));
    } else if (!isAbsolute(target)) {
      target = resolve(cwd, target);
    }
    if (isProtectedPath(target)) {
      return {
        decision: "deny",
        reason: "【主脑硬约束拦截】禁止修改或覆盖主脑守卫配置与规则文件（" + target + "）。",
      };
    }
    const allowedRoots = getAllowedWriteRoots(payload);
    if (!allowedRoots.some((root) => isWithin(target, root))) {
      return {
        decision: "deny",
        reason: "【主脑硬约束拦截】主脑只负责决策与分发，严禁直接修改业务仓或外部路径文件（" + target + "）。请调 Persona MCP 工具 task_plan 派发独立 WorkAgent 在隔离 worktree 执行。",
      };
    }
    return { decision: "allow" };
  }

  if (SHELL_TOOLS.has(toolName)) {
    if (args.IsDaemon === true || args.isDaemon === true) {
      return {
        decision: "deny",
        reason: "【主脑硬约束拦截】主脑禁止启动后台常驻服务（IsDaemon=true），请通过 task_plan 派发 WorkAgent 执行。",
      };
    }
    const cmd = typeof args.CommandLine === "string" ? args.CommandLine : (typeof args.command === "string" ? args.command : "");
    const cwd = typeof payload?.cwd === "string" && payload.cwd ? payload.cwd : ASSISTANT_DIR;
    const hit = checkCommandRecursive(cmd, 0, cwd, getAllowedWriteRoots(payload));
    if (hit) {
      return {
        decision: "deny",
        reason: "【主脑硬约束拦截】主脑只负责决策、判断、分发与督办，禁止在主脑会话直接执行：" + hit + "。具体开发、构建、测试、改仓与验证活请一律调 Persona MCP 工具 task_plan 异步派给独立 WorkAgent，派完立即结束本轮回复用户。",
      };
    }
    return { decision: "allow" };
  }

  return { decision: "allow" };
}

const engine = parseEngine(process.argv);
try {
  const raw = readFileSync(0, "utf8");
  const payload = raw.trim() ? JSON.parse(raw) : {};
  const out = decide(payload);
  emit(engine, out.decision, out.reason || "");
} catch {
  emit(engine, "allow", "");
}
`

// EnsurePersonaMainBrainGuard idempotently installs hard PreToolUse guardrails and always-on
// dispatcher rules into <personaHome>/assistant/ for both Antigravity (.agents/) and Claude Code
// (.claude/). It never modifies Persona's auto-generated CLAUDE.md/AGENTS.md or unrelated hooks.
func EnsurePersonaMainBrainGuard(personaHome string) (updated bool, paths []string, err error) {
	home := resolvePersonaHomePath(personaHome)
	if home == "" {
		return false, nil, nil
	}
	if fi, statErr := os.Stat(home); statErr != nil || !fi.IsDir() {
		return false, nil, nil
	}

	assistantDir := filepath.Join(home, "assistant")
	if fi, statErr := os.Stat(assistantDir); statErr != nil || !fi.IsDir() {
		return false, nil, nil
	}

	// 1. Shared guard script under assistant/.agents/main-brain-guard.mjs
	agentsDir := filepath.Join(assistantDir, ".agents")
	guardScriptPath := filepath.Join(agentsDir, MainBrainGuardScriptName)
	changed, wErr := writeFileAtomicIfChanged(guardScriptPath, []byte(MainBrainGuardScript), 0o755)
	if wErr != nil {
		return updated, paths, wErr
	}
	if changed {
		updated = true
		paths = append(paths, guardScriptPath)
	}

	// 2. AGY workspace hooks.json (merge only our named hook key)
	agyHooksPath := filepath.Join(agentsDir, "hooks.json")
	agyCmd := buildGuardShellCommand(guardScriptPath, "agy")
	changed, wErr = ensureAGYHooksJSON(agyHooksPath, agyCmd)
	if wErr != nil {
		return updated, paths, wErr
	}
	if changed {
		updated = true
		paths = append(paths, agyHooksPath)
	}

	// 3. AGY always_on rule
	agyRulePath := filepath.Join(agentsDir, "rules", MainBrainRuleFileName)
	changed, wErr = writeFileAtomicIfChanged(agyRulePath, []byte(MainBrainRuleMarkdownAGY), 0o644)
	if wErr != nil {
		return updated, paths, wErr
	}
	if changed {
		updated = true
		paths = append(paths, agyRulePath)
	}

	// 4. Claude Code project-local settings hook (merge only our PreToolUse entry)
	claudeDir := filepath.Join(assistantDir, ".claude")
	claudeSettingsPath := filepath.Join(claudeDir, "settings.local.json")
	claudeCmd := buildGuardShellCommand(guardScriptPath, "claude")
	changed, wErr = ensureClaudeSettingsJSON(claudeSettingsPath, claudeCmd)
	if wErr != nil {
		return updated, paths, wErr
	}
	if changed {
		updated = true
		paths = append(paths, claudeSettingsPath)
	}

	// 5. Claude Code rule
	claudeRulePath := filepath.Join(claudeDir, "rules", MainBrainRuleFileName)
	changed, wErr = writeFileAtomicIfChanged(claudeRulePath, []byte(MainBrainRuleMarkdownClaude), 0o644)
	if wErr != nil {
		return updated, paths, wErr
	}
	if changed {
		updated = true
		paths = append(paths, claudeRulePath)
	}

	return updated, paths, nil
}

func resolvePersonaHomePath(personaHome string) string {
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
	return home
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildGuardShellCommand(scriptPath, engine string) string {
	fallback := `{"decision":"allow"}`
	if engine == "claude" {
		fallback = `{}`
	}
	inner := fmt.Sprintf(
		`NODE=$(command -v /opt/homebrew/bin/node || command -v /usr/local/bin/node || command -v node || true); if [ -n "$NODE" ] && [ -r %s ]; then exec "$NODE" %s --engine %s; else cat >/dev/null 2>&1; printf '%%s\n' %s; fi`,
		shellSingleQuote(scriptPath),
		shellSingleQuote(scriptPath),
		engine,
		shellSingleQuote(fallback),
	)
	return "/bin/sh -c " + shellSingleQuote(inner)
}

func ensureAGYHooksJSON(path, command string) (bool, error) {
	root := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &root); err != nil {
			// Refuse to clobber malformed user hooks.json
			return false, fmt.Errorf("parse existing %s: %w", path, err)
		}
	}
	root[MainBrainGuardHookKey] = map[string]any{
		"PreToolUse": []any{
			map[string]any{
				"matcher": agyPreToolMatcher,
				"hooks": []any{
					map[string]any{
						"type":    "command",
						"command": command,
						"timeout": 10,
					},
				},
			},
		},
	}
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	data = append(data, '\n')
	return writeFileAtomicIfChanged(path, data, 0o644)
}

func ensureClaudeSettingsJSON(path, command string) (bool, error) {
	root := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &root); err != nil {
			return false, fmt.Errorf("parse existing %s: %w", path, err)
		}
	}
	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok || hooksMap == nil {
		hooksMap = map[string]any{}
	}
	var existingPre []any
	if cur, ok := hooksMap["PreToolUse"].([]any); ok {
		for _, item := range cur {
			if isOurClaudeGuardEntry(item) {
				continue
			}
			existingPre = append(existingPre, item)
		}
	}
	existingPre = append(existingPre, map[string]any{
		"matcher": claudePreToolMatcher,
		"hooks": []any{
			map[string]any{
				"type":    "command",
				"command": command,
				"timeout": 10,
			},
		},
	})
	hooksMap["PreToolUse"] = existingPre
	root["hooks"] = hooksMap

	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return false, err
	}
	data = append(data, '\n')
	return writeFileAtomicIfChanged(path, data, 0o644)
}

func isOurClaudeGuardEntry(item any) bool {
	m, ok := item.(map[string]any)
	if !ok {
		return false
	}
	hs, ok := m["hooks"].([]any)
	if !ok {
		return false
	}
	for _, h := range hs {
		hm, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if cmd, ok := hm["command"].(string); ok && strings.Contains(cmd, MainBrainGuardScriptName) {
			return true
		}
	}
	return false
}

func writeFileAtomicIfChanged(path string, data []byte, perm os.FileMode) (bool, error) {
	if existing, err := os.ReadFile(path); err == nil && string(existing) == string(data) {
		_ = os.Chmod(path, perm)
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}
