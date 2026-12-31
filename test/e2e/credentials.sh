#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

A=e2e-k
B=e2e-l
GATEWAY_API_VERSION=v1.7.0
GATEWAY_API_SHA256=4e2602c4cbe1afbc394d86f4ac6522e1a5263b01133bba1e40a6d1a549e753a1
TRAEFIK_CHART=43.3.0
TRAEFIK_TAG=v3.8.2@sha256:941d9c397e4e3a22376d0c7d188c441375f42ff6314330a67ab9ea5a21c32968
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
DOMAIN=api.example.com
CONSOLE=https://console.example.com
PORT=18454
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
  if "$@" > "$WORK/out" 2>&1; then echo "PASS  $name"; else echo "FAIL  $name"; sed "s/^/      /" "$WORK/out"; tail -qn 3 "$WORK"/*.pf 2>/dev/null | sed "s/^/      forward: /"; FAILED=1; fi
}
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }
long_wait() { local i; for i in $(seq 1 360); do "$@" && return 0; sleep 1; done; "$@"; }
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
  budget: {cpu: "2", memory: 4Gi, storage: "0", pods: 10}
  deletionPolicy: {persistentVolumeClaims: Delete}
YAML
}
upgrade() {
  helm upgrade fastcluster "$ROOT/charts/fastcluster" -n fastcluster --reuse-values "$@" > /dev/null
  kubectl -n fastcluster rollout status deploy/fastcluster-operator --timeout=180s
}
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
call() {
  local name=$1 ca=$2 token=$3
  listening "$PORT"
  curl -sS --max-time 10 -o /dev/null -w '%{http_code}' --cacert "$WORK/$ca.crt" --connect-to "$name.$DOMAIN:443:127.0.0.1:$PORT" \
    -H "Authorization: Bearer $token" "https://$name.$DOMAIN/api/v1/nodes"
}
not_trusted() { local code=0; call "$@" || code=$?; echo "  curl ended with $code"; [[ "$code" == 60 ]]; }
uid_of() { kubectl get vc "$1" -o jsonpath='{.metadata.uid}'; }
fetch_key() { kubectl -n fastcluster get secret fastcluster-credential-key -o jsonpath='{.data.key\.pem}' | base64 -d > "$WORK/key.pem" && [[ -s "$WORK/key.pem" ]]; }
sign_with() { local key=$1 cluster=$2; shift 2; "$WORK/signer" --key "$WORK/$key.pem" --console-url "$CONSOLE" --cluster-uid "$(uid_of "$cluster")" "$@"; }
sign() { sign_with key "$@"; }
restarts() {
  kubectl -n "vc-$1-system" get pods -l 'fastcluster.franshub.io/component in (apiserver,syncer)' \
    -o jsonpath='{range .items[*]}{.metadata.uid}{" "}{.status.containerStatuses[*].restartCount}{"\n"}{end}' | sort
}

(cd "$ROOT" && go build -o "$WORK/signer" ./test/signer)

echo "== Gateway"
curl -fsSL --retry 3 "https://github.com/kubernetes-sigs/gateway-api/releases/download/$GATEWAY_API_VERSION/standard-install.yaml" -o "$WORK/gateway-api.yaml"
echo "$GATEWAY_API_SHA256  $WORK/gateway-api.yaml" | sha256sum -c > /dev/null
kubectl apply --server-side -f "$WORK/gateway-api.yaml" > /dev/null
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
    api:
      port: 8443
      protocol: TLS
      hostname: "*.$DOMAIN"
      mode: Passthrough
      namespacePolicy: {from: Selector, selector: {matchLabels: {fastcluster.franshub.io/system: "true"}}}
YAML
helm upgrade --install gateway traefik --repo https://traefik.github.io/charts --version "$TRAEFIK_CHART" -n gateway --create-namespace \
  --skip-crds -f "$WORK/traefik.yaml" --wait --timeout 4m > /dev/null
check "the operator gets the Gateway" upgrade --set apiGateway.listener=gateway/shared/api --set apiGateway.domain="$DOMAIN" \
  --set-string apiGateway.pods=gateway/app.kubernetes.io/name=traefik
{ vc "$A"; echo ---; vc "$B"; } | kubectl apply -f - > /dev/null
check "both clusters are ready" kubectl wait vc "$A" "$B" --for=condition=Ready --timeout=300s
for name in "$A" "$B"; do
  check "$name has its address" value_is "https://$name.$DOMAIN" kubectl get vc "$name" -o jsonpath='{.status.endpoint}'
  kubectl get vc "$name" -o jsonpath='{.status.certificateAuthority}' | base64 -d > "$WORK/$name.crt"
  check "the Gateway accepts the route of $name" eventually value_is True kubectl -n "vc-$name-system" get tlsroute kube-apiserver \
    -o jsonpath='{.status.parents[*].conditions[?(@.type=="Accepted")].status}'
done
( while true; do kubectl -n gateway port-forward svc/gateway-traefik "$PORT:443" || true; sleep 0.2; done ) > "$WORK/gateway.pf" 2>&1 < /dev/null &
PF_PIDS+=($!)
eventually grep -q Forwarding "$WORK/gateway.pf"
check "the address answers and knows nobody" eventually value_is 401 call "$A" "$A" nobody

echo "== the egress of the Gateway is limited"
kubectl -n gateway run twin --image="$TOOLS" --labels=app.kubernetes.io/name=traefik -- pause > /dev/null
kubectl -n gateway wait pod twin --for=condition=Ready --timeout=180s > /dev/null
from_gateway() { kubectl -n gateway exec twin -- /agnhost connect --timeout=3s "$1"; }
dns=$(kubectl -n kube-system get pods -l k8s-app=kube-dns -o jsonpath='{.items[0].status.podIP}')
check "without a policy the Gateway reaches another port of the DNS server" eventually from_gateway "$dns:9153"
kubectl apply -f "$ROOT/examples/gateway-egress.yaml" > /dev/null
check "with the policy of the example it does not" eventually value_has TIMEOUT from_gateway "$dns:9153"
kubectl -n gateway delete pod twin --now > /dev/null
check "the address of the first cluster still answers" eventually value_is 401 call "$A" "$A" nobody
check "and the one of the second" eventually value_is 401 call "$B" "$B" nobody

echo "== credentials"
BEFORE_A=$(restarts "$A")
BEFORE_B=$(restarts "$B")
check "the API server and the syncer of the first cluster are watched" value_is 2 grep -c " 0" <<< "$BEFORE_A"
check "the operator gets a console" upgrade --set console.enabled=true,console.publicUrl="$CONSOLE" \
  --set console.database.existingSecret=absent,console.oidc.existingSecret=absent,console.oidc.issuer=https://idp.example.com,console.oidc.clientId=x \
  --set-json 'console.access=[{"subject":"group:nobody","role":"viewer","global":true}]'
check "the operator makes the key" eventually fetch_key
TOKEN_A=$(sign "$A" --lifetime 1h)
TOKEN_B=$(sign "$B" --lifetime 1h)
check "a credential works through the address" long_wait value_is 200 call "$A" "$A" "$TOKEN_A"
check "so does one for the other cluster" long_wait value_is 200 call "$B" "$B" "$TOKEN_B"
check "nothing of the first cluster restarted" value_is "$BEFORE_A" restarts "$A"
check "nothing of the second cluster restarted" value_is "$BEFORE_B" restarts "$B"
ka() { listening "$PORT"; kubectl --kubeconfig /dev/null --server "https://127.0.0.1:$PORT" --tls-server-name "$A.$DOMAIN" --certificate-authority "$WORK/$A.crt" --token "$TOKEN_A" "$@"; }
check "kubectl shows the user" eventually value_has "fastcluster:user:e2e" ka auth whoami
check "and is administrator" eventually value_is yes ka auth can-i '*' '*'
credential_id() { cut -d. -f2 <<< "$TOKEN_A" | tr '_-' '/+' | awk '{while (length % 4) $0 = $0 "="; print}' | base64 -d | grep -oE '"jti":"[^"]*"' | cut -d'"' -f4; }
audited() { kubectl -n "vc-$A-system" logs sts/apiserver -c kube-apiserver --since=5m | grep '"apiVersion":"audit.k8s.io/v1"' | grep '"username":"fastcluster:user:e2e"' | grep -oE "\"authentication.kubernetes.io/credential-id\":\[\"JTI=$(credential_id)\"\]"; }
check "the audit events of the cluster name the credential" eventually audited
create_pod() { ka -n default run web --image="$TOOLS" --dry-run=client -o yaml -- netexec --http-port=8080 | ka apply -f -; }
check "a Pod is created" eventually create_pod
check "it runs" eventually ka -n default wait pod web --for=condition=Ready --timeout=180s
check "exec works through the Gateway" eventually value_is web ka -n default exec web -- hostname

echo "== refusals"
check "a credential of the other cluster is refused" eventually value_is 401 call "$A" "$A" "$TOKEN_B"
check "and the other way round" eventually value_is 401 call "$B" "$B" "$TOKEN_A"
check "a credential for two hours is refused" eventually value_is 401 call "$A" "$A" "$(sign "$A" --lifetime 2h)"
check "a reserved name is refused" eventually value_is 401 call "$A" "$A" "$(sign "$A" --subject system:admin)"
check "the name of the second cluster does not reach the first" eventually not_trusted "$B" "$A" "$TOKEN_A"
check "the name of the first cluster does not reach the second" eventually not_trusted "$A" "$B" "$TOKEN_B"
check "the name of no cluster does not reach the first" eventually not_trusted e2e-none "$A" "$TOKEN_A"
intruder() {
  kubectl -n "$1" apply -f - <<YAML
apiVersion: gateway.networking.k8s.io/v1
kind: TLSRoute
metadata: {name: intruder}
spec:
  parentRefs: [{namespace: gateway, name: shared, sectionName: api}]
  hostnames: ["$B.$DOMAIN"]
  rules: [{backendRefs: [{name: kubernetes, port: 443}]}]
YAML
}
check "the workload namespace of a cluster takes no route for an API address" value_has "HTTPRoute is the only kind of the Gateway API here" intruder "vc-$A"
intruder default > /dev/null
check "the listener takes no route from another namespace" eventually value_is NotAllowedByListeners kubectl -n default get tlsroute intruder \
  -o jsonpath='{.status.parents[*].conditions[?(@.type=="Accepted")].reason}'
kubectl -n default delete tlsroute intruder > /dev/null

for pod in proxy stranger; do
  label=$pod
  [[ "$pod" == proxy ]] && label=traefik
  kubectl -n gateway run "$pod" --image="$TOOLS" --labels="app.kubernetes.io/name=$label" -- pause > /dev/null
done
kubectl -n gateway wait pod proxy stranger --for=condition=Ready --timeout=180s > /dev/null
address() { kubectl -n "vc-$A-system" get svc "$1" -o jsonpath='{.spec.clusterIP}'; }
from() { kubectl -n gateway exec "$1" -- /agnhost connect --timeout=3s "$2"; }
API=$(address kube-apiserver):443
KEYS=$(address syncer):9444
check "a Pod with the labels of the Gateway connects to the API server" eventually from proxy "$API"
check "a Pod next to it does not" value_has TIMEOUT from stranger "$API"
check "the Gateway does not reach the key port" value_has TIMEOUT from proxy "$KEYS"
kubectl -n gateway delete pod proxy stranger --now > /dev/null

echo "== new key"
cp "$WORK/key.pem" "$WORK/old.pem"
kubectl -n fastcluster delete secret fastcluster-credential-key > /dev/null
new_key() { fetch_key && ! cmp -s "$WORK/key.pem" "$WORK/old.pem"; }
check "the operator makes another key" eventually new_key
old_is_refused() { value_is 401 call "$B" "$B" "$(sign_with old "$B" --lifetime 10m)"; }
check "a cluster that saw no new credential refuses what the old key signs now" long_wait old_is_refused
check "it accepts the new key" eventually value_is 200 call "$B" "$B" "$(sign "$B" --lifetime 10m)"
NEW_A=$(sign "$A" --lifetime 1h)
check "a credential with the new key works" long_wait value_is 200 call "$A" "$A" "$NEW_A"
check "the old one ends" eventually value_is 401 call "$A" "$A" "$TOKEN_A"
check "still nothing restarted" value_is "$BEFORE_A" restarts "$A"
check "nor in the other cluster" value_is "$BEFORE_B" restarts "$B"

kubectl delete -f "$ROOT/examples/gateway-egress.yaml" > /dev/null
kubectl delete vc "$A" "$B" --wait=false > /dev/null
upgrade --set console.enabled=false,apiGateway.listener=,apiGateway.domain=,apiGateway.pods= > /dev/null
helm uninstall gateway -n gateway --wait > /dev/null
exit "$FAILED"
