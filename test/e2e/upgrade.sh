#!/usr/bin/env bash
set -euo pipefail

FROM=${FROM:-0.1.0}
CHART=oci://ghcr.io/frans-hub-io/charts/fastcluster
RELEASE=https://github.com/frans-hub-io/fastcluster/releases/download/v$FROM
CLUSTERS=(first second)
NS=upgrade
PEOPLE=(ann:payments ada:platform)
PORTS=(18452 18453)

OLD=$(mktemp -d)
trap 'rm -rf "$OLD"' EXIT
case $(uname -m) in aarch64 | arm64) ARCH=arm64 ;; *) ARCH=amd64 ;; esac
ARCHIVE=fastcluster_${FROM}_linux_$ARCH.tar.gz
curl -fsSL --retry 5 --retry-all-errors -o "$OLD/$ARCHIVE" "$RELEASE/$ARCHIVE" -o "$OLD/SHA256SUMS" "$RELEASE/SHA256SUMS"
(cd "$OLD" && grep -F "  $ARCHIVE" SHA256SUMS | sha256sum -c)
tar -xzf "$OLD/$ARCHIVE" -C "$OLD"
PROGRAM=$OLD/fastcluster
source "$(dirname "$0")/console-lib.sh"
rm -rf "$OLD"

START=$SECONDS
section() { echo "== $1 ($((SECONDS - START)) s)"; }
kube() { local name=$1; shift; as ann kubectl --context "fastcluster-$name" "$@"; }
connect() { as ann fastcluster kubeconfig "$1" && kube "$1" get nodes; }
page() { ports; curl -sS --max-time 10 --cacert "$WORK/ca.crt" --proxy http://127.0.0.1:18455 "https://web--$1.$APPS/${2:-}"; }
deploy() {
  sed "s/demo/$1/g" "$ROOT/examples/application.yaml" > "$WORK/$1.yaml"
  eventually kube "$1" apply -f "$WORK/$1.yaml" || return 1
  kube "$1" rollout status deploy/web --timeout=180s
}
keep_data() { kube "$1" exec deploy/web -- sh -c "echo 'data of $1' > /usr/share/nginx/html/kept"; }
workloads() { kubectl -n "vc-$1" get pods -o json | jq -r '.items[] | "\(.metadata.name) \(.metadata.uid) \([.status.containerStatuses[].restartCount] | add) \(.spec.nodeName)"' | sort; }
volumes() { kubectl get pvc -A -o json | jq -r --arg a "vc-$1" '.items[] | select(.metadata.namespace == $a or .metadata.namespace == $a + "-system") | "\(.metadata.name) \(.metadata.uid) \(.spec.volumeName)"' | sort; }
same() { local what=$1 name=$2; "$what" "$name" > "$WORK/now"; cat "$WORK/$what-$name"; [[ -s "$WORK/now" ]] && diff "$WORK/$what-$name" "$WORK/now"; }
versions() { kubectl -n "vc-$1-system" get sts,deploy -o json | jq -r '.items[] | "\(.metadata.name) \(.metadata.generation)"' | sort | paste -sd ' '; }
syncer_image() { value_is "$IMAGE_REPOSITORY:$IMAGE_TAG" kubectl -n "vc-$1-system" get deploy syncer -o jsonpath='{.spec.template.spec.containers[0].image}'; }
in_order() {
  kubectl get vc -o wide
  kubectl get vc -o json | jq -e --argjson n "${#CLUSTERS[@]}" '[.items[] | .metadata.generation as $g | .status.conditions | map({(.type): "\(.status) \((.observedGeneration // $g) == $g)"}) | add
    | select(.Ready == "True true" and .ControlPlaneCurrent == "True true" and .SyncPaused == "False true")] | length == $n'
}
console_runs() {
  kubectl -n fastcluster get pods -l app.kubernetes.io/name=fastcluster-console -o json | tee "$WORK/console.json" |
    jq -r '.items[] | "  \(.metadata.name) \(.spec.containers[0].image) \([.status.containerStatuses[]? | "\(.ready) \(.restartCount)"])"'
  jq -e --arg image "$1" '.items | length == 2 and all(.[]; .spec.containers[0].image == $image and all(.status.containerStatuses[]; .ready and .restartCount == 0))' "$WORK/console.json"
}
issue() {
  local file=$WORK/home/ann/.cache/fastcluster/credentials.json
  jq 'del(.credentials)' "$file" > "$WORK/logins" && cat "$WORK/logins" > "$file"
  as ann fastcluster credential "$1" > "$WORK/credential" || return 1
  jq -r .status.token "$WORK/credential" | cut -d. -f2 | tr '_-' '/+' | jq -Rr '. + "=" * ((4 - length % 4) % 4) | @base64d | fromjson | .iat // .nbf'
}
issued_since() { local at; at=$(issue "$2") && echo "  issued at $at, want at least $1" && ((at >= $1)); }

section "a host with a Gateway"
HOST_ONLY=1 "$ROOT/test/e2e/setup.sh"
kind load docker-image --name "$CLUSTER" "$IMAGE_REPOSITORY:$IMAGE_TAG" "$CONSOLE_REPOSITORY:$CONSOLE_TAG"
gateway_host
identity_provider

section "version $FROM"
cat > "$WORK/values.yaml" <<YAML
hostCIDRs: [10.244.0.0/16]
apiGateway: {listener: gateway/shared/api, domain: $APIS, pods: gateway/app.kubernetes.io/name=traefik}
appGateway: {listener: gateway/shared/apps, domain: $APPS, pods: gateway/app.kubernetes.io/name=traefik}
console:
  enabled: true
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
  access:
    - {subject: "group:payments", role: developer, scopes: [payments]}
    - {subject: "group:platform", role: admin, global: true}
  profiles:
    - name: small
      description: Short experiments
      budget: {cpu: "1", memory: 1Gi, storage: 1Gi, pods: 10}
      maxAge: 5d
      storageClasses: [{name: $CLASS, default: true}]
      egress: {internet: true}
      routing: {gateway: Shared}
  limits:
    clustersPerOwner: 3
    totalPerOwner: {cpu: "4", memory: 8Gi, storage: 10Gi}
    clustersPerTeam: 5
    totalPerTeam: {cpu: "10", memory: 20Gi, storage: 20Gi}
YAML
check "the published chart installs" helm upgrade --install fastcluster "$CHART" --version "$FROM" -n fastcluster -f "$WORK/values.yaml" --wait --timeout 6m
kubectl apply -f "$ROOT/examples/gateway-egress.yaml" -f "$ROOT/examples/console-ingress.yaml" > /dev/null
forward gateway gateway gateway-traefik 18452
forward idp "$NS" idp 18453
proxy console.example.com:443=18452 "*.$APPS:443=18452" "*.$APIS:443=18452" "$IDP:443=18453"
check "the console answers at its address" eventually answers 200 nobody GET /
check "ann signs in" value_is "$CONSOLE/" sign_in ann "$PASSWORD"
check "ada signs in" value_is "$CONSOLE/" sign_in ada "$PASSWORD"
check "ann signs the program in" login ann
check "the program is the published one" as ann sh -c "fastcluster version | grep -E '^fastcluster $FROM '"
check "ann creates a token" answers 201 ann POST /api/v1/tokens '{"name":"agent","permissions":["clusters:read"],"expiresInDays":1}'
TOKEN=$(jq -r .token "$WORK/body")
for name in "${CLUSTERS[@]}"; do
  check "ann creates $name" as ann fastcluster create "$name" --team payments
done
for name in "${CLUSTERS[@]}"; do
  check "kubectl connects to $name" long_wait connect "$name"
  check "an application with a volume and a route runs in $name" deploy "$name"
  check "it answers" eventually value_is "hello from $name" page "$name"
  check "it has data" keep_data "$name"
done
check "every cluster is in order" long_wait in_order
[[ "$FAILED" == 0 ]] || exit 1
for name in "${CLUSTERS[@]}"; do
  workloads "$name" > "$WORK/workloads-$name"
  volumes "$name" > "$WORK/volumes-$name"
  echo "  $name: $(versions "$name")"
done
OPERATOR_BEFORE=$(kubectl -n fastcluster get deploy fastcluster-operator -o jsonpath='{.spec.template.spec.containers[0].image}')
echo "  $OPERATOR_BEFORE"

section "the upgrade"
( while true; do page first kept || echo missed; sleep 1; done ) > "$WORK/answers" 2>&1 < /dev/null &
PF_PIDS+=($!)
SINCE=$(date +%s)
check "the chart of the tree upgrades it" helm upgrade fastcluster "$ROOT/charts/fastcluster" -n fastcluster -f "$WORK/values.yaml" \
  --set image.repository="$IMAGE_REPOSITORY",image.tag="$IMAGE_TAG" --set console.image.repository="$CONSOLE_REPOSITORY",console.image.tag="$CONSOLE_TAG" --wait --timeout 6m
for name in "${CLUSTERS[@]}"; do
  check "$name gets the new syncer" long_wait syncer_image "$name"
done
[[ -z "${BREAK:-}" ]] || kubectl -n vc-first delete pod --all --wait=true
check "every cluster is current, ready and not paused" long_wait in_order
kubectl get vc -o wide
echo "  after $(($(date +%s) - SINCE)) s"
settled() { for name in "${CLUSTERS[@]}"; do echo "$name: $(versions "$name")"; done; }
settled | tee "$WORK/settled" | sed 's/^/  /'

section "what ann had"
for name in "${CLUSTERS[@]}"; do
  check "the Pods of $name are the same and did not restart" same workloads "$name"
  check "so are its volumes" same volumes "$name"
  check "its application answers" eventually value_is "hello from $name" page "$name"
  check "with its data" value_is "data of $name" page "$name" kept
done
outage() { sort "$WORK/answers" | uniq -c; [[ $(grep -c '^data of first$' "$WORK/answers") -ge 10 ]] && ! grep -v '^data of first$' "$WORK/answers" | grep -q .; }
check "the application answered all the time" outage
check "the new console runs on the old database" eventually console_runs "$CONSOLE_REPOSITORY:$CONSOLE_TAG"
check "the browser is still signed in" answers 200 ann GET /api/v1/me
check "the console has the clusters" field_is "first second" '[.items[].name] | sort | join(" ")' ann GET /api/v1/clusters
check "the token still works" field_is "first second" '[.items[].name] | sort | join(" ")' token GET /api/v1/clusters
check "the audit log goes back before the upgrade" field_is true "any(.items[]; .action == \"cluster.create\" and (.at | sub(\"\\\\.[0-9]+\"; \"\") | sub(\"\\\\+00:00\"; \"Z\") | fromdateiso8601) < $SINCE)" ada GET "/api/v1/audit?limit=200"

section "the program $FROM"
for name in "${CLUSTERS[@]}"; do
  check "it gets a new credential for $name" issued_since "$SINCE" "$name"
  check "and kubectl connects" eventually kube "$name" get nodes
done
check "it creates a cluster" as ann fastcluster create third --team payments --wait
check "and deletes it" as ann fastcluster delete third --yes
check "nothing is left of it" long_wait no_namespaces third

section "life goes on"
check "the application starts again on the old volume" kube first rollout restart deploy/web
check "it runs" kube first rollout status deploy/web --timeout=180s
check "it has a new Pod" refute same workloads first
check "and the old data" eventually value_is "data of first" page first kept
settled > "$WORK/later"
check "no control plane was changed again" diff "$WORK/settled" "$WORK/later"
section "done"
exit "$FAILED"
