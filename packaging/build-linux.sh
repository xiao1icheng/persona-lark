#!/usr/bin/env bash
# Author: xiaolicheng
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v2.6.1}"

cd "$ROOT"

echo "[1/3] 运行构建期零泄露硬门禁..."
go run ./cmd/persona-lark leak-check --dir "$ROOT"

mkdir -p "$ROOT/dist"
: > "$ROOT/dist/SHA256SUMS-linux.txt"

for GOARCH in amd64 arm64; do
  echo "[2/3] 交叉编译并打包 Linux (${GOARCH}，含内嵌 Persona 侧边栏扩展)..."
  STAGE_DIR="$(mktemp -d)"
  PKG_NAME="PersonaLark-${VERSION}-linux-${GOARCH}"
  PKG_DIR="$STAGE_DIR/$PKG_NAME"
  mkdir -p "$PKG_DIR/templates" "$PKG_DIR/extensions/lark-studio/bin"
  CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go build \
    -trimpath \
    -ldflags="-s -w -X main.Version=${VERSION}" \
    -o "$PKG_DIR/persona-lark" ./cmd/persona-lark
  CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go -C "$ROOT/extensions/lark-studio" build \
    -trimpath -ldflags="-s -w" \
    -o "$PKG_DIR/extensions/lark-studio/bin/lark-studio-linux-${GOARCH}" .
  cp "$ROOT/extensions/lark-studio/persona-extension.json" "$PKG_DIR/extensions/lark-studio/persona-extension.json"
  cp "$ROOT/extensions/lark-studio/persona-extension.json" "$PKG_DIR/extensions/lark-studio/persona-plugin.json"
  [[ -f "$ROOT/extensions/lark-studio/README.md" ]] && cp "$ROOT/extensions/lark-studio/README.md" "$PKG_DIR/extensions/lark-studio/"
  if [[ -d "$ROOT/extensions/lark-studio/skills" ]]; then
    cp -R "$ROOT/extensions/lark-studio/skills" "$PKG_DIR/extensions/lark-studio/"
  fi
  cp "$ROOT"/templates/*.json "$PKG_DIR/templates/"
  cp "$ROOT/README.md" "$PKG_DIR/"

  cp "$ROOT/packaging/linux/install.sh" "$PKG_DIR/install.sh"
  cp "$ROOT/packaging/linux/uninstall.sh" "$PKG_DIR/uninstall.sh"
  chmod +x "$PKG_DIR/install.sh" "$PKG_DIR/uninstall.sh"

  TAR_PATH="$ROOT/dist/${PKG_NAME}.tar.gz"
  tar -C "$STAGE_DIR" -czf "$TAR_PATH" "$PKG_NAME"
  rm -rf "$STAGE_DIR"
  (cd "$ROOT/dist" && shasum -a 256 "$(basename "$TAR_PATH")" >> SHA256SUMS-linux.txt)
done

echo "[3/3] Linux 发行包产物："
ls -lh "$ROOT/dist"/PersonaLark-"${VERSION}"-linux-*.tar.gz
cat "$ROOT/dist/SHA256SUMS-linux.txt"
