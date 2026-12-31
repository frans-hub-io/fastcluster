#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-fail
B=e2e-fail-b
KIND=$CLUSTER
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
CLASS=${STORAGE_CLASS:-standard}
AWAY=${AWAY_SECONDS:-60}
WORK=$(mktemp -d)
PF_PIDS=()
FAILED=0
MANIFEST=/etc/kubernetes/manifests/kube-apiserver.yaml

cleanup() {
  for pid in "${PF_PIDS[@]:-}"; do [[ -n "$pid" ]] && kill "$pid" 2>/dev/null || true; done
  docker exec "$KIND-control-plane" sh -c "test -f $MANIFEST || mv /root/kube-apiserver.yaml $MANIFEST" || true
  rm -rf "$WORK"
}
trap cleanup EXIT

check() {
  local name=$1
  shift
  if "$@" > "$WORK/out" 2>&1; then echo "PASS  $name"; else echo "FAIL  $name"; tail -n 20 "$WORK/out" | sed "s/^/      /"; tail -qn 3 "$WORK"/*.pf 2>/dev/null | sed "s/^/      forward: /"; state 2>&1 | cut -c1-400 | sed "s/^/      /" || true; FAILED=1; fi
}
state() {
  local pods='custom-columns=NAME:.metadata.name,UID:.metadata.uid,PHASE:.status.phase,READY:.status.conditions[?(@.type=="Ready")].status,NODE:.spec.nodeName,CREATED:.metadata.creationTimestamp,DELETED:.metadata.deletionTimestamp,GRACE:.metadata.deletionGracePeriodSeconds,ASKS:.spec.terminationGracePeriodSeconds'
  echo "at $(date -u +%T), before:"; cat "$WORK/before" 2> /dev/null
  echo "namespaces:"; kubectl get ns -o json --request-timeout=5s | jq -c --arg n "vc-$A" '.items[] | select(.metadata.name | startswith($n)) | [.metadata.name, .metadata.deletionTimestamp, (.status.conditions // [] | map(.type + "=" + .status + " " + .message))]'
  echo "host Pods:"; host get pods -o "$pods" --request-timeout=5s
  echo "control plane:"; system get pods --request-timeout=5s
  echo "virtual Pods:"; va -n app get pods -o "$pods" --request-timeout=5s
  echo "virtual workloads:"; va -n app get deploy,rs --request-timeout=5s
  for component in syncer controller-manager; do echo "$component:"; system logs "deploy/$component" --tail=12 --request-timeout=5s; done
  echo "operator:"; kubectl -n fastcluster logs deploy/fastcluster-operator --tail=8 --request-timeout=5s
}
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }
long_wait() { local i; for i in $(seq 1 240); do "$@" && return 0; sleep 1; done; "$@"; }
absent() { local out; if out=$("$@" 2>&1); then echo "  still there: $out"; return 1; fi; echo "  $out"; [[ "$out" == *"(NotFound)"* ]]; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }

vc() {
  kubectl apply -f - > /dev/null <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata: {name: $1}
spec:
  owner: {kind: User, name: $1@example.com}
  budget: {cpu: "4", memory: 4Gi, storage: 1Gi, pods: $2}
  storageClasses: [{name: $CLASS, default: true}]
  deletionPolicy: {persistentVolumeClaims: Delete}
YAML
}
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
va() { listening 18461; kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18461 --tls-server-name localhost "$@"; }
host() { kubectl -n "vc-$A" "$@"; }
system() { kubectl -n "vc-$A-system" "$@"; }
not_paused() { value_is "" system get cm syncer-state -o jsonpath='{.data.paused}'; }
apps() { host get pods -o json | jq -r '.items[] | select(.metadata.annotations["fastcluster.franshub.io/virtual-name"] | startswith("web-")) | "\(.metadata.uid) \(.metadata.name)"' | sort; }
host_ready() { host get pods -o json | jq '[.items[] | select((.metadata.annotations["fastcluster.franshub.io/virtual-name"] | startswith("web-")) and .metadata.deletionTimestamp == null and any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | length'; }
ready_apps() { value_is "$1" va -n app get deploy web -o jsonpath='{.status.readyReplicas}' && value_is "$1" host_ready; }
cluster_ready() { kubectl wait vc "$A" --for=condition=Ready --timeout=5s; }
unchanged() { [[ -z "$(comm -23 "$1" <(apps))" ]] || { echo "before:"; cat "$1"; echo "now:"; apps; return 1; }; }
in_step() {
  local virtual
  virtual=$(va get pods -A -o json | jq -r '.items[] | "\(.metadata.uid) \(.status.podIP) \(.status.phase)"' | sort) && [[ -n "$virtual" ]] || return 1
  diff <(echo "$virtual") \
    <(host get pods -o json | jq -r '.items[] | "\(.metadata.annotations["fastcluster.franshub.io/virtual-uid"]) \(.status.podIP) \(.status.phase)"' | sort)
}
operator() {
  kubectl -n fastcluster scale deploy/fastcluster-operator --replicas="$1" > /dev/null
  if [[ "$1" == 0 ]]; then kubectl -n fastcluster wait pod -l app.kubernetes.io/name=fastcluster-operator --for=delete --timeout=60s > /dev/null || true
  else kubectl -n fastcluster rollout status deploy/fastcluster-operator --timeout=180s > /dev/null; fi
}
syncer() {
  system scale deploy/syncer --replicas="$1" > /dev/null
  if [[ "$1" == 0 ]]; then system wait pod -l fastcluster.franshub.io/component=syncer --for=delete --timeout=60s > /dev/null || true
  else system rollout status deploy/syncer --timeout=240s > /dev/null; fi
}

vc "$A" 20
kubectl wait vc "$A" --for=condition=Ready --timeout=300s > /dev/null
system get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$A.kubeconfig"
chmod 600 "$WORK/$A.kubeconfig"
( while true; do kubectl -n "vc-$A-system" port-forward svc/kube-apiserver 18461:443 || true; sleep 0.2; done ) > "$WORK/$A.pf" 2>&1 < /dev/null &
PF_PIDS+=($!)
eventually grep -q Forwarding "$WORK/$A.pf"
va create ns app > /dev/null
eventually va -n app get sa default > /dev/null
cat > "$WORK/app.yaml" <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  replicas: 2
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      terminationGracePeriodSeconds: 1
      containers:
        - name: main
          image: $TOOLS
          args: [netexec, --http-port=8080]
          readinessProbe: {httpGet: {path: /, port: 8080}, periodSeconds: 2}
          resources: {limits: {cpu: 100m, memory: 64Mi}}
---
apiVersion: v1
kind: Service
metadata: {name: web}
spec: {selector: {app: web}, ports: [{port: 80, targetPort: 8080}]}
---
apiVersion: v1
kind: Pod
metadata: {name: witness}
spec:
  terminationGracePeriodSeconds: 1
  containers:
    - name: main
      image: $TOOLS
      resources: {limits: {cpu: 200m, memory: 64Mi}}
      command: [sh, -c]
      args:
        - |
          look() { curl -sk --max-time 5 -o /dev/null -w '%{http_code}' "\$1" || true; }
          while true; do echo "\$(date +%s) app=\$(look http://web/) api=\$(look https://kubernetes.default.svc/readyz)"; sleep 1; done
---
apiVersion: v1
kind: Pod
metadata: {name: stubborn}
spec:
  terminationGracePeriodSeconds: 3600
  containers:
    - name: main
      image: $TOOLS
      resources: {limits: {cpu: 50m, memory: 32Mi}}
      command: [sh, -c, "trap '' TERM; while true; do sleep 1; done"]
YAML
check "the application is created" eventually va -n app apply -f "$WORK/app.yaml"
check "it runs" va -n app rollout status deploy/web --timeout=180s
check "the witness runs" va -n app wait pod witness stubborn --for=condition=Ready --timeout=120s
witnessed() { [[ "$(va -n app logs witness --tail=3 | grep -c 'app=200 api=200')" == 3 ]]; }
check "the witness reaches the application and the virtual API server" eventually witnessed
host_pod() { host get pods -o json | jq -r --arg n "$1" '.items[] | select(.metadata.annotations["fastcluster.franshub.io/virtual-name"] == $n) | .metadata.name'; }
streams() { va -n app logs witness --tail=1 --request-timeout=5s | grep -q app= && va -n app exec witness --request-timeout=5s -- true; }
syncer_restarts() { system get pod -l fastcluster.franshub.io/component=syncer -o jsonpath='{.items[0].status.containerStatuses[0].restartCount}'; }
seen() {
  host logs "$(host_pod witness)" | awk -v from="$1" -v to="$2" -v least="$3" '
    $1 >= from && $1 <= to {n++; if ($2 != "app=200" || $3 != "api=200") {bad++; print}}
    END {print n+0 " looks, " bad+0 " failed"; exit !(n >= least && bad+0 == 0)}'
}

echo "== the host API server is away"
check "logs and exec work" eventually streams
SYNCER_RESTARTS=$(syncer_restarts)
apps > "$WORK/before"
RESTARTS=$(system get pod apiserver-0 -o jsonpath='{.metadata.uid} {.status.containerStatuses[*].restartCount}')
NODE=$(system get pod apiserver-0 -o jsonpath='{.spec.nodeName}')
API_IP=$(system get pod apiserver-0 -o jsonpath='{.status.podIP}')
docker cp "$WORK/$A.kubeconfig" "$NODE:/root/$A.kubeconfig" > /dev/null
direct() { docker exec -i "$NODE" kubectl --kubeconfig "/root/$A.kubeconfig" --server "https://$API_IP:6443" --tls-server-name localhost --request-timeout=10s "$@"; }
check "the node reaches the virtual API server without the host" eventually direct get --raw /readyz
docker exec "$KIND-control-plane" mv "$MANIFEST" /root/kube-apiserver.yaml
host_away() { ! kubectl get --raw /readyz --request-timeout=2s; }
check "it is away" long_wait host_away
FROM=$(date +%s)
VICTIM=$(direct -n app get pods -l app=web -o jsonpath='{.items[0].metadata.name}')
check "the virtual cluster takes changes" direct -n app scale deploy web --replicas=3
check "a virtual Pod is deleted" direct -n app delete pod "$VICTIM" --wait=false
direct -n app create configmap written-meanwhile --from-literal=k=v > /dev/null
sleep "$AWAY"
check "the virtual Pod waits for its host Pod" direct -n app get pod "$VICTIM"
TO=$(date +%s)
docker exec "$KIND-control-plane" mv /root/kube-apiserver.yaml "$MANIFEST"
host_back() { kubectl get --raw /readyz --request-timeout=2s; }
check "it is back" long_wait host_back
BACK=$(date +%s)
check "logs and exec work again" long_wait streams
echo "      after $(($(date +%s) - BACK)) s"
check "the syncer did not fail again and again" test "$(syncer_restarts)" -le $((SYNCER_RESTARTS + 1))
check "the cluster is ready" long_wait cluster_ready
check "the application and the virtual API answered all the time" eventually seen "$FROM" "$TO" $((AWAY / 3))
check "the application has its new size" long_wait ready_apps 3
check "the deleted Pod is gone" long_wait absent va -n app get pod "$VICTIM"
check "both sides agree" long_wait in_step
REPLACED=$(comm -23 "$WORK/before" <(apps) | wc -l)
check "only the deleted Pod was replaced" test "$REPLACED" -le 1
check "the virtual API server did not restart" value_is "$RESTARTS" system get pod apiserver-0 -o jsonpath='{.metadata.uid} {.status.containerStatuses[*].restartCount}'
check "the syncer is not paused" not_paused

echo "== the virtual API server and its database are killed"
apps > "$WORK/before"
va -n app create configmap written-last --from-literal=k=v > /dev/null
kill_container() { docker exec "$NODE" sh -c "crictl stop --timeout 0 \$(crictl ps -q --label io.kubernetes.pod.namespace=vc-$A-system --label io.kubernetes.container.name=$1)"; }
check "the database is killed" kill_container kine
check "the API server is killed" kill_container kube-apiserver
LOST=$(apps | head -1 | cut -d' ' -f2)
check "a host Pod is deleted meanwhile" host delete pod "$LOST" --wait=false
check "the cluster is ready" long_wait cluster_ready
check "the last write is there" eventually va -n app get configmap written-last
check "the application has its size again" long_wait ready_apps 3
check "both sides agree" long_wait in_step
sed -i "/ $LOST\$/d" "$WORK/before"
check "no other Pod was replaced" unchanged "$WORK/before"
check "the syncer is not paused" not_paused

echo "== the virtual API server is away for longer"
apps > "$WORK/before"
operator 0
system scale sts/apiserver --replicas=0 > /dev/null
system wait pod/apiserver-0 --for=delete --timeout=120s > /dev/null
LOST=$(apps | head -1 | cut -d' ' -f2)
host delete pod "$LOST" --timeout=60s > /dev/null
sleep 30
sed -i "/ $LOST\$/d" "$WORK/before"
check "the other Pods run on" unchanged "$WORK/before"
system scale sts/apiserver --replicas=1 > /dev/null
check "it is back" system rollout status sts/apiserver --timeout=180s
operator 1
check "the application has its size again" long_wait ready_apps 3
check "no other Pod was replaced" unchanged "$WORK/before"
check "both sides agree" long_wait in_step

echo "== the syncer is away"
apps > "$WORK/before"
operator 0
syncer 0
va -n app scale deploy/web --replicas=2 > /dev/null
va -n app create deployment later --image="$TOOLS" -- /agnhost pause > /dev/null
sleep 15
check "the host has not changed" diff "$WORK/before" <(apps)
syncer 1
operator 1
check "a Deployment made meanwhile runs" va -n app rollout status deploy/later --timeout=180s
two_apps() { echo "now:"; apps; [[ "$(apps | wc -l)" == 2 && -z "$(comm -13 "$WORK/before" <(apps))" ]]; }
check "one Pod is removed and the others stay" long_wait two_apps
check "both sides agree" long_wait in_step

echo "== the operator is away"
operator 0
vc "$B" 5
vc "$A" 15
kubectl -n "vc-$A" delete networkpolicy workload > /dev/null 2>&1 || true
operator 1
check "a cluster made meanwhile becomes ready" kubectl wait vc "$B" --for=condition=Ready --timeout=300s
check "a changed budget is applied" long_wait value_is 15 host get quota budget -o jsonpath='{.spec.hard.pods}'
check "a removed policy is back" long_wait host get networkpolicy workload
operator 0
kubectl delete vc "$B" --wait=false > /dev/null
sleep 5
check "a deleted cluster waits for the operator" kubectl get ns "vc-$B"
operator 1
check "and is deleted by it" kubectl wait vc "$B" --for=delete --timeout=180s

echo "== a node restarts"
NODE=$(system get pod apiserver-0 -o jsonpath='{.spec.nodeName}')
docker restart "$NODE" > /dev/null
up() { [[ "$(kubectl get node "$NODE" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" == True ]] && docker exec "$NODE" crictl ps > /dev/null; }
sleep 20
check "the node is back" long_wait up
check "the cluster is ready" long_wait cluster_ready
check "the application has its size" long_wait ready_apps 2
check "both sides agree on every address" long_wait in_step
service_addresses() {
  local running
  running=$(host get pods -o json | jq -r '.items[] | select(.metadata.annotations["fastcluster.franshub.io/virtual-name"] | startswith("web-")) | .status.podIP' | sort) && [[ -n "$running" ]] || return 1
  diff <(echo "$running") \
    <(host get endpointslices -o json | jq -r --arg s "$(host get svc -o json | jq -r '.items[].metadata | select(.annotations["fastcluster.franshub.io/virtual-name"] == "web") | .name')" \
      '.items[] | select(.metadata.labels["kubernetes.io/service-name"] == $s) | .endpoints[]?.addresses[]' | sort)
}
check "the Service has exactly the Pods that run" long_wait service_addresses
check "the witness reaches everything" long_wait witnessed
check "the syncer is not paused" not_paused

echo "== deletion with a Pod that does not stop"
check "the Pod runs and asks for an hour" value_is Running va -n app get pod stubborn -o jsonpath='{.status.phase}'
BEGAN=$(date +%s)
kubectl delete vc "$A" --wait=false > /dev/null
check "the cluster is gone within three minutes" kubectl wait vc "$A" --for=delete --timeout=180s
echo "      it took $(($(date +%s) - BEGAN)) s"
gone() { value_is "" kubectl get ns "vc-$A" "vc-$A-system" --ignore-not-found -o name; }
check "and so are its namespaces" eventually gone

exit "$FAILED"
