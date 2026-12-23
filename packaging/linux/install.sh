#!/usr/bin/env bash
# Author: xiaolicheng
# Persona Lark Studio — Friendly Interactive Linux Installer (Desktop & Headless SSH)
# Installs binary, configures PATH, guides 3-step Feishu Bot setup, and starts background daemons
# so closing the terminal or disconnecting SSH never stops the service.
set -euo pipefail

SRC="$(cd "$(dirname "$0")" && pwd)"
TARGET_BIN_DIR="${HOME}/.local/bin"
STUDIO_HOME="${PERSONA_LARK_STUDIO_HOME:-${HOME}/.persona-lark-studio}"
NON_INTERACTIVE=0

for arg in "$@"; do
  case "$arg" in
    -y|--yes|--non-interactive) NON_INTERACTIVE=1 ;;
    -h|--help)
      echo "用法：./install.sh [--yes]"
      echo "  --yes  非交互模式（自动安装二进制、补齐 PATH 并注册后台服务，保留已有配置）"
      exit 0
      ;;
  esac
done

echo "============================================================"
echo "  飞书协同 · Persona Lark（Linux 友好安装向导）"
echo "  · 无独立网页，纯后台常驻（关闭终端 / 断开 SSH 绝不掉线）"
echo "  · 个人配置与密钥保存在 ${STUDIO_HOME}（升级绝不覆盖）"
echo "============================================================"
echo ""

echo "[1/4] 安装主程序并检查 PATH..."
mkdir -p "$TARGET_BIN_DIR" "$STUDIO_HOME/logs" "$STUDIO_HOME/templates"
chmod 700 "$STUDIO_HOME" "$STUDIO_HOME/logs"
install -m 0755 "$SRC/persona-lark-studio" "$TARGET_BIN_DIR/persona-lark-studio"
install -m 0755 "$SRC/persona-lark-studio" "$STUDIO_HOME/persona-lark-studio"
if [[ -d "$SRC/templates" ]]; then
  cp -f "$SRC"/templates/*.json "$STUDIO_HOME/templates/" 2>/dev/null || true
fi
if [[ -f "$SRC/uninstall.sh" ]]; then
  install -m 0755 "$SRC/uninstall.sh" "$STUDIO_HOME/uninstall.sh"
fi
echo "  ✓ 已安装主程序至：$TARGET_BIN_DIR/persona-lark-studio"

if [[ ":$PATH:" != *":$TARGET_BIN_DIR:"* ]]; then
  export PATH="$TARGET_BIN_DIR:$PATH"
  for rc in "$HOME/.bashrc" "$HOME/.zshrc"; do
    if [[ -f "$rc" ]] && ! grep -Fq '.local/bin' "$rc"; then
      printf '\n# Added by Persona Lark Studio installer\nexport PATH="$HOME/.local/bin:$PATH"\n' >> "$rc"
      echo "  ✓ 已自动将 ~/.local/bin 写入 $(basename "$rc")"
    fi
  done
fi

echo ""
echo "[2/4] 检查飞书机器人初始化状态..."
BOT_READY=0
if [[ -f "$STUDIO_HOME/config.json" ]] && grep -Eq '"app_id"[[:space:]]*:[[:space:]]*"cli_' "$STUDIO_HOME/config.json"; then
  BOT_READY=1
  echo "  ✓ 检测到已有飞书机器人配置，原样保留不覆盖。"
fi

if [[ "$BOT_READY" -eq 0 && "$NON_INTERACTIVE" -eq 0 && -t 0 ]]; then
  read -r -p "尚未绑定飞书机器人，是否现在进入 3 步快速配置向导（单 Bot 即可跑通）？[Y/n]: " ans || ans="n"
  if [[ -z "$ans" || "$ans" =~ ^[Yy]$ ]]; then
    "$STUDIO_HOME/persona-lark-studio" init --home "$STUDIO_HOME" || true
  else
    echo "  已跳过，稍后随时可运行：persona-lark-studio init"
  fi
fi

echo ""
echo "[3/4] 注册并启动后台常驻服务（关闭终端 / 断开 SSH 不中断）..."
if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
  if "$STUDIO_HOME/persona-lark-studio" service install --home "$STUDIO_HOME"; then
    echo "  ✓ 已通过 systemd --user 注册开机自启并启动双后台服务。"
    if command -v loginctl >/dev/null 2>&1; then
      linger="$(loginctl show-user "$USER" -p Linger --value 2>/dev/null || true)"
      if [[ "$linger" != "yes" ]]; then
        echo "  提示：如为远程无桌面 SSH 服务器，建议执行一次 'loginctl enable-linger $USER' 以确保退出登录后继续保活。"
      fi
    fi
  else
    echo "  ! systemd --user 注册遇到问题，尝试后台静默拉起本地 API 服务..."
    nohup "$STUDIO_HOME/persona-lark-studio" studio --home "$STUDIO_HOME" --port 18770 \
      </dev/null >>"$STUDIO_HOME/logs/studio.out.log" 2>>"$STUDIO_HOME/logs/studio.err.log" &
  fi
else
  echo "  检测到当前环境无 systemd --user（如容器 / WSL），改用 nohup 后台脱离终端启动..."
  nohup "$STUDIO_HOME/persona-lark-studio" studio --home "$STUDIO_HOME" --port 18770 \
    </dev/null >>"$STUDIO_HOME/logs/studio.out.log" 2>>"$STUDIO_HOME/logs/studio.err.log" &
  if [[ -f "$STUDIO_HOME/config.json" ]] && grep -Eq '"app_id"[[:space:]]*:[[:space:]]*"cli_' "$STUDIO_HOME/config.json"; then
    nohup "$STUDIO_HOME/persona-lark-studio" bridge --home "$STUDIO_HOME" \
      </dev/null >>"$STUDIO_HOME/logs/bridge.out.log" 2>>"$STUDIO_HOME/logs/bridge.err.log" &
  fi
  sleep 1
fi

echo ""
echo "[4/4] 当前后台运行状态："
"$STUDIO_HOME/persona-lark-studio" service status --home "$STUDIO_HOME" || true

echo ""
echo "============================================================"
echo "  安装完成！关闭本终端或断开 SSH 不会停止后台服务。"
echo ""
echo "  常用命令速查："
echo "    persona-lark-studio service status    查看后台运行状态"
echo "    persona-lark-studio init              3 步配置 / 修改飞书机器人"
echo "    persona-lark-studio doctor            运行 8 项端到端健康体检"
echo "    persona-lark-studio doctor --test-card 发送飞书验收测试卡"
echo "    persona-lark-studio service stop      停止后台服务"
echo "    $STUDIO_HOME/uninstall.sh             安全卸载（保留全部配置与数据）"
echo "============================================================"
