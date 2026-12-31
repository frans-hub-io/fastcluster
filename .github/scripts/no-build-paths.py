#!/usr/bin/env python3
"""Fail when a program holds a path of the machine that built it.

usage: no-build-paths.py PROGRAM...
"""

import os
import re
import sys
from pathlib import Path

GENERAL = [rb"/home/[a-z]", rb"/Users/[A-Za-z]", rb"[A-Z]:\\(?:Users|a)\\", rb"[\\/]\.cargo[\\/]", rb"/tmp/[A-Za-z]", rb"/root/"]


def main(argv):
    here = {os.getcwd(), str(Path.home()), os.environ.get("GITHUB_WORKSPACE", ""), os.environ.get("RUNNER_TEMP", "")} - {"", "/"}
    plain = [re.escape(path.encode()) for path in here] + GENERAL
    wide = [re.escape(path.encode("utf-16-le")) for path in here]
    found = False
    for name in argv[1:]:
        data = Path(name).read_bytes()
        for pattern in plain + wide:
            for match in re.finditer(pattern, data):
                found = True
                print(f"::error::{name}: {data[max(0, match.start() - 40):match.end() + 80]!r}")
        print(f"{name}: {len(data)} bytes checked")
    return 1 if found or len(argv) < 2 else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
