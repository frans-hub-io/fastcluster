# FastCluster console

REST API, sign-in, tokens, audit and MCP server over the `VirtualCluster` resource. The specification is
[the console guide](../docs/console.md); the API contract is [the OpenAPI document](schemas/openapi.json). `cli/` is the
program `fastcluster`, which depends on nothing of the server.

## Run

```sh
export FASTCLUSTER_CONSOLE_CONFIG=examples/config.yaml
export FASTCLUSTER_CONSOLE_DATABASE_URL_FILE=/path/to/database-url
export FASTCLUSTER_CONSOLE_OIDC_ISSUER=https://idp.example.com/realms/main
export FASTCLUSTER_CONSOLE_OIDC_CLIENT_ID=fastcluster-console
export FASTCLUSTER_CONSOLE_OIDC_CLIENT_SECRET_FILE=/path/to/client-secret
cargo run -- check-config
cargo run -- serve
```

Kubernetes access comes from the in-cluster ServiceAccount or from `KUBECONFIG`. The interface is embedded from
`ui/dist` when the directory exists at build time.

## Configuration

<!-- --8<-- [start:settings] -->
| Key | Default | Meaning |
|---|---|---|
| `server.listen`, `server.opsListen` | `0.0.0.0:8080`, `0.0.0.0:9090` | API; `/healthz`, `/readyz`, `/metrics` |
| `server.publicUrl` | required | Public origin: host check, origin check, OIDC redirect. `https`; for development also `http://127.0.0.1:<port>`, not `localhost` |
| `server.allowedHosts`, `server.allowedOrigins` | empty | Further `Host` values (such as the Service name) and origins |
| `server.trustedProxies` | empty | CIDRs whose `X-Forwarded-For` is used, in the chart `console.trustedProxies`. Set it to the addresses of the proxies of the Gateway, or of any other proxy in front, and no others, so that the limit for each client address and the audit log see the clients. With local accounts the log has a warning when a proxy is missing here |
| `server.tls.certFile`, `server.tls.keyFile` | off | Serve HTTPS |
| `server.requestTimeoutSeconds` | 30 | |
| `server.maxConcurrentRequests` | 256 | Above it the answer is 503 |
| `server.authFailuresPerMinute` | 30 | Failed sign-ins and tokens per client address before the answer is 429. Valid ones always pass |
| `database.urlFile` | | PostgreSQL URL. It has to name `sslmode`. With `?sslmode=verify-full` the server needs a certificate for its host name, from a public authority or from the one in `sslrootcert=<file>`. `disable` is a connection without TLS |
| `access.file` | required | Bindings of users and groups to `viewer`, `developer`, `team-lead`, `auditor`, `admin`, with `global: true` or with `scopes`, a list of teams. A team exists when a binding names it; `"*"` means every such team. `team-lead` cannot be global |
| `access.staticTokensFile` | none | `name:role:sha256:<hex>` lines. Static tokens own no clusters |
| `signIn.local` | off | Accounts with a password that the console keeps. In the chart `console.signIn: [local]` |
| `signIn.local.firstAdministrator` | none | `name` and `passwordFile`, a one-time password of 12 to 256 characters. Made once for each database, in the group `fastcluster-local-administrators`, which a binding of the access file has to give the role `admin` |
| `credentials.keyFile` | | The key of the operator that signs credentials for virtual clusters (PKCS #8, P-256). Read again for every request. Without it nobody gets a credential |
| `tokens.maxDays` | 90 | Longest token lifetime |
| `audit.retentionDays` | 180 | |
| `notifications.webhook.url` | none | Gets a signed message before and after a cluster ends. HTTPS, without a user or password in it; `http` only for a loopback address |
| `notifications.webhook.secretFile` | required with `url` | The key for the signature, at least 32 characters. Read again for every message |
| `notifications.webhook.caFile` | none | A further certificate authority for the receiver. In the chart `console.notifications.webhook` has `url`, `existingSecret`, `key` and `caKey` |
| `log.format` | `json` | or `text` |
| `applications.domain` | none | The domain of application addresses, as the operator has it. Only host names of a cluster directly below it are shown. `server.publicUrl` must not be inside it |
| `profiles[]` | required | `name`, `description`, `budget` (`cpu`, `memory`, `storage`, `ephemeralStorage`, `pods`), `maxAge` (the cluster is deleted at this age), `idleTimeout` (optional, at most `maxAge`; the cluster is deleted earlier when nobody uses it for so long), `versions`, `podSecurity` |
| `profiles[].storageClasses` | empty | `name` and `default` of the host StorageClasses that the cluster may use. Needed when `budget.storage` is not `0`; without a class no volume can be created. Without a default class every claim has to name one |
| `profiles[].volumes` | `Delete` | Volumes and the database are deleted with the cluster. `Retain` is refused, because kept volumes count against no limit |
| `profiles[].egress` | required | `internet`, required and without a default: whether Pods reach public addresses. `allow`: ranges that are open in any case, each with `cidr` in canonical form and, if needed, `ports` with `protocol` (`TCP` or `UDP`), `port` and `endPort`. Loopback, link-local, multicast and reserved ranges are refused |
| `profiles[].routing.gateway` | `None` | `Shared` lets applications have an address. Needs `appGateway` in the chart |
| `limits.clustersPerOwner`, `limits.totalPerOwner` | required | Count, and CPU, memory and storage over all clusters of one owner |
| `limits.clustersPerTeam`, `limits.totalPerTeam` | `0` | The same over all clusters of one team. Needed when a binding names a team that `limits.teams` does not |
| `limits.teams.<name>` | none | `clusters`, `cpu`, `memory` and `storage` of one team, instead of the two defaults |
| `limits.reservedNamesPerOwner` | `200` | How many names of deleted clusters one person, team or robot keeps for seven days. At the bound the owner gets no further name |
| `limits.requireTeam` | `false` | Refuses a cluster without a team, for everybody |
| `lifetimeHourMinutes` | `60` | How many minutes an hour of a lifetime lasts, 1 to 60, to rehearse the end of clusters. Set it with `testing.lifetimeHourMinutes` and `testing.deletesClustersEarly` of the chart, because the operator needs the same value |
| `hostCapacity` | `true` | Shows what the nodes can allocate. `false` needs no right on nodes |
| `support.text`, `support.url` | none | Whom the users ask: one line of at most 200 characters, and an `https` or `mailto` address. Shown wherever the console sends somebody to an administrator, also on the page before the sign-in, so write nothing there that only signed-in people may know. In the chart `console.support` |

OIDC is optional. Its settings are the `FASTCLUSTER_CONSOLE_OIDC_*` variables of the FransHub platform. The first account
(`sub`) that signs in with a user name keeps it, and every use of a session or a token of a person needs a confirmation by the
identity provider within the last hour. For that the console needs a refresh token. Many providers give one only for the scope
`offline_access`: set `FASTCLUSTER_CONSOLE_OIDC_SCOPES`, in the chart `console.oidc.scopes`, for example to
`[openid, profile, email, groups, offline_access]`. Without a refresh token people sign in again every hour.
Dex 2.46 never answers a refresh with `storage.type: memory`; use another storage.

A token acts with the groups its owner had when creating it, without those the owner has lost; create a new token after
gaining rights. A token of a robot acts in the team of the robot, whoever created it, with permissions that its creator had in that team. No token carries `clusters:admin`, `tokens:admin`, `audit:read`,
`usage:read` or `teams:lead`; use a static token for the automation of administrators.

`fastcluster-console reset-password <name>` gives a local account a new one-time password and prints it, with the same
configuration as the server. `fastcluster-console unlock <name>` unblocks a sign-in after failed attempts and leaves the password. Both are
for the case that no administrator can sign in.

## Kubernetes rights

| Scope | Resource | Verbs |
|---|---|---|
| Cluster | `virtualclusters.fastcluster.franshub.io` | get, list, watch, create, patch, delete |
| `default`, where Kubernetes keeps events of cluster-scoped objects | `events` | list |
| Cluster, unless `hostCapacity` is `false` | `nodes` | list |
| Its own namespace | `leases`, `resourceNames: [fastcluster-console]` | get, update |

The admission policy of the chart limits `patch` to the annotation `fastcluster.franshub.io/last-activity`, `spec.owner`, and
`spec.team` where it is missing.
<!-- --8<-- [end:settings] -->

## Test

```sh
KUBEBUILDER_ASSETS=/path/to/envtest PG_BIN=/path/to/postgresql/bin hack/test.sh
cargo test -p fastcluster
cargo run -- openapi --out schemas/openapi.json
```

`hack/test.sh` starts its own etcd, API server and PostgreSQL on random ports. One test runs `go test` of the engine, so that a
real API server with the configuration of the operator checks the credentials. `tests/cli.rs` runs the built program against a
console. Without the script, `cargo test` skips the
integration tests.

`test/e2e/console.sh` in the root of the repository walks the whole path over HTTP in kind, with a real identity provider:

```sh
make image console-image
CONSOLE_IMAGE=franshub/fastcluster-console:dev test/e2e/setup.sh
cargo build --locked --profile cli -p fastcluster --manifest-path console/Cargo.toml
test/e2e/console.sh
```
