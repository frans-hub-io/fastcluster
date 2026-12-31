#!/usr/bin/env bash
set -euo pipefail

NS=install
PEOPLE=(ann:payments ada:platform)
PORTS=(18452 18453)
source "$(dirname "$0")/console-lib.sh"

NAME=demo
CHART=${CHART:?an archive with the chart, or its address and --version}
VERSION=${VERSION:?the version of the chart}
guide() { python3 "$ROOT/.github/scripts/release.py" block "$ROOT/docs/install.md" "$@"; }

echo "== the host"
HOST_ONLY=1 "$ROOT/test/e2e/setup.sh"
if [[ -n "${MIRROR:-}" ]]; then
  docker network connect kind "${MIRROR%:*}"
  for node in $(kind get nodes --name "$CLUSTER"); do
    docker exec -i "$node" sh -c 'mkdir -p /etc/containerd/certs.d/docker.io && cat > /etc/containerd/certs.d/docker.io/hosts.toml' <<TOML
server = "https://registry-1.docker.io"
[host."http://$MIRROR"]
capabilities = ["pull", "resolve"]
TOML
  done
fi
gateway_host
identity_provider

echo "== the guide"
mkdir "$WORK/guide"
guide Values yaml > "$WORK/guide/values.yaml"
cat > "$WORK/guide/here.yaml" <<YAML
hostCIDRs: [10.244.0.0/16]
console:
  trustedProxies: [10.244.0.0/16]
  oidc: {issuer: "https://$IDP", clientId: console, caKey: ca.crt}
YAML
INSTALL=$(guide "Install and check" sh | sed -e ':a' -e '/\\$/N; s/ *\\\n */ /; ta')
[[ "$INSTALL" =~ ^helm\ upgrade\ --install\ fastcluster\ (oci://ghcr\.io/frans-hub-io/charts/fastcluster\ --version\ [0-9][^\ ]*)\  ]] ||
  { echo "the guide does not install the published chart: $INSTALL"; exit 1; }
INSTALL="${INSTALL/"${BASH_REMATCH[1]}"/"$CHART"} -f here.yaml --kube-context $CONTEXT"
echo "  $INSTALL"
install_chart() { (cd "$WORK/guide" && bash -euc "$INSTALL"); }
check "the chart installs" install_chart
kubectl -n fastcluster get pods -o wide
pods() { kubectl -n fastcluster get pods -o json | jq -r '"\(.items | length) \([.items[].status.conditions[] | select(.type == "Ready").status] | unique | join(" "))"'; }
check "the operator and two Pods of the console are ready" value_is "3 True" pods
policies() { kubectl get validatingadmissionpolicies -o name | grep fastcluster; }
check "the policies are there" policies
accepted() { value_is True kubectl -n fastcluster get httproute fastcluster-console -o jsonpath='{.status.parents[0].conditions[?(@.type=="Accepted")].status}'; }
check "the Gateway has accepted the route" eventually accepted
check "the policy for the Gateway applies" kubectl apply -f "$ROOT/examples/gateway-egress.yaml"
check "the policy for the console applies" kubectl apply -f "$ROOT/examples/console-ingress.yaml"
forward gateway gateway gateway-traefik 18452
forward idp "$NS" idp 18453
proxy console.example.com:443=18452 "*.$APPS:443=18452" "*.$APIS:443=18452" "$IDP:443=18453"
check "the console answers at its address" eventually answers 200 nobody GET /
check "with the built interface" grep -q 'src="/assets/' "$WORK/body"
check "an administrator signs in" value_is "$CONSOLE/" sign_in ada "$PASSWORD"
check "the console knows the version" field_is "${VERSION%%-*}" .version ada GET /api/v1/info
check "a developer signs in" value_is "$CONSOLE/" sign_in ann "$PASSWORD"

echo "== the first cluster"
check "the program has a version and a commit" as ann sh -c "fastcluster version | grep -E '^fastcluster ${VERSION%%-*} \(commit [0-9a-f]{40}\)\$'"
check "the program signs in" login ann
check "it creates a cluster for the team" as ann fastcluster create "$NAME" --team payments --wait
[[ "$FAILED" == 0 ]] || exit 1
first() { as ann fastcluster kubeconfig "$NAME" && as ann kubectl get nodes; }
check "kubectl connects" eventually first
condition() { value_is True kubectl get virtualcluster "$NAME" -o jsonpath="{.status.conditions[?(@.type==\"$1\")].status}"; }
for name in Ready RoutingReady EgressApplied; do check "$name" eventually condition "$name"; done
check "an application is deployed" eventually as ann kubectl apply -f "$ROOT/examples/application.yaml"
check "it runs" as ann kubectl rollout status deploy/web --timeout=180s
page() { ports; curl -sS --max-time 10 --cacert "$WORK/ca.crt" --proxy http://127.0.0.1:18455 "https://web--$NAME.$APPS/"; }
check "it answers at its address" eventually value_is "hello from $NAME" page
pinned() {
  local images
  images=$(for namespace in fastcluster "vc-$NAME-system"; do kubectl -n "$namespace" get pods -o json; done |
    jq -r '.items[].spec | (.containers + (.initContainers // []))[].image' | sort -u)
  sed 's/^/  /' <<< "$images"
  [[ $(wc -l <<< "$images") == 6 ]] && ! grep -v '@sha256:[0-9a-f]\{64\}$' <<< "$images"
}
check "all six images have a digest" pinned
check "the cluster is deleted" as ann fastcluster delete "$NAME" --yes
check "nothing is left of it" long_wait no_namespaces "$NAME"
exit "$FAILED"
