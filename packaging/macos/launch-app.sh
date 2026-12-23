#!/usr/bin/env bash
# Author: xiaolicheng
# Persona Lark — macOS Native Desktop Manager (.app launcher)
# Zero terminal window; auto-installs bundled Persona sidebar extension, discovers dynamic Hub port,
# guides AI model / custom work roles / Feishu bot setup, and keeps launchd daemons running on close.
set -uo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
RES="$(cd "$DIR/../Resources" && pwd)"
APP_BIN="$DIR/persona-lark"
[[ -x "$APP_BIN" ]] || APP_BIN="$DIR/persona-lark-studio"

resolve_home() {
  if [[ -n "${PERSONA_LARK_HOME:-}" ]]; then
    printf '%s' "$PERSONA_LARK_HOME"
    return
  fi
  if [[ -n "${PERSONA_LARK_STUDIO_HOME:-}" ]]; then
    printf '%s' "$PERSONA_LARK_STUDIO_HOME"
    return
  fi
  if [[ -d "$HOME/.persona-lark" ]]; then
    printf '%s' "$HOME/.persona-lark"
    return
  fi
  if [[ -f "$HOME/.persona-lark-studio/config.json" || -f "$HOME/.persona-lark-studio/inbox.json" ]]; then
    printf '%s' "$HOME/.persona-lark-studio"
    return
  fi
  printf '%s' "$HOME/.persona-lark"
}

LARK_HOME="$(resolve_home)"
STABLE_BIN="$LARK_HOME/persona-lark"

mkdir -p "$LARK_HOME/logs"
chmod 700 "$LARK_HOME" "$LARK_HOME/logs" 2>/dev/null || true

# Sync bundled binary & Persona sidebar extension to stable user path so launchd/personad never depend on a mounted .dmg.
if [[ -x "$APP_BIN" ]]; then
  if [[ ! -x "$STABLE_BIN" ]] || ! cmp -s "$APP_BIN" "$STABLE_BIN" 2>/dev/null; then
    cp -f "$APP_BIN" "$STABLE_BIN.tmp" && chmod 755 "$STABLE_BIN.tmp" && mv -f "$STABLE_BIN.tmp" "$STABLE_BIN"
  fi
fi

BUNDLED_EXT="$RES/extensions/lark-studio"
STABLE_EXT="$LARK_HOME/extensions/lark-studio"
if [[ -f "$BUNDLED_EXT/persona-extension.json" ]]; then
  mkdir -p "$LARK_HOME/extensions"
  rm -rf "$STABLE_EXT.tmp"
  cp -R "$BUNDLED_EXT" "$STABLE_EXT.tmp" 2>/dev/null && rm -rf "$STABLE_EXT" && mv "$STABLE_EXT.tmp" "$STABLE_EXT" || true
fi

BIN="$STABLE_BIN"
[[ -x "$BIN" ]] || BIN="$APP_BIN"

# Ensure local Persona sidebar extension is automatically registered/upgraded when Persona is present.
EXT_ARG=()
if [[ -f "$STABLE_EXT/persona-extension.json" ]]; then
  EXT_ARG=(--extension-dir "$STABLE_EXT")
fi
"$BIN" setup-sidebar --home "$LARK_HOME" "${EXT_ARG[@]}" --json >/dev/null 2>&1 || true

alert_info() {
  local title="$1"
  local msg="$2"
  osascript - "$title" "$msg" <<'APPLESCRIPT' >/dev/null 2>&1 || true
on run argv
  display dialog (item 2 of argv) with title (item 1 of argv) buttons {"好"} default button "好"
end run
APPLESCRIPT
}

prompt_text() {
  local title="$1"
  local prompt="$2"
  local def="$3"
  local hidden="$4"
  osascript - "$title" "$prompt" "$def" "$hidden" <<'APPLESCRIPT' 2>/dev/null
on run argv
  set dlgTitle to item 1 of argv
  set dlgPrompt to item 2 of argv
  set dlgDef to item 3 of argv
  set isHidden to item 4 of argv
  if isHidden is "1" then
    set r to display dialog dlgPrompt with title dlgTitle default answer dlgDef with hidden answer buttons {"取消", "下一步"} default button "下一步"
  else
    set r to display dialog dlgPrompt with title dlgTitle default answer dlgDef buttons {"取消", "下一步"} default button "下一步"
  end if
  return text returned of r
end run
APPLESCRIPT
}

read_sidebar_json() {
  "$BIN" setup-sidebar --home "$LARK_HOME" --status --json 2>/dev/null || echo '{}'
}

read_model_json() {
  "$BIN" setup-model --home "$LARK_HOME" --status --json 2>/dev/null || echo '{}'
}

extract_json_field() {
  local raw="$1"
  local key="$2"
  python3 - "$raw" "$key" <<'PY' 2>/dev/null || true
import json, sys
try:
    d = json.loads(sys.argv[1])
except Exception:
    sys.exit(0)
v = d.get(sys.argv[2], "")
if isinstance(v, bool):
    print("true" if v else "false")
elif v is not None:
    print(str(v))
PY
}

probe_status_summary() {
  local svc_raw mod_raw sb_raw
  svc_raw="$("$BIN" service status --home "$LARK_HOME" --json 2>/dev/null || echo '{}')"
  mod_raw="$(read_model_json)"
  sb_raw="$(read_sidebar_json)"
  python3 - "$svc_raw" "$mod_raw" "$sb_raw" "$LARK_HOME" <<'PY' 2>/dev/null || echo "状态检测中..."
import json, sys
from pathlib import Path

def parse(s):
    try:
        return json.loads(s)
    except Exception:
        return {}

st, md, sb, home = parse(sys.argv[1]), parse(sys.argv[2]), parse(sys.argv[3]), Path(sys.argv[4])

live_url = st.get("studio_url") or "动态回环端口"
api_str = f"● 运行中 ({live_url}, PID {st.get('studio_pid')})" if st.get("studio_running") else "○ 未运行"
br_str = f"● 运行中 (PID {st.get('bridge_pid')})" if st.get("bridge_running") else "○ 未运行"

bot_str = "待绑定"
cfg_path = home / "config.json"
if cfg_path.exists():
    try:
        cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
        cb = cfg.get("command_bot") or {}
        if cb.get("enabled") and (cb.get("app_id") or cb.get("bot_name")):
            bot_str = "已绑定 · " + (cb.get("bot_name") or cb.get("app_id"))
    except Exception:
        pass

hub_url = sb.get("hub_url") or "http://127.0.0.1:18660"
hub_str = f"● 在线 ({hub_url})" if sb.get("hub_online") else f"○ 未启动 (探测 {hub_url})"
ext_str = "已装" if sb.get("lark_studio_installed") else "未装"
mod_str = md.get("summary") or "未检测"

print(f"① AI 模型：{mod_str}")
print(f"② 飞书机器人：{bot_str}   |   工作角色：{md.get('work_roles_enabled', 9)}/{md.get('work_roles_count', 9)}")
print(f"③ 后台服务：API {api_str} | 桥接 {br_str}")
print(f"④ Persona 基座：{hub_str} | 侧边栏扩展：{ext_str}")
PY
}

read_cfg_field() {
  local key="$1"
  python3 - "$LARK_HOME/config.json" "$key" <<'PY' 2>/dev/null || true
import json, sys
from pathlib import Path
p = Path(sys.argv[1])
if not p.exists():
    sys.exit(0)
try:
    cfg = json.loads(p.read_text(encoding="utf-8"))
except Exception:
    sys.exit(0)
cur = cfg
for part in sys.argv[2].split("."):
    if isinstance(cur, dict):
        cur = cur.get(part)
    else:
        cur = ""
        break
if isinstance(cur, str):
    print(cur)
PY
}

run_model_wizard() {
  local prov_choice primary pool_prov api_key base_url model_name preset_choice preset_val
  prov_choice="$(osascript <<'APPLESCRIPT' 2>/dev/null || true
choose from list {"Codex (OpenAI)", "Claude (Anthropic)", "Gemini (AGY)", "智谱 GLM (API Key)", "CodeBuddy (免费替补)"} with title "配置 AI 模型 · 第 1/3 步" with prompt "请选择首选 AI 模型引擎：" default items {"Codex (OpenAI)"} OK button name "下一步" cancel button name "取消"
APPLESCRIPT
)"
  [[ -z "$prov_choice" || "$prov_choice" == "false" ]] && return 0

  primary="codex"
  pool_prov="codex"
  case "$prov_choice" in
    Claude*) primary="claude"; pool_prov="claude" ;;
    Gemini*) primary="agy"; pool_prov="gemini" ;;
    智谱*) primary="glm"; pool_prov="glm" ;;
    CodeBuddy*) primary="codebuddy"; pool_prov="" ;;
  esac

  api_key=""
  base_url=""
  model_name=""
  if [[ -n "$pool_prov" ]]; then
    api_key="$(prompt_text "配置 AI 模型 · 第 2/3 步" "可选：粘贴 ${prov_choice} API Key（写入 macOS Keychain 加密存储；若已用 CLI OAuth 登录直接留空点下一步）：" "" "1")" || return 0
    if [[ -n "$api_key" ]]; then
      local def_base=""
      [[ "$pool_prov" == "glm" ]] && def_base="https://open.bigmodel.cn/api/anthropic"
      base_url="$(prompt_text "配置 AI 模型 · 可选 Base URL" "可选：自定义 API Base URL（默认回车即可）：" "$def_base" "0")" || return 0
      model_name="$(prompt_text "配置 AI 模型 · 可选模型名" "可选：指定模型名称（留空使用默认）：" "" "0")" || return 0
    fi
  fi

  preset_choice="$(osascript <<'APPLESCRIPT' 2>/dev/null || true
choose from list {"保持当前角色不变", "标准研发团队（9 角色：4技术+1产品+1设计+2审核+1快手）", "个人极简模式（2 角色：1技术+1快手）", "高配并行团队（13 角色：6技术+1产品+1设计+3审核+1测试+1快手）", "+1 扩容新增 1 位技术角色（自动异构配模）", "+ 添加专职测试角色 @qa"} with title "配置工作角色 · 第 3/3 步" with prompt "可选择工作角色团队规模，或一键扩容自定义角色：" default items {"保持当前角色不变"} OK button name "保存" cancel button name "取消"
APPLESCRIPT
)"
  [[ -z "$preset_choice" || "$preset_choice" == "false" ]] && return 0

  local args=(setup-model --home "$LARK_HOME" --primary-provider "$primary")
  if [[ -n "$api_key" ]]; then
    args+=(--provider "$pool_prov" --api-key-env PERSONA_SETUP_MODEL_KEY)
    [[ -n "$base_url" ]] && args+=(--base-url "$base_url")
    [[ -n "$model_name" ]] && args+=(--model "$model_name")
  fi
  case "$preset_choice" in
    标准研发*) args+=(--role-preset standard) ;;
    个人极简*) args+=(--role-preset minimal) ;;
    高配并行*) args+=(--role-preset high) ;;
    "+1 扩容"*) args+=(--scale-role dev) ;;
    "+ 添加专职测试"*) args+=(--add-template qa) ;;
  esac

  local out rc=0
  out="$(PERSONA_SETUP_MODEL_KEY="$api_key" "$BIN" "${args[@]}" 2>&1)" || rc=$?
  unset api_key
  if [[ "$rc" -eq 0 ]]; then
    alert_info "AI 模型与角色配置已保存" "$out"
  else
    alert_info "保存失败" "$out"
  fi
}

run_bot_wizard() {
  local dom_choice domain cur_app cur_owner cur_dig cmd_app cmd_secret owner_id dig_app dig_secret
  dom_choice="$(osascript <<'APPLESCRIPT' 2>/dev/null || true
choose from list {"Lark 国际版 (larksuite.com)", "飞书国内版 (feishu.cn)"} with title "绑定飞书机器人 · 第 1/3 步" with prompt "请选择你的飞书 / Lark 平台版本：" default items {"Lark 国际版 (larksuite.com)"} OK button name "下一步" cancel button name "取消"
APPLESCRIPT
)"
  [[ -z "$dom_choice" || "$dom_choice" == "false" ]] && return 0
  if [[ "$dom_choice" == *"feishu.cn"* ]]; then
    domain="feishu.cn"
  else
    domain="larksuite.com"
  fi

  cur_app="$(read_cfg_field "command_bot.app_id")"
  cur_owner="$(read_cfg_field "owner_open_id")"
  cur_dig="$(read_cfg_field "digest_bot.app_id")"

  cmd_app="$(prompt_text "绑定飞书机器人 · 第 2/3 步" "请输入指挥 Bot App ID（必填，形如 cli_xxxx）：" "$cur_app" "0")" || return 0
  cmd_app="${cmd_app#"${cmd_app%%[![:space:]]*}"}"
  cmd_app="${cmd_app%"${cmd_app##*[![:space:]]}"}"
  if [[ -z "$cmd_app" ]]; then
    alert_info "提示" "未填写指挥 Bot App ID，已取消配置。"
    return 0
  fi

  cmd_secret="$(prompt_text "绑定飞书机器人 · 密钥" "请输入指挥 Bot App Secret（写入 macOS Keychain 加密存储；留空保留原密钥）：" "" "1")" || return 0
  owner_id="$(prompt_text "绑定飞书机器人 · Open ID（选填）" "请输入你的飞书 Open ID（形如 ou_xxxx，用于接收验收测试卡与白名单；可留空跳过）：" "$cur_owner" "0")" || return 0
  dig_app="$(prompt_text "绑定飞书机器人 · 日报 Bot（选填）" "如需双 Bot 分轨，可填只读日报 Bot App ID；直接点「下一步」跳过先跑单 Bot：" "$cur_dig" "0")" || return 0
  dig_secret=""
  if [[ -n "$dig_app" ]]; then
    dig_secret="$(prompt_text "绑定飞书机器人 · 日报 Bot 密钥" "请输入只读日报 Bot App Secret（留空保留原密钥）：" "" "1")" || return 0
  fi

  local args=(init --home "$LARK_HOME" --non-interactive --skip-model --domain "$domain" --app-id "$cmd_app" --install-service)
  [[ -n "$owner_id" ]] && args+=(--owner-open-id "$owner_id")
  [[ -n "$dig_app" ]] && args+=(--digest-app-id "$dig_app")
  [[ -n "$cmd_secret" ]] && args+=(--app-secret-env PERSONA_INIT_CMD_SECRET)
  [[ -n "$dig_secret" ]] && args+=(--digest-secret-env PERSONA_INIT_DIG_SECRET)

  local out rc=0
  out="$(PERSONA_INIT_CMD_SECRET="$cmd_secret" PERSONA_INIT_DIG_SECRET="$dig_secret" "$BIN" "${args[@]}" 2>&1)" || rc=$?
  unset cmd_secret dig_secret
  if [[ "$rc" -eq 0 ]]; then
    alert_info "机器人绑定完成（后台服务已启动）" "飞书机器人凭据已校验并存入 macOS Keychain，开机后台服务已启动。\n\n可在主菜单打开 Persona 控制台、把 Persona 挂进 Lark 左侧栏，或发送验收测试卡。"
  else
    alert_info "校验或保存未通过" "$out"
  fi
}

open_persona_browser() {
  local fallback_url="$1"
  local out rc=0
  out="$("$BIN" persona-login --home "$LARK_HOME" --target browser --open 2>&1)" || rc=$?
  if [[ "$rc" -ne 0 ]]; then
    if [[ -n "$fallback_url" ]]; then
      open "$fallback_url"
    fi
    alert_info "打开 Persona 登录提示" "已尝试打开 Persona 控制台，但自动换票未成功：\n$out\n\n如果页面弹出「连接到 Persona」登录框，请在主菜单点「复制 Persona 专属登录链接」后粘贴（切勿粘贴 applink 链接）。"
  fi
}

open_persona_lark_sidebar() {
  local fallback_link="$1"
  "$BIN" setup-sidebar --home "$LARK_HOME" "${EXT_ARG[@]}" >/dev/null 2>&1 || true
  if [[ -x "$BIN" ]]; then
    # Run in background so temporary local one-time handoff listener never blocks AppleScript UI.
    "$BIN" persona-login --home "$LARK_HOME" --target lark --open >/dev/null 2>&1 &
  elif [[ -n "$fallback_link" ]]; then
    open "$fallback_link"
  else
    alert_info "未生成侧边栏链接" "请先检查 Persona 基座配置。"
  fi
}

copy_persona_login_link() {
  local out rc=0
  out="$("$BIN" persona-login --home "$LARK_HOME" --target copy 2>&1)" || rc=$?
  out="$(printf '%s' "$out" | tr -d '\r\n')"
  if [[ "$rc" -eq 0 && "$out" == http* ]]; then
    printf '%s' "$out" | pbcopy
    alert_info "已复制 Persona 专属登录链接" "已为本机生成独立的浏览器专属登录链接并复制到剪贴板。\n\n使用方法：\n1. 切回弹出「连接到 Persona」的浏览器或 Lark 侧边栏页面；\n2. 在输入框直接粘贴并点「登录」即可（请勿粘贴 applink.larksuite.com 链接）。\n\n安全说明：该链接不包含总钥匙，后续可随时在 Persona「设置 › 设备」中单独撤销。"
  else
    alert_info "未能自动生成登录链接" "$out\n\n若连接的是他人部署的远程 Persona，请在已登录设备打开「设置 › 设备 › 连接新设备 › 浏览器」点击「拷贝登录链接」。"
  fi
}

# First-launch guided prompt: immediately tell new users where to go instead of dropping them in a cold menu.
FIRST_MARKER="$LARK_HOME/.first_launch_guided"
if [[ ! -f "$FIRST_MARKER" ]]; then
  touch "$FIRST_MARKER" 2>/dev/null || true
  SB_INIT="$(read_sidebar_json)"
  INIT_URL="$(extract_json_field "$SB_INIT" "hub_url")"
  INIT_ONLINE="$(extract_json_field "$SB_INIT" "hub_online")"
  INIT_LINK="$(extract_json_field "$SB_INIT" "lark_sidebar_applink")"
  [[ -z "$INIT_URL" ]] && INIT_URL="http://127.0.0.1:18660"

  if [[ "$INIT_ONLINE" == "true" ]]; then
    FIRST_BTN="$(osascript - "$INIT_URL" <<'APPLESCRIPT' 2>/dev/null || true
on run argv
  set hubUrl to item 1 of argv
  set r to display dialog ("欢迎使用 Persona Lark！\n\n已检测到在线 Persona 基座（" & hubUrl & "），并已自动为你安装/更新「飞书协同」侧边栏扩展。\n\n点击下方按钮会自动为你完成本机免密登录并直达工作台（无需手动找登录链接）：") with title "Persona Lark · 首次启动引导" buttons {"进入桌面管家", "在 Lark 左侧栏打开", "立即打开 Persona"} default button "立即打开 Persona"
  return button returned of r
end run
APPLESCRIPT
)"
    if [[ "$FIRST_BTN" == "立即打开 Persona" ]]; then
      open_persona_browser "$INIT_URL"
    elif [[ "$FIRST_BTN" == "在 Lark 左侧栏打开" ]]; then
      open_persona_lark_sidebar "$INIT_LINK"
    fi
  else
    FIRST_BTN="$(osascript - "$INIT_URL" <<'APPLESCRIPT' 2>/dev/null || true
on run argv
  set hubUrl to item 1 of argv
  set r to display dialog ("欢迎使用 Persona Lark！\n\n当前尚未检测到运行中的 Persona 基座（探测地址：" & hubUrl & "）。\n\n你可以按下面 2 步直接开始：\n1. 先配置 AI 模型（Codex / Claude / Gemini / 智谱 GLM）与工作角色；\n2. 绑定飞书机器人即可在飞书里使用（若稍后启动 Persona，会自动接通侧边栏）。") with title "Persona Lark · 首次启动引导" buttons {"稍后", "第 1 步：配置 AI 模型"} default button "第 1 步：配置 AI 模型"
  return button returned of r
end run
APPLESCRIPT
)"
    if [[ "$FIRST_BTN" == "第 1 步：配置 AI 模型" ]]; then
      run_model_wizard
    fi
  fi
fi

# Main interactive macOS desktop manager loop (zero terminal window)
while true; do
  SUMMARY="$(probe_status_summary)"
  SB_JSON="$(read_sidebar_json)"
  HUB_URL="$(extract_json_field "$SB_JSON" "hub_url")"
  HUB_ONLINE="$(extract_json_field "$SB_JSON" "hub_online")"
  LARK_LINK="$(extract_json_field "$SB_JSON" "lark_sidebar_applink")"
  [[ -z "$HUB_URL" ]] && HUB_URL="http://127.0.0.1:18660"

  HUB_LABEL="打开 Persona 控制台（${HUB_URL}）"
  if [[ "$HUB_ONLINE" != "true" ]]; then
    HUB_LABEL="打开 Persona 控制台（未启动 · 探测 ${HUB_URL}）"
  fi

  CHOICE="$(osascript - "$SUMMARY" "$HUB_LABEL" <<'APPLESCRIPT' 2>/dev/null || true
on run argv
  set statusText to item 1 of argv
  set hubOpt to item 2 of argv
  set opts to {hubOpt, "在 Lark / 飞书桌面客户端左侧栏打开 Persona（自动免密）", "复制 Persona 专属登录链接（遇登录页粘贴用）", "① 配置 AI 模型与自定义工作角色（含 API Key / +1 扩容）", "② 绑定飞书机器人（单 Bot 即刻起步）", "③ 一键启动 / 重启开机后台服务（无黑窗）", "一键安装 / 修复 Persona 侧边栏扩展", "发送飞书 Card 2.0 验收测试卡", "运行 8 项端到端健康体检", "打开日志与配置目录（Finder）", "停止后台服务（保留全部配置）", "卸载开机自启服务（保留个人数据）", "关闭本窗口（后台继续运行）"}
  set picked to choose from list opts with title "Persona Lark · 飞书协同（macOS 桌面管家）" with prompt statusText default items {item 1 of opts} OK button name "执行" cancel button name "关闭窗口"
  if picked is false then
    return ""
  end if
  return item 1 of picked
end run
APPLESCRIPT
)"

  case "$CHOICE" in
    ""|"关闭本窗口（后台继续运行）")
      exit 0
      ;;
    "打开 Persona 控制台"*)
      if [[ "$HUB_ONLINE" == "true" ]]; then
        open_persona_browser "$HUB_URL"
      else
        alert_info "Persona 基座尚未运行" "当前未探测到运行中的 Persona 基座（探测地址：${HUB_URL}）。\n\n· 如已安装 Persona，请先启动 Persona 后再打开 ${HUB_URL}；\n· 如暂不安装 Persona，直接在本管家完成「① 配置 AI 模型」和「② 绑定飞书机器人」即可在飞书中使用。"
      fi
      ;;
    "在 Lark / 飞书桌面客户端左侧栏打开 Persona"*)
      if [[ "$HUB_ONLINE" == "true" ]]; then
        open_persona_lark_sidebar "$LARK_LINK"
      else
        alert_info "Persona 基座尚未运行" "当前未探测到运行中的 Persona 基座（探测地址：${HUB_URL}），请先启动 Persona 后再打开 Lark 左侧栏。"
      fi
      ;;
    "复制 Persona 专属登录链接"*)
      copy_persona_login_link
      ;;
    "① 配置 AI 模型"*)
      run_model_wizard
      ;;
    "② 绑定飞书机器人"*)
      run_bot_wizard
      ;;
    "③ 一键启动 / 重启开机后台服务"*)
      out="$("$BIN" service install --home "$LARK_HOME" 2>&1)" && \
        alert_info "后台服务已启动" "已通过 launchd 注册并启动双后台常驻服务（本地动态 API + 飞书桥接）。\n\n$out\n\n现在可以放心关闭本窗口，重启 Mac 也会自动恢复。" || \
        alert_info "启动后台服务失败" "$out"
      ;;
    "一键安装 / 修复 Persona 侧边栏扩展")
      out="$("$BIN" setup-sidebar --home "$LARK_HOME" "${EXT_ARG[@]}" 2>&1)" || true
      alert_info "侧边栏探测与安装结果" "$out"
      ;;
    "发送飞书 Card 2.0 验收测试卡")
      out="$("$BIN" doctor --home "$LARK_HOME" --test-card 2>&1)" && \
        alert_info "验收测试卡已发送" "$out" || \
        alert_info "发送失败" "$out"
      ;;
    "运行 8 项端到端健康体检")
      out="$("$BIN" doctor --home "$LARK_HOME" 2>&1)" || true
      alert_info "8 项系统健康体检" "$out"
      ;;
    "打开日志与配置目录（Finder）")
      open "$LARK_HOME/logs"
      ;;
    "停止后台服务"*)
      out="$("$BIN" service stop --home "$LARK_HOME" 2>&1)" && \
        alert_info "后台服务已停止" "$out" || \
        alert_info "停止服务提示" "$out"
      ;;
    "卸载开机自启服务"*)
      out="$("$BIN" service uninstall --home "$LARK_HOME" 2>&1)" && \
        alert_info "已卸载开机自启" "$out" || \
        alert_info "卸载提示" "$out"
      ;;
  esac
done
