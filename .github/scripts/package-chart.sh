#!/usr/bin/env bash
set -euo pipefail

usage="usage: package-chart.sh VERSION OPERATOR_DIGEST CONSOLE_DIGEST OUTPUT_DIR"
version=${1:?$usage}
operator=${2:?$usage}
console=${3:?$usage}
output=${4:?$usage}
root=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cp -r "$root/charts/fastcluster" "$work/"
cp "$root/LICENSE" "$root/NOTICE" "$work/fastcluster/"
python3 "$root/.github/scripts/release.py" pin "$work/fastcluster/values.yaml" "$operator" "$console"
helm lint --strict "$work/fastcluster"
helm package "$work/fastcluster" --version "$version" --app-version "$version" --destination "$output"

helm template fastcluster "$output/fastcluster-$version.tgz" --kube-version 1.37.0 \
  --set console.enabled=true,console.publicUrl=https://console.example.com,console.database.existingSecret=x \
  --set console.oidc.issuer=https://idp.example.com,console.oidc.clientId=x,console.oidc.existingSecret=x \
  --set-json 'console.access=[{"subject":"group:x","role":"admin","global":true}]' > "$work/rendered.yaml"
images=$(sed -nE 's/^ *(- )?(image: |--[a-z-]+-image=)"?([^" ]+)"?$/\3/p' "$work/rendered.yaml" | sort -u)
echo "$images"
for want in "docker.io/franshub/fastcluster:$version@$operator" "docker.io/franshub/fastcluster-console:$version@$console"; do
  grep -qxF "$want" <<< "$images" || { echo "::error::the chart does not use $want"; exit 1; }
done
[ "$(wc -l <<< "$images")" -eq 6 ] || { echo "::error::the chart names other images than the six known ones"; exit 1; }
if grep -Ev '@sha256:[0-9a-f]{64}$' <<< "$images"; then
  echo "::error::an image has no digest"
  exit 1
fi
