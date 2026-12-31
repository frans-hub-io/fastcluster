#!/usr/bin/env python3
"""The release as data: one version in every file, the tag, the notes, the digests in the chart and the guide.

check            every file of the tree has the same version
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
]


def one(pattern, text, where):
    found = re.findall(pattern, text, re.M)
    if len(found) != 1:
        raise ValueError(f"{where}: expected one version, found {found}")
    return found[0]


def versions(root):
    def read(path):
        return (root / path).read_text(encoding="utf-8")

    found = {}
    chart = read("charts/fastcluster/Chart.yaml")
    found["Chart.yaml version"] = one(r"^version: *\"?([^\"\s]+)", chart, "Chart.yaml")
    found["Chart.yaml appVersion"] = one(r"^appVersion: *\"?([^\"\s]+)", chart, "Chart.yaml")
    for path in ("console/Cargo.toml", "console/cli/Cargo.toml"):
        found[path] = one(r"\A\[package\]\n(?:(?!\[).*\n)*?version = \"([^\"]+)\"", read(path), path)
    lock = read("console/Cargo.lock")
    for name in ("fastcluster", "fastcluster-console"):
        found[f"console/Cargo.lock {name}"] = one(rf"^name = \"{name}\"\nversion = \"([^\"]+)\"", lock, "console/Cargo.lock")
    found["console/ui/package.json"] = json.loads(read("console/ui/package.json"))["version"]
    lock = json.loads(read("console/ui/package-lock.json"))
    found["console/ui/package-lock.json"] = lock["version"]
    found["console/ui/package-lock.json root package"] = lock["packages"][""]["version"]
    found["console/schemas/openapi.json"] = json.loads(read("console/schemas/openapi.json"))["info"]["version"]
    guides = [path for path in [root / "README.md", *sorted((root / "docs").rglob("*.md"))] if path.is_file()]
    for path in guides:
        text = path.read_text(encoding="utf-8")
        for pattern in IN_GUIDES:
            for version in pattern.findall(text):
                found[f"{path.relative_to(root)} '{version}'"] = version
    return found


def tree_version(root):
    found = versions(root)
    want = found["Chart.yaml version"]
    wrong = [f"{where} is {version}" for where, version in found.items() if version != want]
    if wrong:
        raise ValueError(f"the version of the chart is {want}, but " + ", ".join(wrong))
    if not re.fullmatch(r"\d+\.\d+\.\d+", want):
        raise ValueError(f"the version of the tree is {want}, not MAJOR.MINOR.PATCH")
    return want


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
