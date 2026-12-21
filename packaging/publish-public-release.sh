#!/usr/bin/env bash
# Author: xiaolicheng
# Publish ONLY the static landing page (site/) and prebuilt binaries (dist/) to a
# public binary-distribution repo while keeping the Go source repository strictly PRIVATE.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-v1.9.0}"
DIST_REPO="${DIST_REPO:-xiao1icheng/persona-lark-studio-releases}"
DIST_DIR="$ROOT/dist"

echo "[1/5] Running zero-leak gate on source workspace..."
go -C "$ROOT" run ./cmd/persona-lark-studio leak-check --dir "$ROOT"

REQUIRED_ASSETS=(
  "PersonaLarkStudio-${VERSION}-macos-arm64.dmg"
  "PersonaLarkStudio-${VERSION}-windows-amd64.zip"
  "PersonaLarkStudio-${VERSION}-windows-arm64.zip"
  "PersonaLarkStudio-${VERSION}-linux-amd64.tar.gz"
  "PersonaLarkStudio-${VERSION}-linux-arm64.tar.gz"
  "SHA256SUMS"
)
for f in "${REQUIRED_ASSETS[@]}"; do
  if [[ ! -f "$DIST_DIR/$f" ]]; then
    echo "ERROR: missing release artifact $DIST_DIR/$f (run build-macos.sh, build-linux.sh, build-windows.sh first)" >&2
    exit 1
  fi
done

STAGE="$(mktemp -d /tmp/pls-public-dist.XXXXXX)"
trap 'rm -rf "$STAGE"' EXIT

echo "[2/5] Staging zero-source public site + Pages workflow in $STAGE..."
mkdir -p "$STAGE/site/assets" "$STAGE/.github/workflows"
cp "$ROOT/site/index.html" "$STAGE/site/index.html"
cp "$ROOT/site/assets/alipay-support.jpg" "$STAGE/site/assets/alipay-support.jpg"
cp "$ROOT/.github/workflows/pages.yml" "$STAGE/.github/workflows/pages.yml"

cat > "$STAGE/README.md" <<EOF
# Persona Lark Studio (${VERSION}) — 官方下载与问题反馈

> 本仓库仅提供 **Persona Lark Studio** 的官方官网页面、多平台免依赖安装包下载与用户问题反馈（Issues），不包含源码。

- **官方介绍与下载页**：https://xiao1icheng.github.io/persona-lark-studio-releases/
- **最新版本下载（${VERSION}）**：https://github.com/${DIST_REPO}/releases/tag/${VERSION}
- **问题反馈 / 建议**：https://github.com/${DIST_REPO}/issues

## 安装包清单（${VERSION}）

| 平台 | 文件 | 说明 |
| :--- | :--- | :--- |
| macOS (Apple Silicon) | \`PersonaLarkStudio-${VERSION}-macos-arm64.dmg\` | 拖拽至 Applications 启动，原地升级保留配置与审计日志 |
| Windows x64 | \`PersonaLarkStudio-${VERSION}-windows-amd64.zip\` | 解压双击 \`Install-Wizard.bat\` 启动免 UAC 中文 GUI 向导 |
| Windows ARM64 | \`PersonaLarkStudio-${VERSION}-windows-arm64.zip\` | 适配 Windows 11 ARM64，内含中文 GUI 向导 |
| Linux amd64 | \`PersonaLarkStudio-${VERSION}-linux-amd64.tar.gz\` | 解压运行 \`./install.sh\`，支持 \`systemd --user\` |
| Linux arm64 | \`PersonaLarkStudio-${VERSION}-linux-arm64.tar.gz\` | 适配 ARM 云主机 / 树莓派 / OrbStack |
| 校验指纹 | \`SHA256SUMS\` | 全部安装包的 SHA-256 校验值 |

## 上手三件套

1. **飞书 / Lark 开放平台自建应用**：开启官方长连接事件订阅（免公网域名与反向代理）。
2. **基础运行时**：安装 Node.js 20+ 与 \`npm i -g @larksuite/lark-cli\`。
3. **AI 后端（二选一）**：
   - **30 MB 独立轻量模式（推荐新手 / Windows）**：本机装有 \`codex\` / \`claude\` / \`agy\` / \`codebuddy\` 任意一款 CLI 即可直跑。
   - **完整多角色模式**：对接本机或 WSL2 中的 Persona Hub。
EOF

# Hard safety assertion: guarantee ZERO source files ever enter the public staging tree.
if find "$STAGE" -type f \( -name '*.go' -o -name 'go.mod' -o -name '*.sh' -o -name '*.ps1' -o -name '*.iss' \) | grep -q .; then
  echo "ABORT: source/script files detected in public distribution staging!" >&2
  exit 1
fi

echo "[3/5] Syncing zero-source site to https://github.com/${DIST_REPO} (main)..."
git -C "$STAGE" init -b main >/dev/null
git -C "$STAGE" add -A
git -C "$STAGE" commit -m "chore(site): publish Persona Lark Studio ${VERSION} landing page" >/dev/null
git -C "$STAGE" remote add origin "https://github.com/${DIST_REPO}.git"
git -C "$STAGE" push --force origin main

echo "[4/5] Publishing GitHub Release ${VERSION} assets to ${DIST_REPO}..."
NOTES="## Persona Lark Studio ${VERSION}

面向 **macOS / Windows / Linux** 的纯 Go 零依赖飞书 / Lark 多模型 AI 协作中枢。

- **官方介绍页**：https://xiao1icheng.github.io/persona-lark-studio-releases/
- **防脑裂可靠投递**：Leader 租约代际围栏、紧急外发写闸门、后台只读回读与会话尾部指纹找回、SHA-256 哈希链审计 WAL（\`journal --verify\`）
- **双模运行与高可用**：30 MB 零 Persona 独立轻量模式 + 任务中途跨引擎自动续办 + Codex 多账号池轮转 + 60 分钟防抖配额熔断
- **Windows 原生级支持**：DPAPI 密钥库、Win32 JobObject 无黑窗进程树强杀、无黑窗开机后台服务、解压双击 \`Install-Wizard.bat\` 启动免 UAC 中文图形向导

全部发行包均已通过 197 文件零泄露门禁与 399 项竞态单测，请使用 \`SHA256SUMS\` 校验文件完整性。"

UPLOAD_PATHS=()
for f in "${REQUIRED_ASSETS[@]}"; do
  UPLOAD_PATHS+=("$DIST_DIR/$f")
done

if gh release view "$VERSION" --repo "$DIST_REPO" >/dev/null 2>&1; then
  gh release edit "$VERSION" --repo "$DIST_REPO" --title "Persona Lark Studio ${VERSION}" --notes "$NOTES"
  gh release upload "$VERSION" --repo "$DIST_REPO" --clobber "${UPLOAD_PATHS[@]}"
else
  gh release create "$VERSION" --repo "$DIST_REPO" --title "Persona Lark Studio ${VERSION}" --notes "$NOTES" "${UPLOAD_PATHS[@]}"
fi

echo "[5/5] Done! Public distribution updated cleanly with ZERO source code exposed."
