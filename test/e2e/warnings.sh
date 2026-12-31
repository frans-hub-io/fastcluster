#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-w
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
  if "$@" > "$WORK/out" 2>&1; then echo "PASS  $name"; else echo "FAIL  $name"; sed "s/^/      /" "$WORK/out"; tail -qn 3 "$WORK"/*.pf | sed "s/^/      forward: /"; FAILED=1; fi
}
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }
long_wait() { local i; for i in $(seq 1 240); do "$@" && return 0; sleep 1; done; "$@"; }
count_is() { local want=$1 got; shift; got=$("$@" -o name) || { echo "  the command failed"; return 1; }; got=$(grep -c . <<< "$got" || true); echo "  found $got, want $want"; [[ "$got" == "$want" ]]; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
value_has() { local want=$1 got; shift; got=$("$@" 2>&1 || true); echo "  got '$got', want '$want'"; [[ "$got" == *"$want"* ]]; }

kubectl apply -f - > /dev/null <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata:
  name: $A
spec:
  owner: {kind: User, name: $A@example.com}
  budget: {cpu: "4", memory: 4Gi, storage: 1Gi, pods: 20}
  deletionPolicy: {persistentVolumeClaims: Delete}
YAML
kubectl wait vc "$A" --for=condition=Ready --timeout=300s > /dev/null
kubectl -n "vc-$A-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$A.kubeconfig"
chmod 600 "$WORK/$A.kubeconfig"
( while true; do kubectl -n "vc-$A-system" port-forward svc/kube-apiserver 18452:443 || true; sleep 0.2; done ) > "$WORK/$A.pf" 2>&1 < /dev/null &
PF_PIDS+=($!)
eventually grep -q Forwarding "$WORK/$A.pf"
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
va() { listening 18452; kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18452 --tls-server-name localhost "$@"; }

echo "== warnings"
eventually va create ns shop > /dev/null 2>&1
deployment() {
  va -n shop apply -f - <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: $1}
spec:
  replicas: 3
  selector: {matchLabels: {app: $1}}
  template:
    metadata: {labels: {app: $1}}
    spec:
      hostNetwork: true
      containers: [{name: main, image: $TOOLS, args: [pause]}]
YAML
}
warned() { value_has "Warning: spec.template.spec.hostNetwork: not allowed; the Pod will not start" deployment "$1"; }
check "kubectl apply prints the field" eventually warned front
check "and stores the object" va -n shop get deployment front
check "the Pods are refused for the same field" eventually value_has "spec.hostNetwork" va -n shop get pods -l app=front -o jsonpath='{.items[*].status.conditions[?(@.reason=="FastClusterRejected")].message}'
check "an Ingress gets a hint" value_has "an Ingress has no effect here" va -n shop create ingress front --rule=example.com/=front:80
check "no webhook configuration is visible" count_is 0 va get validatingwebhookconfigurations,mutatingwebhookconfigurations
refused() { value_is "Pod spec.hostNetwork 3" kubectl get vc "$A" -o jsonpath='{.status.refused[0].kind} {.status.refused[0].field} {.status.refused[0].count}'; }
check "the status has the field and the number of Pods" long_wait refused

echo "== without the syncer"
kubectl -n fastcluster scale deploy --all --replicas=0 > /dev/null
check "no operator runs" eventually count_is 0 kubectl -n fastcluster get pods
kubectl -n "vc-$A-system" scale deploy/syncer --replicas=0 > /dev/null
check "no syncer runs" long_wait count_is 0 kubectl -n "vc-$A-system" get pods -l fastcluster.franshub.io/component=syncer
check "an object is stored" deployment back
check "its controller creates the Pods" eventually count_is 3 va -n shop get pods -l app=back
kubectl -n "vc-$A-system" scale deploy/syncer --replicas=1 > /dev/null
kubectl -n fastcluster scale deploy --all --replicas=1 > /dev/null
check "the syncer is ready" kubectl -n "vc-$A-system" rollout status deploy/syncer --timeout=240s
check "the operator is ready" kubectl -n fastcluster rollout status deploy --timeout=240s
warned_again() { warned "again-$RANDOM"; }
check "the warnings are back" eventually warned_again

kubectl delete vc "$A" --wait=false > /dev/null
exit "$FAILED"
