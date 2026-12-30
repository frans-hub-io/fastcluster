# Host requirements

What a host cluster must provide before FastCluster is installed, and how to check it. [design.md](design.md) has the reasons.
A requirement in the first four sections holds for every installation. The others hold when the feature is used.

In the examples `kubectl` works on the host cluster, and `demo` is a virtual cluster made for the check.

## Kubernetes

| Requirement | Check |
|---|---|
| Kubernetes 1.36 or 1.37 on the API servers and on all nodes. The tests run on 1.37 | `kubectl version`; `kubectl get nodes` |
| Linux nodes of one architecture, or images for each one | `kubectl get nodes -L kubernetes.io/arch,kubernetes.io/os` |
| The admission plugins `ValidatingAdmissionPolicy`, `ResourceQuota`, `LimitRanger` and `PodSecurity` are on, as by default | None of them is in `--disable-admission-plugins` of the API servers |
| The policies of the chart and their bindings are there and their failure policy is `Fail` | `kubectl get validatingadmissionpolicies,validatingadmissionpolicybindings \| grep fastcluster` |
| No tool changes or deletes objects in the namespaces `vc-*`, and no other person has rights there | `kubectl auth can-i --list -n vc-demo --as=<user>` for a user who is no administrator |
| Mutating webhooks of the host leave `vc-*` alone or accept that Pods there keep the ServiceAccount `workload` and run without a token | `kubectl get mutatingwebhookconfigurations -o yaml`, field `namespaceSelector` |
| The Pod garbage collector of the host runs with its default threshold or a lower one | `--terminated-pod-gc-threshold` of the controller manager |

## Capacity

The budget of a cluster limits what its Pods use. These parts are outside of it.

| Part | For each cluster | Check |
|---|---|---|
| Control plane | The requests of the four workloads in `vc-<name>-system` and one volume of 5 GiB | `kubectl -n vc-demo-system describe pods`; `kubectl get pvc -A --field-selector metadata.name=state` |
| Objects in the database of the host | Up to 1000 Secrets, 1000 ConfigMaps, 400 EndpointSlices, 200 NetworkPolicies, 200 Services, 100 claims, 50 routes, and Pods up to the budget and 500 more | An alert on the size of the database, for example `apiserver_storage_size_bytes`, well below the quota of etcd |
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

**There is room for identities.** Cilium has at most 65,535 identities in a cluster. It makes a new one for every new set of
labels, and removes one that nobody uses after 30 to 45 minutes with its default settings. Cilium leaves labels such as
`pod-template-hash` out by default. FastCluster cannot, because a virtual policy may select them, so a virtual cluster needs more
identities than the same workload in a namespace of the host. Measured with Cilium 1.20:

| Workload | New identities in a virtual cluster | In a namespace of the host |
|---|---|---|
| A Deployment of 3 with 5 revisions | 5 | 1 |
| A StatefulSet of 5 | 5 | 1 |
| 3 Jobs | 3 | 3 |
| 10 changes of a label of one Pod, 12 seconds apart | 3 to 4 | 3 to 5 |

Cilium takes several changes of one Pod together, so the last row varies from run to run and is below the number of changes.

Plan with one identity for each Pod, and add those of the last 45 minutes: one for each revision of a workload, each Job, and at most one for each
change of a label. Set an alert at half of the limit, for example on `cilium_identity`. `test/e2e/identities.sh` repeats the measurement.

**Address blocks.** The value `hostCIDRs` of the chart has the Pod range and the node range of the host, further
`ServiceCIDR` objects, and every other address that belongs to the platform and not to the internet:

- public addresses of the nodes, the host API and the load balancers;
- addresses in public space at which the cloud serves DNS, health checks or metadata;
- the prefix of a NAT64 gateway, for example `64:ff9b::/96`, if the network has one.

```sh
kubectl get nodes -o jsonpath='{range .items[*]}{.spec.podCIDRs}{" "}{.status.addresses[*].address}{"\n"}{end}'
kubectl get servicecidrs
kubectl -n fastcluster get deploy fastcluster-operator -o jsonpath='{.spec.template.spec.containers[0].args}'
```

**The clusters are separate.** After the installation, start a Pod in each of two virtual clusters. A connection from one to the address of the
other, to a node, and to the host API must run into a timeout, and one inside the cluster must work.

## Nodes and storage

| Requirement | Check |
|---|---|
| The container runtime applies limits for CPU, memory and process ids | The kubelet has a `podPidsLimit` |
| Nodes for developers are apart from the control plane of the host | `kubectl describe nodes \| grep Taints` |
| The StorageClass of the control planes has durable volumes: a write that was confirmed survives the loss of power. The database of a cluster is on one volume, and there is one copy | The documentation of the driver; the value of `spec.controlPlane.storage.className` or the default class |
| If clusters must be restored, the driver offers snapshots and somebody takes them | `kubectl get volumesnapshotclasses` |
| Every class in `spec.storageClasses` has the reclaim policy that the data needs | `kubectl get storageclasses` |

## Application addresses

These hold when `appGateway` is set. Section 20 of the design describes the feature.

| Requirement | Check |
|---|---|
| Gateway API 1.5 or newer, standard channel | `kubectl get crd httproutes.gateway.networking.k8s.io -o jsonpath='{.metadata.annotations.gateway\.networking\.k8s\.io/bundle-version}'` |
| The proxies of the Gateway are Pods on the Pod network, and only they have the labels in `appGateway.pods` | `kubectl -n <namespace> get pods -l <selector> -o custom-columns=NAME:.metadata.name,HOST:.spec.hostNetwork` |
| One HTTPS listener with the host name `*.<domain>` that takes routes only from namespaces with the label `fastcluster.franshub.io/workload` | `kubectl -n <namespace> get gateway <name> -o jsonpath='{.spec.listeners[*].allowedRoutes}'` |
| No other listener of this Gateway takes routes from those namespaces | The same output |
| The domain is used for nothing else, is no subdomain of a domain with cookies that matter, and is not the domain for API addresses | The DNS zone |
| The egress of the Gateway is limited, see below | A connection from the Gateway to a Pod outside the clusters runs into a timeout |
| The controller of the Gateway has the rights that it needs and no more, and no developer has access to its namespace | `kubectl auth can-i --list --as=system:serviceaccount:<namespace>:<name>` |

**Egress of the Gateway.** The proxies of the shared Gateway may connect only to the Pods of virtual clusters, to the host API and to DNS. The
namespaces with the Pods of developers have the label `fastcluster.franshub.io/workload: "true"`. A Gateway that also serves
applications outside the clusters needs their namespaces as well; a Gateway of its own for the clusters is simpler.
[examples/gateway-egress.yaml](../examples/gateway-egress.yaml) is a policy for Cilium and Traefik; change the namespace and the labels to those of
your Gateway. The end-to-end tests use this file.

To check it, start a Pod with the labels of the Gateway in its namespace, and let it connect to a Pod with an open port in a namespace
that is not a virtual cluster:

```sh
kubectl -n gateway run check --image=registry.k8s.io/e2e-test-images/agnhost:2.53 --labels=app.kubernetes.io/name=traefik -- pause
kubectl -n gateway exec check -- /agnhost connect --timeout=3s <address of the Pod>:<port>
kubectl -n gateway delete pod check
```

The answer is `TIMEOUT`. `REFUSED` or no output means that the Gateway can reach it.

## API addresses

These hold when `apiGateway` is set. Section 19 of the design describes the feature.

| Requirement | Check |
|---|---|
| A TLS listener with the mode `Passthrough`; the Gateway never sees the content | `kubectl -n <namespace> get gateway <name> -o jsonpath='{.spec.listeners[*].tls.mode}'` |
| A domain that is not the one for applications | The values `apiGateway.domain` and `appGateway.domain` |

## Operation

| Requirement | Check |
|---|---|
| An alert when updates of control planes stop | `fastcluster_updates_stopped` is 1 for 15 minutes |
| Alerts for a cluster that is paused or holds objects | The conditions `DeletionPaused` and `HostObjectsHeld`; `fastcluster_syncer_paused`, `fastcluster_syncer_held_objects` |
| Clocks of all nodes and API servers are synchronized | Certificates, credentials and lifetimes depend on them |
| Only administrators can change `VirtualCluster` objects, the namespace of the operator and the namespaces `vc-*` | `kubectl auth can-i update virtualclusters --as=<user>` |
