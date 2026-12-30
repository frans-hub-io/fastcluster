# Plan for version 1

This plan cuts sections 18 to 25 of [design.md](design.md) into work packages. Each package is sized for one executor
and ends with a criterion that somebody else can check. The design says what to build and why; this file says in which
order, who can work at the same time, and what to leave out if time runs short.

Start: stage 4 is on `main`, and the console branch is merged with the changes of the next section.

## Before the start

These must be true before the first package begins. They are small, and they change the two pieces of work that are
running now.

**Stage 4**

1. The ranges that developer Pods may reach are one value that both the operator (`controlplane`) and the translator
   (`translate`) take as a parameter, not the constant `ClosedRanges` used in several places. Its default is today's
   behaviour. The function that turns one `ipBlock` peer of a virtual policy into host rules returns rules, each with
   its own peers and ports, so that [P3] can return several with different ports.
2. Removing a host object whose virtual object is gone, for kinds that hold no data, stays one function with one set
   of checks (known database, our labels, UID precondition). [P7] uses it for routes.
3. Passing a changed selector of a Service to the host is one function, so that [P7] can add its check there. A test
   shows what the host keeps after a Service loses its selector: no host EndpointSlice may name an address that the
   virtual cluster does not list.
   The code that copies slices decides from the live host Service, not from the virtual one. [P7] refuses a route while
   a copied slice exists for its backend.
4. The code that reads the record `syncer-state` takes a list of keys with their checks, so that [P2] adds one.
5. Section 14 of the design does not say that a virtual NetworkPolicy closes a Pod to everything outside the
   cluster; [P7] adds the shared Gateway as a sender that such a policy does not close.

**Console branch**

1. `spec.owner` is an object with `kind` and `name` (section 18). Until [C1] the console writes `kind: User` only.
2. `spec.team` can be set once on an object that has none; the rule is in section 18. The test that adds a team to
   a cluster without one now expects success.
3. The permission `kubeconfig:read` is named `clusters:connect`, before any token that carries the old name is stored
   in an installation.
4. A profile has `idleTimeout` and `maxAge` in place of `maxTtl` and `defaultTtl`, and "extend" becomes "keep"
   (`POST /api/v1/clusters/{name}/keep`, MCP `keep_cluster`). The console maps `maxAge` to `spec.lifetime.maxAge`.
5. A cluster with a `Team` or `Robot` owner counts against the team only; one with a `User` owner counts against the
   person and, if set, the team.
6. The branch is rebased on `main` so that `spec.nodeSelector` and its tests are not lost.
7. Left for later, because the design replaces them: requests for a higher limit and their approval, the history of
   usage, CSV export, limits per person set in the interface. Chart values and a message to the administrator do for
   version 1.

The right of the console to read the Secret `kubeconfig`, and the download of a kubeconfig with a certificate, stay
until [C2] removes them.

## Packages

Size: S is up to 3 working days of one executor, M up to 6, L up to 10.

### Engine (Go)

| Id | Package | Needs | Size |
|---|---|---|---|
| P1 | API and seams | start | M |
| P2 | Warnings at admission (section 24) | P1 | M |
| P3 | Egress (section 21) | P1 | M |
| P4 | Lifetime (section 22, operator part) | P1 | S |
| P5 | Limit on updates of control planes (section 23) | P1 | M |
| P6 | Credentials, engine part, and API addresses (section 19) | P1 | L |
| P7 | Application addresses (section 20) | P1, P2 | L |
| P8 | Rest of stage 5: failure tests, quota additions, host requirements, conformance report | P1 | M |
| P8b | Rest of stage 5: accepting a restored database, re-attaching a volume, the restore procedure | P8 | M |

**P1. API and seams.** All new fields of the `VirtualCluster` with their validation, and the places where later
packages plug in, so that those packages do not edit the same lines.

- Types, CRD and CEL rules for `owner`, `team`, the `--` rule for names, `egress`, `routing`, `lifetime`, and the new
  status fields and conditions. No behaviour behind `egress`, `routing` and `lifetime` yet.
- The owner in the engine: the group `fastcluster:admins` is bound instead of a user; the certificate in the Secret
  `kubeconfig` belongs to that group; the retained namespace records kind and name.
- Seams: every new flag of the operator and the syncer is parsed and passed on, unused; chart values for them; the
  static admission files are built by one function per file; the host NetworkPolicies are collected from several
  builders; the reconciler calls one function each for lifetime, update limit, credentials, routing and refusals,
  which do today's work or nothing.
- Exit: every rule of section 18 has an accepted and a refused object in the envtest suite; the stage tests pass
  unchanged except for the owner; a second reconcile still writes nothing.

The places that P1 leaves for the others. A package changes the body of its function, and the line that calls it if it
needs another result; it does not need the functions of the others.

| Place | Used by |
|---|---|
| `refusals` in `internal/controller/refusals.go`; `staticFiles` in `internal/controlplane/admission.go`, one line for each file | P2 |
| `Egress`, `egressPolicies`, `egressAnnotations` in `internal/controlplane/egress.go`; `isolate` in `internal/controller/egress.go`; `Cluster.withEgress` in the syncer; `Settings.HostCIDRs` | P3 |
| `lifetime` in `internal/controller/lifetime.go`; `Reconciler.ConsoleLease` | P4 |
| `rollout` in `internal/controller/rollout.go`, which alone writes the four workloads; `Reconciler.MaxConcurrentUpdates` | P5 |
| `credentials` in `internal/controller/credentials.go`; `authenticationConfig`, `apiGatewayPeers` in `internal/controlplane/credentials.go`; `Settings.APIGateway`, `Settings.ConsoleURL`; `Servers.KeysAddress` in the syncer | P6 |
| `routing` in `internal/controller/routing.go`; `GatewayPeer`, `routingAnnotations`, `routingArgs` in `internal/controlplane/routing.go`; `Settings.AppGateway`; `Cluster.AppGateway`, `Cluster.AppDomain`, `Cluster.GatewayPods` in the syncer; `GatewayReconciler`; `staticFiles` | P7 |

**P2. Warnings.** Exit: the tests of section 24. The handler calls the translators; it does not copy their rules.

**P3. Egress.** The package also owns the host admission policy for translated NetworkPolicies: it takes the allowed
ranges from the namespace, as the policy for routes does, instead of a constant in the chart. Exit: the tests of section
21 in kind with Cilium, and the table test of the intersection. The table test is the proof for node addresses, because
an address range does not match nodes or Pods on Cilium.

**P4. Lifetime.** `spec.ttl` is removed here. Exit: the operator tests of section 22 with a moved clock and a Lease
written by the test.

**P5. Update limit.** Exit: the tests of section 23.

**P6. Credentials.** The signing key Secret; the token issuer in `authentication.yaml`; the key port of the syncer
with its Service port and NetworkPolicy; `status.certificateAuthority`; the `TLSRoute` for the API address with its
NetworkPolicy and label. The package brings a small signer for tests, so it does not wait for the console. Exit: the
engine tests of section 19 against a real kube-apiserver, including every refused case; a token signed by the test
signer works through the API address in kind.

**P7. Application addresses.** The translator with its reflection test; the route reconciler; the CRD in the virtual
cluster and its static policy; the host policy; NetworkPolicy, quota, namespace annotations; `status.routing`; the
entry in the warnings handler. Exit: the tests of section 20, with a Gateway that runs as Pods in kind.

**P8, P8b.** As decided for stage 5. The host requirements say that every label which a virtual policy can select must
stay part of the identity on Cilium, and P8 measures how many identities label changes create. They touch the syncer guard and the operator's deletion path, which no other
package changes.

### Console and program (Rust, TypeScript)

| Id | Package | Needs | Size |
|---|---|---|---|
| C1 | Owner kinds, robots, `clusters:connect`, change of owner | P1 | M |
| C2 | Credentials and kubeconfig without a secret; activity; the Lease | C1; P6 for the end-to-end test | M |
| C3 | The program `fastcluster` | C2 | M |
| C4 | Lifetime in profiles, keep, notifications | C1; P4 for the end-to-end test | M |
| C5 | Profiles with egress and routing; addresses and refusals on the cluster page; names kept for seven days | C1; P2, P3, P7 for the fields | S |

- **C1** starts from the branch of P1 and merges with it, because the shape of `owner` changes for both. Exit: the
  console tests of section 18; an OIDC group maps to a team; a robot is created by a lead and its token is refused
  outside its own clusters, over REST and MCP.
- **C2** signs with a key from a mounted file and reads the file again when it changes. It removes the right on the
  Secret `kubeconfig` from the chart and the operator. Exit: the console tests of section 19; a revoked token gets no
  credential at the next request; a person whom the identity provider no longer confirms gets none after an hour; the
  kubeconfig contains no secret; `get_kubeconfig` over MCP returns the same file;
  the Lease follows the contract of section 22: a gap of more than three minutes gives a new `acquireTime`, a shorter one
  does not, and no leader election uses this Lease.
- **C3**: `login`, `logout`, `kubeconfig`, `credential`, `keep`, `create --wait`, `delete`. Exit: on a clean machine,
  `fastcluster login`, `fastcluster kubeconfig demo` and `kubectl get nodes` work, and no file but the credential
  cache holds a secret; the same with only `FC_TOKEN` set.
- **C4** Exit: the console tests of section 22; a webhook receiver in the test gets each warning once, signed.
- **C5** Exit: a profile without `egress.internet` is refused at start; the cluster page shows the host names and the
  refused fields from the status; a name is refused to another owner for seven days after deletion.

### End

| Id | Package | Needs | Size |
|---|---|---|---|
| F1 | A day of use, documents, the frozen API | everything kept | M |

**F1.** One end-to-end test in kind walks the day of a developer three times, as a person, as a robot with a token
and as an MCP client: sign in, create, deploy an application, open its address, hand the cluster to the team, connect
as a colleague, stop using it, see the warning, see it deleted with its volumes. The README and the console document
describe the result. The API is published as `v1beta1`, the only served version; there is no conversion, because no
release has carried `v1alpha1`. Exit: the test passes on host Kubernetes 1.36 and 1.37, and the markers [P..] and
[C..] are gone from the design.

## Order

```text
start ─ P1 ─┬─ P2 ─ P4 ─ P8 ─ P8b          engine A
            ├─ P3 ─ P5 ─────────┐           engine B
            ├─ P6 ──────── P7 ──┤           engine C  (P7 also needs P2)
            └─ C1 ─┬─ C2 ─ C3 ──┤           console A
                   └─ C4 ─ C5 ──┴─ F1       console B
```

- P1 and C1 are the only packages that everything waits for. Nothing else starts before P1 is merged.
- Three engine executors and two for the console can work at the same time after that. The longest chain is
  P1, P6, P7, F1: about six weeks at the upper sizes. One executor for everything needs about eighteen.
- C2 and C4 are written against the contracts in the design (the key file and the claims; the annotation and the
  Lease) and do not wait for P6 and P4. Only their end-to-end tests do.

Who touches what, so that packages of one column never meet:

| Package | Files it owns |
|---|---|
| P2 | `internal/syncer/warnings*.go`, one static admission file, the `refused` key and status field |
| P3 | `internal/controlplane/egress*.go`, the allowance in `internal/translate/networkpolicy*.go` |
| P4 | `internal/controller/lifetime*.go` |
| P5 | `internal/controller/rollout*.go` |
| P6 | `internal/controller/credentials*.go`, `internal/controlplane/credentials*.go`, `internal/syncer/keys*.go`, the API route |
| P7 | `internal/translate/httproute*.go`, `internal/syncer/route*.go`, `internal/controller/routing*.go`, one static admission file, the host policy for routes |
| P8, P8b | `internal/syncer/guard*.go`, `internal/syncer/held*.go`, `internal/controller/delete.go` |
| C1 to C5 | `console/` only; C2 also the console part of the chart |

Each package adds its own rules to the chart roles. They are separate blocks. The list of roles that the operator
may bind changes only in C2, which takes one away.

## Rules for every package

- The design is the specification. Where the code must differ, the package changes the design in the same merge and
  says why in one line.
- Every security rule that the package implements has a negative test: the forbidden thing is tried and refused. The
  tests named in the design are the minimum.
- No new right on the host beyond the design. A package that needs one stops and asks.
- A field of a Kubernetes or Gateway API type that the package does not handle is refused by name, and a reflection
  test makes a new field in a later version fail the build.
- Nothing from a virtual API server is trusted: names, sizes and forms are checked before use.
- The package removes its marker from the design when it is done.

## If it is too much

Cut in this order. Each line can go without changing the rest.

1. P8b: accepting a restored database, re-attaching a volume, the restore procedure. Version 1 promises no backup; a
   cluster whose database is not the known one stays paused until the administrator deletes it.
2. In the console: requests for a higher limit, usage history and export, if they are not dropped already (see
   "Before the start").
3. `status.refused` and its place on the cluster page (P2, C5). The warnings at `kubectl apply` stay.
4. Filters and timeouts in routes (P7). A route then has host names, matches and backends only.
5. The `TLSRoute` for the API address (P6). The administrator publishes the API and sets `spec.access.hostname`, as
   today.
6. The stop at stalled clusters (P5). The limit on parallel updates stays.
7. Ports in `egress.allow` (P3). An entry then opens a range on every port.
8. The warnings 7 days and 1 hour before the end, and the line from `fastcluster` (C4). The 24-hour warning stays.
9. `create --wait` and `delete` in `fastcluster` (C3). `login`, `kubeconfig`, `credential` and `keep` stay.
10. Names kept for seven days (C5). Only together with a note for administrators, because it guards host names.

Not to cut: the host policy for routes, the notice period before deletion for idleness, the rule that a robot acts
only on its own clusters, the removal of the console's right to read the Secret `kubeconfig`.
