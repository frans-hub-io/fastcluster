#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-egress
B=e2e-egress-b
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
PUBLIC=${PUBLIC_ADDRESS:-1.1.1.1:443}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
WORK=$(mktemp -d)
PF_PIDS=()
FAILED=0

cleanup() {
  for pid in "${PF_PIDS[@]}"; do pkill -P "$pid" || true; kill "$pid" 2> /dev/null || true; done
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
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
value_has() { local want=$1 got; shift; got=$("$@" 2>&1 || true); echo "  got '$got', want '$want'"; [[ "$got" == *"$want"* ]]; }

outside() {
  docker run -d --name "$1" --network kind "$TOOLS" netexec --http-port=8080 --udp-port=8081 > /dev/null
  docker exec -d "$1" /agnhost netexec --http-port=8082 --udp-port=8083
  docker exec -d "$1" /agnhost netexec --http-port=10250 --udp-port=-1
  docker inspect "$1" -f '{{.NetworkSettings.Networks.kind.IPAddress}}'
}
ALLOWED=$(outside e2e-allowed)
OTHER=$(outside e2e-other)
KIND=$(docker network inspect kind | jq -r '[.[0].IPAM.Config[].Subnet | select(contains(":") | not)][0]')
NODES=$(kubectl get nodes -o json | jq -r '.items[].status.addresses[] | select(.type == "InternalIP") | .address | select(contains(":") | not)')
NODE=${NODES%%$'\n'*}
SERVICE=$(kubectl get svc kubernetes -o jsonpath='{.spec.clusterIP}')
RANGES=$(kubectl get nodes -o json | jq -r '[.items[] | .spec.podCIDRs[], (.status.addresses[] | select(.type == "InternalIP") | .address | if contains(":") then . + "/128" else . + "/32" end)] | join(",")')
helm upgrade fastcluster "$ROOT/charts/fastcluster" -n fastcluster --reuse-values --set "hostCIDRs={$RANGES}" --wait --timeout 3m > /dev/null

vc() {
  cat <<YAML
---
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata: {name: $1}
spec:
  owner: {kind: User, name: $1@example.com}
  budget: {cpu: "4", memory: 4Gi, storage: "0", pods: 20}
  deletionPolicy: {persistentVolumeClaims: Delete}
  egress:
    internet: false
    allow:
    - {cidr: $ALLOWED/32, ports: [{protocol: TCP, port: 8080}, {protocol: UDP, port: 8081}]}
    - {cidr: $NODE/32}
    - {cidr: $KIND, ports: [{protocol: TCP, port: 10250}]}
YAML
}
{ vc "$A"; vc "$B"; } | kubectl apply -f - > /dev/null
kubectl wait vc "$A" "$B" --for=condition=Ready --timeout=300s > /dev/null
kubectl -n "vc-$A-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$A.kubeconfig"
chmod 600 "$WORK/$A.kubeconfig"
( while true; do kubectl -n "vc-$A-system" port-forward svc/kube-apiserver 18458:443 || true; sleep 0.2; done ) > "$WORK/$A.pf" 2>&1 < /dev/null &
PF_PIDS+=($!)
eventually grep -q Forwarding "$WORK/$A.pf"
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
va() { listening 18458; kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18458 --tls-server-name localhost "$@"; }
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
kubectl -n "vc-$B" apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: probe}
spec:
  serviceAccountName: workload
  automountServiceAccountToken: false
  containers: [{name: main, image: $TOOLS, args: [netexec, --http-port=8080]}]
YAML
kubectl -n "vc-$B" wait pod probe --for=condition=Ready --timeout=120s > /dev/null
FOREIGN=$(kubectl -n "vc-$B" get pod probe -o jsonpath='{.status.podIP}')
kubectl -n "vc-$B" apply -f - > /dev/null <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: e2e-open}
spec: {podSelector: {}, policyTypes: [Ingress], ingress: [{}]}
YAML
kubectl -n default run e2e-visitor --image="$TOOLS" -- pause > /dev/null
kubectl -n default wait pod e2e-visitor --for=condition=Ready --timeout=120s > /dev/null
check "a Pod of another cluster lets everybody in" eventually kubectl -n default exec e2e-visitor -- /agnhost connect --timeout=3s "$FOREIGN:8080"
HOST_POD=$(kubectl -n kube-system get pods -l k8s-app=kube-dns -o jsonpath='{.items[0].status.podIP}')
reach() { va exec client -- /agnhost connect --timeout=3s "$@"; }
blocked() { value_has TIMEOUT reach "$@"; }
allowance() { kubectl -n "vc-$A" get networkpolicy workload-egress -o json; }
translated() { kubectl -n "vc-$A" get networkpolicy -o json | jq -e '[.items[] | select(.metadata.annotations["fastcluster.franshub.io/virtual-name"] == "wide")][0]'; }
opens() {
  "$1" | python3 -c '
import ipaddress, json, sys
address = ipaddress.ip_address(sys.argv[1])
rules = json.load(sys.stdin)["spec"].get("egress") or []
blocks = [p["ipBlock"] for r in rules for p in r.get("to") or [] if "ipBlock" in p]
within = lambda cidr: address in ipaddress.ip_network(cidr)
print(any(not r.get("to") for r in rules) or any(within(b["cidr"]) and not any(map(within, b.get("except", []))) for b in blocks))' "$2"
}
platform_closed() {
  local node policy address
  for node in $NODES; do check "$1: node $node is closed" eventually blocked "$node:10250"; done
  check "$1: the host API is closed" eventually blocked "$SERVICE:443"
  check "$1: a Pod of the host is closed" eventually blocked "$HOST_POD:53"
  check "$1: a Pod of another cluster is closed" eventually blocked "$FOREIGN:8080"
  for policy in "${@:2}"; do
    for address in $NODES "$SERVICE" "$HOST_POD" "$FOREIGN" 169.254.169.254 224.0.0.1 240.0.0.1; do
      check "$1: no rule of the policy $policy has $address" eventually value_is False opens "$policy" "$address"
    done
  done
}

echo "== allowance"
check "the allowed address and port answer" eventually reach "$ALLOWED:8080"
check "another port of it is closed" eventually blocked "$ALLOWED:8082"
check "the allowed UDP port answers" eventually reach --protocol=udp "$ALLOWED:8081"
check "another UDP port is closed" eventually blocked --protocol=udp "$ALLOWED:8083"
check "another address is closed" eventually blocked "$OTHER:8080"
check "the internet is closed" eventually blocked "$PUBLIC"
check "the range around the nodes is open on its port" eventually reach "$OTHER:10250"
platform_closed "allowance" allowance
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
platform_closed "wide policy" allowance translated
UID_A=$(kubectl get vc "$A" -o jsonpath='{.metadata.uid}')
as_policy() {
  kubectl --as="system:serviceaccount:vc-$A-system:syncer" -n "vc-$A" create --dry-run=server -f - <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: wrong
  labels: {fastcluster.franshub.io/cluster: $A, fastcluster.franshub.io/cluster-uid: $UID_A}
  annotations: {fastcluster.franshub.io/virtual-uid: u}
spec: {podSelector: {}, policyTypes: [Egress], egress: [{to: [{ipBlock: {cidr: $1}}], ports: [{port: $2}]}]}
YAML
}
check "the host takes the allowance from the syncer" as_policy "$ALLOWED/32" 8080
check "the host refuses another port" value_has "that spec.egress of the cluster allows" as_policy "$ALLOWED/32" 8082
check "the host refuses another address" value_has "that spec.egress of the cluster allows" as_policy "$OTHER/32" 8080

echo "== change"
syncer_pod() { kubectl -n "vc-$A-system" get pods -l fastcluster.franshub.io/component=syncer -o jsonpath='{.items[*].metadata.uid}'; }
applied_now() {
  kubectl get vc "$A" -o json | jq -r '.metadata.generation as $now | .status.conditions[] | select(.type == "EgressApplied") | .status + (if .observedGeneration == $now then "" else " for an older spec" end)'
}
applied() { value_is "$1" applied_now; }
SYNCER=$(syncer_pod)
kubectl patch vc "$A" --type merge -p "{\"spec\":{\"egress\":{\"internet\":true,\"allow\":[{\"cidr\":\"$OTHER/32\"},{\"cidr\":\"$KIND\",\"ports\":[{\"protocol\":\"TCP\",\"port\":10250}]}]}}}" > /dev/null
check "a running Pod reaches the new address" long_wait reach "$OTHER:8080"
check "and the internet" long_wait reach "$PUBLIC"
check "but not the old address" long_wait blocked "$ALLOWED:8080"
check "the allowance is applied" eventually applied True
platform_closed "after the change" allowance translated
check "the syncer did not restart" value_is "$SYNCER" syncer_pod
check "the policy is deleted" eventually va delete networkpolicy wide --ignore-not-found
check "the same holds without the policy" long_wait reach "$OTHER:8082"
check "and the old address stays closed" eventually blocked "$ALLOWED:8080"

echo "== narrowing without a syncer"
check "the wide policy is back" eventually wide
check "its translation is open" eventually value_is True opens translated "$OTHER"
check "the Pod reaches the address through it" eventually reach "$OTHER:8080"
CLIENT=$(kubectl -n "vc-$A" get pods -o json | jq -r '.items[].metadata | select(.annotations["fastcluster.franshub.io/virtual-name"] == "client") | .name')
reach() { kubectl -n "vc-$A" exec "$CLIENT" -- /agnhost connect --timeout=3s "$@"; }
check "it answers from the host too" eventually reach "$OTHER:8080"
kubectl -n "vc-$A-system" create quota no-pods --hard=pods=0 > /dev/null
kubectl -n "vc-$A-system" delete pods -l fastcluster.franshub.io/component=syncer --timeout=60s > /dev/null
check "no syncer runs" eventually value_is "" syncer_pod
kubectl patch vc "$A" --type merge -p '{"spec":{"egress":{"internet":false,"allow":[]}}}' > /dev/null
check "the translated policy loses the address" eventually value_is False opens translated "$OTHER"
check "and the internet" eventually value_is False opens translated "${PUBLIC%:*}"
check "the Pod does not reach the address" eventually blocked "$OTHER:8080"
check "nor the internet" eventually blocked "$PUBLIC"
check "the allowance is applied without a syncer" eventually applied True
check "still no syncer runs" value_is "" syncer_pod
kubectl -n "vc-$A-system" delete quota no-pods > /dev/null

check "the other Pod still lets everybody in" eventually kubectl -n default exec e2e-visitor -- /agnhost connect --timeout=3s "$FOREIGN:8080"

kubectl -n default delete pod e2e-visitor --now > /dev/null
kubectl delete vc "$A" "$B" --wait=false > /dev/null
exit "$FAILED"
