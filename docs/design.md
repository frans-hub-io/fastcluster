# FastCluster design

License: Apache-2.0, fully open source. Stages 1 to 3 of 9 are implemented: control plane, Pods, nodes,
tokens, Services, DNS, volumes, logs and exec. A stage number in brackets, such as [3], marks planned work.

FastCluster gives a developer a Kubernetes cluster of their own inside a shared host cluster, with a fixed
resource budget. The developer is `cluster-admin` in the virtual cluster and has no rights on the host.

## 1. Versions

Checked on 2026-12-29. Rule: no release younger than two weeks.

| Component | Version | Note |
|---|---|---|
| Virtual Kubernetes | 1.37.4 | The only minor in v1. 1.38.0 is 13 days old. Older minors lack default-on manifest-based admission (section 7) |
| Host Kubernetes | 1.36, 1.37 | 1.35 reaches end of life on 2027-02-28; 1.38 is added after the e2e suite passes on it |
| Go | 1.27.5 | |
| controller-runtime / client-go | 0.25.3 / 0.37.x | controller-runtime 0.25.3 requires `k8s.io/*` 0.37.0 |
| kubebuilder | 4.16.0 | |
| kine | 0.17.9 | 0.17.10 and 0.18.0 are 12 days old |
| CoreDNS | 1.15.0 | |
| Cilium | 1.20.x | Exact patch pinned in stage 1. Only CNI tested in v1 |
| kind | 0.33.0 | |

## 2. Components

| Component | Runs in | Host API access | Virtual API access |
|---|---|---|---|
| Operator | its own namespace | see section 11 | admin, for bootstrap |
| `apiserver` (StatefulSet, 1 replica): kube-apiserver + kine over a unix socket, SQLite on a PVC | `vc-<name>-system` | none, no token mounted | n/a |
| `controller-manager` (Deployment) | `vc-<name>-system` | none, no token mounted | own client certificate |
| `syncer` (Deployment, 1 replica, Lease) | `vc-<name>-system` | see section 11 | own client certificate, `cluster-admin` |
| `coredns` (Deployment, 2 replicas) | `vc-<name>-system` | none, no token mounted | read-only |

The syncer is a separate Pod on purpose. The API server processes developer input and opens connections on the
developer's behalf (webhooks, aggregated APIs, node proxy), so it must not share a Pod with a host token.

The storage interface is the etcd endpoint passed to kube-apiserver. Moving to etcd later replaces the kine
container and changes one flag; no Go abstraction is needed.

### Namespace names

`vc-<name>` and `vc-<name>-system` are ambiguous: a cluster called `ivan-system` would get the workload namespace
`vc-ivan-system`, which is the control plane namespace of `ivan`. The CRD therefore rejects names ending in
`-system` with a CEL rule, limits the name to 40 characters, and the operator refuses to adopt an existing namespace
that does not carry the UID of this `VirtualCluster`.

## 3. `VirtualCluster` API

Cluster-scoped. Changes against the draft in the task:

| Field | Decision |
|---|---|
| `budget.cpu`, `budget.memory` | Applied to both `requests` and `limits`. Limiting only requests lets a Pod burst past the budget |
| `budget.ephemeralStorage` | New. Without it `emptyDir` and container layers use node disk outside the budget |
| `budget.storage`, `budget.pods` | `requests.storage` and `pods` |
| `isolation.podSecurity` | New: `baseline` (default) or `restricted`. The stock nginx image runs as root and fails `restricted` |
| `storageClasses` | New: list of allowed host classes, one of which can be the default. Empty means no PVC |
| `dns.upstreams` | New: up to three resolvers for names outside the cluster. Unset means the resolvers of the node |
| `nodeSelector` [4] | New: which host nodes the cluster uses. Set only by the administrator |
| `ttl` | Condition `Expiring` 7 days before the end, then deletion through `deletionPolicy`. Unset means no expiry |
| `deletionPolicy.persistentVolumeClaims` | `Retain` (default) or `Delete` |
| `status.used` | Copied from the host `ResourceQuota` status |

`Retain` conflicts with deleting the workload namespace, because namespace deletion removes every PVC in it. With
`Retain` the operator deletes everything except the PVCs and leaves `vc-<name>`, labelled
`fastcluster.franshub.io/retained=true` with the original owner and UID. A new cluster of the same name does not adopt
that namespace automatically; the condition `NamespaceRetained` tells the administrator to delete or release it.
The control plane PVC holds the virtual database and follows the same policy.

Conditions: `ControlPlaneReady`, `SyncerReady`, `QuotaApplied`, `DeletionPaused`, `HostObjectsHeld`, `Expiring`,
`NamespaceRetained`, `Ready`. Phase is derived from them and is only for display.

The console (web UI, MCP server, sign-in, audit) builds on this CRD alone; see [console.md](console.md).

## 4. Names, labels and ownership

Host name: `<slug>-<hash>`. `hash` is the first 16 hex characters of SHA-256 over `<namespace>/<name>`; `/` cannot
appear in either part, so the input is unambiguous. `slug` is `<name>` cut to 46 characters, so the result fits a
63-character DNS label. The hash is always present. Adding it only for long names would let `a-b` in `c` collide
with `a` in `b-c`.

Every host object carries:

| Key | Kind | Value |
|---|---|---|
| `fastcluster.franshub.io/cluster-uid` | label | UID of the `VirtualCluster` |
| `fastcluster.franshub.io/virtual-namespace` | label | SHA-256 prefix of the virtual namespace name |
| `fastcluster.franshub.io/virtual-name`, `virtual-namespace`, `virtual-uid` | annotation | source object |

A virtual object matches a host object when the computed name, the cluster UID and the virtual UID all match. If the name
is taken by another UID, the syncer does not touch that object and reports `HostNameConflict`. Namespaces, names and UIDs
from the virtual API are validated before they are used in an object, a log or a path.

**Virtual labels** never reach the host under their own keys, because host policies, webhooks and Services select on
labels. Key `k` becomes `v.fastcluster.franshub.io/<hash of k>`; the value is unchanged. Selectors, affinity and
topology spread use the same mapping. **Virtual annotations** are not copied as host annotations. The documentation
states this, since annotations are metadata and rejecting them would break most charts.

## 5. Pod synchronization

### Lifecycle

1. The virtual controller-manager creates a Pod. There is no virtual scheduler.
2. The syncer waits until `schedulingGates` is empty, translates the Pod and adds the finalizer
   `fastcluster.franshub.io/host`. Then it creates the token Secret, copies the referenced Secrets and ConfigMaps that
   exist, and creates the host Pod. A missing reference does not block the Pod: the kubelet reports it as on any cluster.
3. The host schedules it. The syncer posts a `Binding` with the same node name to the virtual API.
4. Host status is copied to the virtual Pod: phase, conditions, IPs and container statuses. Never before the Binding.

"Absent" in this table always means a live read, not the cache.

| Virtual Pod | Host Pod | Action |
|---|---|---|
| Live, unbound | Absent | Create |
| Live | Terminating (drain, manual delete) | Copy the status, delete the virtual Pod with the remaining grace period |
| Live | `Failed` (kubelet eviction) | Copy the status only |
| Live, bound, not finished | Absent | Set `Failed`, reason `HostPodLost`; delete it if it has a controller. It is never created again, because its volumes may be in use |
| Finished | Absent | Nothing |
| Deleting | Exists | Delete with grace `max(1, virtual grace)`. Grace 0 would free the name before the kubelet has stopped the containers |
| Deleting | Absent | Remove the finalizer, so the virtual Pod goes |
| Absent | Exists | Hold and report; see section 13 |

A rejected Pod stays `Pending` with `PodScheduled=False`, reason `FastClusterRejected`, and an Event naming each field,
for example `spec.containers[0].securityContext.privileged`. A quota refusal has the reason `BudgetExceeded` and is retried.
Other host refusals are shown as "refused by a host policy", with the detail in the syncer log. The reason is never
`Unschedulable`, because some operators delete the volumes of a Pod that has it.

The finalizer is written only through the `status` subresource, which a developer's webhook on Pods does not see. A dead
webhook therefore cannot stop Pods from starting or ending.

After creation only these changes flow down: labels, the annotations behind downward API references, container images,
`activeDeadlineSeconds` and ephemeral containers. The rest of the translation is not compared, so a new version of the
translator never touches a running Pod. An ephemeral container that is not allowed is left out and reported with the reason
`EphemeralContainerRejected`; the Pod keeps running. `kubectl debug` needs `--profile=baseline` or `restricted`, because its
default profile adds the capability `SYS_PTRACE`. In-place resize is refused, and operators create the Pod again.

A Pod that the developer bound to another node than the host chose gets an Event and no status. Its host Pod goes when the
virtual Pod is deleted.

### Events

Host Events about the Pods and volumes of a cluster are copied to the virtual objects. The object must match by host UID and
virtual UID. The text is copied only for a fixed list of reasons of the scheduler, the kubelet and the volume controllers.
Host names in it are replaced by virtual ones, and text in braces, which describes the taints of the nodes, is removed.
Every other Event keeps its reason and gets a general message, because its text can describe the host.

### Field handling

The translator builds a new Pod from an empty struct. It never copies and strips. A unit test walks the `PodSpec` type
by reflection and fails when a field has no entry in the table, so a dependency bump cannot let a new field through.
The virtual API server is pinned to the same minor as `k8s.io/api`, so unknown JSON fields cannot be stored.

**Allowed, copied:** `restartPolicy`, `terminationGracePeriodSeconds`, `activeDeadlineSeconds`, `hostAliases`,
`shareProcessNamespace`, `setHostnameAsFQDN` (false only), `os` (linux only), pod-level `resources`,
`topologySpreadConstraints` (selectors translated).

**Allowed, translated:**

| Field | Translation |
|---|---|
| `volumes`, `imagePullSecrets`, `env`, `envFrom` | References renamed; see volumes below |
| `hostname` | Virtual `hostname`, or the virtual Pod name; cut to 63 characters as kubelet does |
| `subdomain` | Not set on the host; served by virtual DNS (section 8) |
| `dnsPolicy`, `dnsConfig` | `ClusterFirst` becomes `None` with virtual CoreDNS and virtual search domains. `Default` and `None` are kept |
| `nodeSelector`, `affinity` | Labels and namespaces translated. The administrator's `nodeSelector` is added and wins. Non-empty `namespaceSelector` is rejected in v1 |
| `enableServiceLinks` | Always `false` on the host. If true virtually, the syncer writes the variables for virtual Services |
| `serviceAccountName`, `serviceAccount` (deprecated alias), `automountServiceAccountToken` | Host uses a dedicated ServiceAccount without permissions, automount `false` |
| `securityContext` | Table below |

**System-set values, accepted and not copied.** Kubernetes itself writes these, so a literal ban would reject every
Pod:

| Field | Accepted value |
|---|---|
| `tolerations` | Any, see below. Not reported when `not-ready` and `unreachable` with `NoExecute`; `disk-pressure`, `memory-pressure`, `pid-pressure`, `unschedulable` with `NoSchedule` (DaemonSet controller). Exact match on key, operator and effect |
| `priorityClassName`, `priority`, `preemptionPolicy` | Any, see below |
| `schedulerName` | `default-scheduler` |
| `nodeName` | Only when it equals the node the syncer bound. A Pod created with `nodeName` is rejected |

**Ignored fields.** Tolerations and priority are accepted, never copied, and reported by one Event `FieldIgnored` and the Pod
condition `fastcluster.franshub.io/FieldsIgnored`. Dropping a toleration only narrows where a Pod runs, and admission in the
virtual cluster can write a priority into Pods whose authors did not ask for one.

**Rejected:** `hostNetwork`, `hostPID`, `hostIPC`, `runtimeClassName`, `overhead`,
`resourceClaims`, `readinessGates`, `hostnameOverride`, `workloadRef`, `schedulingGroup`, `evictionResponders`,
and everything not listed here.

**Containers** (regular, init and ephemeral go through the same function):

| Fields | Handling |
|---|---|
| `name`, `image`, `command`, `args`, `workingDir`, `resources`, `imagePullPolicy`, `stdin`, `stdinOnce`, `tty`, `volumeMounts`, `volumeDevices`, `terminationMessagePath`, `terminationMessagePolicy`, `restartPolicy`, `restartPolicyRules` | Copied |
| `ports` | `hostPort` and `hostIP` rejected |
| `livenessProbe`, `readinessProbe`, `startupProbe`, `lifecycle` | Copied; a `host` in `httpGet` or `tcpSocket` is rejected, because kubelet would connect there from the node |
| `env`, `envFrom` | Translated |
| `resizePolicy` | Rejected unless it is the default |
| `targetContainerName` (ephemeral) | Copied |

**Security context:**

| Field | Handling |
|---|---|
| `runAsUser`, `runAsGroup`, `runAsNonRoot`, `readOnlyRootFilesystem`, `allowPrivilegeEscalation`, `fsGroup`, `fsGroupChangePolicy`, `supplementalGroups`, `supplementalGroupsPolicy` | Copied |
| `capabilities.drop` | Copied |
| `capabilities.add` | Only `NET_BIND_SERVICE`, which is in the default runtime set. Others rejected |
| `seccompProfile`, `appArmorProfile` | `RuntimeDefault` allowed and set when absent (seccomp). `Unconfined` and `Localhost` rejected |
| `privileged`, `procMount` | `false` and `Default` only |
| `sysctls`, `seLinuxOptions`, `seLinuxChangePolicy`, `windowsOptions` | Rejected |

**Volumes:** `configMap`, `secret`, `emptyDir`, `downwardAPI`, `persistentVolumeClaim`, `ephemeral` and `projected` with
the sources `configMap`, `secret`, `downwardAPI`, `serviceAccountToken`. `ephemeral` becomes a reference to the PVC that
the virtual controller creates. All other types are rejected, including `hostPath`, `nfs`, inline `csi` and `image`.

**Secrets:** the host type is always `Opaque`, or the two Docker config types for pull secrets. A
`kubernetes.io/service-account-token` type is never copied: the host token controller would fill that Secret with a
real host token.

### Downward API

`metadata.name`, `metadata.namespace`, `metadata.uid`, `spec.serviceAccountName`, single labels and annotations are
stored as host Pod annotations, and each `fieldRef` is rewritten to read that annotation. This also avoids `$(VAR)`
expansion of developer-controlled text. For volumes that expose all labels or annotations, the syncer renders the
kubelet file format into one annotation, so later changes still reach the file. `status.podIP`, `status.hostIP`,
`spec.nodeName` and `resourceFieldRef` work natively.

## 6. API address and ServiceAccount tokens

**Address.** The syncer sets `KUBERNETES_SERVICE_HOST`, `KUBERNETES_SERVICE_PORT`, `KUBERNETES_SERVICE_PORT_HTTPS` and
the `KUBERNETES_PORT*` family in every container. kubelet injects the host values even with service links disabled, but
variables defined on the container take precedence. The value is the ClusterIP of the virtual API Service, which is in
the serving certificate.

**Tokens.** For every `serviceAccountToken` projection, including the default one:

1. Request a token from the virtual `TokenRequest` API, bound to the virtual Pod name and UID, with the requested
   audience and lifetime.
2. Store it in a host Secret for this Pod, before the Pod is created.
3. Replace the projection source with that Secret, same path and mode. The CA comes from the virtual
   `kube-root-ca.crt`.
4. Renew at 80 % of the lifetime, at 50 % when it is under 30 minutes, and at least once a day, with jitter.
5. Set the host Pod as owner of the Secret once the Pod exists, so it is garbage collected.

Audience and lifetime are passed on unchanged. As on any cluster with the Kubernetes defaults, the token of the default
projection is signed for one year, so that old clients which never read the file again keep working. Every other token is
signed for exactly the requested time. All of them end 60 seconds after the Pod's `deletionTimestamp`.

## 7. Services

The virtual and host ClusterIP must be equal, because the host CNI implements it, and the field is immutable.

**Decision:** a mutating webhook served by the syncer handles Service create and the change from `ExternalName`. It
creates the host Service first, receives the host-allocated IP and sets it on the virtual object in the same request.

- The webhook is loaded from a file through manifest-based admission control (beta, on by default in 1.37). A
  `cluster-admin` cannot see, change or delete it. It must use `clientConfig.url`, which points to the syncer Service.
- The virtual service CIDR equals the host's, read by the operator from the host `ServiceCIDR` objects. Otherwise the
  virtual API server refuses the address.
- Dry-run requests create nothing. `failurePolicy: Fail`: while the syncer is down, Services cannot be created, and
  nothing else is affected.
- A create for a name that exists is refused with 409 `AlreadyExists`, and the host Service is not changed.
- If the virtual create fails after the webhook, the host Service is left marked `pending` and removed later. It is the one
  object without a virtual UID, because the webhook runs before the UID exists.
- The reconciler compares the addresses, since a developer's own webhook can change the result. A difference is reported as
  `ServiceAddressConflict`.

The same mechanism loads three policies: one keeps built-in API groups from being redirected to an aggregated API server, one
refuses to remove our finalizer from an object that is being deleted, one refuses `pods/resize`.

Rejected alternatives: requesting the virtual IP on the host (separate allocators collide), recreating the virtual
Service after sync (changes the UID and breaks owner references), an API proxy in front of the API server (a new
critical path for every request).

| Case | Handling |
|---|---|
| Selector | Translated labels plus the virtual namespace label; the host computes endpoints |
| Headless | Not created on the host; DNS only |
| No selector | The host Service gets a selector that matches no Pod, so that the host removes the endpoints of an earlier selector. Once the host has that selector, virtual EndpointSlices are copied, but only addresses that a running Pod of this cluster has now. Checked again when a Pod changes. Others are left out and reported as `EndpointRejected` |
| `NodePort`, `LoadBalancer` | Host Service stays `ClusterIP`; an Event explains it. Host quota sets both counts to 0 |
| `externalIPs`, `externalName` on the host | Never copied |
| `default/kubernetes` | Its virtual ClusterIP is the first address of the CIDR, which on the host is the host API. DNS returns the virtual API Service IP instead, and NetworkPolicy closes the host address |

## 8. DNS

One CoreDNS Deployment per cluster, in the system namespace so it does not use the budget. It reads Services and
EndpointSlices from the virtual API with the `kubernetes` plugin, through a user that can read nothing else. Other names go
to the resolvers of the node or to `spec.dns.upstreams`, not to the host CoreDNS, so the names of host Services are not
visible. Names inside the cluster domain and reverse names of private and Service ranges are never forwarded.
`kubernetes.default` gives the address of the virtual API Service.

The virtual EndpointSlice controller builds slices from synced Pod IPs and the virtual `hostname` and `subdomain`, so
headless Services and names such as `web-0.nginx.default.svc.cluster.local` work without host objects.

Limitation: `hostname -f` returns the short name. Setting `subdomain` on the host would write the host namespace into
`/etc/hosts`. The full name still resolves through DNS. Stage 3 tests this with a real StatefulSet.

## 9. Nodes, logs, exec and port-forward

The syncer creates a virtual Node for each host node that matches `nodeSelector` and has no `NoSchedule` or `NoExecute`
taint outside `node.kubernetes.io/*`. A cordoned node, or one under pressure, stays visible and shows `unschedulable`:
logs must work during a drain, and database operators move their primary when they see a cordon. All matching nodes are shown, not only used ones, because DaemonSet needs them. Copied: name, readiness,
architecture, OS, kubelet version, allocatable (capped by the budget), and the labels `kubernetes.io/hostname`, `os`,
`arch`, `topology.kubernetes.io/zone`, `region`. Other labels, annotations, images and addresses are not copied.

`NotReady` is prevented by not running the node lifecycle controller. The `TaintNodesByCondition` admission plugin is
also off; it adds a `not-ready` taint to each new Node that only that controller removes.

On a cordoned node a DaemonSet still creates its Pod, because tolerations are not copied. That Pod stays `Pending` until the
node is uncordoned.

**Streaming.** kube-apiserver asks the kubelet at the Node's address and `daemonEndpoints` port. Every virtual Node
points to the syncer Service. The syncer serves the kubelet paths `/containerLogs`, `/exec`, `/attach` and
`/portForward`:

1. It accepts only the client certificate the operator issued to this virtual API server, signed by a CA used for nothing
   else.
2. It resolves the virtual Pod to the host Pod and checks the cluster UID and virtual UID.
3. It opens the same subresource on the host API with its own Role and joins the two streams. The host request is built from
   parsed options. Of the headers only those of the protocol upgrade are passed on. Errors show the virtual names.

A node that no longer qualifies stays visible while a Pod of the cluster runs on it. A node that left the host shows
`Ready=Unknown` until no Pod refers to it.

Other kubelet paths return 404. `kubectl top` and HPA on CPU or memory therefore do not work in v1.

A developer can edit Node objects. The syncer restores them, and the API server's egress policy keeps a changed
address from reaching anything outside the allowed list.

## 10. Virtual control plane configuration

**Controllers turned off:**

| Controller | Reason |
|---|---|
| `node-ipam`, `node-lifecycle`, `taint-eviction`, `device-taint-eviction`, `ttl` | Nodes belong to the host |
| `pod-garbage-collector` | Force-deletes Pods whose Node is missing. A deleted pseudo-node would delete workloads. The syncer handles orphans |
| `persistentvolume-binder`, `persistentvolume-attach-detach`, `persistentvolume-expander`, `selinux-warning` | Volumes belong to the host |
| `certificatesigningrequest-*`, `podcertificaterequest-cleaner`, `kube-apiserver-serving-clustertrustbundle-publisher` | No kubelets to sign for; the signing key stays out of the controller-manager |
| `bootstrap-signer`, `token-cleaner` | No node join |
| `resourceclaim`, `resourcepoolstatusrequest` | DRA is out of scope |

All others stay on, including `ephemeral-volume`, `endpointslice`, `root-ca-certificate-publisher`, `disruption`,
`persistentvolumeclaim-protection` and the garbage collector.

**Admission plugins turned off:** `DefaultTolerationSeconds` (the host adds its own), `TaintNodesByCondition`.

**API server access:** anonymous requests only for `/livez` and `/readyz`; authentication through a configuration
file, so OIDC in stage 6 needs no restart. Developer credentials are bound to `cluster-admin` through a
ClusterRoleBinding and are never in `system:masters`, which cannot be revoked. Until stage 6 the kubeconfig uses a
client certificate valid for 24 hours, reissued by the operator.

**Certificates:** separate CAs for serving, clients, front proxy and kubelet clients, plus the ServiceAccount key.
All are Secrets in the system namespace. Leaf certificates rotate at two thirds of their lifetime.

## 11. Host isolation

**Quota.** `ResourceQuota` in `vc-<name>`: `requests` and `limits` for CPU, memory and ephemeral storage,
`requests.storage`, `pods`, counts for PVC, Secrets, ConfigMaps and Services, zero NodePort and LoadBalancer.
`LimitRange` supplies default requests and limits, because a compute quota refuses Pods without them. The control plane
has its own fixed limits, outside the budget. The administrator sees both in the capacity calculation.

**Pod Security Admission.** `vc-<name>` enforces `isolation.podSecurity`. `vc-<name>-system` enforces `restricted`.

**NetworkPolicy.** Both namespaces deny ingress and egress by default. Standard NetworkPolicy is used where it is
enough. Access to the host API needs a `CiliumNetworkPolicy` with the `kube-apiserver` entity, because in Cilium an
`ipBlock` does not match node addresses by default.

| From | Allowed to |
|---|---|
| Developer Pods | Pods of the same cluster, CoreDNS, virtual API, internet without private and link-local ranges |
| API server | Developer Pods (webhooks, aggregated APIs), syncer, DNS |
| controller-manager | Virtual API |
| CoreDNS | Virtual API, port 53 of the resolvers |
| Syncer | Virtual API, host API |

**Virtual NetworkPolicies.** Host policies add up, so a copy alone could never close anything. The open rules of the host
isolation therefore select only Pods without the labels `isolated-ingress` and `isolated-egress`. The syncer sets a label
when a virtual policy selects the Pod for that direction. It is the first thing that the syncer writes for a running Pod, in
a request of its own, so no other failure keeps a Pod open. If the host refuses it, the Pod gets an Event
`NetworkPolicyNotApplied` and the syncer tries again. From then on only the translated policies allow traffic, and each
of them allows at most what the open rules did:

| Virtual peer | Host |
|---|---|
| `podSelector`, `namespaceSelector` | Translated labels, the label of this cluster and the matching virtual namespaces. Followed when namespace labels change |
| No peers | All Pods of this cluster, its API server and DNS server, and for egress the internet without the closed ranges |
| `ipBlock` in egress | The same block without the closed ranges. A block inside a closed range is refused |
| `ipBlock` in ingress | Refused, because nothing outside the cluster reaches its Pods |
| A block with the address of the virtual API server | The API server Pods |
| `k8s-app: kube-dns` in `kube-system` | The DNS server Pods |

A virtual policy covers traffic with the Pods and servers of its own cluster and with addresses outside. It does not
cover what the host itself opens to a Pod: probes of the kubelet, and any other source that the administrator allows.

A refused peer allows nothing, the Pods stay closed for it, and the policy gets an Event `NetworkPolicyRejected`. Nothing
falls back to open.

**Syncer permissions.** The chart installs three ClusterRoles. The operator binds the first two with RoleBindings, so they
apply only in the two namespaces of the cluster.

| Scope | Rule | Reason |
|---|---|---|
| `vc-<name>` | Pods, Secrets, ConfigMaps, Services, PVCs, EndpointSlices, NetworkPolicies: get, list, watch, create, patch, delete | Synchronization |
| `vc-<name>` | `pods/log` get; `pods/exec`, `pods/attach`, `pods/portforward` create and get; `pods/ephemeralcontainers` patch | Streaming and `kubectl debug` |
| `vc-<name>` | Events, ResourceQuotas: read | Scheduling and quota messages |
| `vc-<name>-system` | Lease `syncer` and ConfigMap `syncer-state`, by name: get, update | Leader election, state record. Certificates are mounted, not read |
| Cluster | Nodes, StorageClasses: get, list, watch | Virtual nodes and copies of allowed classes. No namespaced alternative |

It cannot create Roles, read other namespaces or read host PersistentVolumes.

**Operator permissions.** Cluster-wide it manages namespaces and bindings. It may `bind` only the named ClusterRoles of the
chart, and has no `escalate` or `impersonate`. In each `vc-*` namespace it binds itself to a ClusterRole for Secrets and
the other kinds it manages there, so it cannot read Secrets anywhere else. A `ValidatingAdmissionPolicy` limits its writes to
its own namespace and to namespaces with a cluster UID label.

**Host admission policies.** Two more policies hold for every user in workload namespaces, and a third for the syncers: Pods need the `workload`
ServiceAccount without a token and limits above zero, and cannot choose a node, a runtime class, foreign tolerations or a
volume type outside the list; Secrets cannot have the type `kubernetes.io/service-account-token`; Services have the type
`ClusterIP` and no external addresses; PVCs ask for a new and empty volume. They repeat the most
important rules of the translator independently of it.

The policy for PVCs also keeps a syncer from choosing the volume later. The policy for syncers lets them write only
translated NetworkPolicies, with the peers from the table in section 10.

**Load.** Each syncer limits its own request rate. The fair queuing built into Kubernetes separates them on the host.

## 12. Storage

- PVCs are copied when their class is in `spec.storageClasses`. Otherwise they stay `Pending` with an Event.
- Allowed StorageClasses appear in the virtual cluster without parameters. The syncer reverts edits; the host class is never
  changed.
- When the host PVC is bound, the syncer sets `volumeName` and the status of the virtual PVC. There are no virtual
  PersistentVolumes: `kubectl get pv` is empty, and the syncer needs no access to host PVs.
- A bound claim whose host PVC is missing becomes `Lost`. It never gets a new disk, because an empty disk under a database
  is a silent loss of data.
- The host PVC is deleted after the last virtual Pod has stopped using the virtual PVC. The virtual PVC goes last.
- A Pod waits with the reason `VolumeInUse` while a held object (section 13) uses or is its volume. Two Pods that do not know
  each other must not write to one disk.
- `WaitForFirstConsumer` works, since the host sees the Pod and the PVC. Expansion copies the larger request.
- `dataSource`, `dataSourceRef`, `volumeAttributesClassName`, `volumeName` and `selector` are rejected in v1.

## 13. Deletion and recovery

**The syncer never deletes a host object because its virtual object is absent.** An absent object cannot be told from a
database that is empty, new or restored. The finalizer keeps every virtual object until its host object is gone, so a wish
to delete is always visible as a `deletionTimestamp`, also when the syncer was down at that moment.

Before every host delete all of these must hold, by live reads:

1. The database is the known one (below).
2. The virtual object exists with the recorded UID and has a `deletionTimestamp`.
3. The host object carries the UID of this cluster and of that virtual object. The request repeats the host UID as a
   precondition.

**Known database.** Controllers in an old copy of the database delete and create objects too, and their requests look like the
developer's. Therefore a counter, the epoch, is stored on both sides and grows every minute.

| Record | Keys |
|---|---|
| Host ConfigMap `syncer-state` in `vc-<name>-system` | `kubeSystemUID`, `epoch`, `next`, `paused`, `held`, `heldCount`, `acceptToken` |
| Virtual ConfigMap `kube-system/fastcluster-store` | `epoch` |

The database is known when the UID of the virtual `kube-system` namespace is the recorded one and the virtual value equals
`epoch` or `next`. The comparison is only for equality. Each step makes three writes (host `next`, virtual `epoch`, host
`epoch`), and a crash after any of them leaves a valid record. An empty host record is accepted only when the host has no
object of this cluster. `syncer-state` is a record and not configuration: only the syncer writes it.

**Pause.** With an unknown database the syncer neither creates nor deletes on the host, and does not mark anything as failed.
Running Pods keep running. Where the objects match, their status is still copied, their tokens are renewed, and logs and exec
work. The state is in the metric `fastcluster_syncer_paused`, the key `paused` and the condition `DeletionPaused`.

**Restart of the virtual API server.** Watches can stay open and silent after a database was replaced. The syncer reads the
identity Lease of the API server every five seconds, stops writing when that fails, and exits when the server is back or is
another one. The new process starts with new caches and a new check.

**Held objects.** A host object without a virtual one is kept and reported: metric `fastcluster_syncer_held_objects`, keys
`held` and `heldCount`, condition `HostObjectsHeld`. The operator treats the record as untrusted text and limits its form and
length. Conditions follow within two minutes. While paused, the record also has an accept token, a hash over the database and
the UIDs of the held objects. To resume after a restore, the administrator puts this token into an annotation on the
`VirtualCluster` [5]. The approval removes held Pods and Services, never a PVC.

**Derived objects.** NetworkPolicies and EndpointSlices hold no data, and one that stays would keep traffic open. They are the
exception: the syncer deletes them when a live read shows that the virtual object is gone and the database is the known one.
An address in a host EndpointSlice goes even earlier: as soon as no running Pod of the cluster has it. That check reads
only the host, so it also works while the syncer is paused or the virtual API server does not answer.

**Metrics.** Besides the two above, the syncer reports the epoch and the time of its last check, objects that are not in step
with the host and the age of the oldest, refused Pods by field, the remaining life of the ServiceAccount token that ends
first, and the duration of the Service webhook. No label has a name from the virtual cluster as its value.

**Unused copies.** Copies of Secrets and ConfigMaps are not deleted with their source, because a running Pod needs them for a
restart. Every five minutes the syncer deletes those older than ten minutes that no host Pod refers to.

**Backup.** SQLite with kine supports one instance. v1 offers volume snapshots of the control plane PVC by the
administrator.

## 14. Not in v1

Requested exclusions: several hosts, HA control plane, private nodes, sleep mode, billing.

Found during design, and visible to developers:

- Virtual `NetworkPolicy` objects are stored but not enforced until stage 4 adds their translation.
- Ingress and Gateway API objects are not synced, so there is no public address for applications.
- `kubectl top`, HPA by resource metrics, PodDisruptionBudget against host drains, in-place resize, volume snapshots.
- Annotations that a host CNI or sidecar injector would read have no effect.

## 15. Tests that prove the design

| Decision | Test | Stage |
|---|---|---|
| Field table is complete | Reflection test over `PodSpec`, container and security context types | 2 |
| Forbidden fields | One negative test per row, for regular, init and ephemeral containers | 2 |
| No host token in Pods | Pod with a `service-account-token` Secret; assert no host token in the Pod | 2 |
| Namespace ambiguity | `ivan` and `ivan-system`: the second is refused | 1 |
| Reconcile is idempotent | Second reconcile makes no write requests | 1 |
| Service IP | 100 parallel creates in two clusters; IPs equal on both sides | 3 |
| Volumes | A StatefulSet keeps its data over a restart; a lost volume is not replaced; a held volume is not mounted | 3 |
| Streaming | Every certificate but that of the API server gets 401; a held Pod and other kubelet paths get 404 | 3 |
| Webhook cannot be removed | `cluster-admin` deletes all webhook configurations; Services still work | 3 |
| Isolation | Pod to Pod, Pod to host API and Pod to the other virtual API across clusters all fail | 1, 3 |
| Unknown database | Empty database and old copy: no host Pod is deleted or created | 2, 5 |
| Crash safety | The process ends after the n-th write, for every n, during create and delete | 2 |
| Two operators | Two clusters run different CloudNativePG versions; both databases answer; no CRD of them is on the host | 4 |
| Operators cope | A changed resource request replaces the Pods; a cordon moves the primary | 4 |
| Common charts | cert-manager, CloudNativePG, Strimzi and Traefik go through the translator, compared with golden files | 4 |
| NetworkPolicy only narrows | Every translated rule is checked against the isolation; the host refuses wide policies of a syncer | 4 |
| EndpointSlices | An address of another cluster is reported and gets no traffic | 4 |
| Developer webhooks | A webhook that cannot be reached does not stop Pods | 2 |

## 16. Open questions

1. Should applications be exposed through Gateway API? Planned after v1.
2. Should Pods always run in a user namespace (`hostUsers: false`)? GA since 1.36. Planned as an administrator option,
   off by default until storage drivers are tested.

## 17. Differences from the first specification

| Difference | Reason |
|---|---|
| Tolerations and priority are ignored and reported instead of rejected | They never reach the host, and rejecting them would stop common charts |
| Syncer rights are RoleBindings to ClusterRoles of the chart instead of Role objects | Same rights in the same namespaces; the operator need not hold them itself |
| The syncer may update one ConfigMap, its own state record | The record must survive a restart. It is not configuration |
| Grace period 0 becomes 1 on the host | The name must stay taken until the containers have stopped |
| No creates either while the database is unknown | An old database could start a second writer on a volume |
| A Pod evicted on the host shows `Failed` instead of being deleted | Same as on any cluster; Jobs rely on it |
| No virtual PersistentVolumes; a lost disk gives `Lost` | Section 12 |
| Deletes wait for the syncer | Same as a stopped kubelet; the price of the finalizer |
