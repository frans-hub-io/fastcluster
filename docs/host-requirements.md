# Host requirements

What a host cluster must provide before FastCluster is installed, and how to check it. [The design](design.md) has the reasons.
A requirement in the first four sections holds for every installation. The others hold when the feature is used.

In the examples `kubectl` works on the host cluster, and `demo` is a virtual cluster made for the check.

## Kubernetes

| Requirement | Check |
|---|---|
| Kubernetes 1.36 or 1.37 on the API servers and on all nodes. All tests run on 1.37, and a whole day of use on both | `kubectl version`; `kubectl get nodes` |
| Linux nodes of one architecture, or images for each one | `kubectl get nodes -L kubernetes.io/arch,kubernetes.io/os` |
| The admission plugins `ValidatingAdmissionPolicy`, `ResourceQuota`, `LimitRanger` and `PodSecurity` are on, as by default | None of them is in `--disable-admission-plugins` of the API servers |
| The policies of the chart and their bindings are there and their failure policy is `Fail` | `kubectl get validatingadmissionpolicies,validatingadmissionpolicybindings \| grep fastcluster` |
| No tool changes or deletes objects in the namespaces `vc-*`, and no other person has rights there | `kubectl auth can-i --list -n vc-demo --as=<user>` for a user who is no administrator |
| Mutating webhooks of the host leave `vc-*` alone. At least, they add no finalizers and no owners to objects there, because Pods with one are refused, and they accept that Pods there keep the ServiceAccount `workload` and run without a token | `kubectl get mutatingwebhookconfigurations -o yaml`, field `namespaceSelector`: it leaves out namespaces with the labels `fastcluster.franshub.io/workload` and `fastcluster.franshub.io/system` |
| API Priority and Fairness is on, as by default. It shares the host API server between its clients, and each syncer and the operator are among them | `--enable-priority-and-fairness=false` is not among the flags of the API servers |
| The Pod garbage collector of the host runs with its default threshold or a lower one | `--terminated-pod-gc-threshold` of the controller manager |

## Capacity

The budget of a cluster limits what its Pods use. These parts are outside of it.

| Part | For each cluster | Check |
|---|---|---|
| Control plane | The requests of the four workloads in `vc-<name>-system` and one volume of 5 GiB | `kubectl -n vc-demo-system describe pods`; `kubectl get pvc -A --field-selector metadata.name=state` |
| Objects in the database of the host | Up to 1000 Secrets, 1000 ConfigMaps, 400 EndpointSlices, 200 NetworkPolicies, 200 Services, 100 claims, 50 routes, and Pods up to the budget and 500 more | An alert on the size of the database, for example `apiserver_storage_size_bytes`, well below the quota of etcd |
| Writes to that database | The syncer writes up to 32 MiB at once, and 128 KiB per second after that: about 107 MiB in the ten minutes between two compactions. The status of the Pods and what the controllers of the host write come on top, as for all Pods of the host | The same alert, and `rate(apiserver_request_total{resource="pods",subresource="status"}[5m])` |
| Logs of the control plane | Audit events of the virtual API server, about one line for each request of a person or an application. A line has the address of the request and can be up to 1 MiB long | The rotation of the kubelet, and a size limit for one line in the log collector, for example 64 KiB |
| Identities of the network plugin | See the next section | `kubectl get ciliumidentities -o name \| wc -l` |
| Disk of the nodes | Images and logs of the Pods; `ephemeralStorage` of the budget covers only the rest | Alerts on `DiskPressure`; image garbage collection of the kubelet |

The operator needs no more than its limit in the chart, 256Mi, for the largest objects of four clusters that it handles at the same time.

## Network

Cilium 1.20 is the only network plugin that the tests cover. Every rule between clusters is a NetworkPolicy, so a plugin that does
not enforce NetworkPolicy for ingress and egress separates nothing.

**Policies are enforced.** `kubectl -n kube-system get cm cilium-config -o jsonpath='{.data.enable-policy}'` shows `default` or
`always`.

**Labels are part of the identity.** Cilium computes policies from identities, and an identity contains only the labels that its
configuration selects. FastCluster needs all labels of these two prefixes:

- `fastcluster.franshub.io/`: the cluster, the virtual namespace, the component and the isolation of a Pod;
- `v.fastcluster.franshub.io/`: the labels of virtual Pods. Every one of them can be in the selector of a virtual NetworkPolicy.

The default configuration contains them. If the value `labels` of Cilium is set, it must include both prefixes and must not exclude any
part of them:

```sh
kubectl -n kube-system get cm cilium-config -o jsonpath='{.data.labels}'
```

The output is empty, or has both `fastcluster\.franshub\.io/` and `v\.fastcluster\.franshub\.io/`. To check the effect, create a
Pod in a virtual cluster and compare its host labels with those of its identity; no label of the two prefixes may be missing:

```sh
kubectl -n vc-demo get ciliumendpoints -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.identity.labels}{"\n"}{end}'
kubectl -n vc-demo get pods --show-labels
```

**There is room for identities.** Cilium makes an identity for every new set of labels, and with its default settings removes one
that nobody uses after 30 to 45 minutes. Virtual policies can select every label of a Pod, so labels that differ between revisions
and Pods, such as `pod-template-hash`, count too. Plan for all clusters together:

- one identity for each Pod in the budgets;
- one for each revision of a workload, each Job and each change of a label within 45 minutes.

The documentation of Cilium has the maximum for a host cluster. Watch the number in use, and set an alert when it passes what you have
planned: the metric `cilium_identity`, or

```sh
kubectl get ciliumidentities -o name | wc -l
```

`test/e2e/identities.sh` measures how many identities typical workloads need.

**Address blocks.** The value `hostCIDRs` of the chart has the Pod range and the node range of the host, further
`ServiceCIDR` objects, and every other address that belongs to the platform and not to the internet:

- public addresses of the nodes, the host API and the load balancers;
- addresses in public space at which the cloud serves DNS, health checks or metadata;
- the prefix of a NAT64 gateway in public space, if the network has one.

```sh
kubectl get nodes -o jsonpath='{range .items[*]}{.spec.podCIDRs}{" "}{.status.addresses[*].address}{"\n"}{end}'
kubectl get servicecidrs
kubectl -n fastcluster get deploy fastcluster-operator -o jsonpath='{.spec.template.spec.containers[0].args}'
```

**The operator reaches the virtual API servers.** If the namespace of the operator has a policy that closes outgoing connections, allow
them from the Pods with the label `app.kubernetes.io/name: fastcluster-operator` to TCP port 6443 of the Pods with the label
`fastcluster.franshub.io/component: apiserver` in the namespaces with the label `fastcluster.franshub.io/system`.

**The clusters are separate.** After the installation, start a Pod in each of two virtual clusters. A connection from one to the address of the
other, to a node, to the host API, and to a private address of your network outside the host must run into a timeout, and one inside
the cluster must work.

## Nodes and storage

| Requirement | Check |
|---|---|
| The container runtime applies limits for CPU, memory and process ids | The kubelet has a `podPidsLimit` |
| Nodes for developers are apart from the control plane of the host | `kubectl describe nodes \| grep Taints` |
| The StorageClass of the control planes has durable volumes: a write that was confirmed survives the loss of power. The database of a cluster is on one volume, and there is one copy | The documentation of the driver; the value of `spec.controlPlane.storage.className` or the default class |
| If the data of a lost cluster must stay readable, the driver offers snapshots and somebody takes them. A cluster cannot continue from one, see [the operation guide](operations.md) | `kubectl get volumesnapshotclasses` |
| Every class in `spec.storageClasses` enforces the size of a volume. The storage budget counts what the claims request | In a virtual cluster, a Pod with a claim of 1 GiB writes 2 GiB to it and gets `No space left on device` |
| Every class in `spec.storageClasses` has the reclaim policy that the data needs | `kubectl get storageclasses` |

## Application addresses

These hold when `appGateway` is set. Section 20 of the design describes the feature.

| Requirement | Check |
|---|---|
| Gateway API 1.5 or newer, standard channel. The [tests](tested.md) use 1.7.0 with Traefik | `kubectl get crd httproutes.gateway.networking.k8s.io -o jsonpath='{.metadata.annotations.gateway\.networking\.k8s\.io/bundle-version}'` |
| The proxies of the Gateway are Pods on the Pod network, and only they have the labels in `appGateway.pods` | `kubectl -n <namespace> get pods -l <selector> -o custom-columns=NAME:.metadata.name,HOST:.spec.hostNetwork` |
| One HTTPS listener with the host name `*.<domain>` that takes routes only from namespaces with the label `fastcluster.franshub.io/workload` | `kubectl -n <namespace> get gateway <name> -o jsonpath='{.spec.listeners[*].allowedRoutes}'` |
| No other listener of this Gateway takes routes from those namespaces | The same output |
| The domain is used for nothing else, is no subdomain of a domain with cookies that matter, and is not the domain for API addresses | The DNS zone |
| The egress of the Gateway is limited, see below | Connections from the Gateway to a Pod outside the clusters, to a worker node and to an address outside the host cluster run into a timeout |
| The controller of the Gateway has the rights that it needs and no more, and no developer has access to its namespace | `kubectl auth can-i --list --as=system:serviceaccount:<namespace>:<name>` |

**Egress of the Gateway.** The proxies of the shared Gateway may connect only to the Pods of virtual clusters, to the host API and to DNS. The
namespaces with the Pods of developers have the label `fastcluster.franshub.io/workload: "true"`. When the same Gateway serves API addresses, it
also connects to the virtual API servers: Pods with `fastcluster.franshub.io/component: apiserver` in namespaces with
`fastcluster.franshub.io/system: "true"`, TCP port 6443. The example allows both, and the console on the same Gateway; leave out the rules that you do not need. A Gateway that also serves
applications outside the clusters needs their namespaces as well; a Gateway of its own for the clusters is simpler.
[This egress policy](../examples/gateway-egress.yaml) is for Cilium and Traefik; change the namespace and the labels to those of
your Gateway. The end-to-end tests use this file.

To check it, start a Pod in the namespace of the Gateway with exactly the labels of `appGateway.pods` and no others. Let it connect to
a Pod with an open port in a namespace that is not a virtual cluster, to the kubelet of a worker node, and to a server outside the host cluster:

```sh
kubectl -n gateway run check --image=registry.k8s.io/e2e-test-images/agnhost:2.53 --labels=app.kubernetes.io/name=traefik -- pause
kubectl -n gateway exec check -- /agnhost connect --timeout=3s <address of the Pod>:<port>
kubectl -n gateway exec check -- /agnhost connect --timeout=3s <address of the node>:10250
kubectl -n gateway exec check -- /agnhost connect --timeout=3s <address outside>:443
kubectl -n gateway delete pod check
```

Each answer is `TIMEOUT`. `REFUSED` or no output means that the Gateway can reach it. Delete the Pod at once: if the Service of the Gateway
selects only these labels, the Pod gets a part of its traffic as long as it exists.

## API addresses

These hold when `apiGateway` is set. Section 19 of the design describes the feature.

| Requirement | Check |
|---|---|
| A TLS listener with the mode `Passthrough`; the Gateway never sees the content | `kubectl -n <namespace> get gateway <name> -o jsonpath='{.spec.listeners[*].tls.mode}'` |
| A domain that is not the one for applications | The values `apiGateway.domain` and `appGateway.domain` |

## Operation

The metrics `fastcluster_updates_*` and `fastcluster_lifetime_hour_seconds` are on port 8080 of the operator Pods. The chart makes
no Service and no monitor object for them.

| Requirement | Check |
|---|---|
| An alert when updates of control planes stop | `fastcluster_updates_stopped` is 1 for 15 minutes |
| An alert when a rehearsal is left on, see [the operation guide](operations.md) | `fastcluster_lifetime_hour_seconds` is below 3600 |
| Alerts for a cluster that is down, paused or holds objects | The [conditions](conditions.md) `Ready`, `SyncPaused` and `HostObjectsHeld` of the `VirtualCluster` objects |
| Clocks of all nodes and API servers are synchronized, because certificates, credentials and lifetimes depend on them | `timedatectl` on each node shows `System clock synchronized: yes`; an alert on `node_timex_sync_status` of the node exporter |
| Only administrators can change `VirtualCluster` objects, the namespace of the operator and the namespaces `vc-*` | `kubectl auth can-i update virtualclusters --as=<user>` |

**Deletion of a cluster.** The Pods get 30 seconds to stop, so it usually takes a minute or two. Pods that were stopping before finish in the
time that they had, which is at most one hour. A Pod on a node that does not answer holds the deletion until the node is back or removed
from the host cluster. The condition `Ready` of the `VirtualCluster` names the Pods that the deletion waits for.

**Before an upgrade.** A Pod can ask for at most one hour to stop, in `terminationGracePeriodSeconds` of the Pod and of its probes. A Pod
of an earlier version that asks for more keeps running after the upgrade, but its ServiceAccount token is not renewed, changes of its
Secrets and ConfigMaps do not reach it, and a new Pod with the same value is refused. Ask the owners to lower the value and to
replace these Pods before the upgrade:

```sh
kubectl get pods -A -l fastcluster.franshub.io/cluster -o json | jq -r '.items[]
  | select([.spec.terminationGracePeriodSeconds, (.spec.containers[], .spec.initContainers[]? | .livenessProbe, .startupProbe | .terminationGracePeriodSeconds?)] | map(. // 0) | max > 3600)
  | .metadata.namespace + " " + .metadata.annotations["fastcluster.franshub.io/virtual-name"]'
```
