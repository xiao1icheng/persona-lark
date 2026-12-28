"""Build the static download page from a single published GitHub Release."""
# Author: xiaolicheng
import hashlib
import json
import re
import shutil
import subprocess
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def render(html, release, manifest):
    tag = release["tag_name"]
    if release["draft"] or release["prerelease"] or not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag):
        raise ValueError(f"Expected a stable release, got {tag!r}")

    files = {
        "macos": f"PersonaLark-{tag}-macos-arm64.dmg",
        "macos-amd64": f"PersonaLark-{tag}-macos-amd64.dmg",
        "win-setup": f"PersonaLark-Setup-{tag}-windows-amd64.exe",
        "win-amd64": f"PersonaLark-{tag}-windows-amd64.zip",
        "win-arm64": f"PersonaLark-{tag}-windows-arm64.zip",
        "linux-amd64": f"PersonaLark-{tag}-linux-amd64.tar.gz",
        "linux-arm64": f"PersonaLark-{tag}-linux-arm64.tar.gz",
    }
    assets = {a["name"]: a for a in release["assets"]}
    checksums = {}
    for name in [*files.values(), "persona-lark-darwin-amd64", "persona-lark-darwin-arm64", "SHA256SUMS.txt"]:
        asset = assets.get(name)
        if not asset or asset["state"] != "uploaded" or not asset["size"]:
            raise ValueError(f"Missing or incomplete release asset: {name}")
        if not re.fullmatch(r"sha256:[0-9a-f]{64}", asset["digest"] or ""):
            raise ValueError(f"Missing SHA-256 for {name}")
        checksums[name] = asset["digest"][7:]

    if checksums.pop("SHA256SUMS.txt") != hashlib.sha256(manifest).hexdigest():
        raise ValueError("Invalid SHA256SUMS.txt digest")
    expected = [f"{digest}  {name}" for name, digest in checksums.items()]
    if sorted(manifest.decode().splitlines()) != sorted(expected):
        raise ValueError("SHA256SUMS.txt does not match uploaded release assets")

    # Keep the version and digests together even when the browser caches site.js.
    data = {"version": tag, "packages": {key: [name, checksums[name]] for key, name in files.items()}}
    html = html.replace("/releases/latest", f"/releases/tag/{tag}")
    html = html.replace("<!-- release-tag -->Latest", tag)
    return html.replace('id="release-data" type="application/json">{}',
                        f'id="release-data" type="application/json">{json.dumps(data)}')


def main():
    api = "repos/{owner}/{repo}/releases"
    release = json.loads(subprocess.check_output(["gh", "api", f"{api}/latest"]))
    sums = next((a for a in release["assets"] if a["name"] == "SHA256SUMS.txt"), None)
    if not sums:
        raise ValueError("Release is missing SHA256SUMS.txt")
    manifest = subprocess.check_output([
        "gh", "api", f"{api}/assets/{sums['id']}", "-H", "Accept: application/octet-stream"
    ])
    source = ROOT / "site"
    html = render((source / "index.html").read_text(), release, manifest)
    revision = hashlib.sha256((source / "site.js").read_bytes()).hexdigest()[:12]
    out = ROOT / "dist/site"
    shutil.copytree(source, out, dirs_exist_ok=True)
    (out / "index.html").write_text(html.replace('src="site.js"', f'src="site.js?v={revision}"'))
    print(f"Verified {release['tag_name']} downloads and checksums in {out}")


if __name__ == "__main__":
    main()
