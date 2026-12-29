# FastCluster design (stage 0)

Status: draft for owner review, 2026-12-29. License: Apache-2.0, fully open source, no paid edition.
Working assumptions, not yet confirmed: the name, the API group `fastcluster.franshub.io`, Go, Cilium only.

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
| `syncer` (Deployment, 1 active, Lease) | `vc-<name>-system` | Role in the two namespaces | admin |
| `coredns` (Deployment) | `vc-<name>-system` | none, no token mounted | read-only |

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
| `storageClasses` | New: allowed host classes and the default. Empty means no PVC |
| `nodeSelector` | New: which host nodes the cluster uses. Set only by the administrator |
| `ttl` | Condition `Expiring` 7 days before the end, then deletion through `deletionPolicy`. Unset means no expiry |
| `deletionPolicy.persistentVolumeClaims` | `Retain` (default) or `Delete` |
| `status.used` | Copied from the host `ResourceQuota` status |

`Retain` conflicts with deleting the workload namespace, because namespace deletion removes every PVC in it. With
`Retain` the operator deletes everything except the PVCs and leaves `vc-<name>`, labelled
`fastcluster.franshub.io/retained=true` with the original owner and UID. A new cluster of the same name does not adopt
that namespace automatically; the condition `NamespaceRetained` tells the administrator to delete or release it.
The control plane PVC holds the virtual database and follows the same policy.

Conditions: `ControlPlaneReady`, `SyncerReady`, `QuotaApplied`, `DeletionPaused`, `Expiring`, `NamespaceRetained`,
`Ready`. Phase is derived from them and is only for display.

A UI or MCP server needs nothing beyond this CRD: spec, status, conditions and Events.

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
| `fastcluster.franshub.io/virtual-name`, `virtual-namespace`, `virtual-uid`, `virtual-revision` | annotation | source object |

If a host object with the expected name has another cluster UID or virtual UID, the syncer does not touch it and
reports a conflict.

**Virtual labels** never reach the host under their own keys, because host policies, webhooks and Services select on
labels. Key `k` becomes `v.fastcluster.franshub.io/<hash of k>`; the value is unchanged. Selectors, affinity and
topology spread use the same mapping. **Virtual annotations** are not copied as host annotations. The documentation
states this, since annotations are metadata and rejecting them would break most charts.

## 5. Pod synchronization

### Lifecycle

1. The virtual controller-manager creates a Pod. There is no virtual scheduler.
2. The syncer waits until `schedulingGates` is empty, validates the Pod, then creates the referenced Secrets,
   ConfigMaps, PVCs and token Secret on the host, then the Pod.
3. The host schedules it. The syncer posts a `Binding` with the same node name to the virtual API.
4. Host status is copied to the virtual Pod: phase, conditions, IPs, container statuses, QoS class.

A rejected Pod stays `Pending` with `PodScheduled=False`, reason `FastClusterRejected`, and an Event naming each field,
for example `spec.containers[0].securityContext.privileged: not allowed`. A host quota refusal is reported the same way
with reason `BudgetExceeded` and retried with backoff.

Only Secrets and ConfigMaps referenced by a synced Pod are copied. After creation only these changes flow down:
labels, container images, `activeDeadlineSeconds` and ephemeral containers. In-place resize is rejected in v1.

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
| `tolerations` | `not-ready` and `unreachable` with `NoExecute`; `disk-pressure`, `memory-pressure`, `pid-pressure`, `unschedulable` with `NoSchedule` (DaemonSet controller). Exact match on key, operator and effect |
| `priority`, `preemptionPolicy` | `0` and `PreemptLowerPriority` |
| `schedulerName` | `default-scheduler` |
| `nodeName` | Only when it equals the node the syncer bound. A Pod created with `nodeName` is rejected |

**Rejected:** `hostNetwork`, `hostPID`, `hostIPC`, `priorityClassName`, `runtimeClassName`, `overhead`,
`resourceClaims`, `readinessGates`, `hostnameOverride`, `workloadRef`, `schedulingGroup`, `evictionResponders`,
`hostUsers`, any other toleration, and everything not listed here.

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
4. Renew at 80 % of the lifetime with jitter. The minimum lifetime is 600 seconds, which leaves time for kubelet to
   refresh the volume.
5. Set the host Pod as owner of the Secret once the Pod exists, so it is garbage collected.

Deleting the virtual Pod invalidates the token, because it is bound to the Pod.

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
- If the virtual create fails after the webhook, the host Service is left marked `pending`. It is removed after five
  minutes if no virtual Service with that name exists.

Rejected alternatives: requesting the virtual IP on the host (separate allocators collide), recreating the virtual
Service after sync (changes the UID and breaks owner references), an API proxy in front of the API server (a new
critical path for every request).

| Case | Handling |
|---|---|
| Selector | Translated labels plus the virtual namespace label; the host computes endpoints |
| Headless | Not created on the host; DNS only |
| No selector | Virtual EndpointSlices are copied, but only addresses of this cluster's own Pods |
| `NodePort`, `LoadBalancer` | Host Service stays `ClusterIP`; an Event explains it. Host quota sets both counts to 0 |
| `externalIPs`, `externalName` on the host | Never copied |
| `default/kubernetes` | Its virtual ClusterIP is the first address of the CIDR, which on the host is the host API. DNS returns the virtual API Service IP instead, and NetworkPolicy closes the host address |

## 8. DNS

One CoreDNS per cluster, in the system namespace so it does not use the budget. It reads Services and EndpointSlices
from the virtual API with the `kubernetes` plugin and forwards other names to host DNS. Host names under the cluster
domain are not forwarded, so the developer cannot enumerate host Services.

The virtual EndpointSlice controller builds slices from synced Pod IPs and the virtual `hostname` and `subdomain`, so
headless Services and names such as `web-0.nginx.default.svc.cluster.local` work without host objects.

Limitation: `hostname -f` returns the short name. Setting `subdomain` on the host would write the host namespace into
`/etc/hosts`. The full name still resolves through DNS. Stage 3 tests this with a real StatefulSet.

## 9. Nodes, logs, exec and port-forward

The syncer creates a virtual Node for each host node that matches `nodeSelector` and has no `NoSchedule` or `NoExecute`
taint. All matching nodes are shown, not only used ones, because DaemonSet needs them. Copied: name, readiness,
architecture, OS, kubelet version, allocatable (capped by the budget), and the labels `kubernetes.io/hostname`, `os`,
`arch`, `topology.kubernetes.io/zone`, `region`. Other labels, annotations, images and addresses are not copied.

`NotReady` is prevented by not running the node lifecycle controller. The `TaintNodesByCondition` admission plugin is
also off; it adds a `not-ready` taint to each new Node that only that controller removes.

**Streaming.** kube-apiserver asks the kubelet at the Node's address and `daemonEndpoints` port. Every virtual Node
points to the syncer Service. The syncer serves the kubelet paths `/containerLogs`, `/exec`, `/attach` and
`/portForward`:

1. It accepts only the client certificate the operator issued to this virtual API server.
2. It resolves the virtual Pod to the host Pod and checks the cluster UID and virtual UID.
3. It opens the same subresource on the host API with its own Role and joins the two streams.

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
| Developer Pods | Pods of the same cluster, virtual CoreDNS, virtual API, internet without private and link-local ranges |
| API server | Developer Pods (webhooks, aggregated APIs), syncer, DNS |
| controller-manager | Virtual API |
| CoreDNS | Virtual API, host DNS |
| Syncer | Virtual API, host API |

**Syncer permissions**

| Scope | Rule | Reason |
|---|---|---|
| Role in `vc-<name>` | Pods, Secrets, ConfigMaps, Services, EndpointSlices, PVCs: read, create, update, patch, delete | Synchronization |
| Role in `vc-<name>` | `pods/log` get; `pods/exec`, `pods/attach`, `pods/portforward` create and get; `pods/ephemeralcontainers` patch | Streaming and `kubectl debug` |
| Role in `vc-<name>` | Events, ResourceQuota: read | Copy scheduling and quota messages |
| Role in `vc-<name>-system` | Own Lease; read its own named Secrets | Leader election, certificates |
| ClusterRole | Nodes: get, list, watch | Virtual Nodes. No namespaced alternative |
| ClusterRole | StorageClasses: get, list, watch | Read-only copies of allowed classes |

It cannot create Roles, read other namespaces or read host PersistentVolumes.

**Operator permissions.** It manages namespaces, quotas, policies, RBAC and workloads of the control planes. Kubernetes
prevents it from granting rights it does not have, so it holds the union of the syncer's rules. It has no `escalate`,
`bind` or `impersonate`.

**Load.** Each syncer has client-side rate limits, and a host `FlowSchema` puts all syncers in one limited priority
level, so one virtual cluster cannot slow the host API.

## 12. Storage

- PVCs are copied when their class is in `spec.storageClasses`. Otherwise they stay `Pending` with an Event.
- Allowed StorageClasses appear in the virtual cluster. The syncer reverts edits; the host class is never changed.
- When the host PVC is bound, the syncer writes the virtual PVC status and a virtual PV built from the PVC data. That
  PV has no host volume handle, so the syncer needs no access to host PVs.
- `WaitForFirstConsumer` works, since the host sees the Pod and the PVC. Expansion copies the larger request.
- `dataSource`, `dataSourceRef`, `volumeName` and `selector` are rejected in v1.

## 13. Deletion and recovery

| Event | Action |
|---|---|
| Virtual Pod deleted | Host Pod deleted with the same grace period. When it is gone, the virtual Pod is removed with grace 0 and a UID precondition |
| Virtual Pod has finalizers | The host Pod is stopped; the virtual object waits for the finalizers |
| Host Pod evicted or deleted by hand | The virtual Pod is deleted with the remaining grace period; its controller creates a new one with a new UID |
| Pod deleted while the syncer was down | At start the syncer compares both sides and removes host orphans, subject to the guard below |
| Same virtual name, new UID | The old host Pod is deleted first; the new one is created after it is gone |

**Every host delete** requires the cluster UID label, a recorded virtual UID that is confirmed absent by a live read of
the virtual API (not the cache), and a UID precondition on the request.

**Mass-deletion guard.** Deletes are blocked until all informers on both sides are synced and the store check passes:

1. The syncer records the UID of the virtual `kube-system` namespace, which identifies the database.
2. Each host object stores the virtual revision at which it was last synced. kine revisions only grow.
3. At start and after each reconnection the syncer compares. If the UID differs, or the current revision is lower than
   the highest one recorded on host objects, the database is new or restored from an old copy.
4. The syncer then deletes nothing, sets `DeletionPaused=True` with the number of affected objects, and continues with
   creates and status only.
5. The administrator resumes with the annotation `fastcluster.franshub.io/accept-store=<kube-system UID>`. The value
   makes the approval valid for that database only.

Also, if one pass would delete more than half of the host Pods and at least ten, it pauses the same way. A deleted
virtual namespace is a legitimate case, so the count excludes Pods whose virtual namespace was seen terminating.

**Backup.** SQLite with kine supports one instance. v1 offers volume snapshots of the control plane PVC by the
administrator; the guard makes restoring one safe.

## 14. Not in v1

Requested exclusions: UI, MCP, several hosts, HA control plane, private nodes, sleep mode, billing.

Found during design, and visible to developers:

- Virtual `NetworkPolicy` objects are stored but not enforced.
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
| Webhook cannot be removed | `cluster-admin` deletes all webhook configurations; Services still work | 3 |
| Isolation | Pod to Pod, Pod to host API and Pod to the other virtual API across clusters all fail | 1, 3 |
| Mass deletion | Empty database, old snapshot, syncer stopped during deletes: no host Pod is lost | 2, 5 |

## 16. Open questions

1. Name, API group and Go: confirm or change.
2. Should v1 enforce virtual `NetworkPolicy`? Recommended for stage 3: the label mapping already exists, and
   developers will assume it works.
3. Should v1 expose applications through Gateway API? Recommended after v1.
4. Should Pods always run in a user namespace (`hostUsers: false`)? GA since 1.36. Recommended as an administrator
   option, off by default until storage drivers are tested.
5. Where does the threat model with accepted risks live? This file lists only boundaries and controls.
