# FastCluster

FastCluster gives each developer a Kubernetes cluster of their own inside a shared host cluster, with a fixed resource
budget. The developer is `cluster-admin` in the virtual cluster and has no rights on the host.

**Status: 0.1.2 is the newest release**, see the [changelog](CHANGELOG.md). Images, chart and program are signed, see [releases](docs/releases.md). The API is
`v1beta1` and can still change before 1.0. A whole day of use, from the first sign-in to the end of the clusters, is tested on host Kubernetes 1.36 and 1.37. The
upstream Kubernetes conformance tests run against a virtual cluster on host Kubernetes 1.37;
[the conformance page](docs/conformance.md) has the result and every known failure.

![FastCluster console: the clusters of a developer and of the team, with state, owner, budget, use and end](docs/assets/screens/clusters.webp)

## What you get

- **For a developer:** a cluster of their own, with Pods, Services, volumes, custom resources, webhooks and operators, and
  a web address for applications. `kubectl` works as with any cluster.
- **For a team:** clusters that belong to the team and not to a person, robots for pipelines, and an MCP server for agents.
- **For an administrator:** a budget for each cluster and limits for each person and team, networks that are apart, clusters that end
  by themselves when nobody uses them, and an audit log.

## A cluster in five commands

The [console](docs/console.md) lets people make clusters themselves. The program `fastcluster` connects `kubectl` to them:

```sh
fastcluster login --console https://console.example.com
fastcluster create demo --team payments --wait
fastcluster kubeconfig demo
kubectl apply -f examples/application.yaml
kubectl get pods
```

- `login` shows a code that you enter in the browser. It lasts 12 hours.
- `create` needs `--profile` when there are several, and `--team` when your administrator wants one. Without them it ends and names
  the choices.
- `fastcluster list` and `fastcluster get demo` show state, addresses and end, with `--output json` for scripts.
- The kubeconfig has no secret. `kubectl` runs `fastcluster` for a credential that lasts ten minutes, so the program must be
  in the `PATH`.
- Replace `demo` and `apps.example.com` in [the example application](examples/application.yaml) with the name of your cluster and the domain
  on its page. The application then answers at `https://web--demo.apps.example.com`. The parent of the route is always `shared` in the
  namespace `fastcluster`. You do not find either of them in your cluster; they stand for the Gateway of the installation.

A pipeline sets `FC_CONSOLE` and `FC_TOKEN` and leaves out `login`; [the recipe](docs/pipelines-and-agents.md) can run again and again. An agent uses the MCP server at `/mcp` of the console.

On macOS and Linux install the program with Homebrew:

```sh
brew install frans-hub-io/tap/fastcluster
```

There are [archives for Linux, macOS and Windows](docs/releases.md#install-the-program) too, or build it with Rust 1.99:

```sh
cargo install --locked --path console/cli
```

## Install

[The installation guide](docs/install.md) goes from an empty host cluster to the first virtual one. You need:

- Host Kubernetes 1.36 or 1.37 with Cilium. Other network plugins are not tested.
- For the console PostgreSQL and a Gateway. People sign in with accounts of the console, with an identity provider (OIDC), or with both.

## How it works

<!-- --8<-- [start:how] -->
One object describes a cluster. The console writes it, or an administrator with `kubectl`:

```yaml
apiVersion: fastcluster.franshub.io/v1beta1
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

The operator then makes two host namespaces:

| Namespace | Contents |
|---|---|
| `vc-anna-system` | The virtual control plane: kube-apiserver with SQLite storage, controller manager, DNS, and the syncer |
| `vc-anna` | The developer's Pods, with a ResourceQuota, a LimitRange, Pod Security Admission and network policies |

The syncer copies Pods, Services, volumes and routes to the host, where the scheduler and the nodes of the host run them. The developer
has no rights there.
<!-- --8<-- [end:how] -->

## Try it without the console

You need Docker, kind, Helm, kubectl, Go and make, and a clone of the repository. This makes a local kind cluster with Cilium:

```sh
make image
test/e2e/setup.sh
kubectl apply -f examples/virtualcluster.yaml
kubectl wait vc anna --for=condition=Ready --timeout=3m
```

Connect with the kubeconfig for administrators of the host. Its certificate is valid for 24 hours, and the operator renews it.

```sh
kubectl -n vc-anna-system get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > anna.kubeconfig
kubectl -n vc-anna-system port-forward svc/kube-apiserver 8443:443 &
kubectl --kubeconfig anna.kubeconfig --server https://127.0.0.1:8443 --tls-server-name localhost get ns
```

Clean up. The example deletes its volumes with the cluster:

```sh
kill %1
kubectl delete -f examples/virtualcluster.yaml
rm anna.kubeconfig
```

After that you can apply the example again. `kind delete cluster --name fastcluster-dev` removes everything, and you can start
from the top.

## Good to know as a developer

- **A cluster ends.** Its page says when. If the reason is that nobody uses it, a `kubectl` command, **Keep** or `fastcluster keep`
  moves the end. All data goes with the cluster, so keep manifests in Git and data in a backup.
- **Finished Pods count.** A cluster holds at most the Pods of its budget and 500 more that have ended. When that many are left, no new Pod
  starts, and an Event says so. Set `ttlSecondsAfterFinished` on Jobs, so that they and their Pods are removed, and delete failed
  and evicted Pods that you do not need any more.
- **Some fields are refused**, such as `hostNetwork`. `kubectl apply` warns, and the page of the cluster says what to do.
- **After a hand-over** look for what the last owner left inside the cluster, such as ServiceAccounts and role bindings.

## Documents

| For | Read |
|---|---|
| People who use a cluster | [Your first cluster](docs/first-cluster.md), [pipelines and agents](docs/pipelines-and-agents.md), [the console](docs/console.md) |
| Administrators | [Installation](docs/install.md), [host requirements](docs/host-requirements.md), [operation, upgrades and backup](docs/operations.md), [conditions of a cluster](docs/conditions.md), [sizing](docs/sizing.md), [chart values](docs/values.md), [settings of the console](console/README.md), [releases and signatures](docs/releases.md) |
| Everybody, before a decision | [What is not supported](docs/limits.md), [tested with](docs/tested.md), [versions and support](docs/versions.md), [conformance](docs/conformance.md) |
| People who change FastCluster | [The design](docs/design.md), [changelog](CHANGELOG.md) |

## Development

`make vet`, `make test` (unit and envtest) and `make lint-chart`. `mkdocs build --strict` builds the site from `docs/`, with the packages
of `.github/requirements/docs.txt`. The scripts in `test/e2e` need the kind cluster;
`test/e2e/day.sh` walks a whole day as a person, a robot and an agent. It runs for every pull request on host Kubernetes 1.37, and
with the label `host-1.36` on 1.36.

## License

Apache-2.0
