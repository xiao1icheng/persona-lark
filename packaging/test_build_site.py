# Author: xiaolicheng
import hashlib
import json
import re
import unittest

from build_site import ROOT, render


class TestDownloads(unittest.TestCase):
    def setUp(self):
        self.html = (ROOT / "site/index.html").read_text()
        self.tag = "v10.20.30"
        names = [f"PersonaLark-{self.tag}-{os}-{arch}.{ext}"
                 for os, ext in [("macos", "dmg"), ("windows", "zip"), ("linux", "tar.gz")]
                 for arch in ("arm64", "amd64")]
        names += [f"PersonaLark-Setup-{self.tag}-windows-amd64.exe",
                  "persona-lark-darwin-arm64", "persona-lark-darwin-amd64"]
        self.sums = {name: hashlib.sha256(name.encode()).hexdigest() for name in names}
        self.manifest = "".join(f"{digest}  {name}\n" for name, digest in self.sums.items()).encode()
        digests = {**self.sums, "SHA256SUMS.txt": hashlib.sha256(self.manifest).hexdigest()}
        assets = [dict(name=name, state="uploaded", size=1, digest="sha256:" + digest)
                  for name, digest in digests.items()]
        self.release = dict(tag_name=self.tag, draft=False, prerelease=False, assets=assets)

    def test_new_version(self):
        html = render(self.html, self.release, self.manifest)
        self.assertNotIn("/releases/latest", html)
        self.assertNotIn("<!-- release-tag -->", html)
        self.assertEqual(html.count("/releases/tag/" + self.tag), 4)
        data = json.loads(re.search(r'id="release-data"[^>]*>(.*?)</script>', html)[1])
        self.assertEqual(data["version"], self.tag)
        options = set(re.findall(r'<option value="([^"]+)"', html)) - {"source", "ext"}
        self.assertEqual(data["packages"].keys(), options)
        self.assertEqual({file: digest for file, digest in data["packages"].values()},
                         {k: v for k, v in self.sums.items() if k.startswith("PersonaLark-")})

    def test_block_incomplete_or_unpublished_release(self):
        for field in ("draft", "prerelease"):
            with self.subTest(field=field), self.assertRaises(ValueError):
                render(self.html, {**self.release, field: True}, self.manifest)
        with self.assertRaises(ValueError):
            render(self.html, self.release, self.manifest + b"extra")
        assets = self.release["assets"]
        for change in [dict(state="new"), dict(size=0), dict(digest=None),
                       dict(digest="sha256:" + "0" * 64), dict(name="old-version.dmg")]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                modified = [{**assets[0], **change}, *assets[1:]]
                render(self.html, {**self.release, "assets": modified}, self.manifest)


if __name__ == "__main__":
    unittest.main()
