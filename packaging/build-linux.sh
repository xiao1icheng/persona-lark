#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v1.9.0}"

cd "$ROOT"

echo "[1/3] 运行构建期零泄露硬门禁..."
go run ./cmd/persona-lark-studio leak-check --dir "$ROOT"

mkdir -p "$ROOT/dist"
: > "$ROOT/dist/SHA256SUMS-linux.txt"

for GOARCH in amd64 arm64; do
  echo "[2/3] 交叉编译并打包 Linux (${GOARCH})..."
  STAGE_DIR="$(mktemp -d)"
  PKG_NAME="PersonaLarkStudio-${VERSION}-linux-${GOARCH}"
  PKG_DIR="$STAGE_DIR/$PKG_NAME"
  mkdir -p "$PKG_DIR/templates"
  CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go build \
    -trimpath \
    -ldflags="-s -w -X main.Version=${VERSION}" \
    -o "$PKG_DIR/persona-lark-studio" ./cmd/persona-lark-studio
  cp "$ROOT"/templates/*.json "$PKG_DIR/templates/"
  cp "$ROOT/README.md" "$PKG_DIR/"

  cat > "$PKG_DIR/install.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
SRC="$(cd "$(dirname "$0")" && pwd)"
TARGET="${HOME}/.local/bin"
mkdir -p "$TARGET"
install -m 0755 "$SRC/persona-lark-studio" "$TARGET/persona-lark-studio"
echo "已安装到 $TARGET/persona-lark-studio"
echo "运行：$TARGET/persona-lark-studio studio"
EOF
  chmod +x "$PKG_DIR/install.sh"

  TAR_PATH="$ROOT/dist/${PKG_NAME}.tar.gz"
  tar -C "$STAGE_DIR" -czf "$TAR_PATH" "$PKG_NAME"
  rm -rf "$STAGE_DIR"
  (cd "$ROOT/dist" && shasum -a 256 "$(basename "$TAR_PATH")" >> SHA256SUMS-linux.txt)
done

echo "[3/3] Linux 发行包产物："
ls -lh "$ROOT/dist"/PersonaLarkStudio-"${VERSION}"-linux-*.tar.gz
cat "$ROOT/dist/SHA256SUMS-linux.txt"
