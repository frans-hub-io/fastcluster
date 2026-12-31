#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-e
B=e2e-f
IMAGE=${NGINX_IMAGE:-registry.k8s.io/e2e-test-images/nginx:1.15-4}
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
absent() { local out; if out=$("$@" 2>&1); then echo "  still there: $out"; return 1; fi; echo "  $out"; [[ "$out" == *"(NotFound)"* ]]; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
fails_with() { local want=$1 out; shift; if out=$("$@" 2>&1); then echo "  it worked: $out"; return 1; fi; echo "  $out"; [[ "$out" == *"$want"* ]]; }
value_has() { local want=$1 got; shift; got=$("$@" 2>&1 || true); echo "  got '$got', want '$want'"; [[ "$got" == *"$want"* ]]; }

vc() {
  cat <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata:
  name: $1
spec:
  owner: {kind: User, name: $1@example.com}
  budget: {cpu: "4", memory: 6Gi, storage: 10Gi, pods: 20}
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
va() { listening 18447; kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18447 --tls-server-name localhost "$@"; }
vb() { listening 18448; kubectl --kubeconfig "$WORK/$B.kubeconfig" --server https://127.0.0.1:18448 --tls-server-name localhost "$@"; }

{ vc "$A"; echo ---; vc "$B"; } | kubectl apply -f - > /dev/null
kubectl wait vc "$A" "$B" --for=condition=Ready --timeout=300s > /dev/null
connect "$A" 18447
connect "$B" 18448

echo "== StatefulSet"
va create ns shop > /dev/null
vb create ns shop > /dev/null
va -n shop apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Service
metadata:
  name: web
spec:
  clusterIP: None
  selector: {app: web}
  ports: [{port: 80}]
---
apiVersion: v1
kind: Service
metadata:
  name: front
spec:
  selector: {app: web}
  ports: [{port: 80}]
---
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: web
spec:
  serviceName: web
  replicas: 2
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      terminationGracePeriodSeconds: 5
      containers:
        - name: nginx
          image: $IMAGE
          ports: [{containerPort: 80}]
          volumeMounts: [{name: data, mountPath: /usr/share/nginx/html}]
          readinessProbe: {tcpSocket: {port: 80}, periodSeconds: 2}
  volumeClaimTemplates:
    - metadata: {name: data}
      spec:
        accessModes: [ReadWriteOnce]
        resources: {requests: {storage: 100Mi}}
---
apiVersion: v1
kind: Pod
metadata:
  name: tools
spec:
  terminationGracePeriodSeconds: 1
  containers:
    - name: tools
      image: $TOOLS
      args: [pause]
YAML
write_data() { local i; for i in 0 1; do va -n shop exec "web-$i" -- sh -c "echo data-$i > /usr/share/nginx/html/index.html" || return 1; done; }
check "a StatefulSet with volumes becomes ready" va -n shop rollout status sts/web --timeout=240s
va -n shop wait pod/tools --for=condition=Ready --timeout=180s > /dev/null
check "the claims are bound" eventually value_is "Bound Bound" va -n shop get pvc -o jsonpath='{.items[*].status.phase}'
check "exec writes to the volumes" eventually write_data
fetch() { va -n shop exec tools -- curl -s -m 5 "$1"; }
check "a Pod answers under its own name" eventually value_is data-0 fetch http://web-0.web.shop.svc.cluster.local/
check "the short name works too" eventually value_is data-1 fetch http://web-1.web/
check "the ClusterIP Service answers" eventually value_has data- fetch http://front/
IP=$(kubectl -n "vc-$A" get svc -o jsonpath='{.items[0].spec.clusterIP}')
check "the Service has the address of the host" eventually value_is "$IP" va -n shop get svc front -o jsonpath='{.spec.clusterIP}'
eventually va -n shop delete pod web-0 web-1 --ignore-not-found > /dev/null
va -n shop rollout status sts/web --timeout=180s > /dev/null
check "the data survives a restart" eventually value_is data-0 fetch http://web-0.web.shop.svc.cluster.local/

echo "== DNS"
lookup() { va -n shop exec tools -- dig +short +time=3 "$@"; }
no_name() { local got; got=$(lookup "$@") || return 1; echo "  got '$got'"; [[ -z "$got" ]]; }
API=$(kubectl -n "vc-$A-system" get svc kube-apiserver -o jsonpath='{.spec.clusterIP}')
check "kubernetes.default is the virtual API server" eventually value_is "$API" lookup kubernetes.default.svc.cluster.local
check "a client in a Pod trusts the virtual API server" eventually value_has '"major"' va -n shop exec tools -- sh -c \
  'curl -s --cacert /var/run/secrets/kubernetes.io/serviceaccount/ca.crt -H "Authorization: Bearer $(cat /var/run/secrets/kubernetes.io/serviceaccount/token)" "https://$KUBERNETES_SERVICE_HOST/version"'
check "names of the host cluster do not exist" eventually no_name fastcluster-operator.fastcluster.svc.cluster.local
check "an unknown name inside the domain is not forwarded" eventually value_has NXDOMAIN va -n shop exec tools -- dig +time=3 absent.shop.svc.cluster.local
check "a private address has no name of the host" eventually no_name -x "$(kubectl -n kube-system get svc kube-dns -o jsonpath='{.spec.clusterIP}')"
if [[ -z "${OFFLINE:-}" ]]; then
  check "a public name is resolved" eventually value_has . lookup kubernetes.io
fi

echo "== streaming"
check "logs" eventually va -n shop logs web-0 --tail=5
exit_code() { local code=0; echo hello | va -n shop exec -i tools -- sh -c 'read x; [ "$x" = hello ] && exit 7' || code=$?; [[ "$code" == 7 ]]; }
follow_logs() { timeout 30 kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18447 --tls-server-name localhost -n shop logs -f talk > "$WORK/talk" & eventually grep second "$WORK/talk"; }
va -n shop run talk --image="$TOOLS" --restart=Never --command -- sh -c 'echo first; sleep 5; echo second; sleep 600' > /dev/null
va -n shop wait pod/talk --for=condition=Ready --timeout=120s > /dev/null
check "logs follow" follow_logs
check "exec passes the input and the exit code" eventually exit_code
only_virtual() { local got; got=$("$@" 2>&1 || true); echo "  got '$got'"; [[ "$got" == *web-0* && "$got" != *"vc-$A"* ]]; }
check "an error names the virtual Pod" eventually value_has web-0 va -n shop logs web-0 --previous
check "the error does not name the host namespace" only_virtual va -n shop logs web-0 --previous
va -n shop port-forward pod/web-1 18449:80 > "$WORK/forward" 2>&1 < /dev/null &
PF_PIDS+=($!)
check "port-forward" eventually value_is data-1 curl -s -m 5 http://127.0.0.1:18449/

echo "== many Services"
create_many() {
  local run=$1 part pid pids=()
  for part in 0 1 2 3 4; do
    for i in $(seq $((part * 10 + 1)) $((part * 10 + 10))); do
      printf -- '---\napiVersion: v1\nkind: Service\nmetadata: {name: many-%s}\nspec: {ports: [{port: 80}]}\n' "$i"
    done | "$run" -n shop create -f - > /dev/null &
    pids+=($!)
  done
  for pid in "${pids[@]}"; do wait "$pid" || return 1; done
}
create_both() { create_many va & local first=$!; create_many vb || return 1; wait "$first"; }
addresses() { "$1" -n shop get svc -l '!skip' -o jsonpath='{range .items[*]}{.spec.clusterIP}{"\n"}{end}' | grep -v None | sort; }
host_addresses() { kubectl -n "vc-$1" get svc -o jsonpath='{range .items[*]}{.spec.clusterIP}{"\n"}{end}' | sort; }
check "100 Services are created in two clusters at once" create_both
same_addresses() { local virtual; virtual=$(addresses "$1") && [[ -n "$virtual" ]] && diff <(echo "$virtual") <(host_addresses "$2"); }
check "the addresses are equal in the first cluster" same_addresses va "$A"
check "the addresses are equal in the second cluster" same_addresses vb "$B"
delete_many() { "$1" -n shop delete svc $(seq -f 'many-%g' 1 50) --timeout=120s; }
delete_both() { delete_many va & local first=$!; delete_many vb || return 1; wait "$first"; }
check "100 Services are deleted at once" delete_both
check "only the real Service is left on the host" eventually count_is 1 kubectl -n "vc-$A" get svc
va delete mutatingwebhookconfigurations,validatingwebhookconfigurations,validatingadmissionpolicies,validatingadmissionpolicybindings --all > /dev/null
check "Services work after a cluster-admin deleted all webhooks" va -n shop create service clusterip after --tcp=80
check "a built-in API group cannot be redirected" value_has "built-in API groups" va patch apiservice v1.apps --type=merge -p '{"spec":{"service":{"namespace":"shop","name":"front"},"insecureSkipTLSVerify":true}}'

finalizer() { va -n shop get "$1" -o jsonpath='{.metadata.finalizers}'; }
for object in svc/front pod/tools pvc/data-web-0; do
  va -n shop patch "$object" --type=merge -p '{"metadata":{"finalizers":null}}' > /dev/null
  check "the finalizer of $object comes back" eventually value_has fastcluster.franshub.io/host finalizer "$object"
done
va -n shop apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: sample-api, labels: {app: sample-api}}
spec:
  terminationGracePeriodSeconds: 1
  containers:
    - name: server
      image: $TOOLS
      args: [netexec, --http-port=8443, --tls-cert-file=/localhost.crt, --tls-private-key-file=/localhost.key]
---
apiVersion: v1
kind: Service
metadata: {name: sample-api}
spec:
  selector: {app: sample-api}
  ports: [{port: 443, targetPort: 8443}]
---
apiVersion: apiregistration.k8s.io/v1
kind: APIService
metadata: {name: v1.sample.example.com}
spec:
  group: sample.example.com
  version: v1
  groupPriorityMinimum: 100
  versionPriority: 10
  insecureSkipTLSVerify: true
  service: {namespace: shop, name: sample-api}
YAML
check "an aggregated API of the developer answers" eventually value_has NOW va get --raw /apis/sample.example.com/v1/things
va delete apiservice v1.sample.example.com > /dev/null
va -n shop delete pod,svc sample-api > /dev/null

echo "== volumes"
check "the StorageClass has no parameters of the host" value_is fastcluster.franshub.io va get storageclass "$CLASS" -o jsonpath='{.provisioner}{.parameters}'
va -n shop create -f - > /dev/null <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: forbidden}
spec:
  storageClassName: not-allowed
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 1Mi}}
YAML
check "a class that is not allowed is explained" eventually value_has "not available" va -n shop get events -o jsonpath='{.items[*].message}'
va -n shop delete pvc forbidden --timeout=60s > /dev/null
HOST_CLAIM=$(kubectl -n "vc-$A" get pvc -o jsonpath='{.items[?(@.metadata.annotations.fastcluster\.franshub\.io/virtual-name=="data-web-1")].metadata.name}')
va -n shop scale sts/web --replicas=1 > /dev/null
eventually absent va -n shop get pod web-1 > /dev/null 2>&1
va -n shop delete pvc data-web-1 --timeout=60s > /dev/null
check "deleting a claim deletes the volume" absent kubectl -n "vc-$A" get pvc "$HOST_CLAIM"

echo "== restored database"
copy_state() {
  kubectl -n "vc-$A-system" delete pod copy --ignore-not-found > /dev/null
  kubectl -n "vc-$A-system" apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Pod
metadata: {name: copy}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, fsGroup: 65532, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: copy
      image: $TOOLS
      command: [sh, -c, "$1"]
      resources: {limits: {cpu: 100m, memory: 64Mi}}
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      volumeMounts: [{name: state, mountPath: /state}]
  volumes: [{name: state, persistentVolumeClaim: {claimName: state}}]
YAML
  kubectl -n "vc-$A-system" wait pod/copy --for=jsonpath='{.status.phase}'=Succeeded --timeout=60s > /dev/null
}
stop_api() { kubectl -n "vc-$A-system" scale sts/apiserver --replicas=0 > /dev/null; kubectl -n "vc-$A-system" wait pod/apiserver-0 --for=delete --timeout=60s > /dev/null; }
start_api() {
  kubectl -n "vc-$A-system" scale sts/apiserver --replicas=1 > /dev/null
  kubectl -n "vc-$A-system" rollout status sts/apiserver --timeout=120s > /dev/null
  long_wait va get --raw /readyz > /dev/null 2>&1
}
late() {
  va -n shop apply -f - > /dev/null <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: late}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 10Mi}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: late}
spec:
  replicas: 5
  selector: {matchLabels: {app: late}}
  template:
    metadata: {labels: {app: late}}
    spec:
      terminationGracePeriodSeconds: 1
      containers:
        - name: late
          image: $TOOLS
          args: [pause]
          volumeMounts: [{name: data, mountPath: /data}]
      volumes: [{name: data, persistentVolumeClaim: {claimName: late}}]
YAML
}
check "the syncer has made its record of the database" eventually va -n kube-system get configmap fastcluster-store
check "nobody else changes the record" fails_with "only the syncer writes the record" va -n kube-system annotate configmap fastcluster-store example.com/x=y
check "nobody else deletes the record" fails_with "only the syncer writes the record" va -n kube-system delete configmap fastcluster-store
uids() { kubectl -n "vc-$A" get pods,pvc,svc -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}' | sort; }
kubectl -n fastcluster scale deploy --all --replicas=0 > /dev/null
stop_api
copy_state 'mkdir -p /state/old && cp /state/state.db* /state/old/'
start_api
late
check "Pods with a new volume run" va -n shop rollout status deploy/late --timeout=120s
UIDS=$(uids)
stop_api
copy_state 'rm /state/state.db* && mv /state/old/state.db* /state/'
start_api
check "the restored database does not know the new Pods" count_is 0 va -n shop get deploy late --ignore-not-found
late
sleep 60
check "every host object is still there and no second Pod uses the volume" value_is "$UIDS" uids
kubectl -n fastcluster scale deploy --all --replicas=1 > /dev/null
kubectl -n fastcluster rollout status deploy --timeout=120s > /dev/null

echo "== unknown database"
kubectl -n "vc-$A-system" delete pvc state --wait=false > /dev/null
kubectl -n "vc-$A-system" delete pod --all --wait=true > /dev/null
check "the condition SyncPaused appears" long_wait value_is True kubectl get vc "$A" -o jsonpath='{.status.conditions[?(@.type=="SyncPaused")].status}'
check "the held objects are listed" long_wait value_has PersistentVolumeClaim kubectl get vc "$A" -o jsonpath='{.status.conditions[?(@.type=="HostObjectsHeld")].message}'
sleep 20
check "Pods, volumes and Services survive an empty database" value_is "$UIDS" uids

kubectl delete vc "$A" "$B" --timeout=240s > /dev/null
check "deleting the clusters removes the namespaces" count_is 0 kubectl get ns "vc-$A" "vc-$B" "vc-$A-system" "vc-$B-system" --ignore-not-found

exit "$FAILED"
