#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-c
B=e2e-d
IMAGE=${NGINX_IMAGE:-registry.k8s.io/e2e-test-images/nginx:1.15-4}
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
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }

vc() {
  cat <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata:
  name: $1
spec:
  owner: {kind: User, name: $1@example.com}
  budget: {cpu: "2", memory: 4Gi, storage: 10Gi, pods: 5}
  deletionPolicy: {persistentVolumeClaims: Delete}
YAML
}

connect() {
  local name=$1 port=$2
  kubectl -n "vc-$name-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$name.kubeconfig"
  chmod 600 "$WORK/$name.kubeconfig"
  ( while true; do kubectl -n "vc-$name-system" port-forward svc/kube-apiserver "$port:443" || true; sleep 1; done ) > "$WORK/$name.pf" 2>&1 < /dev/null &
  PF_PIDS+=($!)
  eventually grep -q Forwarding "$WORK/$name.pf"
}
va() { kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18445 --tls-server-name localhost "$@"; }
vb() { kubectl --kubeconfig "$WORK/$B.kubeconfig" --server https://127.0.0.1:18446 --tls-server-name localhost "$@"; }

count_is() { local want=$1 got; shift; got=$("$@" -o name) || { echo "  the command failed"; return 1; }; got=$(grep -c . <<< "$got" || true); echo "  found $got, want $want"; [[ "$got" == "$want" ]]; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
value_has() { local want=$1 got; shift; got=$("$@"); echo "  got '$got', want '$want'"; [[ "$got" == *"$want"* ]]; }

{ vc "$A"; echo ---; vc "$B"; } | kubectl apply -f - > /dev/null
kubectl wait vc "$A" "$B" --for=condition=Ready --timeout=240s > /dev/null
connect "$A" 18445
connect "$B" 18446

echo "== nginx"
va create ns shop > /dev/null
vb create ns shop > /dev/null
va -n shop create deployment web --image="$IMAGE" --replicas=2 > /dev/null
vb -n shop create deployment web --image="$IMAGE" > /dev/null
check "a Deployment becomes available" va -n shop rollout status deploy/web --timeout=180s
check "the same names work in another cluster" vb -n shop rollout status deploy/web --timeout=180s
check "the host has the Pods" count_is 2 kubectl -n "vc-$A" get pods
check "the host has no Deployment or ReplicaSet" count_is 0 kubectl -n "vc-$A" get deploy,rs
check "the virtual cluster shows a node" bash -c "[[ -n '$(va get nodes -o name)' ]]"
HOST_POD=$(kubectl -n "vc-$A" get pods -o jsonpath='{.items[0].metadata.name}')
check "the Pod has a token of the virtual cluster only" value_has "$(kubectl -n "vc-$A-system" get svc kube-apiserver -o jsonpath='{.spec.clusterIP}')" \
  kubectl -n "vc-$A" exec "$HOST_POD" -- sh -c 'test -s /var/run/secrets/kubernetes.io/serviceaccount/token && echo $KUBERNETES_SERVICE_HOST'

echo "== changes"
va -n shop scale deploy/web --replicas=1 > /dev/null
check "scaling down removes the host Pod" eventually count_is 1 kubectl -n "vc-$A" get pods
kubectl -n "vc-$A" delete pod --all --wait=false > /dev/null
sleep 3
check "a Pod deleted on the host is replaced" va -n shop rollout status deploy/web --timeout=120s
va -n shop run bad --image="$IMAGE" --overrides='{"spec":{"hostNetwork":true}}' > /dev/null
check "a refused Pod explains itself" eventually value_has spec.hostNetwork va -n shop get pod bad -o jsonpath='{.status.conditions[?(@.type=="PodScheduled")].message}'
check "a refused Pod has an Event" eventually value_has FastClusterRejected va -n shop get events -o jsonpath='{.items[*].reason}'
va -n shop delete pod bad > /dev/null

echo "== restarts"
POD_UID=$(kubectl -n "vc-$A" get pods -o jsonpath='{.items[0].metadata.uid}')
kubectl -n "vc-$A-system" scale deploy/syncer --replicas=0 > /dev/null
kubectl -n "vc-$A-system" delete pod -l app.kubernetes.io/component=syncer --wait=true --ignore-not-found > /dev/null
kubectl -n "vc-$A-system" delete pod kube-apiserver-0 > /dev/null 2>&1 || kubectl -n "vc-$A-system" delete pod -l app.kubernetes.io/component=kube-apiserver > /dev/null
kubectl -n "vc-$A-system" scale deploy/syncer --replicas=1 > /dev/null
check "the cluster is ready after a restart of its API and syncer" bash -c "sleep 10; kubectl wait vc $A --for=condition=Ready --timeout=240s"
check "the restart did not touch the workload" value_is "$POD_UID" kubectl -n "vc-$A" get pods -o jsonpath='{.items[0].metadata.uid}'
va -n shop scale deploy/web --replicas=2 > /dev/null
check "work continues after the restart" va -n shop rollout status deploy/web --timeout=180s

echo "== lost database"
B_UID=$(kubectl -n "vc-$B" get pods -o jsonpath='{.items[0].metadata.uid}')
kubectl -n "vc-$B-system" delete pvc state --wait=false > /dev/null
kubectl -n "vc-$B-system" delete pod --all --wait=true > /dev/null
paused() { [[ -n $(kubectl -n "vc-$B-system" get cm syncer-state -o jsonpath='{.data.paused}') ]]; }
long_wait() { local i; for i in $(seq 1 240); do "$@" && return 0; sleep 1; done; kubectl -n "vc-$B-system" get pods,pvc; return 1; }
check "an empty database pauses the syncer" long_wait paused
sleep 30
check "the workload survives an empty database" value_is "$B_UID" kubectl -n "vc-$B" get pods -o jsonpath='{.items[0].metadata.uid}'

echo "== deletion"
va delete ns shop --timeout=120s > /dev/null
check "deleting a virtual namespace removes its host Pods" count_is 0 kubectl -n "vc-$A" get pods

echo "== old copy of the database"
SYSTEM_A="vc-$A-system"
OPERATOR_NS=${OPERATOR_NAMESPACE:-fastcluster}
operator() { kubectl -n "$OPERATOR_NS" scale deploy -l app.kubernetes.io/name=fastcluster-operator --replicas="$1" > /dev/null; }
api() {
  kubectl -n "$SYSTEM_A" scale sts apiserver --replicas="$1" > /dev/null
  if [[ "$1" == 0 ]]; then kubectl -n "$SYSTEM_A" wait pod/apiserver-0 --for=delete --timeout=120s > /dev/null; else kubectl -n "$SYSTEM_A" rollout status sts/apiserver --timeout=120s > /dev/null; fi
}
host_uids() { kubectl -n "vc-$A" get pods -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' | sort; }
operator 0
kubectl -n "$OPERATOR_NS" wait pod -l app.kubernetes.io/name=fastcluster-operator --for=delete --timeout=60s > /dev/null
VOLUME=$(kubectl -n "$SYSTEM_A" get pvc state -o jsonpath='{.spec.volumeName}')
NODE=$(kubectl get pv "$VOLUME" -o jsonpath='{.spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].values[0]}')
DIR=$(kubectl get pv "$VOLUME" -o jsonpath='{.spec.hostPath.path}{.spec.local.path}')
va create ns old > /dev/null
va -n old create deployment gone --image="$IMAGE" > /dev/null
va -n old rollout status deploy/gone --timeout=120s > /dev/null
api 0
docker exec "$NODE" cp -a "$DIR" "$DIR.copy"
api 1
eventually va get ns old > /dev/null
va -n old delete deploy gone --timeout=60s > /dev/null
eventually count_is 0 kubectl -n "vc-$A" get pods > /dev/null
va -n old create deployment late --image="$IMAGE" > /dev/null
check "work continues before the restore" va -n old rollout status deploy/late --timeout=120s
sleep 130
host_uids > "$WORK/uids"
api 0
docker exec "$NODE" sh -c "rm -rf '$DIR' && mv '$DIR.copy' '$DIR'"
api 1
paused_a() { [[ -n $(kubectl -n "$SYSTEM_A" get cm syncer-state -o jsonpath='{.data.paused}') ]]; }
check "an old copy pauses the syncer" long_wait paused_a
sleep 45
check "an old copy neither deletes nor creates a host Pod" diff "$WORK/uids" <(host_uids)
operator 1

kubectl delete vc "$A" "$B" --timeout=180s > /dev/null
check "deleting the clusters removes the namespaces" count_is 0 kubectl get ns "vc-$A" "vc-$B" "vc-$A-system" "vc-$B-system" --ignore-not-found

exit "$FAILED"
