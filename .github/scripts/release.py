#!/usr/bin/env python3
"""The release as data: one version in every file, the tag, the notes, the digests in the chart and the guide.

check            every file of the tree has the same version
bump VERSION     write the version into every file, and name the lines that a person has to read
meta TAG         the same for a tag, and what the workflow has to know about it, as KEY=VALUE
notes VERSION    the section of CHANGELOG.md, with one line for each paragraph
pin VALUES OPERATOR_DIGEST CONSOLE_DIGEST
                 write the digests into the values of the chart
block GUIDE HEADING LANGUAGE
                 the first code block of that language in a section of a guide
"""

import json
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
CHART = "oci://ghcr.io/frans-hub-io/charts/fastcluster"
TAG = re.compile(r"^v(\d+)\.(\d+)\.(\d+)(-rc\.\d+)?$")
DIGEST = re.compile(r"^sha256:[0-9a-f]{64}$")
IN_GUIDES = [
    re.compile(re.escape(CHART) + r"(?:\s|\\\n)+--version\s+(\d[^\s`]*)"),
    re.compile(r"releases/download/v(\d[^/\s]*)/"),
    re.compile(r"\bfastcluster_(\d+\.\d+\.\d+[^_\s]*)_"),
    re.compile(r"^VERSION=(\d\S*)$", re.M),
    re.compile(r"\b(?:for|installs) version (\d+\.\d+\.\d+)\b"),
]
# Sentences about the newest release. A new number alone can make them wrong, so bump leaves them to a person.
SENTENCES = [re.compile(r"\bStatus: (\d+\.\d+\.\d+)\b"), re.compile(r"\bVersion (\d+\.\d+\.\d+) is the\b")]
PLACES = [
    ("Chart.yaml version", "charts/fastcluster/Chart.yaml", r"^version: *\"?([^\"\s]+)"),
    ("Chart.yaml appVersion", "charts/fastcluster/Chart.yaml", r"^appVersion: *\"?([^\"\s]+)"),
    ("console/Cargo.toml", "console/Cargo.toml", r"\A\[package\]\n(?:(?!\[).*\n)*?version = \"([^\"]+)\""),
    ("console/cli/Cargo.toml", "console/cli/Cargo.toml", r"\A\[package\]\n(?:(?!\[).*\n)*?version = \"([^\"]+)\""),
    ("console/Cargo.lock fastcluster", "console/Cargo.lock", r"^name = \"fastcluster\"\nversion = \"([^\"]+)\""),
    ("console/Cargo.lock fastcluster-console", "console/Cargo.lock", r"^name = \"fastcluster-console\"\nversion = \"([^\"]+)\""),
    ("console/ui/package.json", "console/ui/package.json", r"\A\{\n(?:  .*\n)*?  \"version\": \"([^\"]+)\""),
    ("console/ui/package-lock.json", "console/ui/package-lock.json", r"\A\{\n(?:  .*\n)*?  \"version\": \"([^\"]+)\""),
    ("console/ui/package-lock.json root package", "console/ui/package-lock.json", r"^    \"\": \{\n(?:      .*\n)*?      \"version\": \"([^\"]+)\""),
    ("console/schemas/openapi.json", "console/schemas/openapi.json", r"^  \"info\": \{\n(?:    .*\n)*?    \"version\": \"([^\"]+)\""),
    ("console/ui/src/mocks/fixtures.ts", "console/ui/src/mocks/fixtures.ts", r"^    version: '(\d+\.\d+\.\d+)',$"),
]
# Files with versions of other things.
OTHERS = {"CHANGELOG.md", "go.mod", "go.sum", "console/Cargo.toml", "console/cli/Cargo.toml", "console/Cargo.lock", "console/ui/package.json",
          "console/ui/package-lock.json", ".github/scripts/test_release.py"}
UPGRADE = "test/e2e/upgrade.sh"
FROM = r"^FROM=\$\{FROM:-([^}]+)\}$"


def one(pattern, text, where):
    found = re.findall(pattern, text, re.M)
    if len(found) != 1:
        raise ValueError(f"{where}: expected one version, found {found}")
    return found[0]


def guides(root):
    return [path for path in [root / "README.md", *sorted((root / "docs").rglob("*.md"))] if path.is_file()]


def versions(root):
    found = {name: one(pattern, (root / path).read_text(encoding="utf-8"), path) for name, path, pattern in PLACES}
    for path in guides(root):
        text = path.read_text(encoding="utf-8")
        for pattern in IN_GUIDES + SENTENCES:
            for version in pattern.findall(text):
                found[f"{path.relative_to(root)} '{version}'"] = version
    return found


def tracked(root):
    listed = subprocess.run(["git", "-C", str(root), "ls-files", "-z", "--cached", "--others", "--exclude-standard"], capture_output=True, text=True)
    names = listed.stdout.split("\0") if listed.returncode == 0 else [str(path.relative_to(root)) for path in root.rglob("*")]
    return sorted(name for name in names if name and (root / name).is_file())


def lines_with(root, pattern):
    """Every line outside OTHERS that the pattern matches, as (file, number, line)."""
    for name in tracked(root):
        if name in OTHERS:
            continue
        try:
            text = (root / name).read_text(encoding="utf-8")
        except UnicodeDecodeError:
            continue
        for number, line in enumerate(text.splitlines(), 1):
            if pattern.search(line):
                yield name, number, line.strip()


def exact(version):
    return rf"(?<![\d.]){re.escape(version)}(?!\.?\d)"


def released(root):
    path = root / "CHANGELOG.md"
    return re.findall(r"^## \[?(\d+\.\d+\.\d+)\]?.*\d{4}-\d{2}-\d{2}", path.read_text(encoding="utf-8"), re.M) if path.is_file() else []


def tree_version(root):
    found = versions(root)
    want = found["Chart.yaml version"]
    wrong = [f"{where} is {version}" for where, version in found.items() if version != want]
    if wrong:
        raise ValueError(f"the version of the chart is {want}, but " + ", ".join(wrong))
    if not re.fullmatch(r"\d+\.\d+\.\d+", want):
        raise ValueError(f"the version of the tree is {want}, not MAJOR.MINOR.PATCH")
    # A place that this file does not know yet: a field with the name version and the number of an earlier release.
    old = "|".join(exact(version) for version in released(root) if version != want)
    if old:
        missed = [f"{name}:{line}" for name, line, _ in lines_with(root, re.compile(rf"version[\"']?\s*[:=]\s*[\"']?v?(?:{old})", re.I))]
        if missed:
            raise ValueError(f"the version of the chart is {want}, but an earlier one is in " + ", ".join(missed))
    return want


def rewrite(path, patterns, new):
    text = path.read_text(encoding="utf-8")
    out = text
    for pattern in patterns:
        out = re.sub(pattern, lambda m: m.group(0)[:m.start(1) - m.start()] + new + m.group(0)[m.end(1) - m.start():], out, flags=re.M)
    if out != text:
        path.write_text(out, encoding="utf-8")


def bump(root, new):
    """Returns the lines that still name the old version."""
    if not re.fullmatch(r"\d+\.\d+\.\d+", new):
        raise ValueError(f"{new} is not MAJOR.MINOR.PATCH")
    old = tree_version(root)
    if tuple(map(int, new.split("."))) <= tuple(map(int, old.split("."))):
        raise ValueError(f"{new} is not above {old}")
    for _, path, pattern in PLACES:
        rewrite(root / path, [pattern], new)
    for path in guides(root):
        rewrite(path, [pattern.pattern for pattern in IN_GUIDES], new)
    if old in released(root):
        one(FROM, (root / UPGRADE).read_text(encoding="utf-8"), UPGRADE)
        rewrite(root / UPGRADE, [FROM], old)
    log = root / "CHANGELOG.md"
    text = log.read_text(encoding="utf-8")
    if not re.search(rf"^## \[?{re.escape(new)}\]?(\s|$)", text, re.M):
        log.write_text(re.sub(r"^## ", f"## {new} (unreleased)\n\n## ", text, count=1, flags=re.M), encoding="utf-8")
    return [f"{name}:{line}: {text}" for name, line, text in lines_with(root, re.compile(exact(old))) if name != UPGRADE]


def changelog(text, version):
    heading, body = None, []
    for line in text.splitlines():
        match = re.match(r"^## \[?([^\]\s]+)\]?(.*)$", line)
        if match:
            if heading is not None:
                break
            if match.group(1) == version:
                heading = match.group(2).strip()
            continue
        if heading is not None and not re.match(r"^\s*<!--.*-->\s*$", line):
            body.append(line)
    body = "\n".join(body).strip("\n")
    if not body:
        raise ValueError(f"CHANGELOG.md has no text for {version}")
    return heading, body


def unwrap(text):
    """GitHub shows a line break in the notes of a release as one, so a paragraph gets one line."""
    out, code = [], False
    for line in text.splitlines():
        fence = line.lstrip().startswith("```")
        starts = re.match(r"^\s*([-*+] |\d+\. |#|\||>|```|$)", line)
        if out and not code and not starts and out[-1].strip() and not re.match(r"^\s*(#|\||```)", out[-1]):
            out[-1] = f"{out[-1].rstrip()} {line.strip()}"
        else:
            out.append(line)
        code ^= fence
    return "\n".join(out)


def meta(root, tag, tags):
    match = TAG.match(tag)
    if not match:
        raise ValueError(f"the tag {tag} is not vMAJOR.MINOR.PATCH or vMAJOR.MINOR.PATCH-rc.N")
    number = tuple(int(part) for part in match.groups()[:3])
    base = ".".join(map(str, number))
    tree = tree_version(root)
    if tree != base:
        raise ValueError(f"the tag is {tag}, but the version of the tree is {tree}")
    heading, _ = changelog((root / "CHANGELOG.md").read_text(encoding="utf-8"), base)
    prerelease = match.group(4) is not None
    if not prerelease and not re.search(r"\d{4}-\d{2}-\d{2}", heading):
        raise ValueError(f"CHANGELOG.md has no date for {base}")
    finals = [TAG.match(other) for other in tags]
    finals = [tuple(int(part) for part in other.groups()[:3]) for other in finals if other and not other.group(4)]
    moving = []
    if not prerelease:
        if all(other <= number for other in finals if other[:2] == number[:2]):
            moving.append(f"{number[0]}.{number[1]}")
        if all(other <= number for other in finals):
            moving.append("latest")
    return {"version": tag[1:], "base": base, "prerelease": str(prerelease).lower(), "moving": " ".join(moving)}


def pin(text, operator, console):
    for digest in (operator, console):
        if not DIGEST.match(digest):
            raise ValueError(f"{digest} is not a sha256 digest")
    for block, digest in ((r"^image:\n(?:  .*\n)*?  digest: ", operator), (r"^console:\n(?:  .*\n)*?  image:\n(?:    .*\n)*?    digest: ", console)):
        text, count = re.subn(rf'({block})""$', rf"\g<1>{digest}", text, flags=re.M)
        if count != 1:
            raise ValueError("the values have no empty digest for one of the images")
    return text


def block(text, heading, language):
    section = re.search(rf"^## (?:\d+\. )?{re.escape(heading)}\n(.*?)(?=^## |\Z)", text, re.M | re.S)
    if not section:
        raise ValueError(f"no section '{heading}'")
    code = re.search(rf"^```{re.escape(language)}\b[^\n]*\n(.*?)^```$", section.group(1), re.M | re.S)
    if not code:
        raise ValueError(f"no {language} in the section '{heading}'")
    return code.group(1).rstrip("\n")


def main(argv):
    command, args = (argv[1], argv[2:]) if len(argv) > 1 else ("", [])
    try:
        if command == "check" and not args:
            print(tree_version(ROOT))
        elif command == "bump" and len(args) == 1:
            left = bump(ROOT, args[0])
            print(f"The version is {args[0]}. Write its section of CHANGELOG.md.")
            if left:
                print("These lines name the version before. Correct those that speak of the newest one, then run check:", *left, sep="\n  ")
        elif command == "meta" and len(args) == 1:
            tags = subprocess.run(["git", "-C", str(ROOT), "tag"], check=True, capture_output=True, text=True).stdout.split()
            for key, value in meta(ROOT, args[0], tags).items():
                print(f"{key}={value}")
        elif command == "notes" and len(args) == 1:
            print(unwrap(changelog((ROOT / "CHANGELOG.md").read_text(encoding="utf-8"), args[0])[1]))
        elif command == "pin" and len(args) == 3:
            path = Path(args[0])
            path.write_text(pin(path.read_text(encoding="utf-8"), args[1], args[2]), encoding="utf-8")
        elif command == "block" and len(args) == 3:
            print(block(Path(args[0]).read_text(encoding="utf-8"), args[1], args[2]))
        else:
            print(__doc__, file=sys.stderr)
            return 2
    except (ValueError, OSError, KeyError) as err:
        print(f"::error::{err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
