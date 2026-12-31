#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-ident
PLAIN=e2e-ident-plain
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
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
  if "$@" > "$WORK/out" 2>&1; then echo "PASS  $name"; else echo "FAIL  $name"; tail -n 20 "$WORK/out" "$WORK/watch" | sed "s/^/      /"; FAILED=1; fi
}
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }

listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
va() { listening 18462; kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18462 --tls-server-name localhost "$@"; }

kubectl apply -f - > /dev/null <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata: {name: $A}
spec:
  owner: {kind: User, name: $A@example.com}
  budget: {cpu: "4", memory: 4Gi, storage: "0", pods: 20}
  deletionPolicy: {persistentVolumeClaims: Delete}
YAML
kubectl wait vc "$A" --for=condition=Ready --timeout=300s > /dev/null
kubectl -n "vc-$A-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$A.kubeconfig"
chmod 600 "$WORK/$A.kubeconfig"
( while true; do kubectl -n "vc-$A-system" port-forward svc/kube-apiserver 18462:443 || true; sleep 0.2; done ) > "$WORK/$A.pf" 2>&1 < /dev/null &
PF_PIDS+=($!)
eventually grep -q Forwarding "$WORK/$A.pf"
kubectl create ns "$PLAIN" > /dev/null
eventually va get sa default > /dev/null
eventually kubectl -n "$PLAIN" get sa default > /dev/null

kubectl get ciliumidentities --watch-only --output-watch-events \
  -o jsonpath='{.type} {.object.metadata.name} {.object.metadata.labels.io\.kubernetes\.pod\.namespace}{"\n"}' > "$WORK/identities" 2> "$WORK/watch" &
PF_PIDS+=($!)

virtual() { va -n default "$@"; }
plain() { kubectl -n "$PLAIN" "$@"; }
identities() { grep -c "^ADDED .* $1\$" "$WORK/identities" || true; }
settled() { local a b; a=$(identities "$1"); while sleep 12; b=$(identities "$1"); [[ "$a" != "$b" ]]; do a=$b; done; echo "$a"; }
workload() {
  cat <<YAML
apiVersion: apps/v1
kind: $1
metadata: {name: $2}
spec:
  replicas: $3
  selector: {matchLabels: {app: $2}}
  template:
    metadata: {labels: {app: $2}}
    spec:
      terminationGracePeriodSeconds: 0
      containers: [{name: main, image: $TOOLS, args: [pause], resources: {limits: {cpu: 20m, memory: 32Mi}}}]
YAML
}
rollouts() {
  local i
  workload Deployment web 3 | "$1" apply -f - > /dev/null
  "$1" rollout status deploy/web --timeout=120s > /dev/null
  for i in 1 2 3 4; do
    "$1" set env deploy/web "ROUND=$i" > /dev/null
    "$1" rollout status deploy/web --timeout=120s > /dev/null
  done
}
replicas() { workload StatefulSet db 5 | "$1" apply -f - > /dev/null; "$1" rollout status sts/db --timeout=180s > /dev/null; }
jobs() {
  local i
  for i in 1 2 3; do "$1" create job "job-$i" --image="$TOOLS" -- /agnhost help > /dev/null; done
  for i in 1 2 3; do "$1" wait job "job-$i" --for=condition=Complete --timeout=120s > /dev/null; done
}
relabel() {
  local i
  for i in $(seq 1 10); do "$1" label pod db-0 "round=$i" --overwrite > /dev/null; sleep 12; done
}
in_range() { echo "  got $1, want $2"; [[ "$1" -ge "${2%%.*}" && "$1" -le "${2##*.}" ]]; }
measure() {
  local name=$1 action=$2 want_virtual=$3 want_plain=$4 side namespace before got
  for side in virtual plain; do
    [[ "$side" == virtual ]] && namespace="vc-$A" || namespace=$PLAIN
    before=$(settled "$namespace")
    "$action" "$side"
    got=$(($(settled "$namespace") - before))
    echo "      $name, $side: $got new identities"
    [[ "$side" == virtual ]] && check "$name in a virtual cluster" in_range "$got" "$want_virtual" || check "$name in a namespace of the host" in_range "$got" "$want_plain"
  done
}

echo "== identities"
# Pods with the same labels that start together on both workers can get an identity from each agent.
measure "a Deployment of 3 with 5 revisions" rollouts 5 "1..2"
measure "a StatefulSet of 5" replicas 5 1
measure "3 Jobs" jobs 3 3
measure "10 changes of a label of one Pod" relabel "1..10" "1..10"

kubectl delete vc "$A" --wait=false > /dev/null
kubectl delete ns "$PLAIN" --wait=false > /dev/null
exit "$FAILED"
