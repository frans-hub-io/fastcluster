#!/usr/bin/env bash
# Tries FastCluster on your own computer: a kind cluster with Cilium, the newest release from the
# published chart, and one virtual cluster. Needs Docker, kind, Helm and kubectl.
#   try.sh          makes everything and writes demo.kubeconfig
#   try.sh connect  opens the way to the virtual cluster until you press Ctrl+C
#   try.sh delete   removes everything
set -euo pipefail

name=fastcluster-try
host=(--context "kind-$name")

for tool in docker kind helm kubectl; do
  command -v "$tool" >/dev/null || { echo "$tool is not installed" >&2; exit 1; }
done

case "${1:-create}" in
connect)
  exec kubectl "${host[@]}" -n vc-demo-system port-forward svc/kube-apiserver 8443:443
  ;;
delete)
  kind delete cluster --name "$name"
  rm -f demo.kubeconfig
  exit 0
  ;;
create) ;;
*)
  echo "usage: $0 [create|connect|delete]" >&2
  exit 2
  ;;
esac

echo "1/4 A local Kubernetes cluster"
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

echo "2/4 Cilium, the network"
helm --kube-context "kind-$name" install cilium cilium --repo https://helm.cilium.io --version 1.20.5 -n kube-system \
  --set kubeProxyReplacement=true --set k8sServiceHost="$name-control-plane" --set k8sServicePort=6443 \
  --set ipam.mode=kubernetes --set operator.replicas=1 --set envoy.enabled=false --set hubble.enabled=false \
  --set "policyCIDRMatchMode={nodes}" >/dev/null
kubectl "${host[@]}" -n kube-system rollout status ds/cilium --timeout=10m
kubectl "${host[@]}" -n kube-system rollout status deploy/coredns --timeout=5m

echo "3/4 FastCluster"
helm --kube-context "kind-$name" install fastcluster oci://ghcr.io/frans-hub-io/charts/fastcluster \
  ${VERSION:+--version "$VERSION"} -n fastcluster --create-namespace --wait --timeout 10m >/dev/null

echo "4/4 The virtual cluster demo"
kubectl "${host[@]}" apply -f - <<'EOF'
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata:
  name: demo
spec:
  owner: {kind: User, name: you@example.com}
  budget: {cpu: "4", memory: 8Gi, storage: 20Gi, pods: 50}
  storageClasses: [{name: standard, default: true}]
  deletionPolicy: {persistentVolumeClaims: Delete}
EOF
kubectl "${host[@]}" wait vc demo --for=condition=Ready --timeout=10m

(umask 077 && kubectl "${host[@]}" -n vc-demo-system get secret kubeconfig -o go-template='{{.data.kubeconfig | base64decode}}' >demo.kubeconfig)
kubectl --kubeconfig demo.kubeconfig config set-cluster \
  "$(kubectl --kubeconfig demo.kubeconfig config view -o jsonpath='{.clusters[0].name}')" \
  --server https://127.0.0.1:8443 --tls-server-name localhost >/dev/null

cat <<EOF

Ready. In this terminal:  $0 connect
In a second one:          export KUBECONFIG=$PWD/demo.kubeconfig
                          kubectl create deployment web --image=nginx
                          kubectl get pods
At the end:               $0 delete
EOF
