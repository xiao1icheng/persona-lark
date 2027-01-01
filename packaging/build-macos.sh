#!/usr/bin/env bash
# Author: xiaolicheng
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v2.7.0}"
ARCH="${ARCH:-$(uname -m)}"
GOARCH="arm64"
if [[ "$ARCH" == "x86_64" || "$ARCH" == "amd64" ]]; then
  GOARCH="amd64"
fi

cd "$ROOT"

echo "[1/6] 运行构建期零泄露硬门禁..."
go run ./cmd/persona-lark leak-check --dir "$ROOT"

echo "[2/6] 编译裁剪版 macOS (${GOARCH}) 主程序 persona-lark..."
mkdir -p "$ROOT/dist"
BIN_PATH="$ROOT/dist/persona-lark-darwin-${GOARCH}"
CGO_ENABLED=0 GOOS=darwin GOARCH="$GOARCH" go build \
  -trimpath \
  -ldflags="-s -w -X main.Version=${VERSION}" \
  -o "$BIN_PATH" ./cmd/persona-lark

echo "[3/6] 编译内嵌 Persona 侧边栏扩展（extensions/lark-studio · darwin-${GOARCH}）..."
EXT_STAGE="$ROOT/dist/ext-darwin-${GOARCH}/lark-studio"
rm -rf "$EXT_STAGE"
mkdir -p "$EXT_STAGE/bin"
CGO_ENABLED=0 GOOS=darwin GOARCH="$GOARCH" go -C "$ROOT/extensions/lark-studio" build \
  -trimpath -ldflags="-s -w" \
  -o "$EXT_STAGE/bin/lark-studio-darwin-${GOARCH}" .
cp "$ROOT/extensions/lark-studio/persona-extension.json" "$EXT_STAGE/persona-extension.json"
cp "$ROOT/extensions/lark-studio/persona-extension.json" "$EXT_STAGE/persona-plugin.json"
[[ -f "$ROOT/extensions/lark-studio/README.md" ]] && cp "$ROOT/extensions/lark-studio/README.md" "$EXT_STAGE/"
if [[ -d "$ROOT/extensions/lark-studio/skills" ]]; then
  cp -R "$ROOT/extensions/lark-studio/skills" "$EXT_STAGE/"
fi

echo "[4/6] 组装 macOS 桌面应用包 Persona Lark.app..."
APP_DIR="$ROOT/dist/Persona Lark.app"
rm -rf "$APP_DIR"
mkdir -p "$APP_DIR/Contents/MacOS" "$APP_DIR/Contents/Resources/templates" "$APP_DIR/Contents/Resources/extensions"
cp "$BIN_PATH" "$APP_DIR/Contents/MacOS/persona-lark"
chmod +x "$APP_DIR/Contents/MacOS/persona-lark"
cp "$ROOT"/templates/*.json "$APP_DIR/Contents/Resources/templates/"
cp -R "$EXT_STAGE" "$APP_DIR/Contents/Resources/extensions/"
rm -rf "$ROOT/dist/ext-darwin-${GOARCH}"

cp "$ROOT/packaging/macos/launch-app.sh" "$APP_DIR/Contents/MacOS/launch"
chmod +x "$APP_DIR/Contents/MacOS/launch"

cat > "$APP_DIR/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleName</key>
  <string>Persona Lark</string>
  <key>CFBundleDisplayName</key>
  <string>Persona Lark</string>
  <key>CFBundleIdentifier</key>
  <string>com.persona-lark.app</string>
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

echo "[5/6] 打包 .dmg 镜像..."
DMG_PATH="$ROOT/dist/PersonaLark-${VERSION}-macos-${GOARCH}.dmg"
rm -f "$DMG_PATH"
STAGE_DIR="$(mktemp -d)"
trap 'rm -rf "$STAGE_DIR"' EXIT
cp -R "$APP_DIR" "$STAGE_DIR/"
ln -s /Applications "$STAGE_DIR/Applications"
cat > "$STAGE_DIR/使用说明.txt" <<EOF
Persona Lark (${VERSION}) for macOS
====================================
1. 将「Persona Lark.app」拖入右侧「Applications」文件夹。
2. 双击打开「Persona Lark.app」，无需终端即可自动完成上手引导：
   - 自动探测本机 Persona 真实端口（不写死 18660）并自动安装/启用「飞书协同」侧边栏扩展；
   - 一键直达 Persona 控制台与桌面端 Lark / 飞书左侧主导航栏（AppLink）；
   - 向导式配置 AI 模型、加密 API Key 与自定义 Agent 工作角色（支持一键 +1 扩容与模板添加）；
   - 3 步绑定飞书机器人、注册 launchd 开机双后台服务（本地 API 端口被占用自动顺延防冲突）并发测试卡。
3. 关闭桌面管家窗口不会停止后台服务；个人配置与密钥保存在 ~/.persona-lark（老用户自动平滑沿用 ~/.persona-lark-studio）。
EOF
if [[ "$(uname -s)" == Darwin ]]; then
  hdiutil create -volname "Persona Lark ${VERSION}" -srcfolder "$STAGE_DIR" -ov -format UDZO "$DMG_PATH" >/dev/null
else
  # CI cross-compiles both Darwin targets on Linux, without a hosted Mac or a mount.
  go -C "$ROOT/packaging/macos" tool mkdmg -mode udzo \
    -name "Persona Lark ${VERSION}" -src "$STAGE_DIR" -out "$DMG_PATH"
fi

echo "[6/6] 生成 SHA-256 校验指纹..."
(cd "$ROOT/dist" && shasum -a 256 "$(basename "$BIN_PATH")" "$(basename "$DMG_PATH")" > SHA256SUMS-macos.txt)
ls -lh "$BIN_PATH" "$DMG_PATH"
cat "$ROOT/dist/SHA256SUMS-macos.txt"
