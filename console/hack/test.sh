#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
: "${KUBEBUILDER_ASSETS:?directory with etcd and kube-apiserver}"
: "${PG_BIN:?directory with initdb and postgres}"

work=$(mktemp -d "${TEST_TMPDIR:-${TMPDIR:-/tmp}}/fastcluster-console.XXXXXX")
pids=()
cleanup() {
  for ((i = ${#pids[@]} - 1; i >= 0; i--)); do
    kill "${pids[i]}" 2>/dev/null || true
    wait "${pids[i]}" 2>/dev/null || true
  done
  rm -rf "$work"
}
trap cleanup EXIT

port() {
  local p
  while :; do
    p=$(($1 + RANDOM % 3000))
    if ! (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then
      echo "$p"
      return
    fi
  done
}

etcd_port=$(port 20000)
peer_port=$(port 23000)
api_port=$(port 26000)
pg_port=$(port 29000)

"$KUBEBUILDER_ASSETS/etcd" \
  --data-dir "$work/etcd" \
  --listen-client-urls "http://127.0.0.1:$etcd_port" \
  --advertise-client-urls "http://127.0.0.1:$etcd_port" \
  --listen-peer-urls "http://127.0.0.1:$peer_port" \
  --unsafe-no-fsync >"$work/etcd.log" 2>&1 &
pids+=($!)

openssl genrsa -out "$work/sa.key" 2048 2>/dev/null
openssl rsa -in "$work/sa.key" -pubout -out "$work/sa.pub" 2>/dev/null
admin_token=$(openssl rand -hex 24)
console_token=$(openssl rand -hex 24)
cat >"$work/tokens.csv" <<CSV
$admin_token,test-admin,test-admin,"system:masters"
$console_token,console,console
CSV

"$KUBEBUILDER_ASSETS/kube-apiserver" \
  --etcd-servers "http://127.0.0.1:$etcd_port" \
  --bind-address 127.0.0.1 \
  --secure-port "$api_port" \
  --cert-dir "$work/certs" \
  --token-auth-file "$work/tokens.csv" \
  --authorization-mode RBAC \
  --service-account-issuer https://kubernetes.example.com \
  --service-account-key-file "$work/sa.pub" \
  --service-account-signing-key-file "$work/sa.key" \
  --service-cluster-ip-range 198.51.100.0/24 \
  --disable-admission-plugins ServiceAccount >"$work/apiserver.log" 2>&1 &
pids+=($!)

for authority in ca other; do
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=test $authority" -keyout "$work/$authority.key" -out "$work/$authority.crt" 2>/dev/null
done
openssl req -newkey rsa:2048 -nodes -subj "/CN=localhost" -keyout "$work/pg.key" -out "$work/pg.csr" 2>/dev/null
openssl x509 -req -in "$work/pg.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" -set_serial 1 -days 2 \
  -extfile <(printf 'subjectAltName=DNS:localhost\nbasicConstraints=CA:FALSE\n') -out "$work/pg.crt" 2>/dev/null
chmod 600 "$work/pg.key"

LD_LIBRARY_PATH="$PG_BIN/../lib" "$PG_BIN/initdb" -D "$work/pg" -U postgres --auth=trust -E UTF8 --locale=C >"$work/initdb.log" 2>&1
LD_LIBRARY_PATH="$PG_BIN/../lib" "$PG_BIN/postgres" -D "$work/pg" -p "$pg_port" -h 127.0.0.1 -k "$work" \
  -c ssl=on -c ssl_cert_file="$work/pg.crt" -c ssl_key_file="$work/pg.key" \
  -c fsync=off -c max_connections=300 >"$work/postgres.log" 2>&1 &
pids+=($!)

for user in admin console; do
  token_name="${user}_token"
  cat >"$work/$user.kubeconfig" <<YAML
apiVersion: v1
kind: Config
clusters:
  - name: test
    cluster:
      server: https://127.0.0.1:$api_port
      insecure-skip-tls-verify: true
users:
  - name: test
    user:
      token: ${!token_name}
contexts:
  - name: test
    context:
      cluster: test
      user: test
current-context: test
YAML
done

ready=0
for _ in $(seq 1 120); do
  if curl -fsk -H "Authorization: Bearer $admin_token" "https://127.0.0.1:$api_port/readyz" >/dev/null 2>&1 &&
    (exec 3<>"/dev/tcp/127.0.0.1/$pg_port") 2>/dev/null; then
    ready=1
    break
  fi
  sleep 0.5
done
if [ "$ready" != 1 ]; then
  tail -n 20 "$work/apiserver.log" "$work/postgres.log" >&2
  exit 1
fi

export FASTCLUSTER_TEST_ADMIN_KUBECONFIG="$work/admin.kubeconfig"
export FASTCLUSTER_TEST_CONSOLE_KUBECONFIG="$work/console.kubeconfig"
export FASTCLUSTER_TEST_DATABASE_URL="postgres://postgres@127.0.0.1:$pg_port/postgres?sslmode=disable"
export FASTCLUSTER_TEST_DATABASE_CA="$work/ca.crt"
export FASTCLUSTER_TEST_OTHER_CA="$work/other.crt"

cd "$root"
cargo build --locked -p fastcluster
target=$(cargo metadata --locked --format-version 1 --no-deps | sed 's/.*"target_directory":"\([^"]*\)".*/\1/')
export FASTCLUSTER_TEST_PROGRAM="$target/debug/fastcluster"
cargo test "$@"
