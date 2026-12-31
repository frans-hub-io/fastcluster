#!/usr/bin/env bash
set -euo pipefail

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
CLASS=${STORAGE_CLASS:-standard}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
PROGRAM=${PROGRAM:-$ROOT/console/target/cli/fastcluster}
A=e2e-web
B=e2e-agent
C=e2e-loose
NS=console-e2e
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
refute() { ! "$@"; }
eventually() { local i; for i in $(seq 1 60); do "$@" && return 0; sleep 1; done; "$@"; }
long_wait() { local i; for i in $(seq 1 300); do "$@" && return 0; sleep 1; done; "$@"; }
value_is() { local want=$1 got; shift; got=$("$@"); echo "  got '$got', want '$want'"; [[ "$got" == "$want" ]]; }
kubectl() { command kubectl --context "$CONTEXT" "$@"; }
forward() {
  local name=$1 namespace=$2 service=$3 port=$4
  ( while true; do kubectl -n "$namespace" port-forward "svc/$service" "$port:443" || true; sleep 0.2; done ) > "$WORK/$name.pf" 2>&1 < /dev/null &
  PF_PIDS+=($!)
  eventually grep -q Forwarding "$WORK/$name.pf"
}
listening() { local i; for i in $(seq 1 100); do grep -qi "0100007F:$(printf %04X "$1") 00000000:0000 0A" /proc/net/tcp && return 0; sleep 0.1; done; }

web() {
  listening 18452
  listening 18453
  curl -sS --max-time 60 --cacert "$WORK/ca.crt" --connect-to "console.example.com:443:127.0.0.1:18452" --connect-to "$IDP:443:127.0.0.1:18453" "$@"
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
  listening 18452
  env -u FC_TOKEN -u FC_TOKEN_FILE -u FC_CONSOLE -u XDG_CACHE_HOME HOME="$WORK/home/$who" PATH="$WORK/bin:$PATH" KUBECONFIG="$WORK/$who.kubeconfig" \
    SSL_CERT_FILE="$WORK/ca.crt" HTTPS_PROXY=http://127.0.0.1:18455 "${vars[@]}" "$@"
}
inside() { local who=$1; shift; listening 18454; as "$who" kubectl --server https://127.0.0.1:18454 --tls-server-name localhost "$@"; }
va() { inside ann "$@"; }
exits() { local want=$1 got=0; shift; "$@" || got=$?; echo "  exit code $got, want $want"; [[ "$got" == "$want" ]]; }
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

echo "== identity provider, database and proxy"
PASSWORD=password
SECRET=$(openssl rand -hex 24)
DATABASE_PASSWORD=$(openssl rand -hex 24)
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=e2e" -keyout "$WORK/ca.key" -out "$WORK/ca.crt" \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign" 2> /dev/null
openssl req -newkey rsa:2048 -nodes -subj "/CN=console.example.com" -keyout "$WORK/tls.key" -out "$WORK/tls.csr" 2> /dev/null
openssl x509 -req -in "$WORK/tls.csr" -CA "$WORK/ca.crt" -CAkey "$WORK/ca.key" -CAcreateserial -days 2 -out "$WORK/tls.crt" \
  -extfile <(printf 'basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\nsubjectAltName=DNS:console.example.com,DNS:%s\n' "$IDP") 2> /dev/null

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
$(person ann payments; person ben shipping; person lea payments-leads; person ada platform)
YAML
cat > "$WORK/proxy.conf" <<'CONF'
server {
  listen 8443 ssl;
  server_name console.example.com;
  ssl_certificate /tls/tls.crt;
  ssl_certificate_key /tls/tls.key;
  location / {
    proxy_pass http://fastcluster-console.fastcluster.svc.cluster.local;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  }
}
CONF
put() { "$@" --dry-run=client -o yaml | kubectl apply -f - > /dev/null; }
kubectl delete ns "$NS" --ignore-not-found > /dev/null
put kubectl create ns "$NS"
put kubectl create ns fastcluster
put kubectl -n "$NS" create secret generic tls --from-file=tls.crt="$WORK/tls.crt" --from-file=tls.key="$WORK/tls.key"
put kubectl -n "$NS" create secret generic idp --from-file=config.yaml="$WORK/dex.yaml"
put kubectl -n "$NS" create secret generic postgres --from-literal=password="$DATABASE_PASSWORD"
put kubectl -n "$NS" create configmap proxy --from-file=default.conf="$WORK/proxy.conf"
put kubectl -n fastcluster create secret generic console-oidc --from-literal=client-secret="$SECRET" --from-file=ca.crt="$WORK/ca.crt"
put kubectl -n fastcluster create secret generic console-database \
  --from-literal=url="postgres://postgres:$DATABASE_PASSWORD@postgres.$NS.svc.cluster.local:5432/postgres"
put kubectl -n fastcluster create secret generic console-webhook --from-literal=key="$(openssl rand -hex 24)" --from-file=ca.crt="$WORK/ca.crt"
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
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: proxy}
spec:
  replicas: 0
  selector: {matchLabels: {app: proxy}}
  template:
    metadata: {labels: {app: proxy}}
    spec:
      containers:
        - name: nginx
          image: $NGINX
          readinessProbe: {tcpSocket: {port: 8443}}
          volumeMounts: [{name: config, mountPath: /etc/nginx/conf.d}, {name: tls, mountPath: /tls}]
      volumes: [{name: config, configMap: {name: proxy}}, {name: tls, secret: {secretName: tls}}]
---
apiVersion: v1
kind: Service
metadata: {name: proxy}
spec: {selector: {app: proxy}, ports: [{port: 443, targetPort: 8443}]}
YAML
check "the database runs" kubectl -n "$NS" rollout status deploy/postgres --timeout=180s
sql() { kubectl -n "$NS" exec deploy/postgres -- psql -U postgres -d "${2:-postgres}" -Atc "$1"; }
sql "create database dex" > /dev/null
kubectl -n "$NS" scale deploy/idp --replicas=1 > /dev/null
check "the identity provider runs" kubectl -n "$NS" rollout status deploy/idp --timeout=180s

echo "== chart"
cat > "$WORK/values.yaml" <<YAML
image: {repository: $IMAGE_REPOSITORY, tag: "$IMAGE_TAG"}
hostCIDRs: [10.244.0.0/16]
appGateway: {listener: gateway/shared/apps, domain: apps.example.com, pods: gateway/app.kubernetes.io/name=traefik}
console:
  enabled: true
  image: {repository: $CONSOLE_REPOSITORY, tag: "$CONSOLE_TAG"}
  replicas: 2
  publicUrl: $CONSOLE
  trustedProxies: [10.244.0.0/16]
  database: {existingSecret: console-database}
  oidc:
    issuer: https://$IDP
    clientId: console
    existingSecret: console-oidc
    caKey: ca.crt
    scopes: [openid, profile, email, groups, offline_access]
  notifications:
    webhook: {url: "https://hooks.$NS.svc.cluster.local/fastcluster", existingSecret: console-webhook, caKey: ca.crt}
  access:
    - {subject: "group:payments", role: developer, scopes: [payments]}
    - {subject: "group:shipping", role: developer, scopes: [shipping]}
    - {subject: "group:payments-leads", role: team-lead, scopes: [payments]}
    - {subject: "group:platform", role: admin, global: true}
  profiles:
    - name: small
      description: Short experiments
      budget: {cpu: "2", memory: 2Gi, storage: 1Gi, pods: 10}
      maxAge: 8h
      idleTimeout: 2h
      storageClasses: [{name: $CLASS, default: true}]
      volumes: Delete
      egress: {internet: false, allow: [{cidr: 203.0.113.0/24, ports: [{protocol: TCP, port: 443}]}]}
      routing: {gateway: Shared}
  limits:
    clustersPerOwner: 2
    totalPerOwner: {cpu: "8", memory: 16Gi, storage: 10Gi}
    clustersPerTeam: 5
    totalPerTeam: {cpu: "20", memory: 40Gi, storage: 20Gi}
YAML
sed '/^      egress:/d' "$WORK/values.yaml" > "$WORK/incomplete.yaml"
unnamed() { { helm template fastcluster "$ROOT/charts/fastcluster" --kube-version 1.37.0 -f "$1" 2>&1 > /dev/null || true; } | grep egress; }
check "a profile without egress is refused by name" unnamed "$WORK/incomplete.yaml"
check "but not the one with it" refute unnamed "$WORK/values.yaml"
check "the chart installs with the console" helm --kube-context "$CONTEXT" upgrade --install fastcluster "$ROOT/charts/fastcluster" \
  -n fastcluster -f "$WORK/values.yaml" --wait --timeout 4m
kubectl -n fastcluster get pods
kubectl -n "$NS" scale deploy/proxy --replicas=1 > /dev/null
check "the proxy runs" kubectl -n "$NS" rollout status deploy/proxy --timeout=180s
forward console "$NS" proxy 18452
forward idp "$NS" idp 18453
python3 "$ROOT/test/e2e/connect.py" 18455 console.example.com:443 18452 > "$WORK/connect.pf" 2>&1 < /dev/null &
PF_PIDS+=($!)
listening 18455

echo "== without a session"
check "the image has the interface" eventually answers 200 nobody GET /
check "it is the built one" grep -q 'src="/assets/' "$WORK/body"
for route in info me profiles clusters "clusters/$A" "clusters/$A/events" tokens usage teams robots people audit; do
  check "GET /api/v1/$route is refused" refused 401 unauthorized nobody GET "/api/v1/$route"
done
check "GET /api/openapi.json is refused" refused 401 unauthorized nobody GET /api/openapi.json
check "creating a cluster is refused" refused 401 unauthorized nobody POST /api/v1/clusters "$(new_cluster "$A" payments)"
check "a kubeconfig is refused" refused 401 unauthorized nobody GET "/api/v1/clusters/$A/kubeconfig"
check "a credential is refused" refused 401 unauthorized nobody POST "/api/v1/clusters/$A/credential"
check "deleting a cluster is refused" refused 401 unauthorized nobody DELETE "/api/v1/clusters/$A"
check "MCP is refused" refused 401 unauthorized nobody POST /mcp '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'

echo "== sign-in"
check "a wrong password does not sign in" refute value_is "$CONSOLE/" sign_in ann wrong
check "and gives no session" refused 401 unauthorized ann GET /api/v1/me
for who in ann ben lea ada; do
  check "$who signs in" value_is "$CONSOLE/" sign_in "$who" "$PASSWORD"
  check "the console knows $who" field_is "$who@example.com session" '"\(.owner) \(.authMethod)"' "$who" GET /api/v1/me
done
check "a developer has the rights of the own team" field_is '["payments"]' '.permissions.scopes | keys | tojson' ann GET /api/v1/me

echo "== create"
check "ann sees the profile" field_is small '.items[].name' ann GET /api/v1/profiles
check "no cluster outside a team" refused 403 forbidden ann POST /api/v1/clusters '{"name":"e2e-none","profile":"small"}'
check "nor in a team of others" refused 404 not_found ann POST /api/v1/clusters "$(new_cluster e2e-none shipping)"
check "ann creates a cluster from the profile" answers 201 ann POST /api/v1/clusters "$(new_cluster "$A" payments)"
check "the server sets the owner" value_is "ann@example.com payments" jq -r '"\(.owner) \(.team)"' "$WORK/body"
lifetime() { kubectl get vc "$A" -o jsonpath='{.spec.lifetime.idleTimeout} {.spec.lifetime.maxAge}'; }
check "the profile sets the lifetime" value_is "2h 8h" lifetime
network() { kubectl get vc "$A" -o json | jq -r '.spec | "\(.egress.internet) \(.egress.allow[0].cidr) \(.egress.allow[0].ports[0].port) \(.routing.gateway)"'; }
check "and the network" value_is "false 203.0.113.0/24 443 Shared" network
check "it becomes ready" long_wait field_is Ready .phase ann GET "/api/v1/clusters/$A"
check "its history has events" eventually field_is true '.items | length > 0' ann GET "/api/v1/clusters/$A/events"

echo "== use"
check "without a sign-in the program says what to do" exits 3 as ann fastcluster kubeconfig "$A" --console "$CONSOLE"
check "ann signs the program in with a code" login ann
check "the token is on the page of ann" field_is "ann@example.com active" '.items[] | "\(.owner) \(.status)"' ann GET /api/v1/tokens
check "ann takes the kubeconfig" eventually as ann fastcluster kubeconfig "$A"
check "it holds no secret" refute grep -Eq 'client-(key|certificate)-data|token:|password' "$WORK/ann.kubeconfig"
check "ann gets a credential" answers 200 ann POST "/api/v1/clusters/$A/credential"
check "no cache keeps it" grep -qi '^cache-control: no-store' "$WORK/headers"
CREDENTIAL=$(jq -r '.token // empty' "$WORK/body")
rm -f "$WORK/body"
active() { kubectl get vc "$A" -o json | jq -e '.metadata.annotations["fastcluster.franshub.io/last-activity"]'; }
check "issuing it is activity" active
check "the operator ends it when nobody uses it" eventually value_is Idle kubectl get vc "$A" -o jsonpath='{.status.expiryReason}'
check "the console says so" field_is "Idle false" '"\(.expiryReason) \(.expiring)"' ann GET "/api/v1/clusters/$A"
kept() { as ann fastcluster keep "$A" 2>&1 | grep "unless somebody uses or keeps it"; }
check "ann keeps it with the program" kept
forward "$A" "vc-$A-system" kube-apiserver 18454
whoami() { inside "$1" auth whoami -o jsonpath='{.status.userInfo.username}'; }
check "kubectl connects as ann" eventually value_is fastcluster:user:ann@example.com whoami ann
check "kubectl reads the nodes" va get nodes
cache() { find "$WORK/home/ann" -type f -exec grep -lE 'fc_|eyJ' {} +; }
check "only one file has a secret" value_is "$WORK/home/ann/.cache/fastcluster/credentials.json" cache
modes() { value_is 600 stat -c %a "$WORK/home/ann/.cache/fastcluster/credentials.json" && value_is 700 stat -c %a "$WORK/home/ann/.cache/fastcluster"; }
check "and only ann can read it" modes
check "ben signs the program in" login ben
cp "$WORK/ann.kubeconfig" "$WORK/ben.kubeconfig"
check "but does not connect with the same file" refute whoami ben
check "the console has no binding in the system namespace" refute kubectl -n "vc-$A-system" get rolebinding console
as_console() { kubectl auth can-i "$@" --as system:serviceaccount:fastcluster:fastcluster-console; }
check "it may read clusters" as_console get virtualclusters.fastcluster.franshub.io
check "but not the certificate of the cluster" refute as_console get secrets/kubeconfig -n "vc-$A-system"
check "nor the signing key" refute as_console get secrets/fastcluster-credential-key -n fastcluster
lease() { kubectl -n fastcluster get lease fastcluster-console -o json | jq -r "$1"; }
fresh() { lease '(.spec.renewTime | sub("\\.[0-9]+"; "") | fromdateiso8601) as $t | (now - $t) < 90' | grep -x true > /dev/null; }
check "the console renews its Lease" eventually fresh
ACQUIRED=$(lease .spec.acquireTime)
workload() {
  va create ns work --dry-run=client -o yaml | va apply -f - && va -n work apply -f - <<YAML
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: data}
spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 100Mi}}}
---
apiVersion: v1
kind: Pod
metadata: {name: tools}
spec:
  terminationGracePeriodSeconds: 1
  containers:
    - name: main
      image: $TOOLS
      args: [pause]
      resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {cpu: 500m, memory: 64Mi}}
      volumeMounts: [{name: data, mountPath: /data}]
  volumes: [{name: data, persistentVolumeClaim: {claimName: data}}]
YAML
}
check "a Pod with a volume is accepted" eventually workload
check "the Pod runs" va -n work wait pod/tools --for=condition=Ready --timeout=180s
check "it answers" eventually value_is written va -n work exec tools -- sh -c 'echo written > /data/file && cat /data/file'
check "a Pod with the network of the host is accepted there" va -n work run onhost --image="$TOOLS" --overrides='{"spec":{"hostNetwork":true}}'
check "the console shows the refused field" long_wait field_is "Pod spec.hostNetwork 1" '.refused[] | "\(.kind) \(.field) \(.count)"' ann GET "/api/v1/clusters/$A"
check "and what to do" field_is true '.refused[0].advice | startswith("Remove it")' ann GET "/api/v1/clusters/$A"
check "it is deleted again" va -n work delete pod onhost --wait=false

echo "== usage"
check "ann reads the own usage" eventually field_is "1 2 500m 100Mi" '"\(.quota.granted.clusters) \(.quota.granted.cpu) \(.quota.used.cpu) \(.quota.used.storage)"' ann GET /api/v1/usage
check "ann sees no names behind the total of the team" field_is "1 null" '"\(.quota.granted.clusters) \(.members)"' ann GET /api/v1/usage?scope=team:payments
check "the lead sees who uses the quota of the team" field_is "ann@example.com 1 500m" '.members[] | "\(.name) \(.granted.clusters) \(.used.cpu)"' lea GET /api/v1/usage?scope=team:payments
check "but not another team" refused 404 not_found lea GET /api/v1/usage?scope=team:shipping
check "nor everybody" refused 404 not_found lea GET /api/v1/usage?scope=all
check "the administrator sees everybody and the host" field_is "true true" '"\([.subjects[].name] | contains(["ann@example.com", "payments", "shipping"])) \(.host.nodes > 0)"' ada GET /api/v1/usage?scope=all

echo "== others"
check "another developer has an empty list" field_is 0 '.items | length' ben GET /api/v1/clusters
check "another developer cannot see it" refused 404 not_found ben GET "/api/v1/clusters/$A"
check "nor its events" refused 404 not_found ben GET "/api/v1/clusters/$A/events"
check "nor its usage" refused 404 not_found ben GET /api/v1/usage?scope=owner:ann@example.com
check "nor the usage of the team" refused 404 not_found ben GET /api/v1/usage?scope=team:payments
check "nor connect to it" refused 404 not_found ben POST "/api/v1/clusters/$A/credential"
check "nor keep it" refused 404 not_found ben POST "/api/v1/clusters/$A/keep"
check "nor delete it" refused 404 not_found ben DELETE "/api/v1/clusters/$A"
check "nor read the audit log" refused 403 forbidden ben GET /api/v1/audit
check "the lead sees the cluster" field_is "$A false" '"\(.name) \(.own)"' lea GET "/api/v1/clusters/$A"
check "but cannot take its kubeconfig" refused 403 forbidden lea POST "/api/v1/clusters/$A/credential"
check "nor can the administrator" refused 403 forbidden ada POST "/api/v1/clusters/$A/credential"
check "a request without the header of the interface changes nothing" value_is 403 \
  web -X DELETE -b "$WORK/ann.jar" -o /dev/null -w '%{http_code}' "$CONSOLE/api/v1/clusters/$A"
check "the cluster is still there" field_is "Ready false" '"\(.phase) \(.deleting)"' ann GET "/api/v1/clusters/$A"

echo "== API token"
check "ann creates a token without the right to connect" answers 201 ann POST /api/v1/tokens \
  '{"name":"agent","permissions":["clusters:read","clusters:create","clusters:delete"],"expiresInDays":1}'
TOKEN=$(jq -r .token "$WORK/body")
TOKEN_ID=$(jq -r .info.id "$WORK/body")
rm -f "$WORK/body"
check "it reads over REST" field_is "$A" '.items[].name' token GET /api/v1/clusters
check "it cannot take the kubeconfig" refused 403 forbidden token POST "/api/v1/clusters/$A/credential"
check "it cannot create tokens" refused 403 forbidden token POST /api/v1/tokens '{"name":"more","permissions":["clusters:read"]}'
initialize() { rpc token initialize '{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}' > /dev/null; value_is fastcluster jq -r .result.serverInfo.name "$WORK/body"; }
check "it opens MCP" initialize
tools() { rpc token tools/list '{}' > /dev/null; value_is 10 jq -r '.result.tools | length' "$WORK/body"; }
check "MCP lists the tools" tools
check "MCP reads the cluster" tool_is Ready .result.structuredContent.cluster.phase get_cluster "{\"name\":\"$A\"}"
check "MCP gives no kubeconfig" tool_is forbidden .error.data.code get_kubeconfig "{\"name\":\"$A\"}"
check "MCP creates the second cluster" tool_is "$B ann@example.com" '.result.structuredContent | "\(.name) \(.owner)"' create_cluster "$(new_cluster "$B" payments)"

echo "== limit"
check "the third cluster is refused" refused 409 limit_exceeded ann POST /api/v1/clusters "$(new_cluster e2e-third payments)"
check "the refusal names the limit" value_is "clusters owner:ann@example.com" jq -r '"\(.details.limit) \(.details.of)"' "$WORK/body"
check "over MCP too" tool_is limit_exceeded .error.data.code create_cluster "$(new_cluster e2e-third payments)"
check "no cluster was created" refute kubectl get vc e2e-third
check "MCP deletes only with the name repeated" tool_is confirmation_mismatch .error.data.code delete_cluster "{\"name\":\"$B\",\"confirm\":\"$A\"}"
check "MCP deletes the second cluster" tool_is true .result.structuredContent.deleting delete_cluster "{\"name\":\"$B\",\"confirm\":\"$B\"}"

echo "== revoke"
check "another developer cannot revoke the token" refused 404 not_found ben DELETE "/api/v1/tokens/$TOKEN_ID"
check "ann revokes it" answers 204 ann DELETE "/api/v1/tokens/$TOKEN_ID"
revoked() { local i; for i in $(seq 1 10); do refused 401 unauthorized token GET /api/v1/clusters || return 1; done; }
check "REST refuses it on every replica" eventually revoked
check "MCP refuses it" refused 401 unauthorized token POST /mcp '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'

echo "== team and robot"
owner_is() { local want=$1; shift; field_is "$want" '"\(.ownerKind) \(.owner) \(.team)"' "$@"; }
check "ann hands the cluster over to the team" owner_is "Team payments payments" ann PUT "/api/v1/clusters/$A/owner" '{"kind":"Team"}'
check "and still connects" answers 200 ann POST "/api/v1/clusters/$A/credential"
rm -f "$WORK/body"
check "it cannot leave the team" refused 400 bad_request ada PUT "/api/v1/clusters/$A/owner" '{"kind":"Team","name":"shipping"}'
check "the administrator creates a cluster without a team" answers 201 ada POST /api/v1/clusters "{\"name\":\"$C\",\"profile\":\"small\"}"
check "and gives it to a team" owner_is "Team payments payments" ada PUT "/api/v1/clusters/$C/owner" '{"kind":"Team","name":"payments"}'
check "a developer creates no robot" refused 403 forbidden ann POST /api/v1/robots '{"team":"payments","name":"ci"}'
check "the lead creates a robot" answers 201 lea POST /api/v1/robots '{"team":"payments","name":"ci"}'
check "but gives it no right that the lead does not have" refused 403 forbidden lea POST /api/v1/robots/payments/ci/tokens \
  '{"name":"job","permissions":["clusters:read","clusters:connect"],"expiresInDays":1}'
check "the administrator creates its token" answers 201 ada POST /api/v1/robots/payments/ci/tokens \
  '{"name":"job","permissions":["clusters:read","clusters:create","clusters:delete","clusters:connect"],"expiresInDays":1}'
TOKEN=$(jq -r .token "$WORK/body")
rm -f "$WORK/body"
check "the robot does not see the cluster of its team" refused 404 not_found token GET "/api/v1/clusters/$A"
check "nor over MCP" tool_is not_found .error.data.code get_cluster "{\"name\":\"$A\"}"
check "nor delete it" refused 404 not_found token DELETE "/api/v1/clusters/$A"
check "the lead gives it a cluster" owner_is "Robot ci payments" lea PUT "/api/v1/clusters/$C/owner" '{"kind":"Robot","name":"ci"}'
check "the robot gets a credential for it" answers 200 token POST "/api/v1/clusters/$C/credential"
check "a token without FC_CONSOLE goes nowhere" exits 2 as token env -u FC_CONSOLE fastcluster kubeconfig "$C" --console "$CONSOLE"
check "with only FC_TOKEN and FC_CONSOLE the program takes the kubeconfig" long_wait as token fastcluster kubeconfig "$C"
forward "$C" "vc-$C-system" kube-apiserver 18456
robot_nodes() { listening 18456; as token kubectl --server https://127.0.0.1:18456 --tls-server-name localhost get nodes; }
check "and kubectl reads the nodes" eventually robot_nodes
check "the token is in no file" refute grep -rqF -e "$TOKEN" "$WORK/home/token" "$WORK/token.kubeconfig"
check "that one the robot deletes" as token fastcluster delete "$C" --yes
check "the lead deletes the robot" answers 204 lea DELETE /api/v1/robots/payments/ci
check "its token ends on every replica" revoked

echo "== delete"
volumes() { kubectl get pv -o jsonpath='{range .items[*]}{.spec.claimRef.namespace}{" "}{.metadata.name}{"\n"}{end}' | awk -v a="vc-$A" -v b="vc-$A-system" '$1 == a || $1 == b {print $2}'; }
volume_count() { volumes | grep -c .; }
check "the cluster has a volume for its database and one for the Pod" value_is 2 volume_count
VOLUMES=$(volumes)
check "ann deletes the cluster" answers 202 ann DELETE "/api/v1/clusters/$A"
for name in "$A" "$B" "$C"; do
  check "$name is gone" long_wait refused 404 not_found ann GET "/api/v1/clusters/$name"
  no_namespaces() { ! kubectl get ns "vc-$name" && ! kubectl get ns "vc-$name-system"; }
  check "so are its namespaces" long_wait no_namespaces
done
for volume in $VOLUMES; do
  check "volume $volume is gone" long_wait refute kubectl get pv "$volume"
done
check "nothing counts against ann" eventually field_is 0 .quota.granted.clusters ann GET /api/v1/usage

echo "== name of a deleted cluster"
check "another owner does not get it" refused 409 name_taken ben POST /api/v1/clusters "$(new_cluster "$B" shipping)"
check "the refusal says when it is free" jq -e '.details.freeAt | fromdateiso8601 - now | . > 6.9 * 86400 and . < 7.1 * 86400' "$WORK/body"
check "and not whose it was" refute grep -q ann "$WORK/body"
again() { local i; for i in $(seq 1 6); do refused 409 name_taken ben POST /api/v1/clusters "$(new_cluster "$B" shipping)" || return 1; done; }
check "on every replica" again
check "no cluster was created" refute kubectl get vc "$B"
check "ann cannot free a name" refused 403 forbidden ann DELETE "/api/v1/names/$B"
check "the administrator sees the last owner" long_wait field_is ann@example.com ".items[] | select(.name == \"$A\").owner" ada GET /api/v1/names
check "and frees the name" answers 204 ada DELETE "/api/v1/names/$A"
check "it is recorded" field_is "$A" '.items[0].cluster' ada GET /api/v1/audit?action=cluster.name.free
check "the same owner gets the other one" answers 201 ann POST /api/v1/clusters "$(new_cluster "$B" payments)"
check "and deletes it" answers 202 ann DELETE "/api/v1/clusters/$B"
check "it is gone again" long_wait refused 404 not_found ann GET "/api/v1/clusters/$B"

echo "== end of the sign-in"
LOGIN=$(jq -r '.logins[].token' "$WORK/home/ann/.cache/fastcluster/credentials.json")
check "ann signs the program out" as ann fastcluster logout
check "nothing is left of it" refute cache
check "the console has ended the token" field_is 0 '[.items[] | select(.status == "active")] | length' ann GET /api/v1/tokens
check "ending the access of ben" answers 200 ada DELETE /api/v1/people/ben@example.com/access
check "ends the sign-in of the program" eventually exits 3 as ben fastcluster keep "$A"
check "ben signs in again" value_is "$CONSOLE/" sign_in ben "$PASSWORD"

echo "== audit"
recorded() { field_is "$1" "[.items[] | select(.action == \"$2\") | .principal] | unique | join(\" \")" ada GET "/api/v1/audit?cluster=$A&limit=200"; }
for action in cluster.create credential.issue cluster.delete; do
  check "$action is recorded with its person" recorded ann@example.com "$action"
done
check "refusals are recorded" field_is true '[.items[] | select(.action | endswith(".denied")) | .principal] | contains(["ben@example.com", "lea@example.com"])' ada GET "/api/v1/audit?cluster=$A&limit=200"
check "with the address in front of the proxy" field_is 127.0.0.1 '[.items[].detail.clientAddress] | unique | join(" ")' ada GET "/api/v1/audit?cluster=$A&limit=200"
echo "== confirmation by the identity provider"
aged() { sql "update console_people set confirmed_at = now() - interval '61 minutes', tried_at = null where name = '$1@example.com'"; }
REFRESH=$(sql "select refresh_token from console_people where name = 'ann@example.com'")
aged ann > /dev/null
check "the provider confirms ann again" answers 200 ann GET /api/v1/me
check "with the groups of now" value_is "payments true" sql "select array_to_string(groups, ',') || ' ' || (confirmed_at > now() - interval '1 minute') from console_people where name = 'ann@example.com'"
check "the provider forgets the sign-in of ben" value_is "DELETE 1" sql "delete from refresh_token where claims_email = 'ben@example.com'" dex
aged ben > /dev/null
check "a person whom it no longer confirms is out" eventually refused 401 sign_in_again ben GET /api/v1/me
check "the Lease had no gap" value_is "$ACQUIRED" lease .spec.acquireTime
console_pods() { kubectl -n fastcluster get pods -l app.kubernetes.io/name=fastcluster-console -o name; }
for pod in $(console_pods); do
  kubectl -n fastcluster logs "$pod" --tail=-1 > "$WORK/log-${pod#pod/}"
done
cat "$WORK"/log-* > "$WORK/log"
serving() { grep -l 'audit event' "$WORK"/log-* | grep -c .; }
check "both replicas served requests" value_is 2 serving
check "the log has the events" grep -q credential.issue "$WORK/log"
check "and no secret" refute grep -qF -e "$TOKEN" -e "${LOGIN:-missing}" -e "${CREDENTIAL:-missing}" -e "${REFRESH:-missing}" -e "$SECRET" -e "$DATABASE_PASSWORD" "$WORK/log"

echo "== sign-out"
check "ann signs out" answers 200 ann POST /auth/logout
check "the session is over" refused 401 unauthorized ann GET /api/v1/me

kubectl delete ns "$NS" --wait=false > /dev/null
exit "$FAILED"
