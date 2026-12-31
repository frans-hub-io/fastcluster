#!/usr/bin/env bash
set -euo pipefail

version=0.22.3
dir=${RUNNER_TEMP:-$(mktemp -d)}/cargo-deny
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
"$here/fetch.sh" sha256 f035cdae94653ba549241b4ef9e442b35649e9f7f5c1ee462381571763a9ff8c "$dir/archive.tar.gz" \
  "https://github.com/EmbarkStudios/cargo-deny/releases/download/$version/cargo-deny-$version-x86_64-unknown-linux-musl.tar.gz"
tar -xzf "$dir/archive.tar.gz" -C "$dir" --strip-components=1
cd "$here/../../console"
exec "$dir/cargo-deny" --locked check "$@"
