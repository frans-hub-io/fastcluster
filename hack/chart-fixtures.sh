#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../internal/translate/testdata/charts"

render() {
  local name=$1 namespace=$2 repo=$3 chart=$4 version=$5
  helm template "$name" "$chart" --repo "$repo" --version "$version" --namespace "$namespace" --kube-version 1.37.0 |
    awk 'BEGIN { RS = "---\n" } /(^|\n)kind: (Deployment|DaemonSet|StatefulSet|Job|Service)\n/ { printf "---\n%s", $0 }' |
    sed '/^[[:space:]]*#/d' >"$name.yaml"
}

render cert-manager cert-manager https://charts.jetstack.io cert-manager v1.21.3
render cloudnative-pg cnpg-system https://cloudnative-pg.github.io/charts cloudnative-pg 0.29.2
render strimzi kafka https://strimzi.io/charts/ strimzi-kafka-operator 1.3.1
render traefik traefik https://traefik.github.io/charts traefik 43.2.0
