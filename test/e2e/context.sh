#!/usr/bin/env bash
CLUSTER=${CLUSTER:-fastcluster-dev}
export CONTEXT=${KUBE_CONTEXT:-kind-$CLUSTER}
kubectl() {
  [[ " $* " == *" --kubeconfig "* ]] || set -- --context "$CONTEXT" "$@"
  command kubectl "$@"
}
export -f kubectl
helm() { command helm --kube-context "$CONTEXT" "$@"; }
