#!/usr/bin/env bash
set -euo pipefail

A=e2e-local
NS=local-e2e
PORTS=()
source "$(dirname "$0")/console-lib.sh"
CONSOLE=http://127.0.0.1:18456
OWN=$(openssl rand -hex 12)
NEXT=$(openssl rand -hex 12)
ANN=ann@example.com

ports() { listening 18456; }
web() {
  ports
  curl -sS --max-time 60 "$@"
}
forward_console() {
  ( while true; do kubectl -n fastcluster port-forward svc/fastcluster-console 18456:80 || true; sleep 0.2; done ) > "$WORK/console.pf" 2>&1 < /dev/null &
  PF_PIDS+=($!)
  eventually grep -q Forwarding "$WORK/console.pf"
}
enter() {
  local who=$1 name=$2 password=$3 new=${4:-}
  [[ -n "${SAME_BROWSER:-}" ]] || rm -f "$WORK/$who.jar"
  touch "$WORK/$who.jar"
  jq -n --arg name "$name" --arg password "$password" --arg new "$new" \
    '{name: $name, password: $password} + (if $new == "" then {} else {newPassword: $new} end)' > "$WORK/enter.json"
  web -X POST -b "$WORK/$who.jar" -c "$WORK/$who.jar" -o "$WORK/body" -w '%{http_code}' -H "Content-Type: application/json" \
    -H "X-FransHub-Request: 1" -H "Origin: $CONSOLE" -d "@$WORK/enter.json" "$CONSOLE/api/v1/sign-in"
}
enters() { local want=$1 got; shift; got=$(enter "$@"); echo "  status $got, want $want"; head -c 400 "$WORK/body"; [[ "$got" == "$want" ]]; }
enters_again() { local SAME_BROWSER=1; enters "$@"; }
enters_not() { local code=$1; shift; enters 403 "$@" && value_is "$code" jq -r .code "$WORK/body"; }
first_password() { kubectl -n fastcluster get secret fastcluster-console-first-administrator -o go-template='{{index .data "password" | base64decode}}'; }
install_chart() {
  helm upgrade --install fastcluster "$ROOT/charts/fastcluster" -n fastcluster --create-namespace -f "$WORK/values.yaml" --wait --timeout 4m
}

echo "== database"
kubectl delete ns "$NS" --ignore-not-found > /dev/null
put kubectl create ns "$NS"
put kubectl create ns fastcluster
put kubectl -n "$NS" create secret generic postgres --from-literal=password="$DATABASE_PASSWORD"
printf %s "postgres://postgres:$DATABASE_PASSWORD@postgres.$NS.svc.cluster.local:5432/postgres?sslmode=disable" |
  put kubectl -n fastcluster create secret generic console-database --from-file=url=/dev/stdin
kubectl -n "$NS" apply -f - > /dev/null <<YAML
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

echo "== chart without an identity provider"
cat > "$WORK/values.yaml" <<YAML
image: {repository: $IMAGE_REPOSITORY, tag: "$IMAGE_TAG"}
console:
  enabled: true
  image: {repository: $CONSOLE_REPOSITORY, tag: "$CONSOLE_TAG"}
  replicas: 2
  publicUrl: $CONSOLE
  signIn: [local]
  database: {existingSecret: console-database}
  access:
    - {subject: "group:payments", role: developer, scopes: [payments]}
  profiles:
    - name: small
      description: Short experiments
      budget: {cpu: "2", memory: 2Gi, storage: 1Gi, pods: 10}
      maxAge: 8h
      storageClasses: [{name: $CLASS, default: true}]
      volumes: Delete
      egress: {internet: false}
  limits:
    clustersPerOwner: 2
    totalPerOwner: {cpu: "8", memory: 16Gi, storage: 10Gi}
    clustersPerTeam: 5
    totalPerTeam: {cpu: "20", memory: 40Gi, storage: 20Gi}
YAML
check "the chart installs" install_chart
FIRST=$(first_password)
check "an upgrade works" install_chart
check "and keeps the first password" value_is "$FIRST" first_password
forward_console
check "the console offers local accounts only" eventually field_is "true false" '"\(.local) \(.oidc)"' nobody GET /api/v1/sign-in-help

echo "== first administrator"
check "a wrong password is refused" enters_not wrong_password admin admin "$OWN"
check "an unknown name gets the same answer" enters_not wrong_password admin nobody "$OWN"
check "the first password alone is not enough" enters_not password_change_required admin admin "$FIRST"
check "with a new one the administrator is in" enters 204 admin admin "$FIRST" "$OWN"
check "with the role admin" field_is admin '.globalRoles | join(" ")' admin GET /api/v1/me
check "the first password is over" enters_not wrong_password other admin "$FIRST"

echo "== a person"
check "the administrator adds ann" answers 201 admin POST /api/v1/people "{\"name\":\"$ANN\",\"groups\":[\"payments\"]}"
ONCE=$(jq -r .password "$WORK/body")
check "ann signs in with an own password" enters 204 ann "$ANN" "$ONCE" "$OWN"
check "ann is no administrator" refused 403 forbidden ann GET /api/v1/people
check "ann changes the password" answers 204 ann POST /api/v1/password "{\"password\":\"$OWN\",\"newPassword\":\"$NEXT\"}"
check "and signs in with it" enters 204 ann "$ANN" "$NEXT"
check "ann signs the program in" login ann
check "and creates a cluster" as ann fastcluster create "$A" --team payments --wait
check "the cluster belongs to ann" value_is "User $ANN" kubectl get virtualcluster "$A" -o jsonpath='{.spec.owner.kind} {.spec.owner.name}'
check "kubectl gets a credential" as ann fastcluster credential "$A"

echo "== a blocked sign-in"
for _ in 1 2 3 4 5; do enters_not wrong_password new "$ANN" "$OWN" > /dev/null; done
check "after 5 failed attempts the right password gets the same answer" enters_not wrong_password new "$ANN" "$NEXT"
check "the browser of ann signs in" enters_again 204 ann "$ANN" "$NEXT"
check "the administrator sees it" field_is "1 false" ".items[] | select(.name == \"$ANN\") | .local.blocked[0] | \"\(.step) \(.knownBrowser)\"" admin GET /api/v1/people
check "the administrator unlocks it" answers 204 admin POST "/api/v1/people/$ANN/unlock"
check "ann signs in from a new browser" enters 204 new "$ANN" "$NEXT"
for _ in 1 2 3 4 5; do enters_not wrong_password new2 admin "$NEXT" > /dev/null; done
check "the sign-in of the administrator is blocked" enters_not wrong_password new2 admin "$OWN"
check "an operator unlocks it" kubectl -n fastcluster exec deploy/fastcluster-console -- /fastcluster-console unlock admin
check "the administrator signs in again" enters 204 new2 admin "$OWN"

echo "== the end of the access"
check "the last administrator stays" refused 409 last_administrator admin POST /api/v1/people/admin/disable
check "the administrator disables ann" answers 200 admin POST "/api/v1/people/$ANN/disable"
check "the session is over" refused 401 unauthorized ann GET /api/v1/me
check "the program is out" eventually exits 3 as ann fastcluster list
check "ann cannot sign in" enters_not wrong_password ann "$ANN" "$NEXT"
check "the cluster stays" value_is "$ANN" kubectl get virtualcluster "$A" -o jsonpath='{.spec.owner.name}'
check "the account cannot be deleted before the hand-over" refused 409 clusters_owned admin DELETE "/api/v1/people/$ANN/account"
check "the team gets the cluster" answers 200 admin PUT "/api/v1/clusters/$A/owner" '{"kind":"Team"}'
check "then the account goes" answers 204 admin DELETE "/api/v1/people/$ANN/account"
RESET=$(kubectl -n fastcluster exec deploy/fastcluster-console -- /fastcluster-console reset-password admin 2> /dev/null | tail -n 1)
check "an operator resets the password of the administrator" enters 204 admin admin "$RESET" "$OWN"
check "every change is recorded" field_is true \
  '[.items[].action] | contains(["account.create", "account.change_password", "account.disable", "account.delete", "account.reset_password"])' \
  admin GET "/api/v1/audit?action=account.*&limit=200"
kubectl -n fastcluster logs -l app.kubernetes.io/name=fastcluster-console --tail=-1 > "$WORK/log"
check "the log has the events" grep -q account.create "$WORK/log"
check "and no password" refute grep -qF -e "$FIRST" -e "$ONCE" -e "$OWN" -e "$NEXT" -e "$RESET" -e "$DATABASE_PASSWORD" "$WORK/log"

kubectl delete virtualcluster "$A" --wait=true > /dev/null
kubectl delete ns "$NS" --wait=false > /dev/null
exit "$FAILED"
