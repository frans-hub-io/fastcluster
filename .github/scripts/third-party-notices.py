#!/usr/bin/env python3
"""Print the licences of the third-party software in the programs and images of FastCluster.

usage: third-party-notices.py PLATFORM_DIR
Needs go, cargo and the packages of console/ui. PLATFORM_DIR is the clone of franshub-platform with the fonts.
"""

import json
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
FILES = re.compile(r"^(licen[cs]e|copying|copyright|notice|unlicense)", re.I)
MUSL = "Copyright (c) 2005-2020 Rich Felker, et al.\nMIT licence, see https://git.musl-libc.org/cgit/musl/tree/COPYRIGHT"


def run(*command, cwd=ROOT):
    return subprocess.run(command, cwd=cwd, check=True, capture_output=True, text=True).stdout


def texts(directory):
    files = sorted(path for path in Path(directory).iterdir() if path.is_file() and FILES.match(path.name))
    return [path.read_text(encoding="utf-8", errors="replace").replace("\r\n", "\n").strip() for path in files]


def go():
    form = "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}"
    for line in sorted(set(run("go", "list", "-deps", "-f", form, "./cmd/operator", "./cmd/syncer").splitlines()) - {""}):
        name, version, directory = line.split(" ", 2)
        yield f"{name} {version}", "", texts(directory)
    yield f"Go standard library {run('go', 'env', 'GOVERSION').strip()}", "BSD-3-Clause", texts(run("go", "env", "GOROOT").strip())


def rust():
    console = ROOT / "console"
    tree = run("cargo", "tree", "--locked", "--workspace", "-e", "normal", "--target", "all", "--prefix", "none", "-f", "{p}", cwd=console)
    used = {tuple(line.split()[:2]) for line in tree.splitlines() if line.strip()}
    packages = json.loads(run("cargo", "metadata", "--locked", "--format-version", "1", cwd=console))["packages"]
    for package in sorted(packages, key=lambda p: (p["name"], p["version"])):
        if (package["name"], f"v{package['version']}") in used and (package["source"] or "").startswith("registry+"):
            yield f"{package['name']} {package['version']}", package["license"] or "", texts(Path(package["manifest_path"]).parent)
    yield "Rust standard library", "MIT OR Apache-2.0", []
    yield "musl", "MIT", [MUSL]


def npm():
    ui = ROOT / "console" / "ui"
    packages = json.loads((ui / "package-lock.json").read_text(encoding="utf-8"))["packages"]
    for path, package in sorted(packages.items()):
        if not path.startswith("node_modules/") or package.get("dev") or package.get("link") or not (ui / path).is_dir():
            continue
        yield f"{path.rpartition('node_modules/')[2]} {package['version']}", package.get("license", ""), texts(ui / path)


def fonts(platform):
    found = [path for path in sorted(Path(platform).glob("packages/ui-shell/src/**/OFL-*.txt"))]
    if not found:
        raise SystemExit("no fonts in the clone of franshub-platform")
    for path in found:
        yield f"Font {path.stem.removeprefix('OFL-')}", "OFL-1.1", [path.read_text(encoding="utf-8").strip()]


def main(argv):
    if len(argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2
    print("Third-party software in FastCluster\n\nFastCluster itself is licensed under the Apache License, Version 2.0.")
    for part, found in (("Operator and syncer (Go)", go()), ("Console and the program fastcluster (Rust)", rust()),
                        ("Interface of the console (npm)", npm()), ("Interface of the console (fonts)", fonts(argv[1]))):
        groups, count = {}, 0
        for name, licence, bodies in found:
            count += 1
            groups.setdefault("\n\n".join(bodies), []).append(f"{name}{f' ({licence})' if licence else ''}")
        if not count:
            raise SystemExit(f"nothing found for: {part}")
        print(f"{part}: {count}", file=sys.stderr)
        print(f"\n{'=' * 100}\n{part}\n{'=' * 100}")
        for body, names in groups.items():
            print(f"\n{'-' * 100}\n" + "\n".join(names) + "\n")
            print(body or "The package has no file with the text of its licence.")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
