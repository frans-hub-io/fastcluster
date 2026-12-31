#!/usr/bin/env bash
CLUSTER=${CLUSTER:-fastcluster-dev}
CONTEXT=${KUBE_CONTEXT:-kind-$CLUSTER}
IMAGE_REPOSITORY=${IMAGE_REPOSITORY:-franshub/fastcluster}
IMAGE_TAG=${IMAGE_TAG:-dev}
CONSOLE_REPOSITORY=${CONSOLE_REPOSITORY:-franshub/fastcluster-console}
CONSOLE_TAG=${CONSOLE_TAG:-dev}
DEX=${DEX_IMAGE:-docker.io/dexidp/dex:v2.46.1@sha256:65b72ca0f4b0bf6d4ada84ec21da8851782563404ac7b8f926923d27ceced9ab}
POSTGRES=${POSTGRES_IMAGE:-docker.io/library/postgres:18.1-alpine@sha256:aa6eb304ddb6dd26df23d05db4e5cb05af8951cda3e0dc57731b771e0ef4ab29}
NGINX=${PROXY_IMAGE:-docker.io/nginxinc/nginx-unprivileged:1.30.6-alpine-slim@sha256:5d8bb9437d74a600ec5dbf90c035451c724dc33eac8d3a71078f6f8612c345f6}
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
APPS=apps.example.com
APIS=api.example.com
GATEWAY_API_VERSION=v1.7.0
GATEWAY_API_SHA256=4e2602c4cbe1afbc394d86f4ac6522e1a5263b01133bba1e40a6d1a549e753a1
TRAEFIK_CHART=43.3.0
TRAEFIK_TAG=v3.8.2@sha256:941d9c397e4e3a22376d0c7d188c441375f42ff6314330a67ab9ea5a21c32968
CLASS=${STORAGE_CLASS:-standard}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
PROGRAM=${PROGRAM:-$ROOT/console/target/cli/fastcluster}
CONSOLE=https://console.example.com
IDP=idp.$NS.svc.cluster.local
WORK=$(mktemp -d)
mkdir "$WORK/bin"
install -m 0755 "$PROGRAM" "$WORK/bin/fastcluster"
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
refute() { local code=0; "$@" || code=$?; [[ "$code" == 1 ]]; }
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }
long_wait() { local i; for i in $(seq 1 300); do "$@" && return 0; sleep 1; done; "$@"; }
absent() { local out; if out=$("$@" 2>&1); then echo "  still there: $out"; return 1; fi; echo "  $out"; [[ "$out" == *"(NotFound)"* ]]; }
denied() { local answer; answer=$(kubectl auth can-i "$@" 2> /dev/null) || true; echo "  answer: $answer"; [[ "$answer" == no* ]]; }
fails_with() { local want=$1 out; shift; if out=$("$@" 2>&1); then echo "  it worked: $out"; return 1; fi; echo "  $out"; [[ "$out" == *"$want"* ]]; }
value_is() { local want=$1 got; shift; got=$("$@") || [[ -n "$want" && "$want" != 0 ]] || { echo "  the command failed"; return 1; }; echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
kubectl() { command kubectl --context "$CONTEXT" "$@"; }
no_namespaces() { local left; left=$(kubectl get ns "vc-$1" "vc-$1-system" --ignore-not-found -o name) || return 1; echo "  left: $left"; [[ -z "$left" ]]; }
forward() {
  local name=$1 namespace=$2 service=$3 port=$4
  ( while true; do kubectl -n "$namespace" port-forward "svc/$service" "$port:443" || true; sleep 0.2; done ) > "$WORK/$name.pf" 2>&1 < /dev/null &
  PF_PIDS+=($!)
  eventually grep -q Forwarding "$WORK/$name.pf"
}
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }
ports() { local port; for port in "${PORTS[@]}" 18455; do listening "$port"; done; }
proxy() {
  python3 "$ROOT/test/e2e/connect.py" 18455 "$@" > "$WORK/connect.pf" 2>&1 < /dev/null &
  PF_PIDS+=($!)
  listening 18455
}

web() {
  ports
  curl -sS --max-time 60 --cacert "$WORK/ca.crt" --proxy http://127.0.0.1:18455 "$@"
}
sign_in() {
  local who=$1 password=$2 jar=$WORK/$1.jar form
  rm -f "$jar"
  form=$(web -L -b "$jar" -c "$jar" -o /dev/null -w '%{url_effective}' "$CONSOLE/auth/login")
  web -L -b "$jar" -c "$jar" -o /dev/null -w '%{url_effective}' --data-urlencode "login=$who@example.com" --data-urlencode "password=$password" "$form"
}
api() {
  local who=$1 method=$2 path=$3 args=()
  [[ -z "${4:-}" ]] || args=(-H "Content-Type: application/json" -d "$4")
  case $who in
    nobody) ;;
    token) args+=(-H "Authorization: Bearer $TOKEN") ;;
    *) args+=(-b "$WORK/$who.jar" -H "X-FransHub-Request: 1") ;;
  esac
  rm -f "$WORK/body" "$WORK/headers"
  web -X "$method" "${args[@]}" -H "Accept: application/json, text/event-stream" -D "$WORK/headers" -o "$WORK/body" -w '%{http_code}' "$CONSOLE$path"
}
answers() { local want=$1 got; shift; got=$(api "$@"); echo "  status $got, want $want"; head -c 400 "$WORK/body"; [[ "$got" == "$want" ]]; }
field_is() { local want=$1 filter=$2; shift 2; api "$@" > /dev/null; echo "  $(head -c 1000 "$WORK/body")"; value_is "$want" jq -r "$filter" "$WORK/body"; }
refused() { local status=$1 code=$2; shift 2; answers "$status" "$@" && value_is "$code" jq -r .code "$WORK/body"; }
rpc() { api "$1" POST /mcp "$(jq -cn --arg method "$2" --argjson params "$3" '{jsonrpc: "2.0", id: 1, method: $method, params: $params}')"; }
tool_is() {
  local want=$1 filter=$2 tool=$3 arguments=$4
  rpc token tools/call "$(jq -cn --arg name "$tool" --argjson arguments "$arguments" '{name: $name, arguments: $arguments}')" > /dev/null
  echo "  $(head -c 1000 "$WORK/body")"
  value_is "$want" jq -r "$filter" "$WORK/body"
}
new_cluster() { jq -cn --arg name "$1" --arg team "$2" '{name: $name, team: $team, profile: "small"}'; }
as() {
  local who=$1 vars=()
  shift
  [[ "$who" != token ]] || vars=("FC_TOKEN=$TOKEN" "FC_CONSOLE=$CONSOLE")
  mkdir -p "$WORK/home/$who"
  ports
  env -u FC_TOKEN -u FC_TOKEN_FILE -u FC_CONSOLE -u XDG_CACHE_HOME HOME="$WORK/home/$who" PATH="$WORK/bin:$PATH" KUBECONFIG="$WORK/$who.kubeconfig" \
    SSL_CERT_FILE="$WORK/ca.crt" HTTPS_PROXY=http://127.0.0.1:18455 "${vars[@]}" "$@"
}
exits() { local want=$1 got=0; shift; "$@" || got=$?; echo "  exit code $got, want $want"; [[ "$got" == "$want" ]]; }
put() { "$@" --dry-run=client -o yaml | kubectl apply -f - > /dev/null; }

PASSWORD=password
SECRET=$(openssl rand -hex 24)
DATABASE_PASSWORD=$(openssl rand -hex 24)
WEBHOOK_KEY=$(openssl rand -hex 24)
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=e2e" -keyout "$WORK/ca.key" -out "$WORK/ca.crt" \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign" 2> /dev/null
certificate() {
  local name=$1 names
  shift
  names=$(printf ',DNS:%s' "$@")
  openssl req -newkey rsa:2048 -nodes -subj "/CN=$1" -keyout "$WORK/$name.key" -out "$WORK/$name.csr" 2> /dev/null
  openssl x509 -req -in "$WORK/$name.csr" -CA "$WORK/ca.crt" -CAkey "$WORK/ca.key" -CAcreateserial -days 2 -out "$WORK/$name.crt" \
    -extfile <(printf 'basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\nsubjectAltName=%s\n' "${names#,}") 2> /dev/null
}

login() {
  local who=$1 code pid
  as "$who" fastcluster login --console "$CONSOLE" > "$WORK/$who.out" 2> "$WORK/$who.login" < /dev/null &
  pid=$!
  eventually grep -Eq '^    [A-Z]{4}-[A-Z]{4}$' "$WORK/$who.login" || return 1
  code=$(sed -n 's/^    //p' "$WORK/$who.login")
  answers 200 "$who" POST /api/v1/logins/find "{\"code\":\"$code\"}" || return 1
  value_is true jq -r .sameAddress "$WORK/body" || return 1
  answers 204 "$who" POST /api/v1/logins/decide "{\"code\":\"$code\",\"confirm\":true}" || return 1
  wait "$pid" || { cat "$WORK/$who.login"; return 1; }
  grep "as $who@example.com until" "$WORK/$who.login" && [[ ! -s "$WORK/$who.out" ]]
}

gateway_host() {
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
}

person() {
  cat <<YAML
  - email: $1@example.com
    username: $1
    preferredUsername: $1@example.com
    userID: $1
    hash: "\$2a\$10\$2b2cU8CPhOTaGrs1HRQuAueS7JTT5ZHsHSzYiFPm1leZck7Mc8T4W"
    groups: [$2]
YAML
}
dex_config() {
  cat > "$WORK/dex.yaml" <<YAML
issuer: https://$IDP
storage:
  type: postgres
  config: {host: postgres.$NS.svc.cluster.local, port: 5432, database: dex, user: postgres, password: $DATABASE_PASSWORD, ssl: {mode: disable}}
web: {https: "0.0.0.0:5554", tlsCert: /tls/tls.crt, tlsKey: /tls/tls.key}
oauth2: {skipApprovalScreen: true}
enablePasswordDB: true
staticClients:
  - {id: console, name: console, secret: $SECRET, redirectURIs: ["$CONSOLE/auth/callback"]}
staticPasswords:
$(for entry in "${PEOPLE[@]}"; do person "${entry%%:*}" "${entry#*:}"; done)
YAML
}
sql() { kubectl -n "$NS" exec deploy/postgres -- psql -U postgres -d "${2:-postgres}" -Atc "$1"; }
identity_provider() {
  certificate tls console.example.com "$IDP"
  dex_config
  kubectl delete ns "$NS" --ignore-not-found > /dev/null
  put kubectl create ns "$NS"
  put kubectl create ns fastcluster
  put kubectl -n "$NS" create secret generic tls --from-file=tls.crt="$WORK/tls.crt" --from-file=tls.key="$WORK/tls.key"
  put kubectl -n "$NS" create secret generic idp --from-file=config.yaml="$WORK/dex.yaml"
  put kubectl -n "$NS" create secret generic postgres --from-literal=password="$DATABASE_PASSWORD"
  put kubectl -n fastcluster create secret generic console-oidc --from-literal=client-secret="$SECRET" --from-file=ca.crt="$WORK/ca.crt"
  printf %s "postgres://postgres:$DATABASE_PASSWORD@postgres.$NS.svc.cluster.local:5432/postgres?sslmode=disable" |
    put kubectl -n fastcluster create secret generic console-database --from-file=url=/dev/stdin
  put kubectl -n fastcluster create secret generic console-webhook --from-literal=key="$WEBHOOK_KEY" --from-file=ca.crt="$WORK/ca.crt"
  kubectl -n "$NS" apply -f - > /dev/null <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: idp}
spec:
  replicas: 0
  selector: {matchLabels: {app: idp}}
  template:
    metadata: {labels: {app: idp}}
    spec:
      containers:
        - name: dex
          image: $DEX
          command: [dex, serve, /config/config.yaml]
          readinessProbe: {tcpSocket: {port: 5554}}
          volumeMounts: [{name: config, mountPath: /config}, {name: tls, mountPath: /tls}]
      volumes: [{name: config, secret: {secretName: idp}}, {name: tls, secret: {secretName: tls}}]
---
apiVersion: v1
kind: Service
metadata: {name: idp}
spec: {selector: {app: idp}, ports: [{port: 443, targetPort: 5554}]}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres}
spec:
  selector: {matchLabels: {app: postgres}}
  template:
    metadata: {labels: {app: postgres}}
    spec:
      containers:
        - name: postgres
          image: $POSTGRES
          env: [{name: POSTGRES_PASSWORD, valueFrom: {secretKeyRef: {name: postgres, key: password}}}]
          readinessProbe: {exec: {command: [pg_isready, -h, 127.0.0.1, -U, postgres]}}
---
apiVersion: v1
kind: Service
metadata: {name: postgres}
spec: {selector: {app: postgres}, ports: [{port: 5432}]}
YAML
  check "the database runs" kubectl -n "$NS" rollout status deploy/postgres --timeout=180s
  sql "create database dex" > /dev/null
  kubectl -n "$NS" scale deploy/idp --replicas=1 > /dev/null
  check "the identity provider runs" kubectl -n "$NS" rollout status deploy/idp --timeout=180s
}
