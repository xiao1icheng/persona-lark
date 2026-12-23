#!/usr/bin/env bash
# Author: xiaolicheng
# Cross-compile zero-dependency Windows (amd64 & arm64) release zips with GUI installer & zero-leak gate.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v2.0.2}"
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

  cat > "$stage/Install-Wizard.bat" <<'EOF'
@echo off
cd /d "%~dp0"
powershell -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File "%~dp0Install-LarkStudio-GUI.ps1"
EOF

  cat > "$stage/Start-Studio.bat" <<'EOF'
@echo off
cd /d "%~dp0"
persona-lark-studio.exe studio --port 18770
pause
EOF

  cat > "$stage/Start-Standalone-Bridge.bat" <<'EOF'
@echo off
cd /d "%~dp0"
persona-lark-studio.exe bridge
pause
EOF

  cat > "$stage/README-Windows.txt" <<EOF
Persona Lark Studio ${VERSION} for Windows (${arch})
====================================================
Zero external runtime dependencies (single native .exe).
Includes Windows DPAPI secret vault, Win32 JobObject child-tree isolation, and silent background Task Scheduler service.

Quick Start (GUI Wizard):
1. Double-click "Install-Wizard.bat" to launch the native Windows GUI installer (no admin UAC required).
   - Installs to %LOCALAPPDATA%\PersonaLarkStudio
   - Configures "standalone" (30MB lightweight mode, zero Persona Hub needed) or "auto_fallback" (WSL2 Persona Hub + automatic standalone failover)
   - Creates Desktop/Start Menu shortcuts and registers a zero-flash background bridge task.

Quick Start (Portable):
1. Double-click Start-Studio.bat to start the local loopback API daemon on 127.0.0.1:18770 for the Persona sidebar extension.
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
