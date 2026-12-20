#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v1.2.0}"
ARCH="${ARCH:-$(uname -m)}"
GOARCH="arm64"
if [[ "$ARCH" == "x86_64" || "$ARCH" == "amd64" ]]; then
  GOARCH="amd64"
fi

cd "$ROOT"

echo "[1/5] 运行构建期零泄露硬门禁..."
go run ./cmd/persona-lark-studio leak-check --dir "$ROOT"

echo "[2/5] 编译裁剪版 macOS (${GOARCH}) 单二进制..."
mkdir -p "$ROOT/dist"
BIN_PATH="$ROOT/dist/persona-lark-studio-darwin-${GOARCH}"
CGO_ENABLED=0 GOOS=darwin GOARCH="$GOARCH" go build \
  -trimpath \
  -ldflags="-s -w -X main.Version=${VERSION}" \
  -o "$BIN_PATH" ./cmd/persona-lark-studio

echo "[3/5] 组装 macOS 桌面应用包 Persona Lark Studio.app..."
APP_DIR="$ROOT/dist/Persona Lark Studio.app"
rm -rf "$APP_DIR"
mkdir -p "$APP_DIR/Contents/MacOS" "$APP_DIR/Contents/Resources/templates"
cp "$BIN_PATH" "$APP_DIR/Contents/MacOS/persona-lark-studio"
chmod +x "$APP_DIR/Contents/MacOS/persona-lark-studio"
cp "$ROOT"/templates/*.json "$APP_DIR/Contents/Resources/templates/"

cat > "$APP_DIR/Contents/MacOS/launch" <<'EOF'
#!/usr/bin/env bash
DIR="$(cd "$(dirname "$0")" && pwd)"
RES="$(cd "$DIR/../Resources" && pwd)"
exec "$DIR/persona-lark-studio" studio --presets "$RES/templates"
EOF
chmod +x "$APP_DIR/Contents/MacOS/launch"

cat > "$APP_DIR/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key>
  <string>Persona Lark Studio</string>
  <key>CFBundleDisplayName</key>
  <string>Persona Lark Studio</string>
  <key>CFBundleIdentifier</key>
  <string>com.persona-lark-studio.app</string>
  <key>CFBundleVersion</key>
  <string>${VERSION#v}</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION#v}</string>
  <key>CFBundleExecutable</key>
  <string>launch</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
EOF

echo "[4/5] 打包 .dmg 镜像..."
DMG_PATH="$ROOT/dist/PersonaLarkStudio-${VERSION}-macos-${GOARCH}.dmg"
rm -f "$DMG_PATH"
STAGE_DIR="$(mktemp -d)"
trap 'rm -rf "$STAGE_DIR"' EXIT
cp -R "$APP_DIR" "$STAGE_DIR/"
ln -s /Applications "$STAGE_DIR/Applications"
hdiutil create -volname "Persona Lark Studio ${VERSION}" -srcfolder "$STAGE_DIR" -ov -format UDZO "$DMG_PATH" >/dev/null

echo "[5/5] 生成 SHA-256 校验指纹..."
(cd "$ROOT/dist" && shasum -a 256 "$(basename "$BIN_PATH")" "$(basename "$DMG_PATH")" > SHA256SUMS-macos.txt)
ls -lh "$BIN_PATH" "$DMG_PATH"
cat "$ROOT/dist/SHA256SUMS-macos.txt"
