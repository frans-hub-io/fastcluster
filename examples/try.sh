#!/usr/bin/env bash
# FastCluster with its console on your own computer, from the published images.
# Needs Docker, kind, Helm and kubectl. Everything is in one kind cluster and only reachable from this computer.
#
#   bash try.sh              installs everything the first time, then opens the console until you press Ctrl+C
#   bash try.sh shell NAME   opens a shell in which kubectl talks to the virtual cluster NAME
#   bash try.sh delete       removes everything
set -euo pipefail

name=fastcluster-try
host=(--context "kind-$name")
console=http://127.0.0.1:8800
issuer=http://127.0.0.1:8801

for tool in docker kind helm kubectl; do
  command -v "$tool" >/dev/null || { echo "Install $tool first." >&2; exit 1; }
done
docker info >/dev/null 2>&1 || { echo "Start Docker first." >&2; exit 1; }

install_all() {
  echo "1/4  A local Kubernetes cluster"
  kind create cluster --name "$name" --config - <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  kubeProxyMode: none
nodes:
  - role: control-plane
    image: kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
  - role: worker
    image: kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
EOF

  echo "2/4  The network (Cilium)"
  helm --kube-context "kind-$name" upgrade --install cilium cilium --repo https://helm.cilium.io --version 1.20.5 -n kube-system \
    --set kubeProxyReplacement=true --set k8sServiceHost="$name-control-plane" --set k8sServicePort=6443 \
    --set ipam.mode=kubernetes --set operator.replicas=1 --set envoy.enabled=false --set hubble.enabled=false \
    --set "policyCIDRMatchMode={nodes}" >/dev/null
  kubectl "${host[@]}" -n kube-system rollout status ds/cilium --timeout=10m >/dev/null
  kubectl "${host[@]}" -n kube-system rollout status deploy/coredns --timeout=5m >/dev/null

  echo "3/4  A database and a test sign-in"
  local secret database
  secret=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
  database=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
  kubectl "${host[@]}" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Namespace
metadata: {name: fastcluster}
---
apiVersion: v1
kind: Secret
metadata: {name: console-oidc, namespace: fastcluster}
stringData: {client-secret: "$secret"}
---
apiVersion: v1
kind: Secret
metadata: {name: console-database, namespace: fastcluster}
stringData:
  password: "$database"
  url: "postgres://postgres:$database@try-postgres.fastcluster.svc.cluster.local:5432/postgres?sslmode=disable"
---
apiVersion: v1
kind: Secret
metadata: {name: try-sign-in, namespace: fastcluster}
stringData:
  config.yaml: |
    issuer: $issuer
    storage: {type: sqlite3, config: {file: /data/dex.db}}
    web: {http: "127.0.0.1:8801"}
    oauth2: {skipApprovalScreen: true}
    enablePasswordDB: true
    staticClients:
      - {id: console, name: FastCluster, secret: "$secret", redirectURIs: ["$console/auth/callback"]}
    staticPasswords:
      - email: you@example.com
        username: you
        preferredUsername: you@example.com
        userID: you
        hash: "\$2a\$10\$2b2cU8CPhOTaGrs1HRQuAueS7JTT5ZHsHSzYiFPm1leZck7Mc8T4W"
---
apiVersion: v1
kind: Service
metadata: {name: try-postgres, namespace: fastcluster}
spec: {selector: {app: try-postgres}, ports: [{port: 5432}]}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: try-postgres, namespace: fastcluster}
spec:
  serviceName: try-postgres
  selector: {matchLabels: {app: try-postgres}}
  template:
    metadata: {labels: {app: try-postgres}}
    spec:
      containers:
        - name: postgres
          image: docker.io/library/postgres:18.1-alpine@sha256:aa6eb304ddb6dd26df23d05db4e5cb05af8951cda3e0dc57731b771e0ef4ab29
          env: [{name: POSTGRES_PASSWORD, valueFrom: {secretKeyRef: {name: console-database, key: password}}}]
          readinessProbe: {exec: {command: [pg_isready, -U, postgres, -h, 127.0.0.1]}}
EOF
  kubectl "${host[@]}" -n fastcluster rollout status sts/try-postgres --timeout=5m >/dev/null

  echo "4/4  FastCluster with its console"
  helm --kube-context "kind-$name" upgrade --install fastcluster oci://ghcr.io/frans-hub-io/charts/fastcluster \
    ${VERSION:+--version "$VERSION"} -n fastcluster -f - >/dev/null <<EOF
console:
  enabled: true
  publicUrl: ${console/http:/https:}
  database: {existingSecret: console-database}
  oidc: {issuer: "$issuer", clientId: console, existingSecret: console-oidc, scopes: [openid, profile, email, offline_access]}
  access:
    - {subject: "user:you@example.com", role: admin, global: true}
    - {subject: "user:you@example.com", role: developer, scopes: [demo]}
  profiles:
    - name: small
      description: For a first look
      budget: {cpu: "4", memory: 4Gi, storage: 10Gi, pods: 50}
      maxAge: 7d
      storageClasses: [{name: standard, default: true}]
      egress: {internet: true}
  limits:
    clustersPerOwner: 3
    totalPerOwner: {cpu: "12", memory: 12Gi, storage: 30Gi}
    clustersPerTeam: 3
    totalPerTeam: {cpu: "12", memory: 12Gi, storage: 30Gi}
EOF
  # The chart wants https, as a real installation needs it. On this computer only, the console works without a certificate.
  local part config=()
  for part in config access; do
    config+=("--from-literal=$part.yaml=$(kubectl "${host[@]}" -n fastcluster get secret fastcluster-console-config \
      -o go-template="{{index .data \"$part.yaml\" | base64decode}}" | sed "s|${console/http:/https:}|$console|g")")
  done
  kubectl "${host[@]}" -n fastcluster create secret generic fastcluster-console-config "${config[@]}" --dry-run=client -o yaml |
    kubectl "${host[@]}" replace -n fastcluster -f - >/dev/null
  # The test sign-in runs beside the console, so that the browser and the console reach it at one address.
  kubectl "${host[@]}" -n fastcluster patch deployment fastcluster-console --patch "$(cat <<'EOF'
spec:
  template:
    spec:
      containers:
        - name: console
          env:
            - {name: FASTCLUSTER_CONSOLE_OIDC_INSECURE_COOKIE, value: "true"}
            - {name: FASTCLUSTER_CONSOLE_OIDC_REDIRECT_URL, value: "http://127.0.0.1:8800/auth/callback"}
        - name: sign-in
          image: docker.io/dexidp/dex:v2.46.1@sha256:65b72ca0f4b0bf6d4ada84ec21da8851782563404ac7b8f926923d27ceced9ab
          command: [dex, serve, /config/config.yaml]
          volumeMounts: [{name: sign-in, mountPath: /config}, {name: sign-in-data, mountPath: /data}]
      volumes:
        - {name: sign-in, secret: {secretName: try-sign-in}}
        - {name: sign-in-data, emptyDir: {}}
EOF
)" >/dev/null
  kubectl "${host[@]}" -n fastcluster rollout status deploy/fastcluster-operator --timeout=10m >/dev/null
  kubectl "${host[@]}" -n fastcluster rollout status deploy/fastcluster-console --timeout=10m >/dev/null
  kubectl "${host[@]}" -n fastcluster label ns fastcluster try=ready --overwrite >/dev/null
}

open_console() {
  if [[ "$(kubectl "${host[@]}" get ns fastcluster -o 'jsonpath={.metadata.labels.try}' 2>/dev/null)" != ready ]]; then
    ! kind get clusters 2>/dev/null | grep -qx "$name" || kind delete cluster --name "$name"
    echo "This takes about five minutes the first time."
    install_all
  fi
  cat <<EOF

FastCluster runs. Leave this window open.

  1. Open      $console
  2. Sign in   you@example.com   password: password
  3. Choose    New cluster, name it demo, and wait for Ready
  4. Use it    in a second window:  bash $0 shell demo

Ctrl+C closes the console. Start this script again to open it, or remove everything with: bash $0 delete
EOF
  while true; do
    kubectl "${host[@]}" -n fastcluster port-forward deploy/fastcluster-console 8800:8080 8801:8801 >/dev/null 2>&1 || true
    sleep 1
  done
}

open_shell() {
  local cluster=$1 port=8802 code=0
  kubectl "${host[@]}" wait vc "$cluster" --for=condition=Ready --timeout=5m >/dev/null
  dir=$(mktemp -d)
  kubectl "${host[@]}" -n "vc-$cluster-system" get secret kubeconfig -o go-template='{{.data.kubeconfig | base64decode}}' >"$dir/config"
  export KUBECONFIG=$dir/config
  kubectl config set-cluster "$(kubectl config view -o 'jsonpath={.clusters[0].name}')" \
    --server "https://127.0.0.1:$port" --tls-server-name localhost >/dev/null
  KUBECONFIG=${HOST_KUBECONFIG:-} kubectl "${host[@]}" -n "vc-$cluster-system" port-forward svc/kube-apiserver "$port:443" >/dev/null 2>&1 &
  forward=$!
  trap 'kill "$forward" 2>/dev/null; rm -rf "$dir"' EXIT
  for _ in $(seq 1 30); do kubectl get --raw /readyz >/dev/null 2>&1 && break; sleep 1; done
  echo "kubectl now talks to the virtual cluster $cluster. Try: kubectl create deployment web --image=nginx"
  echo "Leave with: exit"
  "${SHELL:-bash}" || code=$?
  exit "$code"
}

case "${1:-}" in
"") open_console ;;
shell)
  [[ -n "${2:-}" ]] || { echo "usage: bash $0 shell NAME" >&2; exit 2; }
  HOST_KUBECONFIG=${KUBECONFIG:-}
  open_shell "$2"
  ;;
delete) kind delete cluster --name "$name" ;;
*)
  echo "usage: bash $0 [shell NAME | delete]" >&2
  exit 2
  ;;
esac
