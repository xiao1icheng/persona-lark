#!/usr/bin/env bash
# Author: xiaolicheng
set -euo pipefail

# Compare the downloaded bytes to every platform manifest, including Windows CRLF.
cd release-assets
files=(
  "PersonaLark-${VERSION}-macos-"{arm64,amd64}.dmg
  persona-lark-darwin-{arm64,amd64}
  "PersonaLark-${VERSION}-linux-"{amd64,arm64}.tar.gz
  "PersonaLark-${VERSION}-windows-"{amd64,arm64}.zip
  "PersonaLark-Setup-${VERSION}-windows-amd64.exe"
)
for file in "${files[@]}"; do
  [[ -s "$file" ]] || { echo "Missing or empty release asset: $file" >&2; exit 1; }
done
export LC_ALL=C
shasum -a 256 "${files[@]}" | sort > SHA256SUMS.txt
cat SHA256SUMS-{windows,linux,macos-amd64,macos-arm64}.txt | tr -d '\r' | sort | diff -u SHA256SUMS.txt -
mkdir ../release-bundle
mv "${files[@]}" SHA256SUMS.txt ../release-bundle/
