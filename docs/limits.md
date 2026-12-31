# What is not supported

What FastCluster 0.1 does not do, so that you find it here and not by surprise. [The conformance page](conformance.md) has the results of the
upstream Kubernetes tests.

## For developers

| Not supported | Instead |
|---|---|
| `Ingress` | An `HTTPRoute` with the parent `shared` in the namespace `fastcluster`, when the profile gives addresses |
| Services of the types `NodePort` and `LoadBalancer` from outside, `TCPRoute`, `UDPRoute`, own Gateways on the host | `HTTPRoute`, or `kubectl port-forward` |
| Host names of your own | `<cluster>.<domain>` and `<label>--<cluster>.<domain>` |
| `hostNetwork`, `hostPort`, `hostPath`, privileged containers, added capabilities outside the Pod Security level, `seLinuxOptions`, runtime classes | Nothing. The page of the cluster and a warning of `kubectl apply` name the field |
| `kubectl top`, and the HorizontalPodAutoscaler for CPU and memory | An autoscaler with metrics of your own |
| Volume snapshots, clones, volume attribute classes, PersistentVolumes of your own | A backup inside the cluster |
| A change of the resources of a running Pod | A new Pod |
| DaemonSets as a way to every node, taints and labels of nodes, node agents | The nodes are a view of the host |
| `namespaceSelector` in the affinity of Pods; reservations for Pods before a drain of the host (PodDisruptionBudget) | Several replicas |
| NetworkPolicies that open more than the profile | They can only narrow |
| Rules for egress by DNS name | Address ranges in the profile, set by the administrator |
| Another version of Kubernetes than 1.37 | |

A Pod takes at most 128 KiB on the host. Put long texts into a ConfigMap or a Secret instead of variables, arguments or labels.

A cluster holds the Pods of its budget and 500 more that have ended, 1000 Secrets, 1000 ConfigMaps, 200 Services, 200 NetworkPolicies, 100
claims and 50 routes.

A cluster is for one group of people who trust each other: everybody who may connect is its administrator.

## For administrators

| Not supported | Remark |
|---|---|
| Continuing a cluster from a restored database, or moving its volumes to another cluster | A cluster whose database is not the known one after an accident stays paused until the known one is back or you delete the cluster. See [the operation guide](operations.md) |
| A control plane with more than one API server | It is away for about a minute during an update or the loss of its node. Pods go on |
| Several host clusters, own nodes for a cluster outside the host, sleeping clusters, billing | |
| Network plugins other than Cilium | Not tested |
| A Gateway inside the network plugin or on the network of the nodes | Standard policies cannot name its proxies |
| Mutating webhooks that add finalizers or owners to objects in the namespaces `vc-*` | Such Pods are refused, see [the host requirements](host-requirements.md) |
| Another team for a cluster that has one | Create a new cluster |
| Roles below administrator inside a cluster, from the console | The administrators of the cluster use RBAC |
| Limits set in the interface, requests for more, history and export of usage | Values of the chart |

## For pipelines

Use the same few names again and again, for example one for each branch or each runner. The name of a deleted cluster stays reserved for its
owner for seven days, and one robot can hold 200 reserved names (`limits.reservedNamesPerOwner`). A pipeline that makes a
new name for every run gets no further one after 200 runs in a week. The owner itself can use its reserved names at once.
