#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-g
B=e2e-h
CNPG_A=${CNPG_A:-1.29.1}
CNPG_B=${CNPG_B:-1.30.1}
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
CLASS=${STORAGE_CLASS:-standard}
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
lacks() { local unwanted=$1 got; shift; got=$("$@") || return 1; echo "  got '$got'"; [[ "$got" != *"$unwanted"* ]]; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
value_has() { local want=$1 got; shift; got=$("$@" 2>&1 || true); echo "  got '$got', want '$want'"; [[ "$got" == *"$want"* ]]; }

vc() {
  cat <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata:
  name: $1
spec:
  owner: {kind: User, name: $1@example.com}
  budget: {cpu: "8", memory: 8Gi, storage: 10Gi, pods: 30}
  nodeSelector: $2
  storageClasses: [{name: $CLASS, default: true}]
  deletionPolicy: {persistentVolumeClaims: Delete}
YAML
}

connect() {
  local name=$1 port=$2
  kubectl -n "vc-$name-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$name.kubeconfig"
  chmod 600 "$WORK/$name.kubeconfig"
  ( while true; do kubectl -n "vc-$name-system" port-forward svc/kube-apiserver "$port:443" || true; sleep 0.2; done ) > "$WORK/$name.pf" 2>&1 < /dev/null &
  PF_PIDS+=($!)
  eventually grep -q Forwarding "$WORK/$name.pf"
}
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
va() { listening 18449; kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18449 --tls-server-name localhost "$@"; }
vb() { listening 18450; kubectl --kubeconfig "$WORK/$B.kubeconfig" --server https://127.0.0.1:18450 --tls-server-name localhost "$@"; }

WORKERS=($(kubectl get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{.items[*].metadata.name}'))
kubectl label node "${WORKERS[1]}" e2e.example.com/pool=second --overwrite > /dev/null
{ vc "$A" '{}'; echo ---; vc "$B" '{e2e.example.com/pool: second}'; } | kubectl apply -f - > /dev/null
kubectl wait vc "$A" "$B" --for=condition=Ready --timeout=300s > /dev/null
connect "$A" 18449
connect "$B" 18450
as_syncer() { kubectl --as="system:serviceaccount:vc-$1-system:syncer" -n "vc-$1" "${@:2}"; }
event_has() { local cluster=$1 want=$2; value_has "$want" "$cluster" get events -A -o jsonpath='{range .items[*]}{.reason}{" "}{.message}{"\n"}{end}'; }

echo "== nodes"
two_nodes() { [[ "$(va get nodes -o name | grep -c .)" -ge 2 ]]; }
check "a cluster without nodeSelector shows all workers" eventually two_nodes
check "nodeSelector hides the other nodes" eventually value_is "${WORKERS[1]}" vb get nodes -o jsonpath='{.items[*].metadata.name}'

echo "== CloudNativePG"
install() {
  local cluster=$1 version=$2
  curl -fsSL --retry 3 "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v$version/cnpg-$version.yaml" -o "$WORK/cnpg-$version.yaml"
  "$cluster" apply --server-side -f "$WORK/cnpg-$version.yaml" > /dev/null
}
database() {
  cat <<YAML
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: db
spec:
  instances: $1
  storage: {size: 512Mi}
  resources:
    requests: {cpu: 100m, memory: 256Mi}
    limits: {cpu: "1", memory: 512Mi}
YAML
}
healthy() { [[ "$("$1" -n data get cluster db -o jsonpath='{.status.readyInstances}/{.status.phase}')" == "$2/Cluster in healthy state" ]]; }
create_database() { "$1" create ns data --dry-run=client -o yaml | "$1" apply -f - > /dev/null; database "$2" | "$1" -n data apply -f -; }
primary() { "$1" -n data get cluster db -o jsonpath='{.status.currentPrimary}'; }
sql() { local cluster=$1; "$cluster" -n data exec "$(primary "$cluster")" -c postgres -- psql -qtAX -U postgres -c "$2"; }
install va "$CNPG_A"
install vb "$CNPG_B"
check "operator $CNPG_A starts" va -n cnpg-system rollout status deploy/cnpg-controller-manager --timeout=240s
check "operator $CNPG_B starts" vb -n cnpg-system rollout status deploy/cnpg-controller-manager --timeout=240s
check "the first database is accepted" eventually create_database va 2
check "the second database is accepted" eventually create_database vb 1
check "the first database is healthy" long_wait healthy va 2
check "the second database is healthy" long_wait healthy vb 1
check "the first database answers" value_is first sql va "create table t(v text); insert into t values('first'); select v from t"
check "the second database answers" value_is second sql vb "create table t(v text); insert into t values('second'); select v from t"
operator_image() { "$1" -n cnpg-system get deploy cnpg-controller-manager -o jsonpath='{.spec.template.spec.containers[0].image}'; }
versions_differ() { local first second; first=$(operator_image va) && second=$(operator_image vb) && [[ -n "$first" && -n "$second" && "$first" != "$second" ]]; }
check "the versions differ" versions_differ
no_crds() { [[ "$("$1" get crd -o name | grep -c cnpg.io)" -gt 0 ]] && lacks cnpg.io kubectl get crd -o name; }
check "no CRD of the first operator is on the host" no_crds va
check "no CRD of the second operator is on the host" no_crds vb

echo "== resize"
va -n data apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: gated}
spec:
  schedulingGates: [{name: example.com/wait}]
  containers: [{name: main, image: $TOOLS, args: [pause], resources: {requests: {cpu: 10m}, limits: {cpu: 20m}}}]
YAML
check "a resize is refused" value_has "resources of a running Pod cannot change" \
  va -n data patch pod gated --subresource resize -p '{"spec":{"containers":[{"name":"main","resources":{"requests":{"cpu":"11m"}}}]}}'
refused_resize() {
  local out
  if out=$(va -n data patch pod "$(primary va)" --subresource resize -p '{"spec":{"containers":[{"name":"postgres","resources":{"requests":{"cpu":"110m"}}}]}}' 2>&1); then echo "  it worked: $out"; return 1; fi
  echo "  $out"
  [[ "$out" == *"Pod running on node without support for resize"* || "$out" == *"resources of a running Pod cannot change"* ]]
}
check "a resize of a running database is refused" refused_resize
va -n data patch cluster db --type merge -p '{"spec":{"resources":{"requests":{"cpu":"150m"}}}}' > /dev/null
rolled() { healthy va 2 && [[ "$(va -n data get pods -l cnpg.io/cluster=db -o jsonpath='{.items[*].spec.containers[0].resources.requests.cpu}')" == "150m 150m" ]]; }
check "the operator replaces the Pods instead" long_wait rolled
check "the data is still there" value_is first sql va "select v from t"

echo "== drain"
streaming() { value_is streaming sql va "select state from pg_stat_replication"; }
check "the replica follows the primary" eventually streaming
OLD=$(primary va)
NODE=$(va -n data get pod "$OLD" -o jsonpath='{.spec.nodeName}')
switched() { [[ "$(primary va)" != "$OLD" ]] && healthy va 2; }
kubectl cordon "$NODE" > /dev/null
check "the virtual node shows the cordon" eventually value_is true va get node "$NODE" -o jsonpath='{.spec.unschedulable}'
check "the operator moves the primary away" long_wait switched
kubectl uncordon "$NODE" > /dev/null
check "the new primary has the data" eventually value_is first sql va "select v from t"

echo "== NetworkPolicy"
for c in va vb; do
  $c create ns net > /dev/null
  $c -n net apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: server, labels: {app: server}}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: main, image: $TOOLS, args: [netexec, --http-port=8080]}]
---
apiVersion: v1
kind: Pod
metadata: {name: friend, labels: {app: friend}}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: main, image: $TOOLS, args: [pause]}]
---
apiVersion: v1
kind: Pod
metadata: {name: stranger, labels: {app: stranger}}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: main, image: $TOOLS, args: [netexec, --http-port=8080]}]
YAML
  $c -n net wait pod --all --for=condition=Ready --timeout=180s > /dev/null
done
SERVER=$(va -n net get pod server -o jsonpath='{.status.podIP}')
FOREIGN=$(vb -n net get pod server -o jsonpath='{.status.podIP}')
reach() { local cluster=$1 pod=$2 to=$3; "$cluster" -n net exec "$pod" -- /agnhost connect --timeout=3s "$to"; }
blocked() { value_has TIMEOUT reach "$@"; }
no_endpoint() { value_has REFUSED reach "$@" || value_has "no route to host" reach "$@" || value_has TIMEOUT reach "$@"; }
check "without a policy every Pod of the cluster connects" eventually reach va stranger "$SERVER:8080"
va -n net apply -f - > /dev/null <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: server}
spec:
  podSelector: {matchLabels: {app: server}}
  ingress: [{from: [{podSelector: {matchLabels: {app: friend}}}]}]
YAML
check "a policy closes the Pod" eventually blocked va stranger "$SERVER:8080"
check "the selected peer still connects" eventually reach va friend "$SERVER:8080"
check "the same labels in the other cluster do not" eventually blocked vb friend "$SERVER:8080"
va -n net delete networkpolicy server > /dev/null
va -n net apply -f - > /dev/null <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: from-blocks}
spec:
  podSelector: {matchLabels: {app: server}}
  ingress: [{from: [{ipBlock: {cidr: 0.0.0.0/0}}]}]
YAML
check "an address block as a source is reported" eventually event_has va "spec.ingress[0].from[0].ipBlock"
check "it does not open the Pod for a sender with open egress" eventually blocked va stranger "$SERVER:8080"
check "nor for one of the other cluster" eventually blocked vb stranger "$SERVER:8080"
check "the same sender reaches other Pods" eventually reach va friend "$(va -n net get pod stranger -o jsonpath='{.status.podIP}'):8080"
va -n net apply -f - > /dev/null <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: wide}
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
  ingress: [{from: [{ipBlock: {cidr: 0.0.0.0/0}}, {namespaceSelector: {}, podSelector: {matchLabels: {app: friend}}}]}]
  egress: [{to: [{ipBlock: {cidr: 10.0.0.0/8}}, {ipBlock: {cidr: 0.0.0.0/0}}, {namespaceSelector: {}, podSelector: {matchLabels: {app: server}}}]}]
YAML
check "a peer that would widen the isolation is reported" eventually event_has va "spec.egress[0].to[0].ipBlock"
check "the policy does not open the other cluster" eventually blocked va friend "$FOREIGN:8080"
check "nor does it open this one" eventually blocked vb friend "$SERVER:8080"
check "nor the host API" eventually blocked va friend "$(kubectl get svc kubernetes -o jsonpath='{.spec.clusterIP}'):443"
check "the allowed part works" eventually reach va friend "$SERVER:8080"
check "egress to other Pods is closed" eventually blocked va friend "$(va -n net get pod stranger -o jsonpath='{.status.podIP}'):8080"
va -n net delete networkpolicy --all > /dev/null
check "without policies the Pod is open again" eventually reach va stranger "$SERVER:8080"
as_policy() {
  as_syncer "$A" create --dry-run=server -f - <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: wrong
  labels: {fastcluster.franshub.io/cluster: $A, fastcluster.franshub.io/cluster-uid: $(kubectl get vc "$A" -o jsonpath='{.metadata.uid}')}
  annotations: {fastcluster.franshub.io/virtual-uid: u}
spec: {podSelector: {}, policyTypes: [Egress], egress: [$1]}
YAML
}
check "the host refuses a wide policy of the syncer" value_has "a rule must name its peers" as_policy '{}'
check "the host refuses a private range from the syncer" value_has "that spec.egress of the cluster allows" as_policy '{to: [{ipBlock: {cidr: 10.0.0.0/8}}]}'
check "the syncer cannot remove the isolation" value_has "only translated NetworkPolicies" as_syncer "$A" delete networkpolicy workload

echo "== EndpointSlices"
slice() {
  va -n net apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Service
metadata: {name: manual}
spec: {ports: [{port: 8080}]}
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata: {name: manual-1, labels: {kubernetes.io/service-name: manual}}
addressType: IPv4
ports: [{port: 8080}]
endpoints: [{addresses: ["$1"]}]
YAML
}
slice "$SERVER"
check "a Service without a selector reaches a Pod of the cluster" eventually reach va friend manual.net.svc.cluster.local:8080
slice "$FOREIGN"
check "an address of another cluster is reported" eventually event_has va "left out: $FOREIGN"
check "and gets no traffic" eventually no_endpoint va friend manual.net.svc.cluster.local:8080
check "the host slice is empty" value_is "" kubectl -n "vc-$A" get endpointslices -l endpointslice.kubernetes.io/managed-by=syncer.fastcluster.franshub.io -o jsonpath='{.items[*].endpoints[*].addresses}'
va -n net apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Service
metadata: {name: loses}
spec: {selector: {app: server}, ports: [{port: 8080}]}
YAML
LOSES=$(va -n net get svc loses -o jsonpath='{.metadata.uid}')
host_service() { kubectl -n "vc-$A" get svc -o jsonpath='{range .items[*]}{.metadata.annotations.fastcluster\.franshub\.io/virtual-uid}{" "}{.metadata.name}{"\n"}{end}' | awk -v uid="$LOSES" '$1 == uid {print $2}'; }
host_addresses() { kubectl -n "vc-$A" get endpointslices -l "kubernetes.io/service-name=$(host_service)$1" -o jsonpath='{.items[*].endpoints[*].addresses[*]}'; }
virtual_addresses() { va -n net get endpointslices -l kubernetes.io/service-name=loses -o jsonpath='{.items[*].endpoints[*].addresses[*]}'; }
check "a Service with a selector has its Pod on the host" eventually value_is "$SERVER" host_addresses ""
va -n net patch svc loses --type json -p '[{"op":"remove","path":"/spec/selector"}]' > /dev/null
check "without its selector the host empties its own slice" eventually value_is "" host_addresses ",endpointslice.kubernetes.io/managed-by=endpointslice-controller.k8s.io"
check "the virtual cluster still lists the Pod" value_has "$SERVER" virtual_addresses
check "the host takes no copy for a Service that had a selector" eventually event_has va "ServiceSelectorRemoved"
check "and names nothing" value_is "" host_addresses ""
check "and it gets no traffic" eventually no_endpoint va friend loses.net.svc.cluster.local:8080

host_pod() { local uid; uid=$("$1" -n net get pod "$2" -o jsonpath='{.metadata.uid}'); kubectl -n "$3" get pods -o jsonpath='{range .items[*]}{.metadata.annotations.fastcluster\.franshub\.io/virtual-uid}{" "}{.metadata.name}{"\n"}{end}' | awk -v uid="$uid" '$1 == uid {print $2}'; }
FRIEND=$(host_pod va friend "vc-$A")
from_host() { kubectl -n "vc-$A" exec "$FRIEND" -- /agnhost connect --timeout=3s "$1"; }
operator() { kubectl -n fastcluster scale deploy --all --replicas="$1" > /dev/null; }
operator 0
check "no operator runs" eventually count_is 0 kubectl -n fastcluster get pods
check "the syncer stops" kubectl -n "vc-$A-system" scale deploy/syncer --replicas=0
no_syncer() { count_is 0 kubectl -n "vc-$A-system" get pods -l fastcluster.franshub.io/component=syncer; }
check "no syncer runs" long_wait no_syncer
STALE=$(kubectl -n "vc-$A" get endpointslices -l endpointslice.kubernetes.io/managed-by=syncer.fastcluster.franshub.io -o jsonpath='{.items[0].metadata.name}')
stale() { kubectl -n "vc-$A" patch endpointslice "$STALE" --type merge -p "{\"endpoints\":[{\"addresses\":[\"$1\"]}]}"; }
check "a host slice names a Pod of the cluster" stale "$SERVER"
check "it gets traffic without the syncer" eventually from_host manual.net.svc.cluster.local:8080
check "the slice names a Pod of the other cluster" stale "$FOREIGN"
check "the other cluster does not let the traffic in" eventually value_has TIMEOUT from_host manual.net.svc.cluster.local:8080
check "the syncer starts" kubectl -n "vc-$A-system" scale deploy/syncer --replicas=1
check "the syncer is ready" kubectl -n "vc-$A-system" rollout status deploy/syncer --timeout=240s
operator 1
check "the operator is ready" kubectl -n fastcluster rollout status deploy --timeout=240s
stale_addresses() { kubectl -n "vc-$A" get endpointslice "$STALE" --ignore-not-found -o jsonpath='{.endpoints[*].addresses[*]}'; }
check "it removes the foreign address" eventually value_is "" stale_addresses

echo "== Events and debug containers"
va -n net apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: waiting}
spec:
  containers: [{name: main, image: $TOOLS, args: [pause], volumeMounts: [{name: s, mountPath: /s}]}]
  volumes: [{name: s, secret: {secretName: absent-secret}}]
YAML
check "an Event of the kubelet has the virtual names" long_wait event_has va 'secret "absent-secret" not found'
check "no Event has a host name" lacks "vc-$A" va get events -A -o jsonpath='{range .items[*]}{.reason}{" "}{.message}{"\n"}{end}'
debug() { va -n net debug server --image="$TOOLS" --target=main --profile="$2" -c "$1" -- /agnhost pause; }
debugging() { [[ -n "$(va -n net get pod server -o jsonpath='{.status.ephemeralContainerStatuses[?(@.name=="look")].state.running}')" ]]; }
check "kubectl debug is accepted" debug look baseline
check "the debug container runs" long_wait debugging
check "a privileged debug container is refused at once" value_has "disallowed by cluster policy" debug root sysadmin
check "kubectl debug with more capabilities is stored" debug tracer general
check "and reported" eventually event_has va 'ephemeral container "tracer"'
check "and is not on the host" lacks tracer kubectl -n "vc-$A" get pods -o jsonpath='{.items[*].spec.ephemeralContainers[*].name}'

echo "== volumes"
kubectl -n "vc-$A" apply -f - > /dev/null <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: unbound}
spec: {storageClassName: $CLASS, accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Mi}}}
YAML
check "the syncer cannot choose a volume" value_has "volumeName is chosen by the host" as_syncer "$A" patch pvc unbound -p '{"spec":{"volumeName":"pv-of-somebody"}}'
kubectl -n "vc-$A" delete pvc unbound > /dev/null

echo "== DNS"
API=$(kubectl -n "vc-$A-system" get svc kube-apiserver -o jsonpath='{.spec.clusterIP}')
for name in kubernetes.default.svc.cluster.local kube-dns.kube-system.svc.cluster.local; do
  check "AAAA of $name has no answer and no error" eventually value_has "status: NOERROR" va -n net exec friend -- dig +time=3 AAAA "$name"
done
check "musl resolves the API server" eventually value_has "$API" va -n net exec friend -- getent ahosts kubernetes.default
check "glibc resolves the API server" eventually value_has "$API" va -n data exec "$(primary va)" -c postgres -- getent ahosts kubernetes.default
check "Go resolves the API server" eventually reach va friend kubernetes.default.svc:443

echo "== metrics"
va -n net create service clusterip measured --tcp=80 > /dev/null
( kubectl -n "vc-$A-system" port-forward deploy/syncer 18451:8080 > "$WORK/metrics.pf" 2>&1 < /dev/null ) &
PF_PIDS+=($!)
eventually grep -q Forwarding "$WORK/metrics.pf"
curl -fsS http://127.0.0.1:18451/metrics > "$WORK/metrics" || true
for name in unsynced_objects unsynced_age_seconds epoch epoch_timestamp_seconds paused token_remaining_seconds webhook_duration_seconds_count; do
  check "metric $name" grep "^fastcluster_syncer_$name" "$WORK/metrics"
done

kubectl delete vc "$A" "$B" --wait=false > /dev/null
kubectl label node "${WORKERS[1]}" e2e.example.com/pool- > /dev/null
exit "$FAILED"
