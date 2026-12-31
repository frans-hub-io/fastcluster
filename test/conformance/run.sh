#!/usr/bin/env bash
set -euo pipefail
source "$(dirname "$0")/../e2e/context.sh"

MODE=${1:-parallel}
OUT=${2:-conformance-results}
A=conformance
VERSION=${CONFORMANCE_VERSION:-v1.37.4}
TOOLS=${TOOLS_IMAGE:-registry.k8s.io/e2e-test-images/agnhost:2.53}
PROCS=${PROCS:-6}
LIMIT=${LIMIT:-150m}
CLASS=${STORAGE_CLASS:-standard}
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)

MANY_SERVICES='Service endpoints latency should not be very high'
case "$MODE" in
  parallel) PARALLEL=true FOCUS='\[Conformance\]' SKIP="\[Serial\]|$MANY_SERVICES" EXTRA="--procs=$PROCS --timeout=$LIMIT" ;;
  serial) PARALLEL=false FOCUS="\[Conformance\].*\[Serial\]|$MANY_SERVICES" SKIP= EXTRA="--timeout=$LIMIT" ;;
  *) echo "usage: $0 parallel|serial [directory]" >&2; exit 2 ;;
esac

kubectl apply -f - <<YAML
apiVersion: fastcluster.franshub.io/v1beta1
kind: VirtualCluster
metadata: {name: $A}
spec:
  owner: {kind: User, name: conformance@example.com}
  budget: {cpu: "200", memory: 400Gi, storage: 100Gi, ephemeralStorage: 1000Gi, pods: 300}
  storageClasses: [{name: $CLASS, default: true}]
  isolation: {podSecurity: baseline}
  deletionPolicy: {persistentVolumeClaims: Delete}
YAML
kubectl wait vc "$A" --for=condition=Ready --timeout=300s
KUBECONFIG_FILE=$(mktemp)
trap 'rm -f "$KUBECONFIG_FILE"' EXIT
kubectl -n "vc-$A-system" get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$KUBECONFIG_FILE"
SERVER=https://$(kubectl -n "vc-$A-system" get svc kube-apiserver -o jsonpath='{.spec.clusterIP}')
kubectl --kubeconfig "$KUBECONFIG_FILE" config set-cluster "$(kubectl --kubeconfig "$KUBECONFIG_FILE" config view -o jsonpath='{.clusters[0].name}')" --server="$SERVER" > /dev/null
kubectl -n fastcluster delete pod conformance --ignore-not-found --now > /dev/null
kubectl -n fastcluster create secret generic conformance --from-file=kubeconfig="$KUBECONFIG_FILE" --dry-run=client -o yaml | kubectl apply -f - > /dev/null
kubectl -n fastcluster apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: conformance}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  containers:
    - name: tests
      image: registry.k8s.io/conformance:$VERSION
      env:
        - {name: E2E_FOCUS, value: '$FOCUS'}
        - {name: E2E_SKIP, value: '$SKIP'}
        - {name: E2E_PARALLEL, value: "$PARALLEL"}
        - {name: E2E_PROVIDER, value: skeleton}
        - {name: E2E_EXTRA_GINKGO_ARGS, value: '$EXTRA'}
        - {name: KUBECONFIG, value: /secret/kubeconfig}
        - {name: RESULTS_DIR, value: /tmp/results}
      volumeMounts: [{name: results, mountPath: /tmp/results}, {name: secret, mountPath: /secret}]
    - name: results
      image: $TOOLS
      args: [pause]
      volumeMounts: [{name: results, mountPath: /tmp/results}]
  volumes:
    - {name: results, emptyDir: {}}
    - {name: secret, secret: {secretName: conformance}}
YAML
state() { kubectl -n fastcluster get pod conformance -o jsonpath="{.status.containerStatuses[?(@.name=='$1')].state.$2}"; }
for _ in $(seq 1 120); do [[ -n "$(state results running)" ]] && break; sleep 5; done
ended() { [[ -n "$(state tests terminated)" ]]; }
until ended; do
  sleep 60
  kubectl -n fastcluster logs conformance -c tests --tail=400 2> /dev/null | grep -aoE '^(ok|\[FAILED\]|•).*|Ran [0-9]+ of.*' | tail -1 || true
done
kubectl -n fastcluster exec conformance -c results -- sh -c 'cd /tmp/results && tar cf - *.xml e2e.log' | tar xf - -C "$OUT"
grep -a -A 4 "waiting for the following pods" "$OUT/e2e.log" || true
kubectl -n fastcluster delete pod conformance --now > /dev/null
kubectl -n fastcluster delete secret conformance > /dev/null
kubectl delete vc "$A" --wait=false > /dev/null
cd "$ROOT"
go run ./test/conformance -mode "$MODE" -known test/conformance/known.txt "$OUT"/junit*.xml
