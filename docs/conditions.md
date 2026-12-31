# Conditions of a cluster

For the administrator of the host, when a cluster is not as it should be. The operator writes what it knows about each cluster into
the conditions of its `VirtualCluster` object.

## Where to look

```sh
kubectl get virtualclusters -o wide
kubectl describe virtualcluster demo
kubectl get virtualcluster demo -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

In the list, `Ready` is the condition `Ready`, `Current` is `ControlPlaneCurrent` and `Paused` is `SyncPaused`. The last two show
with `-o wide`. `Team` and `Expires` say whose the cluster is and when it ends.

`Phase` is for display: `Provisioning`, `Ready`, `Blocked` or `Deleting`. A cluster that has been ready once keeps the phase `Ready`
when its control plane is down or paused. To find clusters that need attention, read the conditions:

```sh
kubectl get virtualclusters -o json | jq -r '.items[] | .metadata.name as $name | .status.conditions[]?
  | select((.type == "Ready" and .status != "True") or (.type == "SyncPaused" and .status == "True")
    or (.type == "HostObjectsHeld" and .status == "True") or (.type == "EgressApplied" and .status != "True"))
  | [$name, .type, .reason, .message] | @tsv'
```

The conditions are only as new as the operator. When the operator does not run, they do not change.

## Logs and Events

| What | Command |
|---|---|
| Events of a cluster | `kubectl get events -n default --field-selector involvedObject.kind=VirtualCluster,involvedObject.name=demo` |
| Operator | `kubectl -n fastcluster logs deploy/fastcluster-operator` |
| Syncer of a cluster | `kubectl -n vc-demo-system logs deploy/syncer` |
| Virtual API server and its database | `kubectl -n vc-demo-system logs apiserver-0 -c kube-apiserver`, and `-c kine` |
| Controller manager and DNS | `kubectl -n vc-demo-system logs deploy/controller-manager`, `deploy/coredns` |
| Pods and their state | `kubectl -n vc-demo-system get pods`; the Pods of developers are in `vc-demo` |

The names `fastcluster` and `fastcluster-operator` are those of a release that is called `fastcluster`, as in the
[installation guide](install.md).

To look inside a virtual cluster, use the kubeconfig for administrators of the host. Its certificate is valid for 24 hours, and the
operator renews it. It makes you an administrator of the cluster, so treat it like any other credential of one:

```sh
kubectl -n vc-demo-system get secret kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > demo.kubeconfig
kubectl -n vc-demo-system port-forward svc/kube-apiserver 8443:443 &
kubectl --kubeconfig demo.kubeconfig --server https://127.0.0.1:8443 --tls-server-name localhost get pods -A
```

Delete the file when you are done.

## The conditions

In the column "Who acts", **nobody** means that the operator goes on by itself.

### `Ready`

The cluster can be used.

| Status and reason | Meaning | What to do | Who acts |
|---|---|---|---|
| `True`, `Available` | The control plane, the syncer and the DNS server run | | |
| `False`, `ControlPlaneNotReady` | The message names what it waits for | Wait some minutes. Then look at the Pods, their Events and logs in `vc-<name>-system`: a volume that is not bound, an image that cannot be pulled and no room on the nodes are the first things to check | Nobody, then the administrator |
| `False`, `ReconcileFailed` | The host API refused something, and the message has its answer. The operator tries again | Correct the cause that the message names | Administrator |
| `False`, `NamespaceRetained` | A namespace `vc-<name>` or `vc-<name>-system` of a deleted cluster with this name is still there | See [volumes that were kept](operations.md#volumes-that-were-kept) | Administrator |
| `False`, `NamespaceForeign` | A namespace of this name exists and does not belong to this cluster | Choose another name for the cluster, or delete the namespace if nothing needs it | Administrator |
| `False`, `Deleting` | The cluster is being deleted. The message names what the deletion waits for | A Pod on a node that does not answer holds it until the node is back or removed from the host | Nobody, or the administrator for a lost node |

### `ControlPlaneReady`

`True`, `Available`, or `False`, `NotReady` with what it waits for. Handle it as `Ready`.

### `ControlPlaneCurrent`

Whether the control plane is the one that the installed version and the cluster ask for. A new cluster has no such condition
before it was ready for the first time.

| Status and reason | Meaning | What to do | Who acts |
|---|---|---|---|
| `True`, `Current` | Up to date | | |
| `False`, `Waiting` | It waits for one of the `maxConcurrentUpdates` places. The message says when updates are stopped | When they are stopped, look at the `Stalled` ones | Nobody, or the administrator |
| `False`, `Updating` | It is being updated. Its API server is away while its Pod is replaced; the Pods of developers go on | Wait | Nobody |
| `False`, `Stalled` | It was not ready ten minutes after an update | Follow [section 23 of the design](design.md#23-updates-of-control-planes) | Administrator |

### `QuotaApplied`

| Status and reason | Meaning | What to do | Who acts |
|---|---|---|---|
| `True`, `Applied` | The budget is in force in `vc-<name>` | | |
| `False`, `Pending` | The host has not counted the new quota yet | If it stays, look at `kubectl -n vc-<name> describe resourcequota` and at the controller manager of the host | Nobody, then the administrator |

### `EgressApplied`

| Status and reason | Meaning | What to do | Who acts |
|---|---|---|---|
| `True`, `Applied` | The network rules for traffic out of the cluster are in force | | |
| `False`, `EntryNotApplied` | An entry of `egress.allow` opens nothing: it is inside a range of the host or one that is never opened, or `hostCIDRs` is not set. The other entries are in force | Correct the profile, the cluster or `hostCIDRs` | Administrator |
| `False`, `ApplyFailed`, `NamespaceRetained` or `NamespaceForeign` | The rules could not be written | See the message and `Ready` | Administrator |

### `RoutingReady`

Only on a cluster that asks for application addresses.

| Status and reason | Meaning | What to do | Who acts |
|---|---|---|---|
| `True`, `Available` | Applications can have addresses | | |
| `False`, `NoGateway` | The installation has no `appGateway` | Set it, or use a profile without routing | Administrator |
| `False`, `NoGatewayAPI` | The host does not serve `HTTPRoute` `v1` | Install the Gateway API | Administrator |
| `False`, `KindNotInstalled` | The operator could not put the kind `HTTPRoute` into the virtual cluster. The message has the answer | Look at the message and the virtual API server | Administrator |
| `False`, `KindNotServed` or `KindNotReadable` | The definition of `HTTPRoute` inside the virtual cluster was changed | Restore the definition with the version `v1` | Developer |

### `Expiring`

Present when the end of the cluster is near, with the reason `MaxAge` or `Idle` and the time in the message.

| Case | What to do | Who acts |
|---|---|---|
| `Idle` | Use the cluster: a `kubectl` command, **Keep** or `fastcluster keep` | Developer |
| `MaxAge` | Save what is needed. The age is that of `spec.lifetime` | Developer |
| The message says that the cluster is not deleted, or that the notice period cannot start | It names the clocks or the API server. Check the time on the nodes and the log of the operator | Administrator |

### `SyncPaused`

| Status and reason | Meaning | What to do | Who acts |
|---|---|---|---|
| `False`, `DatabaseKnown` | The syncer works | | |
| `True`, `DatabaseUnknown` | The database of the virtual cluster is not the one that the syncer knows. Running Pods go on, and nothing is created or deleted | Follow [a cluster is paused](operations.md#a-cluster-is-paused) | Administrator |

### `HostObjectsHeld`

| Status and reason | Meaning | What to do | Who acts |
|---|---|---|---|
| `False`, `None` | Every host object has its virtual one | | |
| `True`, `VirtualObjectMissing` | Pods, Services or claims in `vc-<name>` have no object in the virtual cluster any more. The message names them. The syncer never deletes them, because their data may be needed | Ask the owner. Save the data of a claim, then delete the objects in `vc-<name>` | Administrator |

### `NamespaceConflict`

`True` with the reason `NamespaceRetained` or `NamespaceForeign`, the same as in `Ready`. The condition is absent when there is no
conflict.

## Fields that the host refuses

`status.refused` counts the Pods and other objects of a cluster that carry a field that the host does not take, such as `hostNetwork`.
The developer acts: [what is not supported](limits.md) says what to use instead.

## Copies that arrive later

The Event `CopyDelayed` is not a condition of the cluster. It says that the cluster writes to the host faster than the host takes
it: 32 MiB at once, then 128 KiB per second, for all objects together. The object arrives later in its latest version. A new Pod waits until
each Secret and ConfigMap that it uses is on the host in a version at least as new as the Pod itself. Running Pods go on, and their
ServiceAccount tokens and the closing of Pods by a NetworkPolicy do not wait. When a Pod ends whose address is in an EndpointSlice of a
Service without a selector, that slice is away until its turn. A NetworkPolicy that is changed at that time allows
nothing until its new version is there, and a Pod keeps its old labels for the policies until its turn. A new Service is answered with the status 429 and the time to try again.

The developer acts: find what changes all the time. Large Secrets and ConfigMaps, and labels of large Pods, are the first things to check.
