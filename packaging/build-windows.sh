#!/usr/bin/env bash
# Author: xiaolicheng
# Cross-compile zero-dependency Windows (amd64 & arm64) release zips with GUI installer & zero-leak gate.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v2.4.1}"
DIST="$ROOT/dist"
mkdir -p "$DIST"

echo "[1/3] Running zero-leak gate..."
go -C "$ROOT" run ./cmd/persona-lark-studio leak-check --dir "$ROOT"

build_arch() {
  local arch="$1"
  local stage="$DIST/stage-win-${arch}"
  rm -rf "$stage"
  mkdir -p "$stage/templates"

  echo "[2/3] Building windows/${arch}..."
  CGO_ENABLED=0 GOOS=windows GOARCH="$arch" \
    go -C "$ROOT" build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" \
    -o "$stage/persona-lark-studio.exe" ./cmd/persona-lark-studio

  cp "$ROOT"/templates/*.json "$stage/templates/"
  cp "$ROOT/packaging/windows/Install-LarkStudio-GUI.ps1" "$stage/"
  cp "$ROOT/packaging/windows/Uninstall-LarkStudio.ps1" "$stage/"
  cp "$ROOT/packaging/windows/LarkStudio-Panel.ps1" "$stage/"
  cp "$ROOT/packaging/windows/LarkStudio-Panel.vbs" "$stage/"

  cat > "$stage/Install-Wizard.bat" <<'EOF'
@echo off
cd /d "%~dp0"
powershell -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -STA -File "%~dp0Install-LarkStudio-GUI.ps1"
EOF

  cat > "$stage/Start-Background-Services.bat" <<'EOF'
@echo off
chcp 65001 >nul
cd /d "%~dp0"
persona-lark-studio.exe service install
persona-lark-studio.exe service status
echo.
echo Background services are running silently with no console window. You may safely close this window.
pause
EOF

  cat > "$stage/Start-Standalone-Bridge.bat" <<'EOF'
@echo off
chcp 65001 >nul
cd /d "%~dp0"
persona-lark-studio.exe bridge
pause
EOF

  cat > "$stage/README-Windows.txt" <<EOF
Persona Lark Studio ${VERSION} for Windows (${arch})
====================================================
Zero external runtime dependencies (single native .exe + built-in Windows GUI control panel).
Includes Windows DPAPI secret vault, Win32 JobObject child-tree isolation, and silent background Task Scheduler services (closing the panel never stops the background daemons).

Quick Start (Recommended):
1. Double-click "Install-Wizard.bat" (or run the Setup .exe) to install without admin UAC.
   - Installs to %LOCALAPPDATA%\PersonaLarkStudio
   - Registers zero-console background services (Bridge + Local API) so closing any window keeps them running.
   - Opens the native Chinese GUI Control Panel to check status, configure your Feishu/Lark Bot, and send a test card.

Quick Start (Portable):
1. Double-click "LarkStudio-Panel.vbs" (or double-click persona-lark-studio.exe) to open the GUI Control Panel directly with no black console window.
2. Uninstall cleanly anytime via Uninstall-LarkStudio.ps1 (strictly preserves %USERPROFILE%\.persona-lark-studio).
EOF

  local out_zip="$DIST/PersonaLarkStudio-${VERSION}-windows-${arch}.zip"
  rm -f "$out_zip"
  (cd "$stage" && zip -q -r "$out_zip" .)
  if [[ "${KEEP_STAGE:-0}" != "1" ]]; then
    rm -rf "$stage"
  fi
  echo "Built: $out_zip"
}

build_arch amd64
build_arch arm64

echo "[3/3] Generating SHA256SUMS-windows.txt..."
(
  cd "$DIST"
  shasum -a 256 "PersonaLarkStudio-${VERSION}-windows-amd64.zip" "PersonaLarkStudio-${VERSION}-windows-arm64.zip" > SHA256SUMS-windows.txt
)
cat "$DIST/SHA256SUMS-windows.txt"
