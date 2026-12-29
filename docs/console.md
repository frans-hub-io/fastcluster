# Console: web UI, MCP server, sign-in and audit

Status: design. Stages 7 to 9 build it. The engine (operator and syncers) works without it, and stopping the console
stops no virtual cluster.

## 1. Shape

`fastcluster-console` is one binary in `console/`: a Rust service (axum) with an embedded React interface, as in the other
FransHub products. It uses the shared `franshub-platform` crates for sign-in, tokens, roles, audit and telemetry, and
`@franshub/ui-shell` for the interface. PostgreSQL stores sessions, token hashes and audit events. Virtual clusters are
stored only as `VirtualCluster` objects, so the console, `kubectl` and GitOps always show the same state.

It runs as its own Deployment with its own ServiceAccount and is off by default in the chart (`console.enabled`).

## 2. Host rights

| Right | Reason |
|---|---|
| `virtualclusters`: get, list, watch, create, patch, delete | The product itself |
| `events`: get, list in the namespace `default`, where Kubernetes keeps events of cluster-scoped objects | The history shown for a cluster |
| `secrets`: get, only the name `kubeconfig`, by a RoleBinding that the operator creates in each `vc-<name>-system` | The temporary kubeconfig |

The console cannot read any other Secret, in particular no CA key, and has no rights in workload namespaces. It never
connects to a virtual API server.

## 3. Who may do what

People sign in with OIDC (authorization code with PKCE). The same provider and user name claim are configured for the
virtual API servers, so the name in the console, in `spec.owner` and inside the virtual cluster is one and the same.

| Permission | viewer | developer | admin |
|---|---|---|---|
| `clusters:read` | own | own | all |
| `clusters:create`, `clusters:update`, `clusters:delete` | | own | all |
| `kubeconfig:read` | | own | own |
| `tokens:read`, `tokens:write` | own | own | all |
| `audit:read` | | | all |

- "Own" means that `spec.owner` equals the signed-in name. The server sets `spec.owner`; a request cannot choose it, except
  one from an administrator, which is audited with both names.
- An administrator can delete any cluster but cannot fetch somebody else's kubeconfig.
- A cluster of somebody else answers `404`, the same as one that does not exist.

### Self-service stays inside a budget

Developers choose a **profile**, not free numbers. The administrator defines profiles in the configuration: name, budget,
largest TTL, versions. `limits.clustersPerOwner` and `limits.totalPerOwner` (CPU, memory, storage) bound one person over
all their clusters. The check and the create run under one lock in PostgreSQL, so parallel requests cannot pass it together.

## 4. Kubeconfig

| Kind | Content | Use |
|---|---|---|
| Sign-in (default, stage 6) | Address, CA and an `exec` entry that signs in through the browser. **No secret inside** | People |
| Temporary | A client certificate valid for at most 24 hours | CI and agents without a browser |

Downloading the temporary kind needs `kubeconfig:read`, is audited, and answers with `Cache-Control: no-store`. The interface
says when it expires. It is never shown in a log, an audit event or an error.

## 5. Tokens

Created on the **Tokens** page for MCP and the REST API. The value has the prefix `fc_`, is shown once and stored as a SHA-256
hash. Every token has an expiry date, a name and a subset of its owner's permissions. `kubeconfig:read` is not selected by
default. A token never outlives the rights of its owner; revoking works at once on the replica that serves the request and
on others within the cache time. The page also shows a ready MCP client configuration.

## 6. MCP

`POST /mcp`, Streamable HTTP, stateless, the same bearer tokens and the same permission checks as REST.

| Tool | Changes state | Needs |
|---|---|---|
| `list_profiles` | no | `clusters:read` |
| `list_clusters`, `get_cluster` (status, budget use, conditions, events) | no | `clusters:read` |
| `create_cluster` (name, profile, ttl) | yes | `clusters:create` |
| `extend_cluster` (name, ttl) | yes | `clusters:update` |
| `delete_cluster` (name, and the name again as confirmation) | yes | `clusters:delete` |
| `get_kubeconfig` (temporary kind) | no | `kubeconfig:read` |

An agent works inside the cluster with `kubectl` and the kubeconfig. There is no "run any command" tool. Text that comes from a
virtual cluster is returned as data, shortened and marked as untrusted.

## 7. Audit

- **Console events**: sign-in and refusal, cluster create, update and delete, kubeconfig download, token create and revoke, each
  with time, principal, how it authenticated (browser, token, MCP), client address and target. They go to standard output as JSON,
  to OTLP when configured, and to PostgreSQL, where the **Audit** page searches them. `audit.retentionDays` limits their age.
- **Virtual API events**: the API server of each virtual cluster writes Kubernetes audit events at level `Metadata` to standard output,
  so the host log pipeline collects who did what inside. Request bodies are never recorded, because they can hold Secrets.

## 8. Interface

Pages: Clusters, Cluster (state, budget use, conditions, events, kubeconfig, extend, delete), New cluster, Tokens, Audit, About.
Dark by default with a remembered light theme, usable from 360 px width, checked with Playwright and axe.

## 9. REST API

| Route | Purpose |
|---|---|
| `GET /api/v1/info`, `GET /api/v1/me` | Version, features, the caller |
| `GET /api/v1/profiles` | Profiles and what the caller has left |
| `GET, POST /api/v1/clusters` | List, create |
| `GET, PATCH, DELETE /api/v1/clusters/{name}` | Read, extend, delete |
| `GET /api/v1/clusters/{name}/events` | History |
| `POST /api/v1/clusters/{name}/kubeconfig` | `{"kind": "signin"}` or `{"kind": "temporary"}`. POST, because it is audited and must not be cached |
| `GET, POST /api/v1/tokens`, `DELETE /api/v1/tokens/{id}` | Tokens |
| `GET /api/v1/audit` | Search |
| `GET /api/openapi.json` | Contract, the source of the typed client of the interface |

Metrics, health and readiness listen on a separate port.

## 10. Stages

| Stage | Result | Exit criterion |
|---|---|---|
| 7 | REST API, sign-in, profiles, tokens, audit | A user signs in through a real OIDC provider, creates a cluster and downloads a kubeconfig that works; a second user gets `404` for it; both are in the audit log |
| 8 | Interface | The same path in a browser at 390 and 1440 px, without axe violations |
| 9 | MCP | An MCP client creates, reads and deletes a cluster with a token from the interface; a token without `kubeconfig:read` is refused |

Stage 7 can be built before stages 2 to 6, because it needs only the CRD. The kubeconfig of the first kind waits for stage 6.
