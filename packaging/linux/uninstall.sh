#!/usr/bin/env bash
# Author: xiaolicheng
# Persona Lark Studio — Safe Linux Uninstaller (Preserves User Config, Encrypted Secrets & Audit WAL)
set -euo pipefail

STUDIO_HOME="${PERSONA_LARK_STUDIO_HOME:-${HOME}/.persona-lark-studio}"
BIN="${HOME}/.local/bin/persona-lark-studio"
[[ -x "$BIN" ]] || BIN="${STUDIO_HOME}/persona-lark-studio"

echo "[1/3] 停止并移除 systemd --user 开机后台服务..."
if [[ -x "$BIN" ]]; then
  "$BIN" service uninstall --home "$STUDIO_HOME" || true
  "$BIN" service stop --home "$STUDIO_HOME" || true
else
  systemctl --user disable --now persona-lark-studio-bridge.service 2>/dev/null || true
  systemctl --user disable --now persona-lark-studio-api.service 2>/dev/null || true
  rm -f "${HOME}/.config/systemd/user/persona-lark-studio-bridge.service" \
        "${HOME}/.config/systemd/user/persona-lark-studio-api.service"
  systemctl --user daemon-reload 2>/dev/null || true
fi

echo "[2/3] 清理已安装程序文件..."
rm -f "${HOME}/.local/bin/persona-lark-studio" "${STUDIO_HOME}/persona-lark-studio"

echo "[3/3] 卸载完成！"
echo "  您的个人配置、加密密钥与投递审计 WAL 已完整保留在：${STUDIO_HOME}"
echo "  如需彻底清除个人数据，请手动执行：rm -rf \"${STUDIO_HOME}\""
