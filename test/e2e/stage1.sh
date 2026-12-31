#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-a
B=e2e-b
PROBE_IMAGE=${PROBE_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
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
  if "$@" > "$WORK/out" 2>&1; then echo "PASS  $name"; else echo "FAIL  $name"; sed "s/^/      /" "$WORK/out"; FAILED=1; fi
}
refused_with() {
  local pattern=$1 output
  shift
  if output=$("$@" 2>&1); then echo "  accepted: $output"; return 1; fi
  grep -qE "$pattern" <<< "$output" || { echo "  other reason: $output"; return 1; }
}
missing() { refused_with NotFound kubectl get "$@"; }

vc() {
  cat <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata:
  name: $1
spec:
  owner: {kind: User, name: $1@example.com}
  budget: {cpu: "2", memory: 4Gi, storage: 10Gi, pods: 5}
  deletionPolicy: {persistentVolumeClaims: $2}
YAML
}

connect() {
  local name=$1 port=$2
  kubectl -n "vc-$name-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$name.kubeconfig"
  chmod 600 "$WORK/$name.kubeconfig"
  kubectl -n "vc-$name-system" port-forward svc/kube-apiserver "$port:443" > "$WORK/$name.pf" 2>&1 < /dev/null &
  PF_PIDS+=($!)
  for _ in $(seq 1 20); do grep -q Forwarding "$WORK/$name.pf" && return 0; sleep 0.5; done
  return 1
}
virtual() {
  local name=$1 port=$2
  shift 2
  kubectl --kubeconfig "$WORK/$name.kubeconfig" --server "https://127.0.0.1:$port" --tls-server-name localhost "$@"
}

probe_pod() {
  kubectl -n "$1" apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: probe
spec:
  serviceAccountName: workload
  automountServiceAccountToken: false
  containers:
    - name: probe
      image: $PROBE_IMAGE
      args: ["netexec", "--http-port=8080"]
YAML
}
reach() { kubectl -n "$1" exec probe -- /agnhost connect --timeout=3s "$2" > /dev/null 2>&1; }
blocked() { refused_with TIMEOUT kubectl -n "$1" exec probe -- /agnhost connect --timeout=3s "$2"; }
versions() {
  for ns in "vc-$A" "vc-$A-system"; do
    kubectl -n "$ns" get sts,deploy,svc,secret,sa,pvc,quota,limits,netpol -o jsonpath='{range .items[*]}{.kind}/{.metadata.name} {.metadata.resourceVersion}{"\n"}{end}'
  done
  kubectl get vc "$A" -o jsonpath='{.metadata.resourceVersion}'
}

{ vc "$A" Delete; echo ---; vc "$B" Retain; } | kubectl apply -f - > /dev/null
kubectl wait vc "$A" "$B" --for=condition=Ready --timeout=240s > /dev/null

echo "== access"
connect "$A" 18443
connect "$B" 18444
check "kubectl get ns works with the issued kubeconfig" virtual "$A" 18443 get ns kube-system -o name
check "the owner is cluster-admin" bash -c "[[ \$(kubectl --kubeconfig $WORK/$A.kubeconfig --server https://127.0.0.1:18443 --tls-server-name localhost auth can-i '*' '*' -A) == yes ]]"
for key in client.crt client.key; do
  kubectl -n "vc-$A-system" get secret kubeconfig -o "jsonpath={.data.${key/./\\.}}" | base64 -d > "$WORK/$key"
done
status() { curl -sk -o /dev/null -w '%{http_code}' --cert "$WORK/client.crt" --key "$WORK/client.key" "https://127.0.0.1:$1/api/v1/namespaces"; }
check "the client certificate is accepted by its own cluster" test "$(status 18443)" = 200
check "the client certificate is refused by another cluster" test "$(status 18444)" = 401
check "anonymous requests are refused" bash -c "[[ \$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:18443/version) == 401 ]]"
virtual "$A" 18443 create ns shop > /dev/null
check "a virtual namespace has a default ServiceAccount" bash -c "for i in \$(seq 1 20); do kubectl --kubeconfig $WORK/$A.kubeconfig --server https://127.0.0.1:18443 --tls-server-name localhost -n shop get sa default -o name && exit 0; sleep 1; done; exit 1"
check "a virtual namespace does not exist on the host" missing ns shop

echo "== idempotence"
kubectl wait vc "$A" --for=condition=ControlPlaneCurrent --timeout=240s > /dev/null
versions > "$WORK/before"
kubectl annotate vc "$A" e2e/poke=1 --overwrite > /dev/null
kubectl -n "${OPERATOR_NAMESPACE:-fastcluster}" rollout restart deploy -l app.kubernetes.io/name=fastcluster-operator > /dev/null
kubectl -n "${OPERATOR_NAMESPACE:-fastcluster}" rollout status deploy -l app.kubernetes.io/name=fastcluster-operator --timeout=120s > /dev/null
sleep 25
versions > "$WORK/after"
check "a full reconcile after an operator restart changes no object" diff <(sed '$d' "$WORK/before") <(sed '$d' "$WORK/after")

echo "== audit events of the virtual API server"
audit() { kubectl -n "vc-$A-system" logs sts/apiserver -c kube-apiserver "$@" | grep '"apiVersion":"audit.k8s.io/v1"' || true; }
quiet() {
  local events
  events=$(audit --since=60s)
  echo "  $(grep -c . <<< "$events") events in a minute"
  grep -oE '"verb":"[^"]*"|"username":"[^"]*"|"requestURI":"[^"?]*' <<< "$events" | paste - - - | sort | uniq -c | sort -rn | head -20
  (($(grep -c . <<< "$events") <= 10))
}
sleep 60
check "a cluster that nobody uses writes almost none" quiet
virtual "$A" 18443 -n shop create secret generic audited --from-literal=password=not-for-the-log > /dev/null
recorded() { audit --since=5m > "$WORK/audit"; grep '"resource":"secrets"' "$WORK/audit" | grep '"name":"audited"' | grep '"verb":"create"' | grep '"level":"Metadata"'; }
check "a change by a person is recorded" bash -c "$(declare -f audit recorded); A=$A WORK=$WORK; for i in \$(seq 1 20); do recorded && exit 0; sleep 1; done; exit 1"
check "without the content" refused_with "^$" grep -E "not-for-the-log|bm90LWZvci10aGUtbG9n|requestObject|responseObject" "$WORK/audit"

echo "== isolation"
probe_pod "vc-$A"
probe_pod "vc-$B"
kubectl create ns e2e-control > /dev/null
kubectl -n e2e-control create sa workload > /dev/null
probe_pod e2e-control
kubectl wait pod/probe -n e2e-control --for=condition=Ready --timeout=120s > /dev/null
kubectl wait pod/probe -n "vc-$A" --for=condition=Ready --timeout=120s > /dev/null
kubectl wait pod/probe -n "vc-$B" --for=condition=Ready --timeout=120s > /dev/null
IP_A=$(kubectl -n "vc-$A" get pod probe -o jsonpath='{.status.podIP}')
IP_B=$(kubectl -n "vc-$B" get pod probe -o jsonpath='{.status.podIP}')
API_A=$(kubectl -n "vc-$A-system" get svc kube-apiserver -o jsonpath='{.spec.clusterIP}')
API_B=$(kubectl -n "vc-$B-system" get svc kube-apiserver -o jsonpath='{.spec.clusterIP}')
HOST_API=$(kubectl get svc kubernetes -o jsonpath='{.spec.clusterIP}')
HOST_NODE=$(kubectl get nodes -l node-role.kubernetes.io/control-plane -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
check "control: Pod A answers in its cluster" reach "vc-$A" "$IP_A:8080"
check "control: Pod B answers in its cluster" reach "vc-$B" "$IP_B:8080"
check "control: API B answers in its cluster" reach "vc-$B" "$API_B:443"
check "control: an ordinary Pod reaches the host API Service" reach e2e-control "$HOST_API:443"
check "control: an ordinary Pod reaches the host API node address" reach e2e-control "$HOST_NODE:6443"
check "an ordinary host Pod cannot reach a virtual API" blocked e2e-control "$API_A:443"
check "a Pod reaches its own virtual API" reach "vc-$A" "$API_A:443"
check "a Pod cannot reach a Pod of another cluster" blocked "vc-$A" "$IP_B:8080"
check "a Pod cannot reach the API of another cluster" blocked "vc-$A" "$API_B:443"
check "a Pod cannot reach the host API Service" blocked "vc-$A" "$HOST_API:443"
check "a Pod cannot reach the host API node address" blocked "vc-$A" "$HOST_NODE:6443"
check "a Pod has no host token" refused_with "No such file" kubectl -n "vc-$A" exec probe -- ls /var/run/secrets/kubernetes.io

echo "== budget and Pod Security"
create() {
  local name=$1 spec=$2 container=$3
  kubectl create --dry-run=server -f - <<YAML
{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "$name", "namespace": "vc-$A"},
 "spec": {"serviceAccountName": "workload", "automountServiceAccountToken": false, $spec
          "containers": [{"name": "c", "image": "$PROBE_IMAGE"$container}]}}
YAML
}
check "an ordinary Pod is accepted" create ok '' ''
check "a privileged Pod is refused" refused_with "violates PodSecurity.*privileged" create bad '' ', "securityContext": {"privileged": true}'
check "a hostNetwork Pod is refused" refused_with "violates PodSecurity.*hostNetwork" create bad '"hostNetwork": true,' ''
check "a Pod over the CPU budget is refused" refused_with "exceeded quota: budget" create bad '' ', "resources": {"limits": {"cpu": "3"}, "requests": {"cpu": "10m"}}'
check "a Pod with a zero limit is refused" refused_with "minimum cpu usage" create bad '' ', "resources": {"limits": {"cpu": "0"}}'
check "a Pod that tolerates everything is refused" refused_with "tolerations" create bad '"tolerations": [{"operator": "Exists"}],' ''
denied() { local answer; answer=$(kubectl auth can-i "$@" 2> /dev/null) || true; echo "  answer: $answer"; [[ "$answer" == no* ]]; }
AS_OPERATOR=(--as "system:serviceaccount:${OPERATOR_NAMESPACE:-fastcluster}:fastcluster-operator")
check "the operator cannot read Secrets of the host" denied get secrets -n kube-system "${AS_OPERATOR[@]}"
check "the operator reads Secrets of its own cluster" kubectl auth can-i get secrets -n "vc-$A-system" "${AS_OPERATOR[@]}"
bind_host() { kubectl create clusterrolebinding extra --clusterrole="$1" --serviceaccount="$2" --dry-run=server "${AS_OPERATOR[@]}"; }
only="only to the ServiceAccount and in the namespace that need it"
check "the operator does not bind its role for the whole host" refused_with "$only" bind_host fastcluster-tenant-operator "${OPERATOR_NAMESPACE:-fastcluster}:fastcluster-operator"
check "nor the role of a syncer" refused_with "$only" bind_host fastcluster-syncer-workload "vc-$A-system:syncer"
check "a NodePort Service is refused" refused_with "only Services of the type ClusterIP" kubectl -n "vc-$A" create service nodeport bad --tcp=80 --dry-run=server
vc "$A-system" Delete > "$WORK/bad.yaml"
check "a name ending in -system is refused" refused_with "must not end with -system" kubectl apply --dry-run=server -f "$WORK/bad.yaml"

echo "== deletion"
kubectl delete vc "$A" "$B" --timeout=180s > /dev/null
check "Delete removes the workload namespace" missing ns "vc-$A"
check "Delete removes the system namespace" missing ns "vc-$A-system"
check "Retain keeps the database volume" kubectl -n "vc-$B-system" get pvc state -o name
check "Retain removes the CA keys" missing -n "vc-$B-system" secret pki
vc "$B" Retain | kubectl apply -f - > /dev/null
kubectl wait vc "$B" --for=condition=NamespaceConflict --timeout=60s > /dev/null || true
check "a new cluster does not adopt a retained namespace" bash -c "[[ \$(kubectl get vc $B -o jsonpath='{.status.phase}') == Blocked ]]"
kubectl delete vc "$B" --timeout=60s > /dev/null
check "deleting the blocked cluster keeps the volume" kubectl -n "vc-$B-system" get pvc state -o name
kubectl delete ns "vc-$B-system" "vc-$B" e2e-control --ignore-not-found > /dev/null

exit "$FAILED"
