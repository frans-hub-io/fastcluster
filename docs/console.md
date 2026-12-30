# Console: web UI, MCP server, sign-in and audit

Status: design. Stages 7 to 9 build it. The engine (operator and syncers) works without it, and stopping the console
stops no virtual cluster.

## 1. Shape

`fastcluster-console` is one binary in `console/`: a Rust service (axum) with an embedded React interface, as in the other
FransHub products. It uses the shared `franshub-platform` crates for sign-in, tokens, roles, audit and telemetry, and
`@franshub/ui-shell` for the interface. PostgreSQL stores sessions, token hashes, audit events and
when each cluster last had a Pod. Virtual clusters are
stored only as `VirtualCluster` objects, so the console, `kubectl` and GitOps always show the same state.

It runs as its own Deployment with its own ServiceAccount and is off by default in the chart (`console.enabled`). When the
identity provider has a certificate of a private CA, `console.oidc.caKey` names the key of `console.oidc.existingSecret` that
holds the CA as PEM.

## 2. Host rights

| Right | Reason |
|---|---|
| `virtualclusters`: get, list, watch, create, patch, delete | The product itself |
| `events`: list in the namespace `default`, where Kubernetes keeps events of cluster-scoped objects | The history shown for a cluster |
| `nodes`: list. Left out with `console.hostCapacity: false` | The allocatable total that administrators see on the usage page |
| `secrets`: get, only the name `kubeconfig`, by a RoleBinding that the operator creates in each `vc-<name>-system` | The temporary kubeconfig |

Kubernetes cannot limit `patch` to some fields, so the chart brings the admission policy `<console>-scope`. At a change of a
`VirtualCluster` by the console it allows only the annotation `fastcluster.franshub.io/last-activity` and `spec.owner`.

The console cannot read any other Secret, in particular no CA key, and has no rights in workload namespaces. It never
connects to a virtual API server.

## 3. Who may do what

People sign in with OIDC (authorization code with PKCE). The name in the console is the one in `spec.owner.name`. Inside the
virtual cluster it gives no rights: the kubeconfig belongs to the group `fastcluster:admins`, whoever owns the cluster.

| Permission | viewer | developer | team-lead | admin |
|---|---|---|---|---|
| `clusters:read` | own | own | own, team | all |
| `clusters:create` | | own | | all |
| `clusters:update`, `clusters:delete` | | own | own, team | all |
| `clusters:connect` | | own | | own |
| `tokens:read`, `tokens:write` | own | own | | all |
| `usage:read` (names behind the totals) | | | team | all |
| `teams:lead` (`clusters:*` reach other members) | | | team | |
| `audit:read` | | | | all |

- "Own" means that `spec.owner` has the kind `User` and the signed-in name. A team or a robot of the same name is somebody
  else. The server sets `spec.owner`, for now always with the kind `User`; a request cannot choose it, except
  one from an administrator, which is audited with both names.
- An administrator can delete any cluster but cannot fetch somebody else's kubeconfig.
- A cluster of somebody else answers `404`, the same as one that does not exist.
- The built-in role `auditor` has `clusters:read` and `usage:read`. Bound globally, it shows the usage of everybody and opens
  no cluster of somebody else, so the interface shows those names without a link. It does not read the audit log.
- `teams:lead` needs a team. The console does not start when a role with it, but without `clusters:admin`, is bound globally.
- Deleting or keeping a cluster of somebody else is recorded before it happens and fails when that is not possible, like the
  download of a kubeconfig. The owner's own changes go on.

### Self-service stays inside a budget

Developers choose a **profile**, not free numbers. The administrator defines profiles in the configuration: name, budget,
largest age, versions, storage classes, and what happens to volumes. A profile with storage names at least one class, because
a cluster without classes gets no volumes. Clusters of the console are deleted with their volumes and database, unlike the
default of the resource. A profile with `volumes: Retain` is refused at start, because kept volumes count against no limit; an
administrator can create such a cluster with `kubectl`. `limits.clustersPerOwner` and `limits.totalPerOwner`
(CPU, memory, storage) bound one person over all their clusters. The check and the create run under one lock in PostgreSQL,
so parallel requests cannot pass it together. What needs no lock (permission, name, profile, team) is refused before it.

A name is 1 to 40 lowercase letters, digits and single dashes, starts and ends with a letter or digit, and does not end with
`-system`. A taken name answers `name_taken`, or `already_yours` when the cluster is the caller's own. When the Kubernetes API
does not answer a create in time, the console looks for the cluster and reports success if it is there.

### Lifetime

The profile sets it, not the caller. `maxAge` becomes `spec.ttl`: the cluster is deleted at that age and nothing moves the
end. **Keep** records in the annotation `fastcluster.franshub.io/last-activity` that somebody still needs the cluster, at
most once in five minutes. `idleTimeout` of a profile is checked but has no effect until the operator can delete idle
clusters, so the interface shows no such deadline and no **Keep** button. `features.keep` of `GET /api/v1/info` switches both on;
REST and MCP have the action already.

## 4. Kubeconfig

| Kind | Content | Use |
|---|---|---|
| Sign-in (default, stage 6) | Address, CA and an `exec` entry that signs in through the browser. **No secret inside** | People |
| Temporary | A client certificate valid for at most 24 hours | CI and agents without a browser |

Downloading the temporary kind needs `clusters:connect`, is audited, and answers with `Cache-Control: no-store`. The interface
says when it expires. It is never shown in a log, an audit event or an error.

## 5. Tokens

Created on the **Tokens** page for MCP and the REST API. The value has the prefix `fc_`, is shown once and stored as a SHA-256
hash. Every token has an expiry date, a name and a subset of its owner's permissions. `clusters:connect` is not selected by
default. Revoking works at once on the replica that serves the request and on others within the cache time. The page also shows
a ready MCP client configuration.

- **Only the owner's own reach.** A token never carries `clusters:admin`, `tokens:admin`, `audit:read`, `usage:read` or
  `teams:lead`. It is checked when a token is created and again whenever one is used. The usage of the owner stays readable with
  every token. The automation of administrators uses static tokens from the configuration.
- **Groups.** A token keeps the groups its owner had when creating it and gains none. Every request that the owner makes while
  signed in removes the groups they no longer have, on every replica.
- **Revoking for somebody else.** `tokens:admin` revokes one token or all active tokens of a person.

A failed authentication counts against the client address, and above `server.authFailuresPerMinute` the answer is `429`. A
valid credential from the same address keeps working.

## 6. MCP

`POST /mcp`, Streamable HTTP, stateless, the same bearer tokens and the same permission checks as REST.

| Tool | Changes state | Needs |
|---|---|---|
| `list_profiles` | no | `clusters:read` |
| `list_clusters`, `get_cluster` (status, budget use, conditions, events) | no | `clusters:read` |
| `get_usage` (scope) | no | the rights of the scope, section 11 |
| `list_teams` | no | a sign-in or token; shows the teams of the caller |
| `create_cluster` (name, profile, team) | yes | `clusters:create` |
| `keep_cluster` (name) | yes | `clusters:update` |
| `delete_cluster` (name, and the name again as confirmation) | yes | `clusters:delete` |
| `get_kubeconfig` (temporary kind) | no | `clusters:connect` |

An agent works inside the cluster with `kubectl` and the kubeconfig. There is no "run any command" tool. Text that comes from a
virtual cluster is returned as data, shortened and marked as untrusted.

## 7. Audit

- **Console events**: sign-in and refusal, cluster create, update and delete, kubeconfig download, token create and revoke, each
  with time, principal, how it authenticated (browser, token, MCP), client address and target. They go to standard output as JSON,
  to OTLP when configured, and to PostgreSQL, where the **Audit** page searches them. `audit.retentionDays` limits their age.
- **Virtual API events**: the API server of each virtual cluster writes Kubernetes audit events at level `Metadata` to standard output,
  so the host log pipeline collects who did what inside. Request bodies are never recorded, because they can hold Secrets.

## 8. Interface

Pages: Clusters, Cluster (state, budget use, conditions, events, kubeconfig, delete), New cluster, Tokens, Usage, Overview,
Audit, About. Long lists have pages of 25. On phones a cluster takes two lines of the list.
Dark by default with a remembered light theme, usable from 360 px width, checked with Playwright and axe.

## 9. REST API

| Route | Purpose |
|---|---|
| `GET /api/v1/info`, `GET /api/v1/me` | Version, features, the caller |
| `GET /api/v1/profiles` | Profiles and what the caller has left |
| `GET, POST /api/v1/clusters` | List, create |
| `GET, DELETE /api/v1/clusters/{name}` | Read, delete |
| `POST /api/v1/clusters/{name}/keep` | Record that the cluster is still in use |
| `GET /api/v1/clusters/{name}/events` | History |
| `POST /api/v1/clusters/{name}/kubeconfig` | `{"kind": "signin"}` or `{"kind": "temporary"}`. POST, because it is audited and must not be cached |
| `GET /api/v1/usage`, `GET /api/v1/teams` | Quotas and usage, section 11 |
| `GET, POST /api/v1/tokens`, `DELETE /api/v1/tokens/{id}` | Tokens |
| `DELETE /api/v1/tokens?owner=<name>` | Revoke all active tokens of a person |
| `GET /api/v1/audit` | Search |
| `GET /api/openapi.json` | Contract, the source of the typed client of the interface |

Metrics, health and readiness listen on a separate port.

The lists come from a watch. Every 20 seconds the console compares what it holds with the Kubernetes API. When they have not
agreed for more than a minute, the answers of clusters and usage carry `staleSince` and the interface says so. Readiness does
not change, because everything that reads directly, such as deleting a cluster or revoking a token, still works.

## 10. Stages

| Stage | Result | Exit criterion |
|---|---|---|
| 7 | REST API, sign-in, profiles, tokens, audit | A user signs in through a real OIDC provider, creates a cluster and downloads a kubeconfig that works; a second user gets `404` for it; both are in the audit log |
| 8 | Interface | The same path in a browser at 390 and 1440 px, without axe violations |
| 8a | Quotas and usage (section 11) | A member, a team lead and an administrator each see exactly their part; a create that would pass a team limit is refused under parallel requests |
| 9 | MCP | An MCP client creates, reads and deletes a cluster with a token from the interface; a token without `clusters:connect` is refused |

Stage 7 can be built before stages 2 to 6, because it needs only the CRD. The kubeconfig of the first kind waits for stage 6.

## 11. Quotas and usage

Three levels, one page **Usage**, the same numbers everywhere (interface, REST, MCP, metrics).

**Deferred**, described below but not built: other limits than those of the configuration (set by an administrator in the
interface and stored in PostgreSQL), requests for more and their approval, history, CSV export.

| Who | Sees |
|---|---|
| Everybody | Own quota: limit, granted to clusters, used by Pods, left; the same per cluster. Totals of their teams |
| Somebody with `usage:read` in a team | The team quota and one row per member: clusters, granted, used, share of the team quota |
| Administrator (`usage:read` globally) | All teams and owners, totals of the installation, and what the host has allocatable |

### Terms

- **Limit**: what a person or a team may take at most.
- **Granted**: the sum of the budgets of their clusters. This is what counts against the limit, because a budget is reserved.
- **Used**: `status.used` of the clusters, that is, the limits of running Pods and requested storage. It is not measured CPU time.
  A large gap between granted and used shows a cluster that is bigger than it needs to be.

### Teams

- `spec.team` of a `VirtualCluster` is optional. It can be set once and never changes after that. The console sets it from the choice of the caller, who needs
  `clusters:create` in that team. Without a team a cluster counts against the owner only, and needs `clusters:create` globally.
  With `limits.requireTeam: true` a cluster without a team is refused for everybody. The interface asks for the choice
  whenever the caller has a team, and has no silent default.
- A team is a scope of the access bindings, so an OIDC group maps to a team and a role in it. It exists as soon as a binding names
  it; `scopes: ["*"]` means every such team. A global binding gives no rights in teams, except to an administrator.
- Role `team-lead`: `clusters:read`, `clusters:update`, `clusters:delete`, `usage:read` and `teams:lead` in the team.
  `teams:lead` is what widens the cluster permissions to other members; a `developer` of a team has only their own clusters.
  The kubeconfig of others is never included.
- A cluster owned by a person counts against that person and, when `spec.team` is set, against the team. One owned by a team
  or a robot counts against the team only. All checks run under the lock of section 3.
- A member without `usage:read` sees the totals of the team, because they explain a refusal, but not the names behind them.
- Reading `spec.team` never gives rights: a team that no binding names is visible to administrators only.

### Where limits come from

Defaults for owners and teams are chart values: `limits.clustersPerOwner`, `limits.totalPerOwner`, `limits.clustersPerTeam`,
`limits.totalPerTeam`, and `limits.teams.<name>` for one team. A cluster that is being deleted counts until it is gone. A limit below the granted amount blocks new clusters and stops
nothing that runs. A refusal names the limit and whose it is.

Deferred: an administrator can set another limit for one person or team in the interface,
with a reason and an optional end date; it is stored in PostgreSQL and audited with the old and the new value.

### Requests for more (deferred)

A person asks for a higher limit with a reason and a duration. A request for a person goes to the leads of the team or to
administrators; a request for a team goes to administrators only. Nobody approves their own request. The decision is audited.

### Interface

| Place | Content |
|---|---|
| **Usage**, tabs *Mine*, *Team*, *All* | Bars with limit, granted and used; rows sorted by the highest share, which names its resource; end and "no Pod since" of each cluster; what the schedulable nodes can allocate, shared with other workloads of the host; filter; warning from 80 %, error from 95 %. Deferred: CSV export |
| **Usage**, history (deferred) | Granted and used over 7, 30 and 90 days, one sample per hour, kept 90 days |
| **Usage**, a person or team | Their clusters, the limit and its origin. Deferred: requests |
| **Clusters** | Columns team and used share, search by name, filters by team, owner and state, sorting |
| **New cluster** | What is left for the person and the team before and after, and which limit refuses |
| **Overview** for administrators and auditors | Clusters by state, expiring in 24 hours, blocked, idle (no Pod for 7 days), quotas from 80 %; ten of each and a link to all. Deferred: open requests |

Compared with cloud consoles: the list with a utilization share, sorting by the most used quota, a view of quotas at risk,
adjustment requests and history are taken over (the last two deferred). Prices, regions and account hierarchies deeper than team and person are not
part of version 1.

### REST and MCP

`GET /api/v1/usage?scope=me|owner:<name>|team:<name>|all` and `GET /api/v1/teams`. MCP gets `get_usage`, read only.
Deferred: `GET /api/v1/usage/history`, `PUT, DELETE /api/v1/limits/{kind}/{name}`, `GET, POST /api/v1/limit-requests`,
`POST /api/v1/limit-requests/{id}/decision`. A scope that the caller may not see answers `404`. Metrics: granted, used and limit per team, never per person.
