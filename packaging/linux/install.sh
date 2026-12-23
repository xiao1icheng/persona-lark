#!/usr/bin/env bash
# Author: xiaolicheng
# Persona Lark — Friendly Interactive Linux Installer (Desktop & Headless SSH)
# Installs binary + bundled Persona sidebar extension, guides 4-step AI model & Bot setup,
# registers background services, and prints dynamic Persona Hub URL + Lark Sidebar AppLink.
set -euo pipefail

SRC="$(cd "$(dirname "$0")" && pwd)"
TARGET_BIN_DIR="${HOME}/.local/bin"

resolve_home() {
  if [[ -n "${PERSONA_LARK_HOME:-}" ]]; then printf '%s' "$PERSONA_LARK_HOME"; return; fi
  if [[ -n "${PERSONA_LARK_STUDIO_HOME:-}" ]]; then printf '%s' "$PERSONA_LARK_STUDIO_HOME"; return; fi
  if [[ -d "${HOME}/.persona-lark" ]]; then printf '%s' "${HOME}/.persona-lark"; return; fi
  if [[ -f "${HOME}/.persona-lark-studio/config.json" || -f "${HOME}/.persona-lark-studio/inbox.json" ]]; then
    printf '%s' "${HOME}/.persona-lark-studio"; return
  fi
  printf '%s' "${HOME}/.persona-lark"
}

LARK_HOME="$(resolve_home)"
NON_INTERACTIVE=0

for arg in "$@"; do
  case "$arg" in
    -y|--yes|--non-interactive) NON_INTERACTIVE=1 ;;
    -h|--help)
      echo "用法：./install.sh [--yes]"
      echo "  --yes  非交互模式（自动安装主程序与侧边栏扩展、补齐 PATH 并注册后台服务，保留已有配置）"
      exit 0
      ;;
  esac
done

echo "============================================================"
echo "  Persona Lark · 飞书协同（Linux 友好安装向导）"
echo "  · 动态端口防冲突 · 内嵌 Persona 侧边栏扩展 · 支持自定义工作角色"
echo "  · 个人配置与密钥保存在 ${LARK_HOME}（升级绝不覆盖）"
echo "============================================================"
echo ""

echo "[1/5] 安装主程序、内置侧边栏扩展并检查 PATH..."
mkdir -p "$TARGET_BIN_DIR" "$LARK_HOME/logs" "$LARK_HOME/templates" "$LARK_HOME/extensions"
chmod 700 "$LARK_HOME" "$LARK_HOME/logs"
BIN_SRC="$SRC/persona-lark"
[[ -x "$BIN_SRC" ]] || BIN_SRC="$SRC/persona-lark-studio"
install -m 0755 "$BIN_SRC" "$TARGET_BIN_DIR/persona-lark"
install -m 0755 "$BIN_SRC" "$LARK_HOME/persona-lark"
if [[ -d "$SRC/templates" ]]; then
  cp -f "$SRC"/templates/*.json "$LARK_HOME/templates/" 2>/dev/null || true
fi
if [[ -d "$SRC/extensions/lark-studio" ]]; then
  rm -rf "$LARK_HOME/extensions/lark-studio"
  cp -R "$SRC/extensions/lark-studio" "$LARK_HOME/extensions/lark-studio"
  echo "  ✓ 已安装内嵌 Persona 侧边栏扩展包至：$LARK_HOME/extensions/lark-studio"
fi
if [[ -f "$SRC/uninstall.sh" ]]; then
  install -m 0755 "$SRC/uninstall.sh" "$LARK_HOME/uninstall.sh"
fi
echo "  ✓ 已安装主程序至：$TARGET_BIN_DIR/persona-lark"

if [[ ":$PATH:" != *":$TARGET_BIN_DIR:"* ]]; then
  export PATH="$TARGET_BIN_DIR:$PATH"
  for rc in "$HOME/.bashrc" "$HOME/.zshrc"; do
    if [[ -f "$rc" ]] && ! grep -Fq '.local/bin' "$rc"; then
      printf '\n# Added by Persona Lark installer\nexport PATH="$HOME/.local/bin:$PATH"\n' >> "$rc"
      echo "  ✓ 已自动将 ~/.local/bin 写入 $(basename "$rc")"
    fi
  done
fi

echo ""
echo "[2/5] 检查 AI 模型与飞书机器人初始化状态..."
BOT_READY=0
if [[ -f "$LARK_HOME/config.json" ]] && grep -Eq '"app_id"[[:space:]]*:[[:space:]]*"cli_' "$LARK_HOME/config.json"; then
  BOT_READY=1
  echo "  ✓ 检测到已有配置，原样保留不覆盖。"
fi

if [[ "$BOT_READY" -eq 0 && "$NON_INTERACTIVE" -eq 0 && -t 0 ]]; then
  read -r -p "尚未完成 AI 模型与飞书机器人初始化，是否现在进入 4 步快速向导？[Y/n]: " ans || ans="n"
  if [[ -z "$ans" || "$ans" =~ ^[Yy]$ ]]; then
    "$LARK_HOME/persona-lark" init --home "$LARK_HOME" || true
  else
    echo "  已跳过，稍后随时可运行：persona-lark init（或 persona-lark setup-model）"
  fi
fi

echo ""
echo "[3/5] 注册并启动后台常驻服务（端口被占用自动顺延，关闭终端不中断）..."
if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
  if "$LARK_HOME/persona-lark" service install --home "$LARK_HOME"; then
    echo "  ✓ 已通过 systemd --user 注册开机自启并启动双后台服务。"
    if command -v loginctl >/dev/null 2>&1; then
      linger="$(loginctl show-user "$USER" -p Linger --value 2>/dev/null || true)"
      if [[ "$linger" != "yes" ]]; then
        echo "  提示：如为远程无桌面 SSH 服务器，建议执行一次 'loginctl enable-linger $USER' 以确保退出登录后继续保活。"
      fi
    fi
  else
    echo "  ! systemd --user 注册遇到问题，尝试后台静默拉起本地 API 服务..."
    nohup "$LARK_HOME/persona-lark" studio --home "$LARK_HOME" --port 18770 \
      </dev/null >>"$LARK_HOME/logs/studio.out.log" 2>>"$LARK_HOME/logs/studio.err.log" &
  fi
else
  echo "  检测到当前环境无 systemd --user（如容器 / WSL），改用 nohup 后台脱离终端启动..."
  nohup "$LARK_HOME/persona-lark" studio --home "$LARK_HOME" --port 18770 \
    </dev/null >>"$LARK_HOME/logs/studio.out.log" 2>>"$LARK_HOME/logs/studio.err.log" &
  if [[ -f "$LARK_HOME/config.json" ]] && grep -Eq '"app_id"[[:space:]]*:[[:space:]]*"cli_' "$LARK_HOME/config.json"; then
    nohup "$LARK_HOME/persona-lark" bridge --home "$LARK_HOME" \
      </dev/null >>"$LARK_HOME/logs/bridge.out.log" 2>>"$LARK_HOME/logs/bridge.err.log" &
  fi
  sleep 1
fi

echo ""
echo "[4/5] 动态探测 Persona 端口并自动配置侧边栏扩展..."
EXT_FLAGS=()
if [[ -f "$LARK_HOME/extensions/lark-studio/persona-extension.json" ]]; then
  EXT_FLAGS=(--extension-dir "$LARK_HOME/extensions/lark-studio")
fi
"$LARK_HOME/persona-lark" setup-sidebar --home "$LARK_HOME" "${EXT_FLAGS[@]}" || true

echo ""
echo "[5/5] 当前后台运行状态："
"$LARK_HOME/persona-lark" service status --home "$LARK_HOME" || true

echo ""
echo "============================================================"
echo "  安装完成！关闭本终端或断开 SSH 不会停止后台服务。"
echo ""
echo "  常用命令速查："
echo "    persona-lark setup-model          配置 AI 模型、加密 API Key 与自定义工作角色"
echo "    persona-lark setup-sidebar        动态探测 Persona 端口、安装侧边栏扩展与获取 Lark 入口链接"
echo "    persona-lark persona-login --target browser --open   本机浏览器免密打开 Persona 控制台"
echo "    persona-lark persona-login --target lark --open      Lark 左侧栏免密直登（零凭据经过外网）"
echo "    persona-lark persona-login --target copy             生成本机 Persona 专属登录链接（遇登录框粘贴用）"
echo "    persona-lark init                 4 步完整初始化向导"
echo "    persona-lark service status       查看后台运行状态与动态端口"
echo "    persona-lark doctor --test-card   发送飞书验收测试卡"
echo "    $LARK_HOME/uninstall.sh           安全卸载（保留全部配置与数据）"
echo "============================================================"
