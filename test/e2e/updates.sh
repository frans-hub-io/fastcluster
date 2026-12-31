#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-update-a
B=e2e-update-b
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
WORK=$(mktemp -d)
PF_PIDS=()
FAILED=0

cleanup() {
  for pid in "${PF_PIDS[@]:-}"; do [[ -n "$pid" ]] && kill "$pid" 2>/dev/null || true; done
  rm -rf "$WORK"
}
trap cleanup EXIT

check() {
  local name=$1
  shift
  if "$@" > "$WORK/out" 2>&1; then echo "PASS  $name"; else echo "FAIL  $name"; sed "s/^/      /" "$WORK/out"; tail -qn 3 "$WORK"/*.pf 2>/dev/null | sed "s/^/      forward: /"; FAILED=1; fi
}
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }
long_wait() { local i; for i in $(seq 1 240); do "$@" && return 0; sleep 1; done; "$@"; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
value_has() { local want=$1 got; shift; got=$("$@" 2>&1 || true); echo "  got '$got', want '$want'"; [[ "$got" == *"$want"* ]]; }

operator() { helm upgrade fastcluster "$ROOT/charts/fastcluster" -n fastcluster --reuse-values --wait --timeout 3m "$@" > /dev/null; }
vc() {
  kubectl apply -f - > /dev/null <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata: {name: $1}
spec:
  owner: {kind: User, name: $1@example.com}
  budget: {cpu: "2", memory: 2Gi, storage: "0", pods: 10}
  deletionPolicy: {persistentVolumeClaims: Delete}
YAML
}
reason() { value_is "$2" kubectl get vc "$1" -o jsonpath='{.status.conditions[?(@.type=="ControlPlaneCurrent")].reason}'; }
image() { value_is "$2" kubectl -n "vc-$1-system" get statefulset apiserver -o jsonpath='{.spec.template.spec.containers[0].image}'; }
ready() { value_is True kubectl get vc "$1" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'; }
pod_uid() { kubectl -n "vc-$1-system" get pod apiserver-0 -o jsonpath='{.metadata.uid}'; }

echo "== a bad image"
operator --set maxConcurrentUpdates=1
vc "$A"
vc "$B"
kubectl wait vc "$A" "$B" --for=condition=Ready --timeout=300s > /dev/null
check "the first cluster is current" long_wait reason "$A" Current
check "the second cluster is current" long_wait reason "$B" Current
GOOD=$(kubectl -n "vc-$A-system" get statefulset apiserver -o jsonpath='{.spec.template.spec.containers[0].image}')
BAD=registry.k8s.io/kube-apiserver:v0.0.0
UID_B=$(pod_uid "$B")
CORRECTED=$(kubectl -n "vc-$A-system" get pod apiserver-0 -o json | jq -r --arg image "$GOOD" '([.spec.containers[] | select(.image == $image) | .name][0]) as $name | .status.containerStatuses[] | select(.name == $name) | .imageID')
check "the image has a digest" test "${CORRECTED#*@sha256:}" != "$CORRECTED"
operator --set controlPlane.images.apiServer="$BAD"
check "the first cluster gets it" long_wait image "$A" "$BAD"
check "its update is not over" eventually reason "$A" Updating
check "the second cluster waits" eventually reason "$B" Waiting
sleep 40
check "it keeps the old image" image "$B" "$GOOD"
check "it stays ready" ready "$B"
check "it still waits" reason "$B" Waiting

echo "== the correction"
check "the second cluster never restarted" value_is "$UID_B" pod_uid "$B"
operator --set controlPlane.images.apiServer="$CORRECTED"
check "the first cluster gets it at once" eventually image "$A" "$CORRECTED"
check "the second cluster still waits" image "$B" "$GOOD"
check "the first cluster recovers" long_wait reason "$A" Current
check "it is ready" long_wait ready "$A"
check "the second cluster is updated when the place is free" long_wait image "$B" "$CORRECTED"
check "it is current" long_wait reason "$B" Current
check "it is ready" long_wait ready "$B"
replaced() { local now; now=$(pod_uid "$B") && [[ -n "$now" && "$now" != "$UID_B" ]]; }
check "its API server is a new Pod" replaced

operator --set maxConcurrentUpdates=5 --set controlPlane.images.apiServer="$GOOD"
kubectl delete vc "$A" "$B" --wait=false > /dev/null
exit "$FAILED"
