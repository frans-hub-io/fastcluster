#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-m
B=e2e-n
GATEWAY_API_VERSION=v1.7.0
GATEWAY_API_SHA256=4e2602c4cbe1afbc394d86f4ac6522e1a5263b01133bba1e40a6d1a549e753a1
TRAEFIK_CHART=43.3.0
TRAEFIK_TAG=v3.8.2@sha256:941d9c397e4e3a22376d0c7d188c441375f42ff6314330a67ab9ea5a21c32968
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
DOMAIN=apps.example.com
PORT=18456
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
  if "$@" > "$WORK/out" 2>&1; then echo "PASS  $name"; else echo "FAIL  $name"; tail -n 20 "$WORK/out" | sed "s/^/      /"; tail -qn 3 "$WORK"/*.pf 2>/dev/null | sed "s/^/      forward: /"; FAILED=1; fi
}
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }
long_wait() { local i; for i in $(seq 1 240); do "$@" && return 0; sleep 1; done; "$@"; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
value_has() { local want=$1 got; shift; got=$("$@" 2>&1 || true); echo "  got '$got', want '$want'"; [[ "$got" == *"$want"* ]]; }
fails_with() { local want=$1 out; shift; if out=$("$@" 2>&1); then echo "  it worked: $out"; return 1; fi; echo "  $out"; [[ "$out" == *"$want"* ]]; }

upgrade() {
  helm upgrade fastcluster "$ROOT/charts/fastcluster" -n fastcluster --reuse-values "$@" > /dev/null
  kubectl -n fastcluster rollout status deploy/fastcluster-operator --timeout=180s
}
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
forward() {
  ( while true; do kubectl -n "$2" port-forward "$3" "$4:443" || true; sleep 0.2; done ) > "$WORK/$1.pf" 2>&1 < /dev/null &
  PF_PIDS+=($!)
  eventually grep -q Forwarding "$WORK/$1.pf"
}
va() { listening 18457; kubectl --kubeconfig "$WORK/$A.kubeconfig" --server https://127.0.0.1:18457 --tls-server-name localhost "$@"; }
vb() { listening 18458; kubectl --kubeconfig "$WORK/$B.kubeconfig" --server https://127.0.0.1:18458 --tls-server-name localhost "$@"; }
get() { listening "$PORT"; curl -sS --max-time 10 --cacert "$WORK/ca.crt" --connect-to "$1:443:127.0.0.1:$PORT" "https://$1/$2"; }
code() { listening "$PORT"; curl -sS --max-time 10 -o /dev/null -w '%{http_code}' --cacert "$WORK/ca.crt" --connect-to "$1:443:127.0.0.1:$PORT" "https://$1/"; }

route() {
  cat <<YAML
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata: {name: $1}
spec:
  parentRefs: [{name: shared, namespace: fastcluster}]
  hostnames: ["$2"]
  rules: [{backendRefs: [$3]}]
YAML
}
app() {
  cat <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $1, labels: {app: $1}}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: main, image: $TOOLS, args: [netexec, --http-port=8080]}]
---
apiVersion: v1
kind: Service
metadata: {name: $1}
spec: {selector: {app: $1}, ports: [{port: 80, targetPort: 8080}]}
YAML
}
apply_to() { local cluster=$1 file=$2; shift 2; "$cluster" -n default apply -f "$file"; }
reason() { "$1" -n default get httproute "$2" -o jsonpath="{.status.parents[?(@.controllerName==\"fastcluster.franshub.io/gateway\")].conditions[?(@.type==\"$3\")].reason}"; }
host_routes() { kubectl -n "vc-$1" get httproutes -o name | wc -l | tr -d ' '; }

echo "== Gateway"
curl -fsSL --retry 3 "https://github.com/kubernetes-sigs/gateway-api/releases/download/$GATEWAY_API_VERSION/standard-install.yaml" -o "$WORK/gateway-api.yaml"
echo "$GATEWAY_API_SHA256  $WORK/gateway-api.yaml" | sha256sum -c > /dev/null
kubectl apply --server-side -f "$WORK/gateway-api.yaml" > /dev/null
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=apps" -addext "subjectAltName=DNS:*.$DOMAIN" \
  -keyout "$WORK/ca.key" -out "$WORK/ca.crt" 2> /dev/null
kubectl create namespace gateway --dry-run=client -o yaml | kubectl apply -f - > /dev/null
kubectl -n gateway create secret tls apps --cert="$WORK/ca.crt" --key="$WORK/ca.key" --dry-run=client -o yaml | kubectl apply -f - > /dev/null
cat > "$WORK/traefik.yaml" <<YAML
image: {tag: "$TRAEFIK_TAG"}
providers:
  kubernetesCRD: {enabled: false}
  kubernetesIngress: {enabled: false}
  kubernetesGateway: {enabled: true}
ingressClass: {enabled: false}
service: {spec: {type: ClusterIP}}
gateway:
  name: shared
  listeners:
    web: null
    apps:
      port: 8443
      protocol: HTTPS
      hostname: "*.$DOMAIN"
      certificateRefs: [{name: apps}]
      namespacePolicy: {from: Selector, selector: {matchLabels: {fastcluster.franshub.io/workload: "true"}}}
YAML
helm upgrade --install gateway traefik --repo https://traefik.github.io/charts --version "$TRAEFIK_CHART" -n gateway \
  --skip-crds -f "$WORK/traefik.yaml" --wait --timeout 4m > /dev/null
check "the operator gets the Gateway" upgrade --set appGateway.listener=gateway/shared/apps --set appGateway.domain="$DOMAIN" \
  --set-string appGateway.pods=gateway/app.kubernetes.io/name=traefik
for name in "$A" "$B"; do
  kubectl apply -f - > /dev/null <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata: {name: $name}
spec:
  owner: {kind: User, name: $name@example.com}
  budget: {cpu: "2", memory: 4Gi, storage: "0", pods: 10}
  deletionPolicy: {persistentVolumeClaims: Delete}
  routing: {gateway: Shared}
YAML
done
check "both clusters are ready" kubectl wait vc "$A" "$B" --for=condition=Ready --timeout=300s
check "both have addresses for applications" kubectl wait vc "$A" "$B" --for=condition=RoutingReady --timeout=180s
for name in "$A" "$B"; do
  kubectl -n "vc-$name-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$WORK/$name.kubeconfig"
  chmod 600 "$WORK/$name.kubeconfig"
done
forward "$A" "vc-$A-system" svc/kube-apiserver 18457
forward "$B" "vc-$B-system" svc/kube-apiserver 18458
forward gateway gateway svc/gateway-traefik "$PORT"

echo "== an application gets its address"
app web > "$WORK/web.yaml"
app other > "$WORK/other.yaml"
route web "web--$A.$DOMAIN" "{name: web, port: 80}" > "$WORK/route.yaml"
check "the application starts" eventually apply_to va "$WORK/web.yaml"
check "it runs" eventually va wait pod web --for=condition=Ready --timeout=60s
check "the route is taken" eventually apply_to va "$WORK/route.yaml"
check "the Gateway accepts it" eventually value_is Accepted reason va web Accepted
check "the application answers" eventually value_is web get "web--$A.$DOMAIN" hostname
check "a name without a route does not" eventually value_is 404 code "$A.$DOMAIN"

echo "== the second cluster"
check "it has an application too" eventually apply_to vb "$WORK/other.yaml"
check "which runs" eventually vb wait pod other --for=condition=Ready --timeout=60s
route thief "web--$A.$DOMAIN" "{name: other, port: 80}" > "$WORK/thief.yaml"
route foreign "foreign--$B.$DOMAIN" "{name: other, port: 80}" > "$WORK/own.yaml"
route foreign "foreign--$B.$DOMAIN" "{name: web, namespace: vc-$A, port: 80}" > "$WORK/foreign.yaml"
route good "good--$B.$DOMAIN" "{name: other, port: 80}" > "$WORK/good.yaml"
check "the name of the first cluster gets a warning" eventually value_has "Warning: spec.hostnames[0]" apply_to vb "$WORK/thief.yaml"
check "and is refused" eventually value_is UnsupportedValue reason vb thief Accepted
check "a route with a backend of its own is taken" eventually apply_to vb "$WORK/own.yaml"
check "and serves it" eventually value_is other get "foreign--$B.$DOMAIN" hostname
check "a backend of the first cluster is sent" eventually apply_to vb "$WORK/foreign.yaml"
check "and is refused too" eventually value_is UnsupportedValue reason vb foreign Accepted
check "its own name is taken" eventually apply_to vb "$WORK/good.yaml"
check "and answers" eventually value_is other get "good--$B.$DOMAIN" hostname
check "the first cluster keeps its name" eventually value_is web get "web--$A.$DOMAIN" hostname
check "the refused route has lost its address" eventually value_is 404 code "foreign--$B.$DOMAIN"
check "one route of the second cluster is on the host" value_is 1 host_routes "$B"

echo "== past the syncer"
route direct "web--$A.$DOMAIN" "{name: web, port: 80}" | sed 's/{name: shared, namespace: fastcluster}/{name: shared, namespace: gateway, sectionName: apps}/' > "$WORK/direct.yaml"
UID_B=$(kubectl get vc "$B" -o jsonpath='{.metadata.uid}')
labels="fastcluster.franshub.io/cluster: $B, fastcluster.franshub.io/cluster-uid: $UID_B"
sed "s|{name: direct}|{name: direct, labels: {$labels}}|" "$WORK/direct.yaml" > "$WORK/labelled.yaml"
check "the host refuses the name of another cluster" fails_with "a host name must be" kubectl -n "vc-$B" create -f "$WORK/labelled.yaml"
check "and a route without the labels of its cluster" fails_with "the labels of its cluster" kubectl -n "vc-$B" create -f "$WORK/direct.yaml"
for namespace in "vc-$B-system" default; do
  kubectl -n "$namespace" create -f "$WORK/direct.yaml" > /dev/null
  check "the listener takes no route from $namespace" eventually value_is NotAllowedByListeners kubectl -n "$namespace" get httproute direct \
    -o jsonpath='{.status.parents[*].conditions[?(@.type=="Accepted")].reason}'
  kubectl -n "$namespace" delete httproute direct > /dev/null
done

echo "== Services without Pods of their own"
address=$(kubectl -n "vc-$B" get pods -o jsonpath='{.items[0].status.podIP}')
cat > "$WORK/services.yaml" <<YAML
apiVersion: v1
kind: Service
metadata: {name: manual}
spec: {ports: [{port: 80, targetPort: 8080}]}
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata: {name: manual-1, labels: {kubernetes.io/service-name: manual}}
addressType: IPv4
ports: [{name: "", port: 8080, protocol: TCP}]
endpoints: [{addresses: ["$address"]}]
---
apiVersion: v1
kind: Service
metadata: {name: headless}
spec: {clusterIP: None, selector: {app: other}, ports: [{port: 80, targetPort: 8080}]}
---
apiVersion: v1
kind: Service
metadata: {name: external}
spec: {type: ExternalName, externalName: web.vc-$A.svc.cluster.local, ports: [{port: 80}]}
YAML
check "the Services are created" eventually apply_to vb "$WORK/services.yaml"
copied() { kubectl -n "vc-$B" get endpointslices -l endpointslice.kubernetes.io/managed-by=syncer.fastcluster.franshub.io -o jsonpath="{.items[*]$1}"; }
check "the endpoints of the developer are on the host" eventually value_is "$address" copied '.endpoints[*].addresses[*]'
check "and serve the cluster itself" eventually vb exec other -- /agnhost connect --timeout=3s manual.default.svc.cluster.local:80
for name in manual headless external; do
  route "$name" "$name--$B.$DOMAIN" "{name: $name, port: 80}" > "$WORK/$name.yaml"
  check "a route to $name is sent" eventually apply_to vb "$WORK/$name.yaml"
  check "$name is no backend" eventually value_is BackendNotFound reason vb "$name" ResolvedRefs
  check "the Gateway knows the route to $name and has nothing behind it" eventually value_is 500 code "$name--$B.$DOMAIN"
done
unselected=$(copied '.metadata.labels.kubernetes\.io/service-name')
selected=$(kubectl -n "vc-$B" get svc -o json | jq -r '.items[].metadata | select(.annotations["fastcluster.franshub.io/virtual-name"] == "other") | .name')
as_syncer() { kubectl --as="system:serviceaccount:vc-$B-system:syncer" -n "vc-$B" create --dry-run=server -f -; }
to_service() {
  route direct "direct--$B.$DOMAIN" "{name: $1, port: 80}" | sed -e 's/{name: shared, namespace: fastcluster}/{name: shared, namespace: gateway, sectionName: apps}/' \
    -e "s|{name: direct}|{name: direct, labels: {$labels}}|" | as_syncer
}
slice_for() {
  as_syncer <<YAML
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata: {name: direct, labels: {$labels, kubernetes.io/service-name: $1, endpointslice.kubernetes.io/managed-by: syncer.fastcluster.franshub.io}}
addressType: IPv4
endpoints: [{addresses: ["203.0.113.10"]}]
YAML
}
check "the host takes a route to a Service with a selector" to_service "$selected"
check "and none to one without" fails_with "a backend must be a Service" to_service "$unselected"
check "the host takes endpoints for a Service without a selector" slice_for "$unselected"
check "and none for one with a selector" fails_with "only for Services that were created without a selector" slice_for "$selected"

echo "== NetworkPolicies"
cat > "$WORK/closed.yaml" <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: closed}
spec: {podSelector: {matchLabels: {app: web}}, policyTypes: [Ingress]}
YAML
app client > "$WORK/client.yaml"
check "a client in the first cluster" eventually apply_to va "$WORK/client.yaml"
check "runs" eventually va wait pod client --for=condition=Ready --timeout=60s
web=$(kubectl -n "vc-$A" get pods -o json | jq -r '.items[] | select(.metadata.annotations["fastcluster.franshub.io/virtual-name"] == "web") | .status.podIP')
reach() { va exec client -- /agnhost connect --timeout=3s "$web:8080"; }
check "the client connects to the application" eventually reach
check "and nothing listens on another port of it" value_has REFUSED va exec client -- /agnhost connect --timeout=3s "$web:9090"
check "a policy closes the application" eventually apply_to va "$WORK/closed.yaml"
check "the client is blocked" eventually value_has TIMEOUT reach
check "the Gateway still gets through" eventually value_is web get "web--$A.$DOMAIN" hostname
kubectl -n gateway run stranger --image="$TOOLS" -- pause > /dev/null
kubectl -n gateway wait pod stranger --for=condition=Ready --timeout=180s > /dev/null
check "a Pod next to the Gateway does not" value_has TIMEOUT kubectl -n gateway exec stranger -- /agnhost connect --timeout=3s "$web:8080"
kubectl -n gateway delete pod stranger --now > /dev/null

echo "== what the Gateway can reach"
restart_gateway() { kubectl -n gateway rollout restart deploy/gateway-traefik && kubectl -n gateway rollout status deploy/gateway-traefik --timeout=180s; }
pod_ip() { kubectl -n "vc-$1" get pods -o json | jq -r --arg name "$2" '.items[] | select(.metadata.annotations["fastcluster.franshub.io/virtual-name"] == $name) | .status.podIP'; }
app private > "$WORK/private.yaml"
check "the second cluster has a Pod without a route" eventually apply_to vb "$WORK/private.yaml"
check "which runs" eventually vb wait pod private --for=condition=Ready --timeout=60s
client=$(pod_ip "$A" client)
private=$(pod_ip "$B" private)
other=$(pod_ip "$B" other)
check "it answers inside its cluster" eventually vb exec other -- /agnhost connect --timeout=3s "$private:8080"
kubectl -n gateway run twin --image="$TOOLS" --labels=app.kubernetes.io/name=traefik -- pause > /dev/null
kubectl -n gateway wait pod twin --for=condition=Ready --timeout=180s > /dev/null
from_gateway() { kubectl -n gateway exec twin -- /agnhost connect --timeout=3s "$1"; }
kubectl create namespace e2e-outside > /dev/null
kubectl -n e2e-outside run outside --image="$TOOLS" -- netexec --http-port=8080 > /dev/null
kubectl -n e2e-outside wait pod outside --for=condition=Ready --timeout=180s > /dev/null
outside=$(kubectl -n e2e-outside get pod outside -o jsonpath='{.status.podIP}')
check "without a limit of its egress the Gateway reaches a Pod outside the clusters" eventually from_gateway "$outside:8080"
kubectl apply -f "$ROOT/examples/gateway-egress.yaml" > /dev/null
check "with the policy of the example it does not" eventually value_has TIMEOUT from_gateway "$outside:8080"
check "the Gateway starts with this policy" restart_gateway
check "the application answers through it" long_wait value_is web get "web--$A.$DOMAIN" hostname
check "a Pod with the labels of the Gateway reaches the routed port" eventually from_gateway "$web:8080"
check "and the one of the second cluster" eventually from_gateway "$other:8080"
check "no other port of the same Pod" value_has TIMEOUT from_gateway "$web:9090"
check "no Pod without a route" value_has TIMEOUT from_gateway "$client:8080"
check "no other port in the second cluster" value_has TIMEOUT from_gateway "$other:9090"
check "no Pod without a route there" value_has TIMEOUT from_gateway "$private:8080"

echo "== the end of an address"
check "the operator lists the address" long_wait value_is "[\"web--$A.$DOMAIN\"]" kubectl get vc "$A" -o jsonpath='{.status.routing.hostnames}'
check "the route is deleted" eventually va -n default delete httproute web --ignore-not-found
check "the address is gone" eventually value_is 404 code "web--$A.$DOMAIN"
check "nothing is left on the host" eventually value_is 0 host_routes "$A"
check "the Gateway cannot connect to the application any more" eventually value_has TIMEOUT from_gateway "$web:8080"
check "but still to the second cluster" from_gateway "$other:8080"
kubectl patch vc "$B" --type merge -p '{"spec":{"routing":{"gateway":"None"}}}' > /dev/null
check "the feature is switched off" eventually value_is 0 host_routes "$B"
check "the address of the second cluster is gone" eventually value_is 404 code "good--$B.$DOMAIN"
check "the Gateway cannot connect to it any more" eventually value_has TIMEOUT from_gateway "$other:8080"
kubectl -n gateway delete pod twin --now > /dev/null
kubectl delete -f "$ROOT/examples/gateway-egress.yaml" > /dev/null
kubectl delete namespace e2e-outside --wait=false > /dev/null

kubectl delete vc "$A" "$B" --wait=false > /dev/null
upgrade --set appGateway.listener=,appGateway.domain=,appGateway.pods= > /dev/null
helm uninstall gateway -n gateway --wait > /dev/null
exit "$FAILED"
