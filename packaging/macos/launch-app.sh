#!/usr/bin/env bash
# Author: xiaolicheng
# Persona Lark Studio — macOS Native Desktop Manager (.app launcher)
# Zero terminal window; closing this dialog never stops the launchd background services.
set -uo pipefail

DIR="$(cd "$(dirname "$0")" && pwd)"
RES="$(cd "$DIR/../Resources" && pwd)"
APP_BIN="$DIR/persona-lark-studio"
STUDIO_HOME="${PERSONA_LARK_STUDIO_HOME:-$HOME/.persona-lark-studio}"
STABLE_BIN="$STUDIO_HOME/persona-lark-studio"

mkdir -p "$STUDIO_HOME/logs"
chmod 700 "$STUDIO_HOME" "$STUDIO_HOME/logs" 2>/dev/null || true

# Sync bundled binary to stable user path so launchd never depends on a mounted .dmg volume.
if [[ -x "$APP_BIN" ]]; then
  if [[ ! -x "$STABLE_BIN" ]] || ! cmp -s "$APP_BIN" "$STABLE_BIN" 2>/dev/null; then
    cp -f "$APP_BIN" "$STABLE_BIN.tmp" && chmod 755 "$STABLE_BIN.tmp" && mv -f "$STABLE_BIN.tmp" "$STABLE_BIN"
  fi
fi

BIN="$STABLE_BIN"
[[ -x "$BIN" ]] || BIN="$APP_BIN"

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

probe_status_summary() {
  local raw
  raw="$("$BIN" service status --home "$STUDIO_HOME" --json 2>/dev/null || echo '{}')"
  python3 - "$raw" "$STUDIO_HOME" <<'PY' 2>/dev/null || echo "后台状态检测中..."
import json, socket, sys
from pathlib import Path

raw, home = sys.argv[1], Path(sys.argv[2])
try:
    st = json.loads(raw)
except Exception:
    st = {}

api_str = f"● 运行中 (PID {st.get('studio_pid')})" if st.get("studio_running") else "○ 未运行"
br_str = f"● 运行中 (PID {st.get('bridge_pid')})" if st.get("bridge_running") else "○ 未运行"

bot_str = "尚未配置"
cfg_path = home / "config.json"
if cfg_path.exists():
    try:
        cfg = json.loads(cfg_path.read_text(encoding="utf-8"))
        cb = cfg.get("command_bot") or {}
        if cb.get("enabled") and (cb.get("app_id") or cb.get("bot_name")):
            bot_str = cb.get("bot_name") or cb.get("app_id")
    except Exception:
        pass

hub_on = False
try:
    with socket.create_connection(("127.0.0.1", 18660), timeout=0.3):
        hub_on = True
except OSError:
    pass

print(f"本地 API 后台（18770）：{api_str}")
print(f"飞书桥接引擎（Bridge）：{br_str}")
print(f"飞书机器人：{bot_str}   |   Persona 基座：{'● 在线' if hub_on else '未启动'}")
print("说明：后台通过 launchd 开机常驻，关闭本窗口不会停止服务。")
PY
}

persona_hub_online() {
  python3 - <<'PY' 2>/dev/null
import socket, sys
try:
    with socket.create_connection(("127.0.0.1", 18660), timeout=0.3):
        sys.exit(0)
except OSError:
    sys.exit(1)
PY
}

read_cfg_field() {
  local key="$1"
  python3 - "$STUDIO_HOME/config.json" "$key" <<'PY' 2>/dev/null || true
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

run_bot_wizard() {
  local dom_choice domain cur_app cur_owner cur_dig cmd_app cmd_secret owner_id dig_app dig_secret
  dom_choice="$(osascript <<'APPLESCRIPT' 2>/dev/null || true
choose from list {"Lark 国际版 (larksuite.com)", "飞书国内版 (feishu.cn)"} with title "第 1/3 步 · 选择平台" with prompt "请选择你的飞书 / Lark 平台版本：" default items {"Lark 国际版 (larksuite.com)"} OK button name "下一步" cancel button name "取消"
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

  cmd_app="$(prompt_text "第 2/3 步 · 绑定指挥 Bot" "请输入指挥 Bot App ID（必填，形如 cli_xxxx）：" "$cur_app" "0")" || return 0
  cmd_app="${cmd_app#"${cmd_app%%[![:space:]]*}"}"
  cmd_app="${cmd_app%"${cmd_app##*[![:space:]]}"}"
  if [[ -z "$cmd_app" ]]; then
    alert_info "提示" "未填写指挥 Bot App ID，已取消配置。"
    return 0
  fi

  cmd_secret="$(prompt_text "第 2/3 步 · 指挥 Bot 密钥" "请输入指挥 Bot App Secret（写入 macOS Keychain 加密存储；留空则保留原密钥）：" "" "1")" || return 0
  owner_id="$(prompt_text "第 2/3 步 · 本人飞书 Open ID（选填）" "请输入你的飞书 Open ID（形如 ou_xxxx，用于接收验收测试卡与白名单；可留空跳过）：" "$cur_owner" "0")" || return 0
  dig_app="$(prompt_text "第 2/3 步 · 日报 Bot App ID（选填）" "如需双 Bot 分轨，可填只读日报 Bot App ID；直接点「下一步」跳过，先以单 Bot 模式跑通：" "$cur_dig" "0")" || return 0
  dig_secret=""
  if [[ -n "$dig_app" ]]; then
    dig_secret="$(prompt_text "第 2/3 步 · 日报 Bot 密钥" "请输入只读日报 Bot App Secret（留空保留原密钥）：" "" "1")" || return 0
  fi

  local args=(init --home "$STUDIO_HOME" --non-interactive --domain "$domain" --app-id "$cmd_app" --install-service)
  [[ -n "$owner_id" ]] && args+=(--owner-open-id "$owner_id")
  [[ -n "$dig_app" ]] && args+=(--digest-app-id "$dig_app")
  [[ -n "$cmd_secret" ]] && args+=(--app-secret-env PERSONA_INIT_CMD_SECRET)
  [[ -n "$dig_secret" ]] && args+=(--digest-secret-env PERSONA_INIT_DIG_SECRET)

  local out rc=0
  out="$(PERSONA_INIT_CMD_SECRET="$cmd_secret" PERSONA_INIT_DIG_SECRET="$dig_secret" "$BIN" "${args[@]}" 2>&1)" || rc=$?
  unset cmd_secret dig_secret
  if [[ "$rc" -eq 0 ]]; then
    alert_info "配置完成（第 3/3 步已自动注册后台）" "飞书机器人凭据已校验并通过 macOS Keychain 加密保存，开机常驻后台服务已启动。\n\n可在主菜单点击「发送飞书验收测试卡」确认消息通道，关闭本窗口不会影响后台运行。"
  else
    alert_info "校验或保存未通过" "$out"
  fi
}

# Main interactive macOS desktop manager loop (zero terminal window)
while true; do
  SUMMARY="$(probe_status_summary)"
  EXTRA_PERSONA=""
  if persona_hub_online; then
    EXTRA_PERSONA='"打开 Persona 基座（http://127.0.0.1:18660）",'
  fi

  CHOICE="$(osascript - "$SUMMARY" <<APPLESCRIPT 2>/dev/null || true
on run argv
  set statusText to item 1 of argv
  set opts to {${EXTRA_PERSONA}"一键启动 / 重启开机后台服务（无黑窗）", "3 步绑定飞书机器人（单 Bot 即刻起步）", "发送飞书 Card 2.0 验收测试卡", "运行 8 项端到端健康体检", "打开日志与配置目录（Finder）", "停止后台服务（保留全部配置）", "卸载开机自启服务（保留个人数据）", "关闭本窗口（后台继续运行）"}
  set picked to choose from list opts with title "飞书协同 · Persona Lark（macOS 桌面管家）" with prompt statusText default items {item 1 of opts} OK button name "执行" cancel button name "关闭窗口"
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
    "打开 Persona 基座"*)
      open "http://127.0.0.1:18660"
      ;;
    "一键启动 / 重启开机后台服务"*)
      out="$("$BIN" service install --home "$STUDIO_HOME" 2>&1)" && \
        alert_info "后台服务已启动" "已通过 launchd 注册并启动双后台常驻服务（本地 API + 飞书桥接）。\n\n$out\n\n现在可以放心关闭本窗口，重启 Mac 也会自动恢复。" || \
        alert_info "启动后台服务失败" "$out"
      ;;
    "3 步绑定飞书机器人"*)
      run_bot_wizard
      ;;
    "发送飞书 Card 2.0 验收测试卡")
      out="$("$BIN" doctor --home "$STUDIO_HOME" --test-card 2>&1)" && \
        alert_info "验收测试卡已发送" "$out" || \
        alert_info "发送失败" "$out"
      ;;
    "运行 8 项端到端健康体检")
      out="$("$BIN" doctor --home "$STUDIO_HOME" 2>&1)" || true
      alert_info "8 项系统健康体检" "$out"
      ;;
    "打开日志与配置目录（Finder）")
      open "$STUDIO_HOME/logs"
      ;;
    "停止后台服务"*)
      out="$("$BIN" service stop --home "$STUDIO_HOME" 2>&1)" && \
        alert_info "后台服务已停止" "$out" || \
        alert_info "停止服务提示" "$out"
      ;;
    "卸载开机自启服务"*)
      out="$("$BIN" service uninstall --home "$STUDIO_HOME" 2>&1)" && \
        alert_info "已卸载开机自启" "$out" || \
        alert_info "卸载提示" "$out"
      ;;
  esac
done
