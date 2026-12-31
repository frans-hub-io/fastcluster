#!/usr/bin/env bash
set -euo pipefail

usage="usage: publish-image.sh ARCHIVE_DIR VERSION REPOSITORY..."
archives=${1:?$usage}
version=${2:?$usage}
shift 2
[ "$#" -gt 0 ] || { echo "$usage" >&2; exit 2; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
here=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
retry="$here/retry.sh"
copy=(skopeo copy --quiet --preserve-digests)
[ -z "${LOCAL_REGISTRY:-}" ] || copy+=(--dest-tls-verify=false)

digests=()
for archive in "$archives"/*-amd64.tar "$archives"/*-arm64.tar; do
  skopeo inspect --raw "oci-archive:$archive" > "$work/manifest"
  digests+=("$(skopeo manifest-digest "$work/manifest")")
done
[ "${#digests[@]}" -eq 2 ] || { echo "::error::expected an archive for amd64 and one for arm64 in $archives"; exit 1; }
want=$(printf '%s\n' "${digests[@]}" | sort)

there=()
for repo in "$@"; do
  if docker buildx imagetools inspect --raw "$repo:$version" > "$work/index" 2> "$work/error"; then
    have=$(jq -r '.manifests[]?.digest' "$work/index" | sort)
    [ "$have" = "$want" ] || { echo "::error::$repo:$version exists already with other content; a release never overwrites a tag"; exit 1; }
    there+=("$repo")
  elif ! grep -Eqi 'not found|unknown|denied|insufficient_scope|unauthorized|forbidden' "$work/error"; then
    cat "$work/error" >&2
    echo "::error::cannot tell whether $repo:$version exists"
    exit 1
  fi
done

result=
for repo in "$@"; do
  if [[ " ${there[*]:-} " != *" $repo "* ]]; then
    n=0
    for archive in "$archives"/*-amd64.tar "$archives"/*-arm64.tar; do
      "$retry" "${copy[@]}" "oci-archive:$archive" "docker://$repo@${digests[$n]}"
      n=$((n + 1))
    done
    "$retry" docker buildx imagetools create -t "$repo:$version" "$repo@${digests[0]}" "$repo@${digests[1]}"
  fi
  docker buildx imagetools inspect --raw "$repo:$version" > "$work/index"
  digest=$(skopeo manifest-digest "$work/index")
  platforms=$(jq -r '[.manifests[].platform | "\(.os)/\(.architecture)"] | sort | join(",")' "$work/index")
  [ "$platforms" = "linux/amd64,linux/arm64" ] || { echo "::error::the platforms of $repo:$version are $platforms"; exit 1; }
  [ "${result:-$digest}" = "$digest" ] || { echo "::error::$repo has $digest, the others have $result"; exit 1; }
  result=$digest
  echo "$repo:$version is $digest ($platforms)"
done
[ -z "${GITHUB_OUTPUT:-}" ] || echo "digest=$result" >> "$GITHUB_OUTPUT"
