# FastCluster design

How FastCluster works and why, for people who change it or decide whether to trust it. It describes FastCluster 0.1
as it is built. To install it, read [the installation guide](install.md); what it does not do is in [the list of limits](limits.md).

FastCluster gives a developer a Kubernetes cluster of their own inside a shared host cluster, with a fixed
resource budget. The developer is `cluster-admin` in the virtual cluster and has no rights on the host.

## 1. Versions

Checked on 2026-12-29. Rule: no release younger than two weeks.

| Component | Version | Note |
|---|---|---|
| Virtual Kubernetes | 1.37.4 | The only minor. 1.38.0 was too young. Older minors lack default-on manifest-based admission (section 7) |
| Host Kubernetes | 1.36, 1.37 | 1.35 reaches end of life on 2027-02-28; 1.38 is added after the e2e suite passes on it |
| Go | 1.27.5 | |
| controller-runtime / client-go | 0.25.3 / 0.37.x | controller-runtime 0.25.3 requires `k8s.io/*` 0.37.0 |
| kubebuilder | 4.16.0 | |
| kine | 0.17.9 | 0.17.10 and 0.18.0 are 12 days old |
| CoreDNS | 1.15.0 | |
| Cilium | 1.20.x | The tests pin the exact patch. The only network plugin that they cover |
| Gateway API (host) | 1.7.0 | Needed only when an administrator sets a Gateway for the addresses of sections 19 and 20. `HTTPRoute` and `TLSRoute` are `v1` in the standard channel since 1.5. 1.7.1 is 12 days old |
| kind | 0.33.0 | |

## 2. Components

| Component | Runs in | Host API access | Virtual API access |
|---|---|---|---|
| Operator | its own namespace | see section 11 | admin, for bootstrap |
| `apiserver` (StatefulSet, 1 replica): kube-apiserver + kine over a unix socket, SQLite on a PVC | `vc-<name>-system` | none, no token mounted | n/a |
| `controller-manager` (Deployment) | `vc-<name>-system` | none, no token mounted | own client certificate |
| `syncer` (Deployment, 1 replica, Lease) | `vc-<name>-system` | see section 11 | own client certificate, `cluster-admin` |
| Console (optional, see [the console guide](console.md)) | namespace of the operator | `VirtualCluster` objects and one Lease | none; it never connects to a virtual API server |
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

Cluster-scoped. Only administrators of the host and the console write this object; a developer never does. Where a
section says who may set a field, it means which rule of the console leads to it (section 18).

| Field | Meaning |
|---|---|
| `owner` | Object with `kind` (`User`, `Team` or `Robot`) and `name`. It says who answers for the cluster. It gives no rights by itself (section 18) |
| `team` | Optional. It can be set once and never changes after that. Required for the kinds `Team` and `Robot` |
| `budget.cpu`, `budget.memory` | Applied to both `requests` and `limits`. So a Pod cannot burst past the budget |
| `budget.ephemeralStorage` | Without it `emptyDir` and container layers use node disk outside the budget |
| `budget.storage`, `budget.pods` | `requests.storage` and `pods` |
| `isolation.podSecurity` | `baseline` (default) or `restricted`. The stock nginx image runs as root and fails `restricted` |
| `storageClasses` | List of allowed host classes, one of which can be the default. Empty means no PVC |
| `dns.upstreams` | Up to three resolvers for names outside the cluster. Unset means the resolvers of the node |
| `nodeSelector` | Which host nodes the cluster uses. Set only by the administrator |
| `egress` | What the developer's Pods may reach outside the cluster (section 21) |
| `routing.gateway` | `None` (default) or `Shared`, which gives applications an address (section 20) |
| `lifetime.idleTimeout`, `lifetime.maxAge` | The cluster ends after a time without activity, and at the latest at a fixed age (section 22) |
| `deletionPolicy.persistentVolumeClaims` | `Retain` (default) or `Delete`. The console always sets `Delete`, because a self-service cluster that leaves its volumes behind also blocks its name |
| `status.used` | Copied from the host `ResourceQuota` status |

`Retain` conflicts with deleting the workload namespace, because namespace deletion removes every PVC in it. With
`Retain` the operator removes the workloads and keeps each namespace of the cluster that has a claim, labelled
`fastcluster.franshub.io/retained=true` with the owner: always `vc-<name>-system`, which has the database volume, and `vc-<name>`
when the developer has claims there. A new cluster of the same name does not adopt such a
namespace. Its condition `NamespaceConflict` is true, with the reason `NamespaceRetained`, until the administrator has saved the
data and deleted the namespace. The reason `NamespaceForeign` says that the namespace never belonged to a virtual cluster.
The control plane PVC holds the virtual database and follows the same policy.

Conditions: `Ready`, `ControlPlaneReady`, `ControlPlaneCurrent`, `QuotaApplied`, `EgressApplied`, `RoutingReady`, `Expiring`,
`SyncPaused`, `HostObjectsHeld` and `NamespaceConflict`. Phase is derived from them and is only for display.

Further status fields: `lastActivity`, `expiryReason` and
`idleNoticeSince` (the start of the notice period, section 22), `lifetime` (the lifetime that the operator has seen last,
and when it changed, section 22), `certificateAuthority` (the public certificate that
a kubeconfig needs), `routing`, `refused` (section 24).

A name must not contain `--`: host names of applications use it as the separator (section 20).

Retained namespaces are listed with `kubectl get namespaces -l fastcluster.franshub.io/retained=true`; each carries the kind and
name of the last owner.

The console (web UI, MCP server, sign-in, audit) builds on this CRD alone; see [the console guide](console.md).

## 4. Names, labels and ownership

Host name: `<slug>-<hash>`. `hash` is the first 16 hex characters of SHA-256 over `<namespace>/<name>`; `/` cannot
appear in either part, so the input is unambiguous. `slug` is `<name>` cut to 46 characters, so the result fits a
63-character DNS label. The hash is always present. Adding it only for long names would let `a-b` in `c` collide
with `a` in `b-c`.

A Service without a selector is `unselected-<slug>-<hash>`. The prefix says in the object itself that its endpoints are
copied from the virtual cluster and not computed by the host, and the host policies read it there. No other Service gets a
name that begins with it. A Service keeps the name that it got when it was created.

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
| Deleting | Exists | Delete with the virtual grace, at least 1 second and at most 1 hour. Grace 0 would free the name before the kubelet has stopped the containers |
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

**Allowed, copied:** `restartPolicy`, `terminationGracePeriodSeconds` (at most one hour, also in probes), `activeDeadlineSeconds`, `hostAliases`,
`shareProcessNamespace`, `setHostnameAsFQDN` (false only), `os` (linux only), pod-level `resources`,
`topologySpreadConstraints` (selectors translated).

**Allowed, translated:**

| Field | Translation |
|---|---|
| `volumes`, `imagePullSecrets`, `env`, `envFrom` | References renamed; see volumes below |
| `hostname` | Virtual `hostname`, or the virtual Pod name; cut to 63 characters as kubelet does |
| `subdomain` | Not set on the host; served by virtual DNS (section 8) |
| `dnsPolicy`, `dnsConfig` | `ClusterFirst` becomes `None` with virtual CoreDNS and virtual search domains. `Default` and `None` are kept |
| `nodeSelector`, `affinity` | Labels and namespaces translated. The administrator's `nodeSelector` is added and wins. Non-empty `namespaceSelector` is rejected |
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
| `livenessProbe`, `readinessProbe`, `startupProbe`, `lifecycle` | Copied; a `host` in `httpGet` or `tcpSocket` is rejected, so a probe goes to the Pod itself |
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
`kubernetes.io/service-account-token` type is never copied, so no Secret of a cluster ever gets a token of the host.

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

The same mechanism loads the webhook for warnings (section 24) and three policies: one keeps built-in API groups from being redirected to an aggregated API server, one
refuses to remove our finalizer from an object that is being deleted, one refuses `pods/resize`.

Rejected alternatives: requesting the virtual IP on the host (separate allocators collide), recreating the virtual
Service after sync (changes the UID and breaks owner references), an API proxy in front of the API server (a new
critical path for every request).

| Case | Handling |
|---|---|
| Selector | Translated labels plus the virtual namespace label; the host computes endpoints |
| Headless | Not created on the host; DNS only |
| No selector | The host Service has the prefix from section 4 and a selector that matches no Pod. Virtual EndpointSlices are copied, but only addresses that a running Pod of this cluster has now. Checked again when a Pod changes. Others are left out and reported as `EndpointRejected` |
| A selector that is added later | The host computes the endpoints from then on, and the copies are removed. The name keeps its prefix, so the Service cannot be a backend of a route; that needs a new Service |
| A selector that is removed later | The host Service matches no Pod any more. The name has no prefix, so no EndpointSlice is copied. An Event `ServiceSelectorRemoved` tells the developer to create the Service again |
| More than 1000 ports | Refused. A stored Service keeps the ports and the selector that it has on the host, and an Event explains it |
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
`/etc/hosts`. The full name still resolves through DNS. An end-to-end test covers this with a real StatefulSet.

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

Logs, exec, attach and port-forward need the syncer and the host API server. While either is away or restarts, the virtual
API server answers these requests with an error, and no Service can be created (section 7); running Pods, existing
Services, DNS and the rest of the virtual API go on. When the host API server is away, the syncer loses its Lease,
restarts once and then waits for that server. Without this wait it would fail at every start, and the kubelet would
restart it after pauses of up to five minutes.

A node that no longer qualifies stays visible while a Pod of the cluster runs on it. A node that left the host shows
`Ready=Unknown` until no Pod refers to it.

Other kubelet paths return 404. `kubectl top` and HPA on CPU or memory therefore do not work.

The syncer reverts changes to Node objects, and the egress policy of the API server holds whatever address a Node has.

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

**API server access:** anonymous requests only for `/livez` and `/readyz`. Authentication is a configuration file, which
the API server reads again when it changes. The group `fastcluster:admins` is bound to `cluster-admin` through a
ClusterRoleBinding. No credential of a developer is in `system:masters`, which cannot be revoked. The
Secret `kubeconfig` holds a client certificate of that group, valid for 24 hours and reissued by the operator. It is for
administrators of the host, and the console cannot read it. Developers use credentials of the console (section 19).

**Certificates:** separate CAs for serving, clients, front proxy and kubelet clients, plus the ServiceAccount key.
All are Secrets in the system namespace. Leaf certificates rotate at two thirds of their lifetime.

## 11. Host isolation

**Quota.** `ResourceQuota` in `vc-<name>`: `requests` and `limits` for CPU, memory and ephemeral storage,
`requests.storage`, `pods`, zero NodePort and LoadBalancer, and counts: 100 PVCs, 1000 Secrets, 1000 ConfigMaps, 200
Services, 200 NetworkPolicies, 400 EndpointSlices and 50 HTTPRoutes. `pods` counts only Pods that have not ended, so
`count/pods` limits all Pod objects to the budget and 500 more. Finished Pods stay until somebody deletes them; a Job with
`ttlSecondsAfterFinished` removes its own.
`LimitRange` supplies default requests and limits, because a compute quota refuses Pods without them. The control plane
has its own fixed limits, outside the budget. The administrator sees both in the capacity calculation.

**Pod Security Admission.** `vc-<name>` enforces `isolation.podSecurity`. `vc-<name>-system` enforces `restricted`.

**NetworkPolicy.** Both namespaces deny ingress and egress by default. All policies are standard
NetworkPolicy objects. The rule for the host API goes by the ports in `hostAPIPorts`, because in Cilium an `ipBlock` does not match node
addresses by default.

| From | Allowed to |
|---|---|
| Developer Pods | Pods of the same cluster, CoreDNS, virtual API, and outside the cluster what `spec.egress` allows (section 21) |
| API server | Developer Pods (webhooks, aggregated APIs), syncer (webhook, streaming, key), DNS |
| Pods of the shared Gateway | Developer Pods behind a Service that an accepted route names, only the target ports of that route (section 20) |
| Pods of the Gateway for API addresses | API server, only its port |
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
| No peers | All Pods of this cluster, its API server and DNS server, and for egress what `spec.egress` allows |
| `ipBlock` in egress | What the block and its ports share with `spec.egress`. A block that shares nothing is refused. Blocks of a rule that are left with the same ports share one host rule |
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
| `vc-<name>` | HTTPRoutes: get, list, watch, create, patch, delete | Application addresses. No right on Gateways, ReferenceGrants or any other route kind |
| `vc-<name>-system` | Lease `syncer` and ConfigMap `syncer-state`, by name: get, update | Leader election, state record. Certificates are mounted, not read |
| Cluster | Nodes, StorageClasses: get, list, watch | Virtual nodes and copies of allowed classes. No namespaced alternative |

It cannot create Roles, read other namespaces or read host PersistentVolumes.

**Operator permissions.** Cluster-wide it manages namespaces and bindings. It may `bind` only the named ClusterRoles of
the chart, each one only to the ServiceAccount and in the namespace that need it, and has no `escalate` or `impersonate`. In each `vc-*` namespace it binds itself to a ClusterRole for Secrets
and the other kinds it manages there, so it cannot read Secrets anywhere else, except the one Secret with the signing
key in its own namespace (section 19). A `ValidatingAdmissionPolicy` limits its writes to its own namespace, where that
key is the only Secret it can create, and to namespaces with a cluster UID label. These enforce the Pod Security level
`baseline` or `restricted`. It makes no token Secrets for ServiceAccounts, only Services of the type `ClusterIP` without external
addresses, and claims that name no volume; its workloads have no claim templates and no ephemeral volumes. The right on the key exists only when
the chart installs a console.

**Host admission policies.** Two more policies hold for every user in workload namespaces, and others for the syncers: Pods need the `workload`
ServiceAccount without a token and limits above zero, and cannot choose a node, a runtime class, foreign tolerations or a
volume type outside the list; Secrets cannot have the type `kubernetes.io/service-account-token`; Services have the type
`ClusterIP` and no external addresses; PVCs ask for a new and empty volume. They repeat the most
important rules of the translator independently of it. A third policy does the same for routes: in a workload
namespace the only Gateway API object is an `HTTPRoute` with host names of its own cluster, the shared Gateway as its
only parent and Services of its own namespace as backends (section 20).

The policy for PVCs also keeps a syncer from choosing the volume later. The policy for NetworkPolicies lets syncers write only
translated ones that carry the labels of their cluster, with the peers from the table above.

The policy `fastcluster-syncer-objects` holds for the other objects of a syncer:

- An EndpointSlice carries the label of the syncer as its manager and names a Service with the prefix `unselected-`, before
  and after the change. So the syncer cannot touch the slices that the host computes, and a Service of the host with
  endpoints from a syncer can be told from its name alone.
- No object carries the component label, which marks the objects of the operator.
- A Service has a selector, at most 1000 ports and at most 64 labels, so its endpoints come from the host and fit
  into EndpointSlices. The translator writes a selector for every Service (section 7).
- The syncer adds no finalizer and no owner to any object, because a finalizer would hold the deletion of the cluster. There
  are two exceptions: the Pod that owns the Secret with its tokens, and the finalizer that the API server gives to every claim.
  The policy `fastcluster-syncer-records` says the same, without exceptions, for the record and the Lease in the system namespace.
- NetworkPolicies and HTTPRoutes have at most eight labels and annotations of limited size, all with our prefix. The syncer
  adds no more than four field managers, each with a short list of managed fields.
- What a controller of the host has added stays, and the syncer can still change the object.

**Sizes.** The operator serves all clusters from one process, so it never holds more than a few objects that a syncer wrote.
Its cache has only the metadata of NetworkPolicies, reduced to the labels and the mark of a translated one, and of Services
and claims only its own. It reads whole NetworkPolicies one at a time, only when the resource version, the allowance or the
Gateway has changed, lists their metadata 50 at a time, and reads routes ten at a time. The spec of a translated NetworkPolicy or
route has at most 64 KiB as JSON. A larger route is refused; a larger policy becomes one without rules that closes all
Pods of its virtual namespace, because its own selector may be what is large. Both are reported by an Event and a
warning. The host policies bound the same objects by the number and the length of their parts, without the translator.

**Requirements on the host.** [The host requirements](host-requirements.md) list what an administrator provides and how to
check it. Two of them carry the isolation: the network plugin enforces NetworkPolicy, and every label with the prefix
`fastcluster.franshub.io/` or `v.fastcluster.franshub.io/` is part of the identity from which it computes the rules, because
a virtual policy can select any label of a virtual Pod.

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
- `dataSource`, `dataSourceRef`, `volumeAttributesClassName`, `volumeName` and `selector` are rejected.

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
| Host ConfigMap `syncer-state` in `vc-<name>-system` | `kubeSystemUID`, `epoch`, `next`, `paused`, `held`, `heldCount`, `refused`, `routes` |
| Virtual ConfigMap `kube-system/fastcluster-store` | `epoch` |

The database is known when the UID of the virtual `kube-system` namespace is the recorded one and the virtual value equals
`epoch` or `next`. The comparison is only for equality. Each step makes three writes (host `next`, virtual `epoch`, host
`epoch`), and a crash after any of them leaves a valid record. An empty host record is accepted only when the host has no
object of this cluster. `syncer-state` is a record and not configuration: only the syncer writes it.

**Pause.** With an unknown database the syncer neither creates nor deletes on the host, and does not mark anything as failed.
Running Pods keep running. Where the objects match, their status is still copied, their tokens are renewed, and logs and exec
work. The state is in the metric `fastcluster_syncer_paused`, the key `paused` and the condition `SyncPaused`.

**Restart of the virtual API server.** Watches can stay open and silent after a database was replaced. The syncer reads the
identity Lease of the API server every five seconds, stops writing when that fails, and exits when the server is back or is
another one. The new process starts with new caches and a new check.

**Held objects.** A host object without a virtual one is kept and reported: metric `fastcluster_syncer_held_objects`, keys
`held` and `heldCount`, condition `HostObjectsHeld`. The operator treats the record as untrusted text and limits its form and
length. Conditions follow within two minutes.

**The end of a pause.** FastCluster 0.1 cannot accept another database, an older copy of the same one included. A paused cluster goes on
when the known database is back, for example after a wrong volume was mounted. Otherwise it stays paused until the administrator
of the host deletes it.

**What the pause is for.** It protects the Pods and volumes of a cluster after an accident with its database: a volume that is lost,
exchanged or restored. The administrator puts the known volume back, or saves the data and deletes the cluster
([the operation guide](operations.md)). A static policy of the virtual API server lets only the syncer create, change and delete the record
`kube-system/fastcluster-store`.

**Derived objects.** NetworkPolicies and EndpointSlices hold no data, and one that stays would keep traffic open. They are the
exception: the syncer deletes them when a live read shows that the virtual object is gone and the database is the known one.
An address in a host EndpointSlice goes even earlier: as soon as no running Pod of the cluster has it. That check reads
only the host, so it also works while the syncer is paused or the virtual API server does not answer.

**Deletion of a cluster.** The operator first takes the rights of the syncer in `vc-<name>` away and deletes the Pods with 30
seconds to stop, whatever they ask for themselves. An API server learns from a watch that the rights are gone, so the
operator counts the Pods at the earliest three seconds later. The annotation `fastcluster.franshub.io/syncer-revoked` on the
namespace has the time, for another process of the operator too. After that no Pod can be new any more, and the namespace
goes when all have stopped. It does not go earlier: its deletion gives each Pod the time that the Pod asks for, and the
namespace controller of the host plans its looks by that time, so it would come back minutes after the Pods have stopped.
Until then the condition `Ready` names the namespace that the deletion waits for and a few of its Pods. Pods that were
stopping before finish in the time that they had. `terminationGracePeriodSeconds` is at most one hour, and so is the time in
a request to delete a Pod, so an administrator can expect the end of a deletion within about an hour, and usually within
minutes. With `persistentVolumeClaims: Retain` the namespace stays with its volumes. A pause protects from a database, not
from the administrator: a paused cluster can be deleted, and the end of its lifetime deletes it.

**Metrics.** Each syncer serves them in its Pod. The network policy of the cluster admits only its virtual API server there, so a
scraper of the host does not reach them; the conditions of the `VirtualCluster` say when a cluster is paused or holds objects.
Besides the two above, the syncer reports the epoch and the time of its last check, objects that are not in step
with the host and the age of the oldest, refused Pods by field, the remaining life of the ServiceAccount token that ends
first, and the duration of the Service webhook. No label has a name from the virtual cluster as its value.

**Unused copies.** Copies of Secrets and ConfigMaps are not deleted with their source, because a running Pod needs them for a
restart. Every five minutes the syncer deletes those older than ten minutes that no host Pod refers to and no
virtual Pod waits for.

**The rate of writes.** The API server of the host keeps every version of an object until the next compaction, up to ten minutes
later. So the syncer of one cluster may write 32 MiB at once, and 128 KiB per second after that; the 32 MiB are there again after
about four minutes. A syncer that starts has 8 MiB of them. Everything that it writes counts, with the size of the whole object as the host stores it, and at least 4 KiB. An
ordinary new Pod with its tokens counts 10 to 20 KiB. A restart of the syncer writes nothing again.

Above the limit, new objects and changes by developers wait. Each object waits for a turn of its own, so one that changes all the
time does not hold up the others, and arrives in its latest version. A Pod gets the Event `CopyDelayed`, and so do claims,
NetworkPolicies, EndpointSlices, HTTPRoutes and changed Services. A new Pod starts when each of its copies is at least as new
as the Pod. The API answers a new Service with the status 429 and a time, after which `kubectl` tries again by itself.

Some writes count, but never wait: the first deletion of an object, closing a Pod that a NetworkPolicy selects, the ServiceAccount tokens of running
Pods and the record of the database. They make the others wait longer. When a changed NetworkPolicy has to wait, the host closes what the
old one allowed until the new one is there. Opening a Pod again and a shorter time to stop wait like other changes. The metric
`fastcluster_syncer_copy_delays_total` counts the delays by kind, and `fastcluster_syncer_host_write_bytes` has the size of all
writes.

**The size of a Pod.** A new Pod takes at most 128 KiB on the host, with the list of field names that the API server keeps with it and
4 KiB for each ServiceAccount token. A larger one is refused like a field that is not supported, and the message names its largest part. A
running Pod cannot grow beyond this by labels, annotations or debug containers. Pods that version 0.1.0 has created larger go on and stay in step.

**Audit log.** The virtual API server writes audit events of the level `Metadata` to its standard output: who, what, when, from
where, and the id of the credential, never the content of an object. The address of a request is part of an event, so the
arguments of a `kubectl exec` are in the log. Routine requests of the components are left out.

**Backup.** There is no way yet to accept a restored database, so a backup of a virtual cluster is a source to read data from
and not a way to continue it. [The operation guide](operations.md) says what an administrator backs up.

## 14. Not supported

[What is not supported](limits.md) has the list for administrators and developers. Each of the sections 18 to 24 ends with what it leaves
out.

## 15. Tests that prove the design

| Decision | Test |
|---|---|
| Field table is complete | Reflection test over `PodSpec`, container and security context types |
| Forbidden fields | One negative test per row, for regular, init and ephemeral containers |
| No host token in Pods | Pod with a `service-account-token` Secret; assert no host token in the Pod |
| Namespace ambiguity | `ivan` and `ivan-system`: the second is refused |
| Reconcile is idempotent | Second reconcile makes no write requests |
| Service IP | 100 parallel creates in two clusters; IPs equal on both sides |
| Volumes | A StatefulSet keeps its data over a restart; a lost volume is not replaced; a held volume is not mounted |
| Streaming | Every certificate but that of the API server gets 401; a held Pod and other kubelet paths get 404 |
| The Service webhook stays in force | Services work without any webhook configuration in the virtual API |
| Isolation | Pod to Pod, Pod to host API and Pod to the other virtual API across clusters all fail |
| Unknown database | Empty database and old copy: no host Pod is deleted or created |
| Crash safety | The process ends after the n-th write, for every n, during create and delete; for the syncer and for the operator |
| Failures | The operator, the syncer, the virtual or the host API server is away while objects change on both sides: no running Pod is replaced or deleted, and afterwards both sides agree |
| Deletion is quick | A Pod that asks for an hour to stop gets 30 seconds; no Pod gets more than an hour; the syncer creates no Pod after the first step |
| Finished Pods are limited | Pods that have ended count in the quota of the cluster |
| Two operators | Two clusters run different CloudNativePG versions; both databases answer; no CRD of them is on the host |
| Operators cope | A changed resource request replaces the Pods; a cordon moves the primary |
| Common charts | cert-manager, CloudNativePG, Strimzi and Traefik go through the translator, compared with golden files |
| NetworkPolicy only narrows | Every translated rule is checked against the isolation; the host refuses wide policies of a syncer |
| EndpointSlices | Only addresses of Pods of the own cluster get traffic; others are reported |
| Developer webhooks | A webhook that cannot be reached does not stop Pods |
| Owner model | Each CRD rule with an accepted and a refused object; a robot token cannot act on a cluster it does not own; a lead gets no credential for a personal cluster |
| Warnings | The handler and the syncer name the same fields for the same fixtures; no value of an object appears in a warning |
| Egress stays inside the allowance | Checked with wide, private, link-local and random virtual policies |
| Activity is not taken from the cluster | Requests with a ServiceAccount token leave `lastActivity` unchanged; a stale console Lease stops deletion for idleness |
| Update limit | Never more clusters than the limit in an update; a bad image stops at the limit |
| Console credentials | Wrong audience, expired, too long, other key, other issuer, other algorithm and reserved names are refused by a real kube-apiserver; a revoked token gets no credential; the console reads no Secret of a cluster |
| Host names | A route has only host names of its own cluster; checked in the translator and in the host policy alone |
| Route backends | A Service of another namespace, without selector, headless or `ExternalName` serves nothing |
| Copied endpoints | The host policies hold for the syncer itself: slices only for Services with the prefix, slices of the host stay as they are, routes only to Services without the prefix, every Service has a selector |
| Memory of the operator | Its cache holds no whole NetworkPolicy, Service or claim of a syncer; the host refuses policies and routes above 64 KiB; with four clusters full of the largest admitted ones the heap stays below half of the limit in the chart |
| A day of use | Sign in, create, deploy, open the address, hand the cluster to a team, let it end by idleness; with a person, a robot and an MCP client |

## 16. Open questions

1. Should Pods always run in a user namespace (`hostUsers: false`)? GA since 1.36. Planned as an administrator option,
   off by default until storage drivers are tested.

## 17. Decisions that surprise

| Decision | Reason |
|---|---|
| Tolerations and priority are ignored and reported instead of rejected | They never reach the host, and rejecting them would stop common charts |
| Syncer rights are RoleBindings to ClusterRoles of the chart instead of Role objects | Same rights in the same namespaces; the operator need not hold them itself |
| The syncer may update one ConfigMap, its own state record | The record must survive a restart. It is not configuration |
| Grace period 0 becomes 1 on the host | The name must stay taken until the containers have stopped |
| No creates either while the database is unknown | An old database could start a second writer on a volume |
| A host NetworkPolicy or EndpointSlice is removed when its virtual object is gone | They hold no data, and one that stays would keep traffic open |
| A Pod evicted on the host shows `Failed` instead of being deleted | Same as on any cluster; Jobs rely on it |
| No virtual PersistentVolumes; a lost disk gives `Lost` | Section 12 |
| Deletes wait for the syncer | Same as a stopped kubelet; the price of the finalizer |

In sections 18 to 25:

| Decision | Reason |
|---|---|
| A host name is `<label>--<cluster>.<domain>`, not `<service>-<cluster>.<domain>` | With one hyphen a name can belong to two clusters (section 20) |
| A refusal is a warning at `kubectl apply`, and the object is stored | One place decides; a denial written a second time as a policy could differ from the translator (section 24) |
| A revoked credential works until it ends, at most its lifetime | Kubernetes cannot refuse a signed token earlier (section 19) |
| Activity is what the console sees, not what the cluster does | Everything inside a cluster can be produced by a workload without a user (section 22) |
| Deletion for idleness waits for a notice period with a live console | Otherwise an outage of the console deletes clusters that nobody could keep (section 22) |
| `spec.owner` gives no rights in the engine | A change of owner then needs no write to the virtual cluster (section 18) |
| No list of members per cluster | A team as owner covers sharing; fewer rules to get wrong before the API is fixed |

## 18. Owners, teams and robots

| `owner.kind` | `owner.name` | `team` | Who can get a credential for the cluster (section 19) | Counts against the quota of |
|---|---|---|---|---|
| `User` | A person, named as the identity provider names them | Optional | That person | The person, and the team if set |
| `Team` | The team | Required, equal to the name | Everybody who may connect in that team | The team |
| `Robot` | A robot of the team | Required | The robot, and everybody who may connect in that team | The team |

A robot is a named principal of a team that is not a person. A team lead or an administrator creates it in the console,
and it holds tokens as a person does. It lives as long as the team, not as long as the account of whoever made it, and
keeps its clusters when a person leaves. It never signs in and has no session. Its name is unique in the team.
Deleting it ends its tokens at the next request; its clusters stay with the team, and a new robot of the same name owns
them again, but the old tokens stay dead.

**Validation**, as CEL rules of the CRD:

- `owner.kind` is one of the three values. The name of a `User` matches `^[A-Za-z0-9][A-Za-z0-9._%+@-]*$` and has at
  most 253 characters, as before. The name of a `Team` or a `Robot`, and `team`, are DNS labels of at most 63
  characters.
- `Team`: `team` is set and equals `owner.name`. `Robot`: `team` is set.
- `team` can be set on an object that has none and cannot be changed or removed after that:
  `!has(oldSelf.team) || (has(self.team) && self.team == oldSelf.team)`. A cluster therefore never leaves the quota of
  its team. Moving work to another team means a new cluster.
- `owner` can change as long as the rules above hold. This is how a personal cluster is handed to a team or to another
  person.

**The engine gives the owner nothing.** In every virtual cluster the operator binds the group `fastcluster:admins` to
`cluster-admin`, and no object there names the owner. A change of owner needs no change inside the virtual cluster, and
no text from `spec.owner` ever becomes a user name. The certificate in the Secret `kubeconfig` has the fixed name
`fastcluster:kubeconfig` and that group, so a change of owner does not replace it. The operator uses the owner only for
display and for the annotation on a retained namespace.

**Who sets what.** The console never takes these values from a request body without a check:

| Field | Source |
|---|---|
| `metadata.name` | The caller, checked by the console |
| `owner` | The caller's own identity. A robot that creates a cluster owns it. `Team` only where the caller may create clusters in that team. Any other value needs an administrator and is audited with both names |
| `team` | The caller's choice among the teams in which the caller may create clusters. For a robot, its team |
| `budget`, `storageClasses`, `nodeSelector`, `isolation`, `egress`, `routing`, `lifetime`, `deletionPolicy`, `kubernetesVersion` | The profile, which the administrator writes. A caller chooses a profile, never a value |
| Annotation `fastcluster.franshub.io/last-activity` | The console alone (section 22) |
| Annotation `fastcluster.franshub.io/release-update-place` | An administrator of the host (section 23). The console never writes it |

**Rules of the console.** "Member" is somebody with the named permission in the team of the cluster.

| Action | Owner is a `User` | Owner is a `Team` | Owner is a `Robot` |
|---|---|---|---|
| Read, keep, delete | The owner; a lead of the team; an administrator | Members; an administrator | The robot; members; an administrator |
| Connect (`clusters:connect`) | The owner only | Members | The robot; members |
| Change the owner | The owner, to the team of the cluster, or to one of theirs when it has none, when they may create clusters there; a lead, to the team or one of its robots; an administrator | A lead, to a robot of the team; an administrator | A lead, to the team or another of its robots; an administrator |

- A token of a robot acts only on clusters that the robot owns, whatever permissions the token has in the team. A
  pipeline or an agent with such a token cannot delete the shared cluster of its team.
- Whoever creates a token of a robot can use it. So it carries only permissions that its creator has in the team of the
  robot at that moment; an administrator gives any of the five. A lead who is also a member with `clusters:connect` can
  give that one, a lead who is not cannot. A token cannot be extended or changed, only replaced under the same rule.
- At use, a token of a robot is not compared with the rights of its creator. The console sees the groups of somebody only
  while they use it, so such a check would rest on old groups, and a pipeline would stop when a colleague changes teams.
  The token shows who created it (`createdBy`) and ends at its expiry, when it is revoked, or with its robot.
- "End access" of a person also revokes the active tokens that they created for robots, because they know the values. The
  answer and the audit record name each token and its robot. The robot stays, with its clusters and the tokens that other
  people created for it. A release of the user name alone leaves the tokens of robots. When the identity provider refuses
  the person, the same tokens end 72 hours later (section 19).
- A person and a robot are told apart by their kind, never by the text of the name. All tokens of a robot are revoked by whoever manages it and
  by `tokens:admin`.
- A team lead manages the personal clusters of the team but cannot connect to them. An administrator cannot connect to
  a cluster of somebody else through the console.
- Only an administrator who is signed in gives a cluster to a person. The console sees the groups of somebody only while
  they use it, so it cannot tell a lead who belongs to the team. A lead who needs access to a personal cluster hands it over to the team, where everybody sees it.
- A cluster without a team can be handed to one, and `team` is then set with the owner, for good. That needs the right
  to create clusters in that team. The owner, the team and the activity (section 22) are one write, so the new owner does
  not get a cluster that is about to end for idleness.
- A change of owner is checked against the limits that the receiver did not have before, under the lock of a creation.
  It is recorded with both owners before it happens, whoever asks for it, and fails when that is not possible. So is every
  change to a cluster of somebody else, which for a person includes the clusters of teams and robots.
- A cluster of another owner answers `404`, the same as one that does not exist. A name that was used by another
  owner or team in the last seven days answers as taken, because the name is part of the host names of
  applications (section 20). The refusal says from which full hour the name is free and not whose it was. The limits of the
  caller come first. An owner keeps a bounded number of such names and at the bound gets no further one, so that no
  reservation ends early and a deletion always works. An administrator can free a name, which is recorded.
- The seven days start when the console finds the cluster gone, and the last owner counts: a person, a team and a robot
  of a team are three owners, also with the same name. After a release of a user name the next account is another owner.
  The console keeps this in its database, also for clusters that it did not create. `kubectl` on the host is not bound by it.

| Guarantee | How it holds |
|---|---|
| The owner and the team of a new cluster are those of its creator, or a team in which the creator may create clusters | The console sets both from the caller's identity and rights |
| Only the console and administrators of the host change the owner | The object lives on the host; nothing in the virtual cluster can write it |
| A token of a robot acts only on clusters of that robot | The rule above, checked on the server for REST and MCP alike |
| The name of an owner never gives a right in Kubernetes | The patterns allow no colon, and the name is never used as a user or a group |
| A cluster goes only to an owner who can have it | Only an administrator chooses a person; the robot must exist in the team of the cluster |
| A cluster counts against the quota of one team for as long as it exists | `team` cannot change once set |
| A robot has at most the permissions that its creator has in the team | The token of a robot carries only those; an administrator gives any of the five |
| What runs in a personal cluster is visible to its owner only | No credential is issued to a lead; the lead can only keep, hand over or delete it |

Tests: every CEL rule with one accepted and one refused object; a robot token gets `404` for a cluster of its team that
it does not own; the end of access of a person revokes the robot tokens that they created and no others; so does a refusal
by the provider after 72 hours, once with several replicas, and not when the person came back; a lead is
refused a credential for a personal cluster; after a change of owner the old owner is refused and the new one connects,
with no write to the virtual cluster; a create with a foreign owner in the body is refused; a lead without
`clusters:connect` cannot give it to a robot.

Left out: lists of members with roles other than administrator on one cluster; moving a cluster between teams;
sign-in of a pipeline with the identity token of its CI system; access for support staff through the console.

## 19. Credentials for the virtual API

No long-lived key lies in a file, in a pipeline variable or in the context of a model. A person or a robot proves to
the console who it is, and the console gives out a credential for one virtual cluster that is valid for minutes.

### Parts

| Part | Where | What |
|---|---|---|
| Signing key | Secret `fastcluster-credential-key` in the namespace of the operator. The operator creates it at its start, before the first cluster, and never changes it; the console mounts it read-only and has no API right on Secrets | One file, `key.pem`: an ECDSA P-256 key as PKCS #8. The key id is its thumbprint after RFC 7638, so both sides derive it and no second file can disagree |
| Credential | Made by the console for one principal and one cluster | A signed token (JWT, ES256) |
| Trust | `authentication.yaml` of every virtual API server, written by the operator | One token issuer: the audience of this cluster, where the key is, and the rules below |
| Key address | The syncer, port 9444, `/credentials/<key id>/.well-known/openid-configuration` and `/credentials/<key id>/keys` | The public key. The operator puts both documents into the Secret of the syncer, next to its certificates; a change of them does not restart the syncer, and a change of `authentication.yaml` does not restart the API server |
| `fastcluster` | A program on the machine of the developer, the pipeline or the agent | Signs in, writes the kubeconfig and is the `exec` plugin that kubectl calls |

kube-apiserver accepts the key of a token issuer only from an HTTPS address; a file is not possible. The syncer serves
it because the API server already connects to the syncer, so there is no new path between namespaces and a virtual API
server never connects to the console. The port asks for no client certificate and answers `GET` with two fixed
documents. The serving certificate is the one the syncer already has.

The key id in the path ends the trust in a replaced key. kube-apiserver reads the keys of an issuer again only after a
signature that it cannot check, so with a fixed address a cluster that nobody visits would keep the old key. A new key
changes the address in `authentication.yaml`, so the API server builds a new authenticator, which knows only the new
key. The syncer answers 404 for every other key id. The console sees nothing of this: `iss` has no key id, and the
console only signs with the key in the Secret and puts the key id into the header `kid`, as RFC 7638 defines it.

| Claim | Value |
|---|---|
| `iss` | `<origin of the console>/credentials`. The operator gets the public URL with the flag `--console-url` and writes it as browsers write an origin: lower case, no slash at the end, no port 443. The console must send the same text |
| `aud` | `fastcluster:<UID of the VirtualCluster>`. Every other cluster refuses the token |
| `sub` | `user:<name>` or `robot:<team>/<name>`, with the characters that `spec.owner` allows: letters, digits and `. _ % + @ -` for a user, a letter or digit first; DNS labels for a team and a robot. So the two cannot collide, and no name looks like another |
| `groups` | `["admins"]`, a list with this one entry |
| `iat`, `nbf`, `exp` | Integers. The console sets a lifetime of 10 minutes, which is not a setting. `nbf` is required, and `exp` is at most one hour after it |
| `jti` | Unique. The console records it, and the API server adds it to the user as `authentication.kubernetes.io/credential-id`, with the prefix `JTI=`, so the audit events of the virtual cluster name the credential |

Inside the virtual cluster the user is `fastcluster:<sub>` and the group `fastcluster:admins`. The mapping uses
`claim` and `prefix`. Five rules hold whatever was signed:

- `0 <= nbf <= exp`, and `exp` is not after the year 9999. kube-apiserver computes with these numbers in other types
  than its rules do; within these bounds both get the same result.
- `claims.exp - claims.nbf <= 3600`: no token works longer than one hour. The rule counts from `nbf`, because kube-apiserver
  compares `nbf` with its clock and does not compare `iat`.
- `exp` and `nbf` are written in lower case only, so that every part of kube-apiserver reads the same times.
- `sub` has one of the two forms above.
- `groups` is exactly `["admins"]`.

**The console needs an https URL.** Kubernetes accepts only an `https` issuer, and with another one the API server would
not start. The chart refuses `console.publicUrl` with `http://` and names this reason, and so does the operator at its
start. This includes `http://127.0.0.1`, which the console itself accepts for development.

The virtual API server accepts three kinds of credentials and no other: certificates
signed by the operator (the components and the kubeconfig of the host administrator), credentials of the console, and
ServiceAccount tokens of the cluster itself. Certificate signing, bootstrap tokens and static tokens stay off.

Checked with kube-apiserver 1.37.0 and a key server of our own: the API server starts and is ready while the key address
does not answer, refuses console credentials during that time and accepts them 8 seconds after the address answers; a
wrong audience, an expired token, a lifetime of two hours, another key with the same key id and another issuer are
refused; a running API server takes over a changed configuration without a restart; a group mapping written as a CEL
comprehension over the claim does not compile, hence `claim` and `prefix`.

### Issuing

`POST /api/v1/clusters/{name}/credential` answers with the token and its end. The caller needs `clusters:connect`
and must pass the rules of section 18. The check reads the cluster, its owner and the token at that moment, without
a cache. Every new credential is an audit event with principal, cluster, `jti`, channel and client address, written before
the answer; without the record there is no credential. The token is never written to a log, an audit event or an error, and
the answer carries `Cache-Control: no-store`.

- **The log stays small.** While a credential has at least five minutes left, the same caller (the same token or kind of
  sign-in, from the same address) gets it again from the memory of the replica, after the same checks. So a client that
  stores nothing leaves at most one record in five minutes per replica. One principal gets at most 30 new credentials per
  cluster in a minute from a replica; refusals beyond 30 a minute are answered but not recorded.
- **Issuing is activity** (section 22). It writes `last-activity` when the last one is older than five minutes, and needs no
  `clusters:update` for that. A failed write does not stop the credential; the next one tries again.
- A user name that the pattern of `spec.owner` refuses gets no credential, and neither does a static token of the
  configuration, which stands for nobody.

### Who a person is

The rights of a person belong to the `sub` of the identity provider, not to the user name, which a provider can give to
somebody else later. The first `sub` that signs in with a name keeps it, also when the provider renames the person. Another
one with the same name is refused (`name_taken`) until an administrator releases the name on the page of the person, which
is possible only when the first one owns no cluster any more, because the next one would get it.

A local account is an issuer of its own, beside the identity provider. One name still belongs to one account of either kind,
because ownership of clusters is by name. A lock in the database covers the first use of a name and the creation of an account, so
both at the same time give it to one of them. A local account gets the first claim on a name only from an administrator.
Everything below about confirmations is for people of the identity provider: for a local person the row of the account is the
confirmation, read at every use, with its groups and whether it is disabled.

A person can be disabled at the identity provider without the console hearing of it. Therefore every use of a session or
of a token of a person, not only a request for a credential, needs a confirmation by the provider within the last hour.

- The console asks with the refresh token of the last sign-in when a confirmation is older than 20 minutes and somebody
  uses it. It reads the groups again at the same time, and the tokens of the person lose the groups that are gone. All
  replicas together ask once, because many providers accept each refresh token only once.
- When the provider refuses, sessions and tokens of the person answer `401` with the code `sign_in_again` until the
  person signs in, and bearer tokens that the provider issued before no longer count.
- The tokens that the person made for robots go on for 72 hours after a refusal. A provider also refuses when a session of
  its own has ended, after a new password or a long absence, and a pipeline must not stop at once for that. When the
  provider confirms the person again in that time, by a sign-in in the browser or with a new bearer token, nothing
  changes. Otherwise the hourly maintenance revokes them. A second refusal does not extend the time. Only a refusal of the
  person counts: an outage or an error in the settings starts nothing.
- When the provider does not answer, the last confirmation counts until it is an hour old; after that the answer is `503`.
- A provider that gives no refresh token confirms a person only at a sign-in. Sessions and tokens then work for one hour
  after each sign-in in the browser. Many providers give one only for the scope `offline_access`.
- A bearer token of the provider itself is a confirmation at its `iat` and counts for an hour, whatever its `exp` says.
  Its first use gives the account its name, so a token without the claim of the user name is refused until the account is
  known.
- "End access" and a refusal by the provider also hold for requests that are under way. Each one raises a number, the
  epoch, in the row of the person. A new token, of the person or of a robot, is created under a lock on the row of its
  creator, and only with the epoch that the request was let in with; a bearer token confirms nobody across a change of it.
  Revoking all tokens of a person raises it too, and a robot has one of its own for the same purpose. A bearer token
  counts again when its `iat` is more than a minute after the end, which leaves room for different clocks.
- A release of the user name sets the same mark as an end, in the transaction that forgets the account. Bearer tokens
  from before do not take the name back.
- Every change locks the row of the person first, then the robot, tokens, the mark of the end, and sessions.
- A cluster is created only while the account still has its name, checked under the lock of a creation.
- A refresh token is deleted when the person has neither a session nor an active token.

A robot itself has no such check; a lead or an administrator removes it. Unattended work therefore belongs to robots, not to
tokens of people.

`GET /api/v1/clusters/{name}/kubeconfig` and the MCP tool `get_kubeconfig` return the address, the certificate
authority from `status.certificateAuthority` and an `exec` entry that runs `fastcluster credential`. There is no
secret in it, so it may be stored, pasted and shown to a model. The console has no right to read the Secret `kubeconfig`;
the operator deletes the RoleBinding `console` that earlier versions made in the system namespaces, with or without a
console.

`fastcluster` signs a person in through the browser: `fastcluster login` shows a code, the person enters and confirms
it in a signed-in session of the console, and the program stores a token of that person. The token is valid for 12
hours, has the cluster permissions of the person, is listed on the Tokens page and can be revoked there. The program
asks for the token with a secret of its own that it never shows, so the code alone gives no access, and it shows whose
account has confirmed the sign-in. Code and
secret work once and for ten minutes, and the end of the access of the person also ends a sign-in that waits. A
pipeline or an agent sets `FC_TOKEN` or `FC_TOKEN_FILE` to a token of a robot or of a person, and `FC_CONSOLE` to its
console, the only one that gets it. kubectl starts the plugin anew for every command, so the program keeps the
credential in a file that only the user can read, until one minute before its end. That file is the only place where a
credential rests, and it is worthless after minutes. The token of `fastcluster login` is in the same file. The program
sends a token only over HTTPS, or to the machine itself, and follows no redirect. It takes only the address and the
certificate authority from the kubeconfig of the console and writes the rest itself, because kubectl runs the command
in that file. Every text in it has quotes, because kubectl reads YAML 1.1, where `yes` and `0123` are no texts. In the
file of the person the program changes only the lines of its own entry and the current context. It is a Rust binary of
its own in `console/cli`, tested against the real console. It shares no code with the server, because a small program
must not contain one.

### Address from outside

With the operator flags `--api-gateway=<namespace>/<name>/<listener>`, `--api-domain` and
`--api-gateway-pods=<namespace>/<label selector>`, which belong together, each cluster gets a host `TLSRoute` in
`vc-<name>-system` with the host name `<name>.<api domain>` and the Service `kube-apiserver` as backend, and that name
is added to the serving certificate. Setting these flags therefore restarts the API servers once. The Gateway must run
as Pods with the given labels, because the NetworkPolicy of the API server lets in only those. The listener works in
`Passthrough` mode: TLS ends in the virtual API server with the certificate authority of the cluster, and the Gateway
sees no credential. The administrator lets the listener accept routes only from namespaces with the label
`fastcluster.franshub.io/system`, which the operator puts on system namespaces. `spec.access.hostname` replaces the name
for administrators who publish the API another way; then the operator creates no route and removes the one it made, as
it does when the flags are gone.

The API domain serves nothing but the virtual API servers. The operator does not start, and the chart does not render, when
the API domain and the application domain (section 20) are equal or one is inside the other.

### What revocation means

1. Revoking a token or a session, removing a robot, a change of owner, or "end access" of a person stops the console from
   issuing at the next request, on every replica. Disabling a person at the identity provider, or taking them out of a
   group there, does so when the console asks the provider the next time, within an hour. The tokens that a disabled person
   made for robots follow 72 hours after that; "end access" ends them at once.
2. A credential that was issued before ends by itself within 10 minutes. Kubernetes checks credentials when a request
   starts.
3. To end all access to a cluster, delete the cluster. Its administrators manage users, roles and ServiceAccounts inside
   it themselves, as in any Kubernetes cluster, and FastCluster does not manage those. The documents for administrators
   say this where they describe how a person leaves. A cluster whose people are gone records no activity and ends by its
   idle time unless somebody takes it over (section 22).
4. Deleting the signing key Secret makes the operator create a new key. Each virtual API server drops the old key when
   the new one has reached it and its syncer, whether anybody signs in there or not. Every credential that was signed
   with the old key ends then, and by its lifetime at the latest.

### Failure and restart

| Event | Effect |
|---|---|
| Console down | No new credentials. Issued ones work until they end; then `fastcluster` reports that the console cannot be reached. Pods, their ServiceAccount tokens, addresses of applications and the syncer are not affected. Administrators of the host use the Secret `kubeconfig` |
| Syncer down while its API server starts | Console credentials are refused until the syncer answers; the API server asks every 10 seconds. An API server that is running keeps the key in memory |
| Operator down | Nothing changes for clusters that exist |
| Key replaced | The operator makes the new one within 30 seconds, and it reaches the syncers in a few minutes. There a virtual API server changes to the new one without a restart. It keeps the old one while its syncer does not answer with the new one, and remembers an accepted token for 10 seconds |
| No console installed | No signing key, no token issuer in the configuration; the key address answers 404. The Secret `kubeconfig` is the only way in. A key from an earlier console stays until somebody deletes it |
| The Secret with the key is damaged or empty | The operator reports it in its log and with the Event `CredentialKeyDamaged`. Clusters keep the key that they have, and everything else goes on, the renewal of certificates included; a new cluster accepts no credentials of the console yet. Deleting the Secret makes a new key |

| Guarantee | How it holds |
|---|---|
| A credential works for one cluster | The audience is the UID of the cluster |
| The key and the trust are out of reach of the virtual cluster | Both are files of the API server Pod, outside the virtual API |
| Webhooks and aggregated APIs never get a credential | Kubernetes passes them the user name, the groups and the credential id, never the token |
| The key port serves only public data | It answers `GET` with two fixed documents and nothing else |
| Every credential ends within its lifetime | It cannot be renewed without the console |
| No credential works longer than an hour, whoever signed it | The rules above in every cluster; replacing the key ends them all |
| A credential of the console never stands for a reserved user or group of Kubernetes | The rules above accept only the two forms of `sub` and one group, and both get a prefix |
| Only signatures with the private key count | kube-apiserver accepts only asymmetric algorithms |

Tests: each refused case above against a real kube-apiserver; a revoked token is refused at the next request for a
credential; a credential for one cluster is refused by another; the console cannot read any Secret in a `vc-*`
namespace; the kubeconfig from the console contains no key, token or certificate of a client; no log line or audit
event contains a token; with the console stopped, a running Pod still reaches its API and an existing credential
works until its end.

Left out: roles other than administrator; automatic rotation of the key; ending the credentials of one cluster before
their time (the configuration can carry a not-before rule; checked: the API server applies a changed file within
seconds and without a restart); cutting open streams.

## 20. Application addresses

An `HTTPRoute` in the virtual cluster gives an application a host name on a Gateway of the host that all clusters
share. The syncer creates the host route. The developer never gets a certificate or a Gateway.

### Set by the administrator

Operator flags, all three or none: `--app-gateway=<namespace>/<name>/<listener>`, `--app-domain=<domain>` and
`--app-gateway-pods=<namespace>/<label selector>`. `spec.routing.gateway: Shared` turns the feature on for one cluster.
Requirements on the host:

1. Gateway API 1.5 or newer, standard channel.
2. One HTTPS listener with the host name `*.<domain>`, a wildcard certificate, and `allowedRoutes` limited to
   namespaces with the label `fastcluster.franshub.io/workload`. The default of Gateway API, routes from the namespace
   of the Gateway only, would attach nothing.
3. The proxies of the Gateway run as Pods on the Pod network, so that a standard NetworkPolicy can name them. A
   Gateway that is part of the network plugin or runs on the host network needs a policy kind that NetworkPolicy does
   not have; it is not supported.
4. The domain is used for nothing else and is not a subdomain of a domain whose cookies matter. A browser sends the
   cookies of a parent domain to every application below it.
5. Browsers let applications below one domain share cookies, also when they belong to different clusters. An application
   should name its cookies with the prefix `__Host-`, which binds them to its own host name. When clusters must not share
   cookies at all, enter the domain into the
   Public Suffix List or give the groups their own installation.
6. It is separate from the API domain (section 19). The host of the console is in neither of the two, because a cluster could
   have the same name below them; the chart refuses such values.
7. The Gateway itself can connect only to the namespaces with the label `fastcluster.franshub.io/workload`, to the host API,
   to DNS, and to the virtual API servers when it also serves API addresses (section 19). The policies in those namespaces
   say what it reaches there; only a policy at the Gateway can say where else it does not go.
   [The host requirements](host-requirements.md) have an example and the check.

### Host names

A host name is `<name of the cluster>.<domain>` or `<label>--<name of the cluster>.<domain>`, where `<label>` is one
DNS label. The whole first label never starts with `xn--`: a browser would show it as other characters, and the label `xn`
with the cluster `abc` gives `xn--abc`. With cluster `demo` and domain `apps.example.com`: `demo.apps.example.com`,
`web--demo.apps.example.com`. Everything stays one level below the domain, so one wildcard certificate covers it.

The separator is two hyphens and a cluster name cannot contain two hyphens in a row (section 3). With one hyphen the
name `web-a-b` would belong to the cluster `b` and to the cluster `a-b`. With this rule a host name has exactly one
owner: if a label ended in `--A` and in `--B` for two different valid names, the longer name would contain `--` or
start with a hyphen. A search over all short names confirms it. No cluster can therefore claim a host name of another
one, whatever the order of creation.

### The virtual object

The operator installs the `HTTPRoute` CRD of Gateway API 1.7.0 into the virtual cluster when it is missing, and never
updates one that is there. If that fails, or if the one that is there does not serve `v1`, `RoutingReady` is false and the
rest of the cluster works: the syncer watches routes from the moment that their kind is served. A static policy
`route-crd.static.k8s.io`, only in clusters with `routing.gateway: Shared`, refuses to delete that CRD or to stop serving
`v1`; a developer can still replace it with a newer one. In these clusters another API server cannot take over the group
`gateway.networking.k8s.io` either (section 10). If the syncer still cannot list or watch the routes, for example because
the CRD asks a conversion webhook that does not answer, it goes on with everything else, tries again and says so in its
record. The virtual cluster has no
Gateway object. A route is ours when a parent is `{name: shared, namespace: fastcluster}`; routes for other parents
are left to whatever controller the developer runs.

The translator builds the host route from an empty object, as for Pods, and a reflection test over the Go type fails
for a field without a rule.

| Field | Handling |
|---|---|
| `parentRefs` | Exactly one, the reference above, without `sectionName` or `port`. Replaced by the Gateway and listener of the administrator |
| `hostnames` | 1 to 16, each by the rule above. An empty list is refused: in Gateway API it means every name of the listener. Wildcards and IP addresses are refused |
| `rules[].matches` | Path `Exact` and `PathPrefix`, header and query `Exact`, method: copied. `RegularExpression` is refused, so no pattern of a developer runs in a shared proxy |
| `rules[].filters` | `RequestHeaderModifier`, `ResponseHeaderModifier`, `RequestRedirect`, `URLRewrite`: copied. `RequestMirror`, `ExtensionRef`, `CORS` and unknown types are refused |
| `rules[].backendRefs` | A `Service` in the namespace of the route, with a port. The name becomes the host name of that Service; `weight` is copied. Another group, kind or namespace is refused, and so are filters on a backend |
| `rules[].timeouts` | Copied |
| Everything else | Refused |

A backend must be a Service that was created with a selector and still has one. The host then computes the endpoints from
Pods of this namespace only. A headless or `ExternalName` Service has no host object and cannot be a backend. A Service
without selector is refused as a backend, although its EndpointSlices are filtered (section 7): a slice can be older than
the Pods, and the Gateway serves many clusters. The names from section 4 keep the two kinds apart. The
translator writes only names without the prefix `unselected-`, the host refuses a route with one that has it, and it
refuses a slice of the syncer for a Service without it. So a Service that a route names never has endpoints from the
virtual cluster, in whatever order the objects change.

The host route is written also while a backend does not exist. The virtual route then shows `ResolvedRefs=False` with the
reason `BackendNotFound`, and the Gateway answers with an error for that share of requests, as Gateway API defines.

Labels and annotations of the virtual route are not copied, so nothing a developer writes can steer a controller on
the host that reads annotations.

### Host objects and rights

| Object | Made by | Note |
|---|---|---|
| `HTTPRoute` in `vc-<name>` | Syncer | Name from section 4, with cluster UID and virtual UID. Rights: the row in section 11. The operator may list and delete them, for the status and for the cases below |
| NetworkPolicy `gateway.<host Service>` in `vc-<name>` | Syncer | One for each Service that an accepted route names, see below |
| Annotations `route-domain`, `route-parent` and `route-pods` on the namespace `vc-<name>` | Operator | The values that the host policies compare with. All three are empty without `Shared` |
| Quota `count/httproutes.gateway.networking.k8s.io: 50` | Operator | |

A host route is a derived object without data, like a translated NetworkPolicy: the syncer removes it when the virtual
route is gone or being deleted, only while the database is the known one, and with the UID as precondition. It puts no
finalizer on virtual routes.

The host policy `fastcluster-workload-routes` holds for every user in workload namespaces, the syncer included: the
only Gateway API kind is `HTTPRoute`; every host name follows the rule above for the cluster and domain written on
the namespace; the only parent is the one written on the namespace; a backend is a Service and never one of another
namespace or one with the prefix `unselected-`; filter types are from the list; no match is a regular expression; a rule has
no other fields than those of the table above; the route carries the labels of its cluster, and no other labels and
annotations than ours. When they are empty every route is refused. An update that leaves the spec, the labels and the
annotations as they are passes, so that an old route can lose its finalizers. So names, the Gateway, the listener and the
kinds are fixed on the host, independently of the syncer.

### The way from the Gateway to a Pod

The Gateway can connect only to what a cluster publishes. For each host Service that an accepted route names, the syncer
writes one NetworkPolicy: it selects the Pods of the Service, the only source is the Pods of the Gateway, and the ports are
the target ports, by number or by name, of the Service ports that the routes name. So whatever
address the Gateway uses, it reaches only applications that their owners have published. The syncer is the writer because it
has the routes and Services already; the operator does not keep the Services of syncers in memory (section 11).

- The policy is made from the host objects only, which the host policies have checked. It exists once the Gateway says
  `Accepted` and goes with the last such route, with the Service or with its selector. While the Gateway looks at a changed
  route, its last answer counts, so a change does not interrupt the application. A new application can answer a moment
  later than its route is accepted.
- The operator passes the Pods of the Gateway to the syncer and writes them in the annotation `route-pods`. The host
  policy for NetworkPolicies takes a source in another namespace only when it has every requirement of that annotation,
  the rule has single TCP ports and the policy selects Pods of a virtual namespace. The other such source is the API server of
  the cluster. A translated virtual NetworkPolicy never has the Gateway as a source.
- The operator looks at the sources of these policies whenever it looks at their address blocks (section 21). When routing is
  switched off, or the Pods of the Gateway change, it empties the annotation or writes the new one first and then removes
  the rules for the earlier Gateway. It needs no syncer for that, and no right to delete policies. The syncer deletes the empty ones.
- They count in the quota of 200 NetworkPolicies of the cluster and have the same limit of 64 KiB. When the host refuses
  one, an Event at the route has the reason, and the route shows `ResolvedRefs=False` with the reason `BackendNotOpen` for as
  long as the way is closed. When the host refuses a change, the syncer removes the policy, because its old form does not
  fit any more.
- Earlier versions had one policy `workload-gateway` for all Pods of a cluster. The operator deletes it and
  may delete no other NetworkPolicy. Applications answer again when the new syncer of their cluster runs.

A virtual NetworkPolicy does not close a Pod to the shared Gateway on the port of a route. To take an application off its
address, delete the route.

### Status

The syncer writes one entry in `status.parents` of the virtual route, with the controller name
`fastcluster.franshub.io/gateway`, and touches no other entry. `Accepted` and `ResolvedRefs` come from the host route.
Only the reasons defined by Gateway API are copied, each with a fixed text; any other reason becomes "refused by the
host Gateway" with the detail in the syncer log. A refusal of our own is `Accepted=False`, reason `UnsupportedValue`,
with every field path, and an Event. The operator publishes the host names of accepted routes in `status.routing`
(at most 20, and the count), so the console shows them without reading the virtual cluster. It reads them with every
reconcile, so a new name can take two minutes to appear there.

`RoutingReady` is true while applications can get addresses. The reasons for false are `NoGateway` (the operator has no
Gateway for applications), `NoGatewayAPI` (the host does not serve `HTTPRoute` `v1`), `KindNotInstalled` and
`KindNotServed` (the CRD in the virtual cluster), and `KindNotReadable` (the syncer cannot list or watch the routes). With `routing.gateway: None` there is no such condition.

### What a cluster can publish

| Guarantee | How it holds |
|---|---|
| A cluster can publish only host names of its own | The name rule, in the translator and again in the host policy |
| Every route names its hosts, so a name that no cluster has published leads nowhere | A route without host names or with a wildcard is refused |
| The host names of a deleted cluster stay reserved for its last owner or team for seven days | The console keeps the name (section 18) |
| A route leads only to Services of its own namespace | A backend is a Service that exists on the host in the namespace of the cluster; other kinds and namespaces are refused, and an `ExternalName` Service never reaches the host |
| The host computes the endpoints of every published Service | Only Services with a selector are backends |
| The Gateway connects only to Pods and ports that their own cluster has published with a route | One NetworkPolicy for each published Service, for its target ports |
| Only published ports are open to the Gateway, whatever virtual NetworkPolicies say | Virtual selectors match only Pods of the own cluster; the host takes only the exact Pods of the Gateway as a source, and only for single ports |
| Every route is attached to the Gateway and the listener that the administrator chose | The translator and the host policy fix the parent, and each listener accepts only its own namespaces |
| The Services of a cluster serve only routes of the same cluster, and `HTTPRoute` is the only Gateway API kind that a cluster has on the host | The syncer has no right for `ReferenceGrant` or a Gateway, and the host policy refuses every kind but `HTTPRoute` |
| Annotations of a virtual route have no effect on controllers of the host | They are not copied |
| A host route has only the fields listed under "The virtual object", whatever CRD the virtual cluster has | The syncer decodes strictly and refuses unknown fields |
| The share of one cluster in the configuration of the Gateway is bounded | Quota of 50 routes, the limits of Gateway API, no regular expressions |
| The status of a virtual route decides nothing | The syncer decides from the spec and from the host only |

### Failure and restart

| Event | Effect |
|---|---|
| Syncer down or paused | Host routes stay; applications stay reachable. Changes wait |
| The virtual database is not the known one | No route is created or removed (section 13) |
| The Gateway refuses a route | The reason is copied to the virtual route |
| `routing.gateway` set back to `None` | The operator empties the annotations, closes every policy for the Gateway and removes every route of the namespace |
| Another domain or Gateway | The operator removes every route that does not have the labels of the cluster, the new parent and host names below the new domain. It does so whenever it looks at the cluster and needs no syncer. New routes come from the syncer once it runs with the new settings |
| Gateway API missing on the host | `RoutingReady=False`; the syncer is started without the feature, the rest of the cluster works |

Deviations from Gateway API, on purpose: a route without host names is refused; a backend in another namespace is
refused even with a `ReferenceGrant`; the virtual cluster has no Gateway object, so tools that look for one find none.

Tests: every row of both tables above, each refused case once in the translator and once in the
host policy alone; the name rule with the exhaustive search; an application answers on its
name through a real Gateway in kind, and keeps it when a second cluster asks for the same one; a route to a Service
without selector, to a headless and to an `ExternalName` Service serves nothing; with an empty database no host route
is removed; a Pod of another cluster is not reachable through any route; a Pod with the namespace and the labels of the
Gateway reaches the port of a route and neither another port of that Pod, nor a Pod without a route, nor either of
them in a second cluster, and nothing after the route is deleted or the feature is switched off; every wider source is refused by the host.

Left out: `Ingress`; `GRPCRoute`, `TLSRoute` and `TCPRoute` for applications; a Gateway object in the virtual
cluster; backends across namespaces; more than one shared Gateway; own domains and certificates; a Gateway that is
part of the network plugin; limits on requests per cluster, which belong to the Gateway of the administrator.

## 21. Egress

The administrator decides what the Pods of a cluster may reach outside it. A developer cannot widen it.

```yaml
egress:
  internet: true
  allow:
  - cidr: 198.51.100.0/24
    ports:
    - {protocol: TCP, port: 5432}
    - {protocol: TCP, port: 8000, endPort: 8099}
```

| Field | Validation |
|---|---|
| `internet` | Default `true`, which is the behaviour before this field existed: every address outside the closed ranges (private, carrier-grade NAT, unique local, and the ranges that are never opened). `false` leaves only `allow`. A profile of the console must state it; there the administrator gets no default |
| `allow` | At most 32 entries |
| `allow[].cidr` | A network address in canonical form. It must neither contain nor lie inside a range that is never opened: unspecified (`0.0.0.0/8`, `::/128`), loopback, link-local, multicast and reserved (`240.0.0.0/4`), in both address families |
| `allow[].ports` | At most 8; `protocol` is `TCP` or `UDP` and has no default; `port` 1 to 65535; `endPort` not below `port`. Empty means every port |

The operator knows the ranges of the host itself: the Service range, which it reads, and the Pod and node ranges from
the flag `--host-cidrs`. They and the ranges that are never opened are cut out of every rule, the internet rule included,
as `except` entries. An entry
that lies inside a host range is not applied and sets `EgressApplied=False` with the entry in the message; the other
entries apply. Without the flag no entry of `allow` is applied, because nothing could keep it away from nodes and Pods.
The operator reads the `ServiceCIDR` named `kubernetes`; an administrator who adds others lists them in the flag too. Whether a CIDR rule also matches Pods and nodes depends on the network plugin and its settings, so the
design does not rely on it.

`--host-cidrs` is also the place for every other address that belongs to the platform and not to the internet. Some clouds
serve DNS, health checks or metadata from an address in public space. The operator cannot know them, so the administrator
adds them to the flag, like the public addresses of the nodes and of the host API.

The internet rule names `2000::/3` and not `::/0`, because Cilium 1.18 without IPv6 takes `::/0` for every address outside the
cluster, IPv4 included.

Host objects: the NetworkPolicy `workload-egress` of the operator carries the rules for Pods that no virtual
NetworkPolicy closes. For the others, the syncer reads the allowance from that same policy and cuts every
`ipBlock` peer of a virtual policy down to it: the narrower of the two ranges, both lists of exceptions, and the ports
that both allow. A port with a name matches nothing in an entry with ports. A peer that leaves nothing allows nothing and
is reported. A virtual policy can so only narrow the allowance. Names outside the cluster resolve through `spec.dns.upstreams` as before; reaching an internal
name needs its resolver there and its address range here.

The host admission policy for NetworkPolicies of syncers compares each address block with the same allowance. The operator
writes it as the annotation `fastcluster.franshub.io/egress` on the workload namespace, which neither a syncer nor a
developer can change. Without the annotation no address block is accepted. A virtual policy whose translation the host
does not take is reported. If an earlier version of it is on the
host, the syncer removes its rules, so its Pods stay closed.

A change of `spec.egress` or of a host range applies to running Pods and restarts nothing. The operator goes in this order:

1. The annotation on the workload namespace. From then on the host refuses a wider policy of the syncer, also one that is
   there already and is written again without a change.
2. The policy `workload-egress`. The syncer watches it and translates every virtual policy again.
3. The policies that the syncer has written before: every one that has the annotation `virtual-uid`, whatever its value, and
   the host refuses an empty value. The operator cuts each address block that is outside the allowance down
   to it. When the result is too large, it removes all egress rules and leaves the policy, which still closes its Pods. This
   needs neither the syncer nor the virtual API, so an allowance that is taken away ends also for a cluster whose syncer is
   paused, broken or old. The operator looks at these policies whenever it looks at the cluster.

`EgressApplied` is `True` only after all three, when every entry is in force and no policy exceeds the allowance. It is
`False` with the reason `EntryNotApplied` for an entry inside a host range, and `ApplyFailed` when a write failed.
`status.observedGeneration` stays behind too until the operator has applied the whole `spec` without an error.

| Guarantee | How it holds |
|---|---|
| A virtual NetworkPolicy never opens more than the allowance | It is cut down to it |
| Link-local addresses, such as the metadata service of a cloud, are closed | No entry can name them, and they are an exception of every rule |
| Nodes, the host API and Pods of others are closed, also inside an allowed private range | Host ranges are cut out of every rule; other clusters also refuse the traffic on their side |
| Services lead only to Pods of the own cluster | An `ExternalName` or an outside address in an EndpointSlice is never copied to the host (section 7) |
| The virtual API server connects only to developer Pods, the syncer and DNS | Its NetworkPolicy, for webhooks and aggregated APIs too |
| The shared Gateway gives no way out of a cluster | A route reaches only Services of its own cluster, and the Gateway only published ports (section 20) |
| Only the administrator changes the allowance | A developer has no access to the host; the only thing written there on their behalf is the translation, cut down as above |

Tests, in kind with Cilium: a Pod reaches an allowed address on an allowed port, and neither another port nor
another address; with `internet: false` a public address is closed; a virtual policy without limits opens nothing
more; an entry inside a host range is not applied and is
reported; the CRD refuses a link-local, a loopback and a non-canonical range; the intersection of ranges, exceptions
and port ranges as a table test; nodes stay closed inside an allowed range, with Cilium set to match nodes with address
blocks; after a change of the allowance nodes, the host API and Pods of others are still closed; an allowance that is taken
away also closes in a translated policy while no syncer runs; random virtual policies under random allowances, where the host opens exactly what both allow.

Left out: rules by DNS name, which need the DNS proxy of the network plugin and its own policy kind; filtering of DNS
questions; different egress per virtual namespace; ICMP and SCTP; flow logs.

## 22. Lifetime and notifications

```yaml
lifetime:
  idleTimeout: 7d
  maxAge: 30d
```

Both are optional, in hours or days, and `idleTimeout` is not above `maxAge`. A cluster
without `lifetime` does not end by itself.

An administrator can rehearse the end of a cluster: with `testing.lifetimeHourMinutes` below 60, an hour of every
lifetime, of the notice periods and of the warnings lasts so many minutes, in the operator and in the console. Clocks,
the Lease and the pause between two activities stay as they are. It is for an installation without clusters that matter:
the ends of the existing ones come nearer at once, and what is over then is deleted. So the chart wants the second value
`testing.deletesClustersEarly: true`, and the log and the metric `fastcluster_lifetime_hour_seconds` of the operator, the notes of the
chart, `GET /api/v1/info` and every page of the console show a rehearsal.

### What counts as activity

The engine measures nothing. It reads one time, the annotation `fastcluster.franshub.io/last-activity`, which only
writers of the host object can set: the console, or the automation of an administrator.

The console writes it when it issues a credential for the cluster (section 19), when somebody with the right asks to
keep the cluster (`POST /api/v1/clusters/{name}/keep`, `fastcluster keep`, MCP `keep_cluster`), and when the owner
changes; at most once in five minutes per cluster. Each of these needs a principal that exists now and may use the
cluster.

Nothing that happens in or around the virtual cluster counts: requests to its API server, running Pods, traffic to
its addresses. A workload produces all of these for ever without anybody using the cluster, and anybody can send
requests to an application address. A script that asks for a credential every hour does count. It is the act of a
live principal who may keep the cluster, it is in the audit log, it stops when the token is revoked or the person
leaves, and `maxAge` bounds it.

### Rules of the operator

- `lastActivity` is the latest of the creation time, the annotation and the `lastActivity` that the status has already, so
  an annotation that is lost or overwritten takes no time away. A value that does not parse, or that is more than three
  minutes in the future, is ignored with the Event `InvalidActivity`. One that is less far in the future counts as now, in
  steps of five minutes. `lastActivity` goes back only when the API server confirms
  that it is in the future.
- `expiresAt` is the earlier of creation plus `maxAge` and `lastActivity` plus `idleTimeout`. `expiryReason` is
  `MaxAge` or `Idle`. `Expiring` is true in the last 7 days before `MaxAge`, and for `Idle` from the start of the notice
  period, because an earlier warning would be there all the time for a short `idleTimeout`. Its message has the time and,
  for `Idle`, the remedy: fetch a credential or keep the cluster.
- `MaxAge`: the cluster is deleted when the time has come. Only a change of the lifetime and a wrong clock postpone it.
- A change of `spec.lifetime` never deletes a cluster in the 24 hours after the operator first saw it: both ends are at
  the earliest then, and `Expiring` and an Event tell it at the start. `status.lifetime` has the lifetime that was seen
  last and the time of the change. A cluster that was created with its lifetime gets no such time, and no other change of
  the spec, such as a new owner, starts it again.
- `Idle`: the cluster is deleted only after a full notice period. The period is 24 hours, or half of `idleTimeout` if
  that is shorter. It starts when the idle end is that near and the console is alive, and its start is stored in
  `status.idleNoticeSince`. It starts again when the console was away in between, or when it began before the notice period
  of the present end, that is, for an earlier end. Right before deleting, the operator
  reads the object and the Lease from the API server, not from its cache, and it deletes only that version of the
  object. When the Lease cannot be read, nothing is deleted. `expiresAt` can be over before the notice period is.
- The console is alive when its Lease `fastcluster-console` in the namespace of the operator was renewed in the last
  three minutes. The console renews it every 30 seconds, and sets a new `acquireTime` when it finds the Lease older
  than three minutes. A notice period that started before `acquireTime` starts again. Without a console (no
  `--console-lease` flag) the Lease plays no part.
- The Lease is a contract with the console: `renewTime` every 30 seconds; a
  new `acquireTime` after every gap of more than three minutes, also when the same process renews it again, and no new one
  otherwise. The usual leader election does not keep this contract, because it leaves `acquireTime` as it is when the
  holder returns, so it must not use this Lease. The chart creates the Lease, and every replica of the console renews it
  while it reaches the Kubernetes API and its database, and the identity provider, if there is one, serves its discovery
  document. Its only right on Leases is to read and update this one.
- While the provider is away nobody can sign in to keep a cluster, so no cluster ends for idleness, also none of a robot,
  and afterwards every notice period starts again. An outage of less than three minutes changes nothing. The console asks
  before every renewal and waits five seconds at most. It does not see a provider that serves the document but signs nobody
  in. `maxAge` does not depend on the Lease.
- Before a notice period starts, before a change of the lifetime is recorded, and before any deletion for age or idleness,
  the operator compares the time that it decides with, not a later one, with the clock of the API server, which sets the
  creation time of an object in a dry run.
  When they differ by more than three minutes, or there is no answer, it does none of these. The condition `Expiring` and
  an Event say that a deletion or a notice period is held back, and why.
- A new annotation does not wake the operator. It sees it at its next look at the cluster, after two minutes at the
  latest, and the read before the deletion sees every one.
- Deletion follows `deletionPolicy`, as today.

So a console that is down for a weekend deletes nothing: nobody could have connected or asked to keep a cluster
during that time, and no warning could be sent.

### Notifications

The console warns 7 days, 24 hours and 1 hour before the end, once for each cluster, threshold and end time. It leaves out
a warning that is as long as the lifetime or longer, because it would come at the creation. When activity moves the end,
earlier warnings are forgotten, also those that are not delivered yet.

- For `Idle` the end is the later of `expiresAt` and a full notice period from `status.idleNoticeSince`. While `expiresAt` is
  over and no notice period runs, nobody deletes the cluster, so there is no end to warn of.
- Two ends less than 30 minutes apart are the same end. The start of a notice period moves an end by a few minutes, and
  nobody needs a second warning for that.
- When several warnings are due at once, for example after an outage of the console, only the shortest is sent.
- `cluster.expired` comes once, when the cluster is gone and its end had come. A cluster that somebody deleted before gets
  none, and after more than a day without a console nobody hears of it any more.
- One replica at a time looks at the clusters, with a lock in PostgreSQL. It stores the warning and the message in one
  transaction, and any replica sends the message. A replica that dies between the answer of the receiver and its own record
  makes another one send the message again, with the same `id`. A receiver that must not act twice compares the `id`.
- A receiver refuses a message that is older than two hours, because it can be a copy. So the console gives up one that it
  could not send for so long, for example because it was away itself, and records that as a failed delivery.

| Channel | Content |
|---|---|
| Webhook of the administrator | `POST` with JSON: `id`, event (`cluster.expiring`, `cluster.expired`), cluster, owner, team, end time, reason, warning, link to the cluster page. Signed with HMAC-SHA256 over the body. Five tries, with pauses of 1, 5, 15 and 30 minutes |
| Console and MCP | The cluster page, the list, and `get_cluster` show the end, the reason and what to do |
| `fastcluster` | One line on standard error when it fetches a credential for a cluster that is `Expiring` |

Who receives a message is the matter of the receiving system; the payload names owner and team. A delivery that
fails is counted and audited and does not postpone the deletion. The address comes only from the configuration of the
console and needs HTTPS, except on the same machine. The console follows no redirect, waits ten seconds at most, and
does not read the body of the answer. No message, log line or audit record shows the address or the key. Without the console the condition `Expiring` and an
Event are the only notice.

| Guarantee | How it holds |
|---|---|
| Only the act of a principal keeps a cluster | Load, API requests and CronJobs inside it are no activity |
| Whoever keeps a cluster, a script too, has a valid session or token and is in the audit log | The console writes the activity, and the right to it ends with the session or token |
| The time of the activity comes from the host only | The annotation is on the host object |
| No cluster outlives `maxAge` | Only the profile of the administrator sets it |
| Activity never shortens the life of a cluster | It only moves an end later, and all clocks are the host's |
| No cluster ends for idleness while the console or the identity provider is away | Without its Lease nothing is deleted for idleness, and afterwards the notice period starts again |

Tests, with a clock that the test moves: an idle cluster is deleted after its time plus the notice period and not
before; an annotation moves the end, a broken or future one does not; with a stale Lease nothing is deleted for
idleness, and after the Lease returns a full notice period passes first; the console renews no Lease while the identity
provider is away; a shorter or a new lifetime on an old cluster
deletes after 24 hours and not before, also when the owner changes in between; `maxAge` deletes with a stale Lease; a clock
that jumps deletes nothing; a new operator goes on with the notice period; a
request to the virtual API with a ServiceAccount token leaves `lastActivity` unchanged; the console writes the
annotation for a credential and for keep, and for nothing else; a warning is sent once per threshold.

Left out: stopping a cluster instead of deleting it; mail; choices per person; activity taken from metrics.

## 23. Updates of control planes

A new image or flag of the operator changes the Pod template of every virtual control plane. Without a limit all API
servers restart together, every syncer follows, and the host pulls and starts hundreds of Pods at once.

The operator flag `--max-concurrent-updates` (default 5) limits how many clusters are in an update at one time. The
revision of a cluster is a hash over the Pod templates of its four workloads.

| `ControlPlaneCurrent` | Meaning |
|---|---|
| absent | A new control plane has not been ready yet |
| `True`, `Current` | The workloads have the revision that the operator wants, and all of them have been ready with it |
| `False`, `Waiting` | A new revision exists; the cluster runs the old one and waits for a free place. The message says when updates are stopped |
| `False`, `Updating` | The new templates are written and not all ready yet |
| `False`, `Stalled` | Not ready ten minutes after the update |

The transition time of this condition changes with the reason too, because the ten minutes count from it.

1. A new cluster needs no place, and neither does one that has never been ready or has lost its API server workload. Any
   other lost workload is created again at once, also while the cluster waits.
2. A change that comes from the cluster itself is written at once and takes a place: a change of its `spec` that reaches
   the workloads, or a new address of one of its Services. While updates are stopped (rule 5), it waits too if a revision of
   the operator may be pending for the cluster, because it would bring that revision with it. The message of the condition
   says so.
3. Every other change waits until fewer clusters than the limit are `Updating` or `Stalled`, counted together. A bad
   image therefore stops after as many clusters as the limit, and the rest keep running the old one.
4. `Updating` ends when every replica of the four workloads is available on the new revision, that is, ready for 30 seconds
   (`minReadySeconds`), or after ten minutes as `Stalled`. An image that starts and then crashes so stalls too. A stalled
   cluster keeps its place and becomes current when it is available. Because it holds a place, the next
   revision is written to it at once; otherwise a corrected image could never reach the clusters that need it. A cluster
   that was not ready, or was stalled, before its update says so in the message, and gives its place back when it stalls
   again. So clusters that are broken for another reason cannot keep a correction from the others, and every bad revision
   still stops after as many healthy clusters as the limit.
5. When stalled clusters hold every place, updates are stopped until one of them recovers, a new revision comes or an
   administrator acts. The metric `fastcluster_updates_stopped` is 1 then, and the operator records the Event
   `UpdatesStopped` with the number of stalled clusters on its ServiceAccount, again every 30 minutes, whether or not another
   cluster waits. The metrics
   `fastcluster_updates_running`, `_stalled` and `_waiting` count the clusters.
6. Clusters go in the order of their names, as far as they have asked. The first ones in the queue ask every 15 seconds, the
   others every minute, and while updates are stopped all of them every two minutes, as often as the operator looks at any
   cluster. There are no maintenance windows.
7. The count comes from the conditions of all clusters plus what this process has granted, under one lock. The condition is
   written before the templates, so a restart of the operator loses nothing. A cluster that is being deleted does not
   count.

The API server has the Pod management policy `Parallel`. With the default, a StatefulSet waits for a broken Pod forever,
even after its template is corrected.

Only the four workloads wait. NetworkPolicies, quota, Secrets and the authentication file are written at once; the
API server reads that file without a restart. Certificates are renewed at two thirds of 90 days, so waiting for a
place cannot let one expire.

**A cluster that does not get ready again holds its place, whatever the reason.** The operator cannot tell a bad image from a
problem of the cluster itself, such as a full volume. When such clusters hold every place, the updates of the others wait,
those that correct a fault of the platform included. Administrators therefore need an alert on the metric
`fastcluster_updates_stopped`, for example when it is 1 for 15 minutes, and should look at `fastcluster_updates_stalled` before
they start an update. Only an administrator releases a place, as described in step 3.

**When updates are stopped.** For administrators of the host:

1. `kubectl get virtualclusters -o json | jq -r '.items[] | . as $c | .status.conditions[]? | select(.type == "ControlPlaneCurrent" and .reason != "Current") | [$c.metadata.name, .reason, .message] | @tsv'`
   lists the clusters that are not current.
2. Look at the Pods and Events in `vc-<name>-system` of the stalled ones. If the image or a flag is the reason, correct it in
   the values of the chart. The stalled clusters get the correction first and the others follow, also when some of the
   stalled ones do not recover.
3. If a cluster is stalled for a reason of its own, release its place:
   `kubectl annotate virtualcluster <name> fastcluster.franshub.io/release-update-place=true`. The next cluster goes on within
   a few minutes. The annotation works only while the cluster is stalled, and it stays until it is removed. Remove it when the
   cluster is current again, because otherwise the cluster does not count when a later revision breaks it.
4. Do not raise `--max-concurrent-updates` to get past stalled clusters before the reason is known. It lets the same revision
   reach more clusters.

**Availability during an update.** Kubernetes sets one limit that this does not remove: a control plane with one API
server on a volume that one node mounts is away for about a minute during its update. Only a highly available control plane would avoid that, and
that does not exist.

Tests: with twelve ready clusters and a new image, at no moment more than the limit have a new template and are not
ready, and all become current; with workloads that never get ready the update stops at the limit and the others keep
the old template; a corrected image then reaches the stalled clusters first, and the others also when the stalled ones
never recover; a second bad image stops at the limit too; an image that gets ready and then crashes stops there; a change of
`spec` is not delayed, but waits while updates are stopped; a place that an administrator releases is used; the limit
holds across a restart of the operator; a new cluster is created during an update; a deleted cluster gives its place back.

Left out: maintenance windows, a version policy, groups that go first, rolling back by itself.

## 24. Warnings at admission

A developer learns of a refusal at `kubectl apply`, not from a Deployment that stays at `0/1`.

A validating webhook, loaded from a file like the Service webhook (section 7) and therefore neither visible nor
removable for a `cluster-admin`, sends these kinds to the syncer on create and update: Pods and everything with a Pod
template (Deployments, ReplicaSets, StatefulSets, DaemonSets, Jobs, CronJobs, ReplicationControllers, PodTemplates),
PersistentVolumeClaims, Services, NetworkPolicies, Ingresses and HTTPRoutes. `failurePolicy: Ignore`, a timeout of
three seconds, no side effects. Requests of the syncer and of ServiceAccounts in `kube-system`, where the controllers are,
are left out: nobody reads their warnings, and a slow syncer must not slow the controllers down.

The handler runs the same translator that later builds the host object, and answers "allowed" with warnings. It never
denies. The translator decides in one place, so a warning and its later refusal cannot differ. What only the host
refuses gets no warning, above all the Pod Security level of the host namespace: with `restricted`, a Pod without the
`securityContext` that this level asks for is refused on the host although nothing was printed. A warning is a field
path and the fixed reason of the translator, for example `spec.template.spec.hostNetwork: not allowed; the Pod will not
start`. It never repeats a value from the object: a path is followed through the Go type of the object, and a map key
becomes `[*]`. At most eight warnings of about 200 characters are sent, then a count of the rest; kube-apiserver may cut
one above 256, so a long path loses its beginning. Fields of the whole Pod come before those of containers, and list
indexes become `[*]` when there would be more than eight lines. The claim templates of a StatefulSet and of ephemeral
volumes are checked like claims. A field without effect, such as `spec.type: LoadBalancer`, gets a warning too. An
Ingress gets the hint to use an HTTPRoute when the cluster has application addresses. An object that the syncer has
accepted already gets none.

What the handler cannot read, a review above 256 KiB, and what comes while it looks at eight other objects, gets an HTTP
error and not an answer, because the API server ignores an error but not a denial.

Enforcement stays where it is: the translator when it syncs, and the host policies. A Pod that is refused still stays
`Pending` with the reason `FastClusterRejected` and an Event (section 5).

For the console, the syncer writes into its record `syncer-state` which fields are refused now, of which kind and for
how many objects, with list indexes replaced by `[*]`, at most 20 entries. It computes them every minute with the
function that the handler uses. The operator accepts only that form, with fields that the kind has, and copies it to
`status.refused`. A claim from a template counts as the claim that it is, once it exists. So the cluster page can say "3
Pods refused: `spec.containers[*].ports[*].hostPort`" without reading the virtual cluster.

Checked with kube-apiserver 1.37.0: a validating webhook from the manifest directory is not listed in the API, its
warnings appear in the output of `kubectl apply`, and with the webhook server stopped the apply succeeds without them.

| Guarantee | How it holds |
|---|---|
| The handler changes nothing | It reads nothing but the body of the request, which is limited to 256 KiB |
| A warning has no text of a developer in it | Warnings are built from field names of Kubernetes types and fixed texts |
| The list of refused fields in the status stays short and well formed | The operator checks the form and the number of entries |

Tests: `kubectl apply` of a Deployment with `hostNetwork` prints the warning with the path and creates the object;
the same fixtures give the same fields from the handler and from the syncer; a value from the object never appears in
a warning; with the syncer stopped or silent every kind but a Service with an address (section 7) can still be created; a
`cluster-admin` finds no webhook configuration to delete; a record with a malformed entry is not copied to the status.

Left out: denying at admission; warnings for kinds that are not synced at all, except Ingress.

## 25. When the console is down

| What | Effect |
|---|---|
| Pods, their ServiceAccount tokens, Services, volumes, application addresses | Not affected |
| Operator and syncers | Not affected |
| kubectl with a credential issued before | Works until the credential ends, at most its lifetime |
| A new credential, a new cluster, keep, delete, change of owner | Not possible through the console. Administrators of the host use `kubectl` on the `VirtualCluster` objects and the Secret `kubeconfig` |
| Deletion for idleness | Waits, and a full notice period passes after the console is back (section 22) |
| Deletion at `maxAge` | Goes on |
| Notifications | Not sent in that time; sent afterwards if still due |

The console is a single point for signing in and nothing else. It should run with two replicas; its database is the
part that cannot be doubled by the chart.
