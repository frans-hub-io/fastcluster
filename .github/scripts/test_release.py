"""Tests of release.py: python3 -m unittest discover -s .github/scripts."""

import shutil
import tempfile
import unittest
from pathlib import Path

import release

A = "sha256:" + "a" * 64
B = "sha256:" + "b" * 64
LOG = """# Changelog

<!-- start -->
## 0.2.0 (unreleased)

First line
goes on.

- **One.** A point
  over two lines.
- Two

```sh
a
b
```
<!-- end -->
## [0.1.0] - 2026-12-31

Old.
"""


class Tree(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.root = Path(self.dir.name)
        for path in ("charts/fastcluster/Chart.yaml", "console/Cargo.toml", "console/cli/Cargo.toml", "console/Cargo.lock",
                     "console/ui/package.json", "console/ui/package-lock.json", "console/schemas/openapi.json"):
            (self.root / path).parent.mkdir(parents=True, exist_ok=True)
            shutil.copy(release.ROOT / path, self.root / path)
        self.version = release.tree_version(self.root)

    def tearDown(self):
        self.dir.cleanup()

    def log(self, heading):
        (self.root / "CHANGELOG.md").write_text(f"# Changelog\n\n{heading}\n\nText.\n", encoding="utf-8")

    def guide(self, text):
        (self.root / "README.md").write_text(text, encoding="utf-8")

    def test_a_file_with_another_version_is_named(self):
        for path, old, new in (("console/cli/Cargo.toml", f'version = "{self.version}"', 'version = "9.9.9"'),
                               ("charts/fastcluster/Chart.yaml", f'appVersion: "{self.version}"', 'appVersion: "9.9.9"'),
                               ("console/Cargo.lock", f'name = "fastcluster"\nversion = "{self.version}"', 'name = "fastcluster"\nversion = "9.9.9"')):
            text = (self.root / path).read_text(encoding="utf-8")
            self.assertIn(old, text)
            (self.root / path).write_text(text.replace(old, new, 1), encoding="utf-8")
            with self.assertRaisesRegex(ValueError, "9.9.9"):
                release.tree_version(self.root)
            (self.root / path).write_text(text, encoding="utf-8")

    def test_guides_name_the_version(self):
        for text in (f"{release.CHART} \\\n  --version {{}} -n x", "releases/download/v{}/SHA256SUMS", "fastcluster_{}_linux_amd64.tar.gz", "VERSION={}"):
            self.guide(text.format(self.version))
            release.tree_version(self.root)
            self.guide(text.format("9.9.9"))
            with self.assertRaisesRegex(ValueError, "README.md '9.9.9'"):
                release.tree_version(self.root)

    def test_a_variable_in_a_guide_is_no_version(self):
        self.guide("releases/download/v$VERSION/x fastcluster_${VERSION}_linux_amd64.tar.gz --version <new version>")
        release.tree_version(self.root)

    def test_a_candidate_has_the_version_of_the_tree_and_moves_no_tag(self):
        self.log(f"## {self.version} (unreleased)")
        out = release.meta(self.root, f"v{self.version}-rc.2", [])
        self.assertEqual(out, {"version": f"{self.version}-rc.2", "base": self.version, "prerelease": "true", "moving": ""})

    def test_a_release_needs_a_date(self):
        self.log(f"## {self.version} (unreleased)")
        with self.assertRaisesRegex(ValueError, "no date"):
            release.meta(self.root, f"v{self.version}", [])
        self.log(f"## {self.version} - 2026-12-31")
        minor = self.version.rsplit(".", 1)[0]
        self.assertEqual(release.meta(self.root, f"v{self.version}", ["v0.0.1", f"v{self.version}"])["moving"], f"{minor} latest")
        self.assertEqual(release.meta(self.root, f"v{self.version}", ["v99.0.0", "v100.0.0-rc.1"])["moving"], minor)

    def test_other_tags_are_refused(self):
        self.log(f"## {self.version} - 2026-12-31")
        for tag in ("v9.9.9", self.version, f"v{self.version}-beta.1", f"v{self.version}-rc", f"v{self.version}\nx=1"):
            with self.assertRaises(ValueError):
                release.meta(self.root, tag, [])


class Text(unittest.TestCase):
    def test_changelog(self):
        heading, body = release.changelog(LOG, "0.2.0")
        self.assertEqual(heading, "(unreleased)")
        self.assertEqual(release.unwrap(body), "First line goes on.\n\n- **One.** A point over two lines.\n- Two\n\n```sh\na\nb\n```")
        self.assertEqual(release.changelog(LOG, "0.1.0"), ("- 2026-12-31", "Old."))
        with self.assertRaises(ValueError):
            release.changelog(LOG, "0.3.0")

    def test_pin(self):
        values = (release.ROOT / "charts/fastcluster/values.yaml").read_text(encoding="utf-8")
        out = release.pin(values, A, B)
        self.assertLess(out.index(A), out.index(B))
        self.assertEqual(out.replace(A, '""').replace(B, '""'), values)
        for arguments in ((out, A, B), (values, "latest", B)):
            with self.assertRaises(ValueError):
                release.pin(*arguments)

    def test_block(self):
        guide = "## 5. Values\n\n```yaml\na: 1\n```\n\n## 6. Install\n\n```sh\nhelm x \\\n  y\n```\n\n```sh\nno\n```\n"
        self.assertEqual(release.block(guide, "Values", "yaml"), "a: 1")
        self.assertEqual(release.block(guide, "Install", "sh"), "helm x \\\n  y")
        for heading, language in (("Values", "sh"), ("Nothing", "sh")):
            with self.assertRaises(ValueError):
                release.block(guide, heading, language)


if __name__ == "__main__":
    unittest.main()
