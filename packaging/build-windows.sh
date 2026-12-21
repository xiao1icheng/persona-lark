#!/usr/bin/env bash
# Author: xiaolicheng
# Cross-compile zero-dependency Windows (amd64 & arm64) release zips with zero-leak gate.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v1.8.0}"
DIST="$ROOT/dist"
mkdir -p "$DIST"

echo "[1/3] Running zero-leak gate..."
go -C "$ROOT" run ./cmd/persona-lark-studio leak-check --dir "$ROOT"

build_arch() {
  local arch="$1"
  local stage="$DIST/stage-win-${arch}"
  rm -rf "$stage"
  mkdir -p "$stage"

  echo "[2/3] Building windows/${arch}..."
  CGO_ENABLED=0 GOOS=windows GOARCH="$arch" \
    go -C "$ROOT" build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" \
    -o "$stage/persona-lark-studio.exe" ./cmd/persona-lark-studio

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

Quick Start:
1. Double-click Start-Studio.bat to open the 127.0.0.1 Control Center.
2. In "配额容灾与备份 -> 执行引擎模式", select:
   - "standalone" (30MB lightweight standalone mode, zero Persona Hub required, directly runs Codex multi-account pool / AGY / Claude / CodeBuddy)
   - OR "auto_fallback" (connects to Persona Hub in WSL2 when available, seamlessly falls back to standalone CLI when offline)
3. Install background service via "persona-lark-studio.exe service install" (Windows Task Scheduler).
EOF

  local out_zip="$DIST/PersonaLarkStudio-${VERSION}-windows-${arch}.zip"
  rm -f "$out_zip"
  (cd "$stage" && zip -q -r "$out_zip" .)
  rm -rf "$stage"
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
