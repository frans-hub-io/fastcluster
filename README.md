# FastCluster

FastCluster gives each developer a Kubernetes cluster of their own inside a shared host cluster, with a fixed resource
budget. The developer is `cluster-admin` in the virtual cluster and has no rights on the host.

**Status: in development, not ready for use.** The virtual control plane, budget, network isolation and deletion work.
Pods created in a virtual cluster do not run yet; that is the next stage.

## How it works

An administrator creates one object:

```yaml
apiVersion: fastcluster.franshub.io/v1alpha1
kind: VirtualCluster
metadata:
  name: anna
spec:
  owner: {kind: User, name: anna@example.com}
  budget:
    cpu: "10"
    memory: 32Gi
    storage: 200Gi
    pods: 100
```

The operator then creates two host namespaces:

| Namespace | Contents |
|---|---|
| `vc-anna-system` | Virtual kube-apiserver with SQLite storage, controller manager, certificates |
| `vc-anna` | The developer's Pods, with a ResourceQuota, a LimitRange, Pod Security Admission and network policies |

The design, with the reasons behind it, is in [docs/design.md](docs/design.md).

## Try it

You need Docker, kind, Helm, kubectl, Go and make. This creates a local kind cluster with Cilium:

```sh
make image
test/e2e/setup.sh
kubectl apply -f examples/virtualcluster.yaml
kubectl wait vc anna --for=condition=Ready --timeout=3m
```

Connect with the issued kubeconfig. The certificate in it is valid for 24 hours and the operator renews it.

```sh
kubectl -n vc-anna-system get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > anna.kubeconfig
kubectl -n vc-anna-system port-forward svc/kube-apiserver 8443:443 &
kubectl --kubeconfig anna.kubeconfig --server https://127.0.0.1:8443 --tls-server-name localhost get ns
```

## With the console

The [console](docs/console.md) lets people create clusters themselves. The program `fastcluster` connects `kubectl` to them:

```sh
fastcluster login --console https://console.example.com
fastcluster create demo --wait
fastcluster kubeconfig demo
kubectl get nodes
```

`login` shows a code that you enter in the browser. The kubeconfig has no secret; `kubectl` runs `fastcluster` for a
credential that lasts ten minutes, so the program must be in the `PATH`. A pipeline sets `FC_CONSOLE` and `FC_TOKEN` and leaves
out `login`. There is no release yet. Build the program with Rust 1.99:

```sh
cargo install --locked --path console/cli
```

## Good to know as a developer

Finished Pods count: a cluster holds at most the Pods of its budget and 500 more that have ended. When that many are left, no new Pod
starts, and an Event says so. Set `ttlSecondsAfterFinished` on Jobs, so that they and their Pods are removed, and delete failed and
evicted Pods that you do not need any more.

## Requirements

- Host Kubernetes 1.36 or 1.37. The tests run on 1.37.
- Cilium. Other network plugins are not tested.

[docs/host-requirements.md](docs/host-requirements.md) has the full list with a check for each requirement.
[docs/conformance.md](docs/conformance.md) says what the virtual clusters support of Kubernetes, by the upstream conformance tests.

## Development

`make vet`, `make test` (unit and envtest), `make lint-chart`, and `test/e2e/stage1.sh` against the kind cluster.

## License

Apache-2.0
