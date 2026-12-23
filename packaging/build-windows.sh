#!/usr/bin/env bash
# Author: xiaolicheng
# Cross-compile zero-dependency Windows (amd64 & arm64) release zips with GUI installer & zero-leak gate.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v2.5.1}"
DIST="$ROOT/dist"
mkdir -p "$DIST"

echo "[1/3] Running zero-leak gate..."
go -C "$ROOT" run ./cmd/persona-lark leak-check --dir "$ROOT"

build_arch() {
  local arch="$1"
  local stage="$DIST/stage-win-${arch}"
  rm -rf "$stage"
  mkdir -p "$stage/templates"

  echo "[2/3] Building windows/${arch}..."
  CGO_ENABLED=0 GOOS=windows GOARCH="$arch" \
    go -C "$ROOT" build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" \
    -o "$stage/persona-lark.exe" ./cmd/persona-lark

  cp "$ROOT"/templates/*.json "$stage/templates/"
  cp "$ROOT/packaging/windows/Install-PersonaLark-GUI.ps1" "$stage/"
  cp "$ROOT/packaging/windows/Uninstall-PersonaLark.ps1" "$stage/"
  cp "$ROOT/packaging/windows/PersonaLark-Panel.ps1" "$stage/"
  cp "$ROOT/packaging/windows/PersonaLark-Panel.vbs" "$stage/"

  cat > "$stage/Install-Wizard.bat" <<'EOF'
@echo off
cd /d "%~dp0"
powershell -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -STA -File "%~dp0Install-PersonaLark-GUI.ps1"
EOF

  cat > "$stage/Start-Background-Services.bat" <<'EOF'
@echo off
chcp 65001 >nul
cd /d "%~dp0"
persona-lark.exe service install
persona-lark.exe service status
echo.
echo Background services are running silently with no console window. You may safely close this window.
pause
EOF

  cat > "$stage/Start-Standalone-Bridge.bat" <<'EOF'
@echo off
chcp 65001 >nul
cd /d "%~dp0"
persona-lark.exe bridge
pause
EOF

  cat > "$stage/README-Windows.txt" <<EOF
Persona Lark ${VERSION} for Windows (${arch})
=============================================
Zero external runtime dependencies (single native .exe + built-in Windows 3-step GUI control panel).
Includes AI Model & Custom Work-Role Setup, Windows DPAPI secret vault, dynamic port conflict avoidance,
Win32 JobObject child-tree isolation, and silent background Task Scheduler services.

Quick Start (Recommended):
1. Double-click "Install-Wizard.bat" (or run PersonaLark-Setup-${VERSION}-windows-amd64.exe) without admin UAC.
   - Choose your preferred AI model & work-role team preset right in the installer.
   - Installs to %LOCALAPPDATA%\PersonaLark and starts zero-console background services.
   - Automatically opens the 3-tab Chinese Control Panel:
     Tab 1: Configure AI model, DPAPI-encrypted API Key, CLI OAuth login & custom work roles
     Tab 2: Bind Feishu/Lark Bot & send acceptance test card
     Tab 3: Manage background services, dynamically discovered Persona Hub URL & Lark desktop sidebar AppLink

Quick Start (Portable):
1. Double-click "PersonaLark-Panel.vbs" (or double-click persona-lark.exe) to open the Control Panel with no console window.
2. Uninstall cleanly anytime via Uninstall-PersonaLark.ps1 (strictly preserves your config & DPAPI secrets).
EOF

  local out_zip="$DIST/PersonaLark-${VERSION}-windows-${arch}.zip"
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
  shasum -a 256 "PersonaLark-${VERSION}-windows-amd64.zip" "PersonaLark-${VERSION}-windows-arm64.zip" > SHA256SUMS-windows.txt
)
cat "$DIST/SHA256SUMS-windows.txt"
