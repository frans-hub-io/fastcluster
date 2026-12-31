#!/usr/bin/env bash
set -euo pipefail

SHOP=shop
BUILD=shop-ci
REVIEW=shop-review
NOTES=notes
NS=day
PEOPLE=(ann:payments cleo:payments lea:payments,payments-leads ada:platform)
PORTS=(18452 18453)
APPS=apps.example.com
APIS=api.example.com
source "$(dirname "$0")/console-lib.sh"

GATEWAY_API_VERSION=v1.7.0
GATEWAY_API_SHA256=4e2602c4cbe1afbc394d86f4ac6522e1a5263b01133bba1e40a6d1a549e753a1
TRAEFIK_CHART=43.3.0
TRAEFIK_TAG=v3.8.2@sha256:941d9c397e4e3a22376d0c7d188c441375f42ff6314330a67ab9ea5a21c32968
START=$SECONDS
section() { echo "== $1 ($((SECONDS - START)) s)"; }

browser() {
  ports
  mkdir -p "$WORK/profiles"
  PLAYWRIGHT="$WORK/playwright/package" PROFILES="$WORK/profiles" CONSOLE="$CONSOLE" PROXY=http://127.0.0.1:18455 \
    BROWSER_CHANNEL="${BROWSER_CHANNEL-chrome}" node "$ROOT/test/e2e/browser.cjs" "$@"
}
login() {
  local who=$1 pid
  as "$who" fastcluster login --console "$CONSOLE" > "$WORK/$who.out" 2> "$WORK/$who.login" < /dev/null &
  pid=$!
  eventually grep -Eq '^    [A-Z]{4}-[A-Z]{4}$' "$WORK/$who.login" || return 1
  browser "$who" confirm "$(sed -n 's/^    //p' "$WORK/$who.login")" || return 1
  wait "$pid" || { cat "$WORK/$who.login"; return 1; }
}
application() { sed -e "s/demo/$1/g" "$ROOT/examples/application.yaml"; }
kube() { local who=$1 name=$2; shift 2; as "$who" kubectl --context "fastcluster-$name" "$@"; }
deploy() {
  local who=$1 name=$2
  application "$name" > "$WORK/$name.yaml"
  eventually kube "$who" "$name" apply -f "$WORK/$name.yaml" || return 1
  kube "$who" "$name" rollout status deploy/web --timeout=180s
}
page() { ports; curl -sS --max-time 10 --cacert "$WORK/ca.crt" --proxy http://127.0.0.1:18455 "https://$1/"; }
whoami() { kube "$1" "$2" auth whoami -o jsonpath='{.status.userInfo.username}'; }
use() { as "$1" fastcluster kubeconfig "$2" && as "$1" kubectl get nodes; }
colleague() { use cleo "$1" && value_is fastcluster:user:cleo@example.com whoami cleo "$1" && kube cleo "$1" get deploy web; }
volumes() { kubectl get pv -o json | jq -r --arg a "vc-$1" '.items[] | select(.spec.claimRef.namespace == $a or .spec.claimRef.namespace == $a + "-system") | .metadata.name'; }
message() { jq -se --arg e "$2" --arg c "$1" --arg r "$3" --argjson w "$4" 'any(.[]; .event == $e and .cluster == $c and .reason == $r and .warning == $w)' "$WORK/hooks.log"; }

section "a host with a Gateway"
kubectl delete vc --all --wait=false > /dev/null
read -r resolved integrity < <(jq -r '.packages["node_modules/playwright-core"] | "\(.resolved) \(.integrity)"' "$ROOT/console/ui/package-lock.json")
curl -fsSL --retry 3 "$resolved" -o "$WORK/playwright.tgz"
echo "$(base64 -d <<< "${integrity#sha512-}" | od -An -vtx1 | tr -d ' \n')  $WORK/playwright.tgz" | sha512sum -c > /dev/null
mkdir "$WORK/playwright"
tar -xzf "$WORK/playwright.tgz" -C "$WORK/playwright"
curl -fsSL --retry 3 "https://github.com/kubernetes-sigs/gateway-api/releases/download/$GATEWAY_API_VERSION/standard-install.yaml" -o "$WORK/gateway-api.yaml"
echo "$GATEWAY_API_SHA256  $WORK/gateway-api.yaml" | sha256sum -c > /dev/null
kubectl apply --server-side -f "$WORK/gateway-api.yaml" > /dev/null
certificate console console.example.com
certificate apps "*.$APPS"
put kubectl create namespace gateway
put kubectl -n gateway create secret tls console --cert="$WORK/console.crt" --key="$WORK/console.key"
put kubectl -n gateway create secret tls apps --cert="$WORK/apps.crt" --key="$WORK/apps.key"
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
    console:
      port: 8443
      protocol: HTTPS
      hostname: console.example.com
      certificateRefs: [{name: console}]
      namespacePolicy: {from: Selector, selector: {matchLabels: {kubernetes.io/metadata.name: fastcluster}}}
    apps:
      port: 8443
      protocol: HTTPS
      hostname: "*.$APPS"
      certificateRefs: [{name: apps}]
      namespacePolicy: {from: Selector, selector: {matchLabels: {fastcluster.franshub.io/workload: "true"}}}
    api:
      port: 8443
      protocol: TLS
      hostname: "*.$APIS"
      mode: Passthrough
      namespacePolicy: {from: Selector, selector: {matchLabels: {fastcluster.franshub.io/system: "true"}}}
YAML
helm --kube-context "$CONTEXT" upgrade --install gateway traefik --repo https://traefik.github.io/charts --version "$TRAEFIK_CHART" -n gateway \
  --skip-crds -f "$WORK/traefik.yaml" --wait --timeout 4m > /dev/null
identity_provider

HOOKS=hooks.$NS.svc.cluster.local
certificate hooks "$HOOKS"
printf '%s' "$WEBHOOK_KEY" > "$WORK/hooks.key.txt"
touch "$WORK/hooks.log"
python3 "$ROOT/test/e2e/hooks.py" 18460 "$WORK/hooks.crt" "$WORK/hooks.key" "$WORK/hooks.key.txt" "$WORK/hooks.log" > "$WORK/hooks.pf" 2>&1 < /dev/null &
PF_PIDS+=($!)
HOST=$(docker network inspect kind | jq -r '.[0].IPAM.Config[].Gateway | select(. != null and (contains(":") | not))')
kubectl -n "$NS" apply -f - > /dev/null <<YAML
apiVersion: v1
kind: Service
metadata: {name: hooks}
spec: {ports: [{port: 443, targetPort: 18460}]}
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata: {name: hooks-1, labels: {kubernetes.io/service-name: hooks}}
addressType: IPv4
ports: [{name: "", port: 18460, protocol: TCP}]
endpoints: [{addresses: ["$HOST"]}]
YAML

section "the administrator installs FastCluster"
cat > "$WORK/values.yaml" <<YAML
image: {repository: $IMAGE_REPOSITORY, tag: "$IMAGE_TAG"}
hostCIDRs: [10.244.0.0/16]
testing: {lifetimeHourMinutes: 1, deletesClustersEarly: true}
apiGateway: {listener: gateway/shared/api, domain: $APIS, pods: gateway/app.kubernetes.io/name=traefik}
appGateway: {listener: gateway/shared/apps, domain: $APPS, pods: gateway/app.kubernetes.io/name=traefik}
console:
  enabled: true
  image: {repository: $CONSOLE_REPOSITORY, tag: "$CONSOLE_TAG"}
  replicas: 2
  publicUrl: $CONSOLE
  trustedProxies: [10.244.0.0/16]
  httpRoute: {parentRefs: [{name: shared, namespace: gateway, sectionName: console}]}
  database: {existingSecret: console-database}
  oidc:
    issuer: https://$IDP
    clientId: console
    existingSecret: console-oidc
    caKey: ca.crt
    scopes: [openid, profile, email, groups, offline_access]
  notifications:
    webhook: {url: "https://$HOOKS/fastcluster", existingSecret: console-webhook, caKey: ca.crt}
  access:
    - {subject: "group:payments", role: developer, scopes: [payments]}
    - {subject: "group:payments-leads", role: team-lead, scopes: [payments]}
    - {subject: "group:platform", role: admin, global: true}
  profiles:
    - name: day
      description: Ends when nobody uses it
      budget: {cpu: "1", memory: 1Gi, storage: 1Gi, pods: 10}
      maxAge: 5d
      idleTimeout: 8h
      storageClasses: [{name: $CLASS, default: true}]
      egress: {internet: true}
      routing: {gateway: Shared}
    - name: pipeline
      description: One run of a pipeline
      budget: {cpu: "1", memory: 1Gi, storage: 1Gi, pods: 10}
      maxAge: 13h
      storageClasses: [{name: $CLASS, default: true}]
      egress: {internet: false}
      routing: {gateway: Shared}
    - name: lasting
      description: For some days
      budget: {cpu: "1", memory: 1Gi, storage: "0", pods: 10}
      maxAge: 5d
      egress: {internet: true}
  limits:
    clustersPerOwner: 3
    totalPerOwner: {cpu: "4", memory: 8Gi, storage: 10Gi}
    clustersPerTeam: 5
    totalPerTeam: {cpu: "10", memory: 20Gi, storage: 20Gi}
YAML
check "the chart installs" helm --kube-context "$CONTEXT" upgrade --install fastcluster "$ROOT/charts/fastcluster" -n fastcluster \
  -f "$WORK/values.yaml" --wait --timeout 4m
kubectl apply -f "$ROOT/examples/gateway-egress.yaml" > /dev/null
kubectl -n "$NS" run visitor --image="$TOOLS" -- pause > /dev/null
kubectl -n "$NS" wait pod/visitor --for=condition=Ready --timeout=120s > /dev/null
CONSOLE_POD=$(kubectl -n fastcluster get pods -l app.kubernetes.io/name=fastcluster-console -o jsonpath='{.items[0].status.podIP}')
visit() { kubectl -n "$NS" exec visitor -- /agnhost connect --timeout=3s "$CONSOLE_POD:$1"; }
check "without a policy every Pod connects to the console" eventually visit 8080
kubectl apply -f "$ROOT/examples/console-ingress.yaml" > /dev/null
for port in 8080 9090; do
  check "with the policy of the guide only the Gateway connects to port $port" eventually fails_with TIMEOUT visit "$port"
done
forward gateway gateway gateway-traefik 18452
forward idp "$NS" idp 18453
proxy console.example.com:443=18452 "*.$APPS:443=18452" "*.$APIS:443=18452" "$IDP:443=18453"
check "the console answers at its address" eventually answers 200 nobody GET /

section "a person"
check "ann signs in" browser ann sign-in "$PASSWORD"
check "ann creates a cluster" browser ann create "$SHOP" day payments
check "ann signs the program in" login ann
check "ann creates a second cluster with the program" as ann fastcluster create "$NOTES" --profile lasting --team payments

section "a robot"
check "lea signs in" browser lea sign-in "$PASSWORD"
ROBOT=$(browser lea robot payments ci clusters:read clusters:create clusters:delete clusters:connect) || { echo "FAIL  lea creates a robot with a token"; FAILED=1; }
TOKEN=$ROBOT
check "the robot creates a cluster" as token fastcluster create "$BUILD" --profile pipeline --team payments

section "an agent over MCP"
AGENT=$(browser ann token agent clusters:read clusters:create clusters:update clusters:connect) || { echo "FAIL  ann creates a token for an agent"; FAILED=1; }
TOKEN=$AGENT
initialize() { rpc token initialize '{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"day","version":"1"}}' > /dev/null; value_is fastcluster jq -r .result.serverInfo.name "$WORK/body"; }
check "it connects" initialize
check "it reads the profiles" tool_is "day pipeline lasting" '[.result.structuredContent.items[].name] | join(" ")' list_profiles '{}'
check "it creates a cluster" tool_is "$REVIEW ann@example.com" '.result.structuredContent | "\(.name) \(.owner)"' create_cluster \
  "{\"name\":\"$REVIEW\",\"profile\":\"day\",\"team\":\"payments\"}"

section "ann works"
check "the cluster is ready" long_wait browser ann ready "$SHOP"
check "kubectl connects at the address of the cluster" eventually use ann "$SHOP"
check "as ann" value_is fastcluster:user:ann@example.com whoami ann "$SHOP"
check "ann deploys an application" deploy ann "$SHOP"
check "and opens it with the link of the page" browser ann open "$SHOP" "web--$SHOP.$APPS" "hello from $SHOP"
grep -m1 reloads "$WORK/out" || true
check "at both names, with the certificate of the Gateway" eventually value_is "hello from $SHOP" page "$SHOP.$APPS"
check "ann hands the cluster to the team" browser ann hand-over "$SHOP" payments
check "and works in the other one" long_wait use ann "$NOTES"
as ann fastcluster credential "$NOTES" 2> /dev/null | jq -r .status.token > "$WORK/last"
LAST=$SECONDS
kubectl get vc "$NOTES" -o jsonpath='{.status.certificateAuthority}' | base64 -d > "$WORK/notes.crt"
with_last() { ports; curl -sS --max-time 10 -o /dev/null -w '%{http_code}' --cacert "$WORK/notes.crt" --proxy http://127.0.0.1:18455 -H "Authorization: Bearer $(cat "$WORK/last")" "https://$NOTES.$APIS/api/v1/nodes"; }
check "with a credential of its own" eventually value_is 200 with_last

section "the robot works"
TOKEN=$ROBOT
warned() { as token fastcluster kubeconfig "$BUILD" && as token fastcluster credential "$BUILD" 2>&1 > /dev/null | grep "because of its age; nothing moves that end"; }
check "the program warns of the end of the cluster" long_wait warned
check "the robot deploys an application" deploy token "$BUILD"
check "and reads it at its address" eventually value_is "hello from $BUILD" page "web--$BUILD.$APPS"
check "it does not see the cluster of ann" refused 404 not_found token GET "/api/v1/clusters/$SHOP"

section "the agent works"
TOKEN=$AGENT
check "its cluster is ready" long_wait tool_is Ready .result.structuredContent.cluster.phase get_cluster "{\"name\":\"$REVIEW\"}"
connection() {
  tool_is true '.result.structuredContent.kubeconfig | contains("kind: \"Config\"")' get_kubeconfig "{\"name\":\"$REVIEW\"}" || return 1
  jq -r .result.structuredContent.kubeconfig "$WORK/body" > "$WORK/review.kubeconfig"
}
check "it takes the kubeconfig" eventually connection
agent() { as token kubectl --kubeconfig "$WORK/review.kubeconfig" "$@"; }
application "$REVIEW" > "$WORK/$REVIEW.yaml"
check "it deploys an application" eventually agent apply -f "$WORK/$REVIEW.yaml"
check "which runs" agent rollout status deploy/web --timeout=180s
check "it reads the address" long_wait tool_is true ".result.structuredContent.untrusted.applications.hostnames | contains([\"web--$REVIEW.$APPS\"])" get_cluster "{\"name\":\"$REVIEW\"}"
check "and the application there" eventually value_is "hello from $REVIEW" page "web--$REVIEW.$APPS"

section "the team"
VOLUMES=$(for name in "$SHOP" "$BUILD" "$REVIEW"; do volumes "$name"; done)
check "every cluster has a volume for its database and one for the application" value_is 6 wc -w <<< "$VOLUMES"
check "cleo signs in" browser cleo sign-in "$PASSWORD"
check "and the program too" login cleo
check "cleo cannot connect to a cluster of ann alone" exits 5 as cleo fastcluster kubeconfig "$NOTES"
check "the agent hands over its cluster" tool_is "Team payments" '.result.structuredContent | "\(.ownerKind) \(.owner)"' hand_over_cluster \
  "{\"name\":\"$REVIEW\",\"confirm\":\"$REVIEW\"}"
for name in "$SHOP" "$REVIEW" "$BUILD"; do
  check "cleo connects to $name" eventually colleague "$name"
done

section "ann leaves"
check "ada signs in" browser ada sign-in "$PASSWORD"
PEOPLE=(cleo:payments lea:payments,payments-leads ada:platform)
dex_config
put kubectl -n "$NS" create secret generic idp --from-file=config.yaml="$WORK/dex.yaml"
kubectl -n "$NS" rollout restart deploy/idp > /dev/null
check "the identity provider does not know ann any more" kubectl -n "$NS" rollout status deploy/idp --timeout=120s
check "ada ends the access of ann and gives the cluster to cleo" browser ada leaves ann@example.com "$NOTES" cleo@example.com
check "the browser of ann is signed out" browser ann signed-out
check "ann cannot sign in again" browser ann no-sign-in "$PASSWORD"
check "the program of ann has to sign in" exits 3 as ann fastcluster keep "$NOTES"
check "and gets no credential" exits 3 as ann fastcluster kubeconfig "$NOTES"
TOKEN=$AGENT
check "the token of the agent has ended" refused 401 unauthorized token GET /api/v1/clusters
check "over MCP too" refused 401 unauthorized token POST /mcp '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
check "cleo owns the cluster" eventually use cleo "$NOTES"
TOKEN=$ROBOT
check "the robot of the team goes on" answers 200 token GET "/api/v1/clusters/$BUILD"

section "nobody uses the clusters"
check "the page warns of the end" browser cleo ends-soon "$SHOP" "Nobody uses this cluster."
listed() { field_is "true Idle" ".items[] | select(.name == \"$1\") | \"\(.expiring) \(.expiryReason)\"" cleo GET /api/v1/clusters; }
check "cleo signs in over REST" value_is "$CONSOLE/" sign_in cleo "$PASSWORD"
check "so does the interface data of the other one" long_wait listed "$REVIEW"
check "the webhook warns of $SHOP" long_wait value_is true message "$SHOP" cluster.expiring Idle '"1h"'
check "and of $REVIEW" long_wait value_is true message "$REVIEW" cluster.expiring Idle '"1h"'
check "$SHOP is gone" long_wait no_namespaces "$SHOP"
check "$REVIEW is gone" long_wait no_namespaces "$REVIEW"
check "the webhook warns of $BUILD" long_wait value_is true message "$BUILD" cluster.expiring MaxAge '"1h"'
check "$BUILD is gone" long_wait no_namespaces "$BUILD"
check "the page says so" browser cleo gone "$SHOP"
no_volumes() { local volume; for volume in $VOLUMES; do absent kubectl get pv "$volume" || return 1; done; }
check "their volumes are gone" long_wait no_volumes
check "the webhook tells the end of $BUILD" long_wait value_is true message "$BUILD" cluster.expired MaxAge null
check "and of $SHOP" long_wait value_is true message "$SHOP" cluster.expired Idle null
check "and of $REVIEW" long_wait value_is true message "$REVIEW" cluster.expired Idle null
check "an application of a deleted cluster does not answer" value_is 404 web -o /dev/null -w '%{http_code}' "https://web--$SHOP.$APPS/"
check "the cluster that somebody has is still there" use cleo "$NOTES"

section "the last credential of ann"
while ((SECONDS < LAST + 610)); do sleep 5; done
check "it has ended after ten minutes" value_is 401 with_last
check "kubectl of ann does not connect" fails_with "exit code 3" kube ann "$NOTES" get nodes
check "cleo still connects" use cleo "$NOTES"
for pod in $(kubectl -n fastcluster get pods -l app.kubernetes.io/name=fastcluster-console -o name); do
  kubectl -n fastcluster logs "$pod" --tail=-1 > "$WORK/log-${pod#pod/}"
done
serving() { grep -l 'audit event' "$WORK"/log-* | grep -c .; }
check "both replicas of the console served the day" value_is 2 serving
section "done"
exit "$FAILED"
