#!/usr/bin/env bash
set -euo pipefail

A=e2e-egress
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
PUBLIC=${PUBLIC_ADDRESS:-1.1.1.1:443}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
WORK=$(mktemp -d)
PF_PIDS=()
FAILED=0

cleanup() {
  for pid in "${PF_PIDS[@]:-}"; do [[ -n "$pid" ]] && kill "$pid" 2>/dev/null || true; done
  docker rm -f e2e-allowed e2e-other > /dev/null 2>&1 || true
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
value_is() { local want=$1 got; shift; got=$("$@"); echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
value_has() { local want=$1 got; shift; got=$("$@" 2>&1 || true); echo "  got '$got', want '$want'"; [[ "$got" == *"$want"* ]]; }

outside() {
  docker run -d --name "$1" --network kind "$TOOLS" netexec --http-port=8080 --udp-port=8081 > /dev/null
  docker exec -d "$1" /agnhost netexec --http-port=8082 --udp-port=8083
  docker inspect "$1" -f '{{.NetworkSettings.Networks.kind.IPAddress}}'
}
ALLOWED=$(outside e2e-allowed)
OTHER=$(outside e2e-other)
NODE=$(kubectl get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
SERVICE=$(kubectl get svc kubernetes -o jsonpath='{.spec.clusterIP}')
RANGES=$(kubectl get nodes -o json | jq -r '[.items[] | .spec.podCIDRs[], (.status.addresses[] | select(.type == "InternalIP") | .address | if contains(":") then . + "/128" else . + "/32" end)] | join(",")')
helm upgrade fastcluster "$ROOT/charts/fastcluster" -n fastcluster --reuse-values --set "hostCIDRs={$RANGES}" --wait --timeout 3m > /dev/null

kubectl apply -f - > /dev/null <<YAML
apiVersion: fastcluster.franshub.io/v1alpha1
kind: VirtualCluster
metadata: {name: $A}
spec:
  owner: {kind: User, name: $A@example.com}
  budget: {cpu: "4", memory: 4Gi, storage: "0", pods: 20}
  deletionPolicy: {persistentVolumeClaims: Delete}
  egress:
    internet: false
    allow:
    - {cidr: $ALLOWED/32, ports: [{protocol: TCP, port: 8080}]}
    - {cidr: $NODE/32}
YAML
kubectl wait vc "$A" --for=condition=Ready --timeout=300s > /dev/null
kubectl -n "vc-$A-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$A.kubeconfig"
chmod 600 "$WORK/$A.kubeconfig"
( while true; do kubectl -n "vc-$A-system" port-forward svc/kube-apiserver 18452:443 || true; sleep 0.2; done ) > "$WORK/$A.pf" 2>&1 < /dev/null &
PF_PIDS+=($!)
eventually grep -q Forwarding "$WORK/$A.pf"
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
va() { listening 18452; kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18452 --tls-server-name localhost "$@"; }
pod() {
  va apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: client, labels: {app: client}}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: main, image: $TOOLS, args: [pause]}]
YAML
}
check "a Pod is accepted" eventually pod
check "it runs" eventually va wait pod client --for=condition=Ready --timeout=5s
reach() { va exec client -- /agnhost connect --timeout=3s "$1"; }
blocked() { value_has TIMEOUT reach "$1"; }

echo "== allowance"
check "the allowed address and port answer" eventually reach "$ALLOWED:8080"
check "another port of it is closed" eventually blocked "$ALLOWED:8082"
check "another address is closed" eventually blocked "$OTHER:8080"
check "the internet is closed" eventually blocked "$PUBLIC"
check "a node is closed" eventually blocked "$NODE:10250"
check "the host API is closed" eventually blocked "$SERVICE:443"
check "the entry inside a host range is reported" value_has "allow[1] $NODE/32 is inside a range of the host" \
  kubectl get vc "$A" -o jsonpath='{.status.conditions[?(@.type=="EgressApplied")].message}'

echo "== virtual policy"
wide() {
  va apply -f - <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: wide}
spec:
  podSelector: {}
  policyTypes: [Egress]
  egress: [{to: [{ipBlock: {cidr: 0.0.0.0/0}}]}]
YAML
}
check "a wide policy is accepted" eventually wide
isolated() { value_is true kubectl -n "vc-$A" get pods -o jsonpath='{.items[0].metadata.labels.fastcluster\.franshub\.io/isolated-egress}'; }
check "the policy closes the Pod" eventually isolated
check "the allowed address and port still answer" eventually reach "$ALLOWED:8080"
check "0.0.0.0/0 opens no other port" eventually blocked "$ALLOWED:8082"
check "nor another address" eventually blocked "$OTHER:8080"
check "nor the internet" eventually blocked "$PUBLIC"
as_policy() {
  kubectl --as="system:serviceaccount:vc-$A-system:syncer" -n "vc-$A" create --dry-run=server -f - <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: wrong, annotations: {fastcluster.franshub.io/virtual-uid: u}}
spec: {podSelector: {}, policyTypes: [Egress], egress: [{to: [{ipBlock: {cidr: $1}}], ports: [{port: $2}]}]}
YAML
}
check "the host takes the allowance from the syncer" as_policy "$ALLOWED/32" 8080
check "the host refuses another port" value_has "that spec.egress of the cluster allows" as_policy "$ALLOWED/32" 8082
check "the host refuses another address" value_has "that spec.egress of the cluster allows" as_policy "$OTHER/32" 8080

echo "== change"
kubectl patch vc "$A" --type merge -p "{\"spec\":{\"egress\":{\"internet\":true,\"allow\":[{\"cidr\":\"$OTHER/32\"}]}}}" > /dev/null
check "a running Pod reaches the new address" long_wait reach "$OTHER:8080"
check "and the internet" long_wait reach "$PUBLIC"
check "but not the old address" long_wait blocked "$ALLOWED:8080"
check "the policy is deleted" eventually va delete networkpolicy wide --ignore-not-found
check "the same holds without the policy" long_wait reach "$OTHER:8082"
check "and the old address stays closed" eventually blocked "$ALLOWED:8080"

kubectl delete vc "$A" --wait=false > /dev/null
exit "$FAILED"
