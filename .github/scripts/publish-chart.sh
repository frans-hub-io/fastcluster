#!/usr/bin/env bash
set -euo pipefail

usage="usage: publish-chart.sh ARCHIVE VERSION REPOSITORY"
archive=${1:?$usage}
version=${2:?$usage}
repository=${3:?$usage}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
plain=()
[ -z "${LOCAL_REGISTRY:-}" ] || plain=(--plain-http)

if helm pull "oci://$repository/fastcluster" --version "$version" --destination "$work" ${plain[@]+"${plain[@]}"} > "$work/log" 2>&1; then
  mkdir "$work/old" "$work/new"
  tar -xzf "$work/fastcluster-$version.tgz" -C "$work/old"
  tar -xzf "$archive" -C "$work/new"
  diff -r "$work/old" "$work/new" || { echo "::error::$repository/fastcluster $version exists already with other content; a release never overwrites it"; exit 1; }
  cp "$work/fastcluster-$version.tgz" "$archive"
elif grep -Eqi 'not found|unknown|denied|unauthorized|forbidden' "$work/log"; then
  helm push "$archive" "oci://$repository" ${plain[@]+"${plain[@]}"} > "$work/log" 2>&1 || { cat "$work/log"; exit 1; }
else
  cat "$work/log"
  exit 1
fi
cat "$work/log"
digest=$(sed -n 's/^Digest: *//p' "$work/log" | tail -n 1)
[[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "::error::helm printed no digest"; exit 1; }
[ -z "${GITHUB_OUTPUT:-}" ] || echo "digest=$digest" >> "$GITHUB_OUTPUT"
