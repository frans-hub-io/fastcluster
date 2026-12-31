#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/context.sh"

IMAGE_REPOSITORY=${IMAGE_REPOSITORY:-franshub/fastcluster}
IMAGE_TAG=${IMAGE_TAG:-dev}
CILIUM_VERSION=${CILIUM_VERSION:-1.20.5}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)

kind create cluster --name "$CLUSTER" --config "$ROOT/test/e2e/kind.yaml" ${NODE_IMAGE:+--image "$NODE_IMAGE"}
helm upgrade --install cilium cilium --repo https://helm.cilium.io --version "$CILIUM_VERSION" -n kube-system \
  --set kubeProxyReplacement=true --set k8sServiceHost="$CLUSTER-control-plane" --set k8sServicePort=6443 \
  --set ipam.mode=kubernetes --set operator.replicas=1 --set envoy.enabled=false --set hubble.enabled=false \
  --set "policyCIDRMatchMode={nodes}"
kubectl -n kube-system rollout status ds/cilium --timeout=300s
kubectl -n kube-system rollout status deploy/coredns --timeout=300s
[[ -z "${HOST_ONLY:-}" ]] || exit 0
kind load docker-image --name "$CLUSTER" "$IMAGE_REPOSITORY:$IMAGE_TAG" ${CONSOLE_IMAGE:+"$CONSOLE_IMAGE"}
helm upgrade --install fastcluster "$ROOT/charts/fastcluster" -n fastcluster --create-namespace \
  --set image.repository="$IMAGE_REPOSITORY" --set image.tag="$IMAGE_TAG" --wait --timeout 3m
