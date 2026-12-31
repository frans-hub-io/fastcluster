#!/usr/bin/env python3
"""Put a build of the program it into an archive.

usage: package-program.py PROGRAM SYSTEM ARCHITECTURE VERSION OUTPUT_DIR FILE...
"""

import gzip
import io
import sys
import tarfile
import zipfile
from pathlib import Path


def main(argv):
    if len(argv) < 7:
        print(__doc__, file=sys.stderr)
        return 2
    program, system, architecture, version, output = Path(argv[1]), argv[2], argv[3], argv[4], Path(argv[5])
    files = [(program.name, program.read_bytes(), 0o755)] + [(Path(name).name, Path(name).read_bytes(), 0o644) for name in argv[6:]]
    output.mkdir(parents=True, exist_ok=True)
    base = f"fastcluster_{version}_{system}_{architecture}"
    if system == "windows":
        with zipfile.ZipFile(output / f"{base}.zip", "w", zipfile.ZIP_DEFLATED, compresslevel=9) as archive:
            for name, data, mode in files:
                entry = zipfile.ZipInfo(name)
                entry.compress_type = zipfile.ZIP_DEFLATED
                entry.external_attr = mode << 16
                archive.writestr(entry, data)
    else:
        with open(output / f"{base}.tar.gz", "wb") as raw:
            with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as packed, tarfile.open(fileobj=packed, mode="w") as archive:
                for name, data, mode in files:
                    entry = tarfile.TarInfo(name)
                    entry.size, entry.mode = len(data), mode
                    archive.addfile(entry, io.BytesIO(data))
    for path in sorted(output.iterdir()):
        print(path.name, path.stat().st_size)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
