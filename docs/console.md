# Console: web UI, MCP server, sign-in and audit

The console is where people, pipelines and agents get their clusters. The engine (operator and syncers) works without it, and
stopping the console stops no virtual cluster and none of its Pods. But `fastcluster` then gets no new credentials, so the `kubectl`
of developers stops working within ten minutes.

## A day with the console

**A person.** Ann opens the console, signs in with the account of the organisation, or with a name and a password of the console, and chooses **New cluster**: a team, a
profile and a name. The page of the cluster says `Ready` when it can be used. **Connect** shows the commands: Ann runs
`fastcluster login` once a day, enters the code that it shows on the page `/login`, and `fastcluster kubeconfig shop` once for
each cluster. From then on `kubectl` works as with any cluster, and Ann is its administrator. An `HTTPRoute` for
`shop.apps.example.com` or `web--shop.apps.example.com` gives an application an address, and the page of the cluster has the
link to it a minute or two later. If the first page says that no server is available, load it again after a few seconds: the
Gateway knows a new address a moment before it knows the Pods behind it.

**The team.** Until now only Ann connects. **Hand over to the team** gives the cluster to everybody who may connect in the
team. Ann cannot take it back; an administrator can give it to a person again.

**A pipeline.** A lead makes a robot on the page **Robots** and a token for it. The pipeline sets `FC_CONSOLE` and `FC_TOKEN` and
runs `fastcluster create shop-ci --team payments --profile small --reuse`, `fastcluster kubeconfig shop-ci --wait`, `kubectl`, and
at the end, also after a failure of what follows `create`, `fastcluster delete shop-ci --yes --wait`; [the recipe](pipelines-and-agents.md#a-pipeline) has the details. It uses the same names again and again, because the name of a deleted cluster stays
reserved for seven days, and a robot can hold only `limits.reservedNamesPerOwner` of them.

**An agent.** Ann makes a token on the page **Tokens** and copies the configuration for the MCP client from there. The agent creates a
cluster with `create_cluster`, asks `get_cluster` until the phase is `Ready`, and works inside with `kubectl` and the same token.

**The end.** Nobody has used the cluster for a week. Its page says when it is deleted, the list says so too, and the webhook tells the
people whom the administrator chose. **Keep**, `fastcluster keep shop` or simply the next `kubectl` command moves the end. Without
one the cluster goes with its volumes and all its data.

**Ann leaves.** An administrator ends the access on the page **People** and gives the clusters that Ann still owns to somebody else.
Robots and the clusters of the team go on. Tokens that Ann made for robots end as well, so those pipelines need new ones. Without an
administrator Ann, when the account is one of an identity provider, loses the access within an hour after the provider has disabled the account. The tokens for robots end
72 hours after the provider has refused Ann, and it is asked only when somebody still uses a sign-in or a token of Ann. So only
**End access** is certain to end them.

## 1. Shape

`fastcluster-console` is one binary in `console/`: a Rust service (axum) with an embedded React interface, as in the other
FransHub products. It uses the shared `franshub-platform` crates for sign-in, tokens, roles, audit and telemetry, and
`@franshub/ui-shell` for the interface. PostgreSQL stores sessions, people with their
refresh tokens, local accounts with the hash of the password, robots, token hashes, audit events, when each cluster last had a Pod and who had the name of a cluster last. Virtual clusters are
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
| `leases`: get and update, only `fastcluster-console` in its own namespace | Its sign of life for the operator ([the design](design.md), section 22) |

Kubernetes cannot limit `patch` to some fields, so the chart brings the admission policy `<console>-scope`. At a change of a
`VirtualCluster` by the console it allows only the annotation `fastcluster.franshub.io/last-activity`, `spec.owner`, and
`spec.team` on a cluster that has none.

The console has no right on Secrets and none in the namespaces of clusters. The key that signs credentials is mounted as a
file, which the console reads again for every new credential. A Pod of the console starts only when
the operator has created the key. It never connects to a virtual API server.

## 3. Who may do what

People sign in with OIDC (authorization code with PKCE), with a local account, or with either (`signIn`, in the chart
`console.signIn`). The name in the console is the one in `spec.owner.name`. It belongs to one account: a local one, or the first one of
the identity provider (`sub`) that signs in with it. Inside the virtual cluster everybody who may
connect is in the group `fastcluster:admins`.

The identity provider must have confirmed a person within the last hour for every use of their session or tokens, and their
groups are read again at that time. A local account needs no such confirmation: the console reads the account itself. Section 19 of [the design](design.md) says how, and what happens without a refresh token.

| Permission | viewer | developer | team-lead | admin |
|---|---|---|---|---|
| `clusters:read` | own, shared | own, shared | own, team | all |
| `clusters:create` | | own, shared | | all |
| `clusters:update`, `clusters:delete` | | own, shared | own, team | all |
| `clusters:connect` | | own, shared | | own |
| `tokens:read`, `tokens:write` | own | own | | all |
| `usage:read` (names behind the totals) | | | team | all |
| `teams:lead` (`clusters:*` reach other members; change of owner; robots, with the permissions that the lead has) | | | team | |
| `audit:read` | | | | all |

- "Own" means that `spec.owner` has the kind `User` and the signed-in name. A team or a robot of the same name is somebody
  else. "Shared" means a cluster that a team or a robot owns, for somebody who has the permission in that team. "Team" means
  every cluster of the team.
- The server sets `spec.owner` to the caller. A request can name the team instead, where the caller may create clusters. Any
  other owner needs a signed-in administrator and is audited with both names.
- A lead and an administrator manage personal clusters but cannot connect to them. They can connect to a shared cluster only
  with `clusters:connect` in that team.
- A cluster of somebody else answers `404`, the same as one that does not exist.
- The built-in role `auditor` has `clusters:read` and `usage:read`. Bound globally, it shows the usage of everybody and opens
  no cluster of somebody else, so the interface shows those names without a link. It does not read the audit log.
- `teams:lead` needs a team. The console does not start when a role with it, but without `clusters:admin`, is bound globally.
- Deleting or keeping a cluster of somebody else, a shared one included, is recorded before it happens and fails when that is
  not possible, like a change of owner and a new credential. The owner's own changes go on.

### Local accounts

Administrators (`tokens:admin` with `clusters:admin`, as the role `admin` has them globally) manage them on the page **People**:

| Action | What happens |
|---|---|
| **Add person** | A name, and the groups to which the access rules give roles. The console shows a one-time password once. It works for 7 days, and the first sign-in asks for a new one |
| **Change groups** | Counts at once. Tokens of the person lose the rights of a removed group for good |
| **Unlock** | Unblocks the sign-in after failed attempts. Nothing else changes |
| **Reset password** | A new one-time password for 7 days, and the sign-in is not blocked any more. The sessions of the person end, tokens go on. For an account that somebody else has used, take **Disable** first |
| **Disable** | The person cannot sign in. Sessions, tokens and the tokens that the person made for robots end at once, as with **End access**. Clusters stay |
| **Enable** | The person signs in with the same password again. Ended tokens stay ended |
| **Delete account** | Frees the name. Possible only when the person owns no cluster any more |

- Everybody with a local account changes their own password on the page **About**. All other sessions end.
- A password has 12 to 256 characters of any kind. About 20 000 common ones, one repeated character and the name itself are
  refused. The console stores an Argon2id hash.
- Failed sign-ins block the sign-in in steps, as the table below says.
- Local people work like all others: the same access rules, tokens, robots, `fastcluster login`, MCP.
- **A name belongs to one account.** A local account cannot get a name that somebody of the identity provider has, whatever its
  case, and nobody new of the identity provider gets the name of a local account, whatever its case (`name_taken`). So clusters, which belong to a name, and
  tokens never pass from one to the other. To move a person, give the clusters to the team or to somebody else, release the name or
  delete the account, let the person in the other way, and give the clusters back.
- An account has only groups that an access rule names.
- An administrator gives only rights that they have themselves, and resets, disables and deletes only accounts with such rights. Rights in a
  team need the same rights in that team; only somebody with every permission manages the members of all teams. Each change checks
  again whether the administrator still may do it.
- A static token with the role `admin` manages local accounts too, so keep such tokens few.
- Without an identity provider the last enabled local administrator cannot be disabled, deleted or taken out of the groups
  (`last_administrator`).
- The first administrator comes from the configuration, once for each database. Its group `fastcluster-local-administrators` counts
  only for local accounts.

#### Blocked sign-in

| Failed attempts | The sign-in is blocked |
|---|---|
| 5 | For 5 minutes |
| 5 more | For 30 minutes |
| 5 more | Until somebody unlocks it |

- This holds for everybody, from a developer to an administrator, and for all replicas together. The right password clears the count.
  Attempts while the sign-in is blocked do not count and do not make it longer.
- **Strangers do not lock a person out of their own browser.** A browser in which the person has signed in before has a count of its own;
  all other browsers share one. The console knows such a browser by a cookie, for 180 days after the last sign-in there, until
  the password is changed or reset or the account is disabled. The cookie gives no access.
- While the others are blocked, a first sign-in from a **new** browser does not work, also with the right password. Open sessions and tokens go on.
- The page for the sign-in has the same answer for a wrong name, a wrong password, a disabled account and a blocked sign-in. It says neither how
  long that lasts nor how many attempts are left.

| Who unlocks | Whom | Where |
|---|---|---|
| An administrator | Accounts with rights that they have themselves | **Unlock** on the page of the person, which also has the step, the time and the last address |
| A lead (`teams:lead`) | People with rights only in teams that they lead. Never an administrator or themselves | **Usage**, **Team**. A lead can do nothing else with an account |
| An operator | Everybody | `fastcluster-console unlock <name>` in a Pod of the console. `reset-password <name>` unlocks too |

The first administrator can be alone: then the command always helps, see [operations](operations.md#a-blocked-sign-in). An unlock
counts for all browsers. To end the access of a person, disable the account.

### Change of owner

| From | Who | To |
|---|---|---|
| A person | That person, with `clusters:create` in the team that receives it | The team of the cluster, or any such team when it has none |
| Anybody | A lead of the team | The team, or a robot of the team |
| Anybody | A signed-in administrator | The team, a robot of the team, or any person |

A cluster without a team stays in the first one that receives it; after that its team never changes. A person or a team
that receives a cluster needs room in its limit; the check runs under the lock of a creation. A change of owner also
records activity, in the same write. A credential that the old owner has works
for ten minutes at most. `actions.owner` of a cluster lists the kinds of owner that the caller may choose.

### Robots

A robot is a principal of one team for a pipeline or an agent. A lead of the team or an administrator creates it while signed
in, and creates its tokens. A robot never signs in. Its name is a DNS label, unique in the team.

- Its token works only on clusters that the robot owns, over REST and MCP, and answers `404` for every other cluster of the
  team. It can carry `clusters:read`, `create`, `update`, `delete` and `connect` and nothing else.
- Whoever creates the token gives only permissions that they have in the team themselves, or everything as an
  administrator. The role `team-lead` has no `create` and no `connect`, so a lead who gives them is a `developer` of the team
  too. The interface offers only what the caller can give and names the rest. A token cannot be changed or renewed later.
- A token of a robot is not compared with the rights of its creator when it is used. It keeps its permissions when the
  creator leaves the team or loses a right, until it expires or somebody revokes it. It ends when an administrator ends the
  access of its creator. The page **Robots** and `createdBy` in the API say who created each token; `tokens.maxDays`
  limits how long one lasts.
- What it creates belongs to it, is in its team and counts against the team. The members of the team can use it as well.
- Deleting the robot ends its tokens at the next request on every replica. Its clusters stay. A new robot of the same name
  owns them; the old tokens stay dead.
- When no binding names the team any more, the tokens of its robots do not work.

### When a person leaves

Disable a local account on the page of the person: this ends sessions, tokens and the tokens that the person made for robots at once.
The rest of this section is about people of an identity provider, and what the page does for both.

A person who is disabled at the identity provider, or taken out of a group there, loses the rights in the console within an
hour, without an administrator. The page **People** of an administrator shows who has an account, an active token, a
cluster, or created an active token of a robot.

The tokens that the person made for robots do not end with that by themselves. The console asks the provider about a person only when
somebody uses a sign-in or a token of that person. When nobody does, there is no refusal, and the tokens for robots go on until
their expiry date. **End access** on the page of the person is the certain way.

After a refusal those tokens go on for 72 hours, because the provider also refuses after a new password or a long absence. When
the provider confirms the person again in that time, by a sign-in in the browser or with a new bearer token, they stay. Otherwise
the console revokes them within the hour after it. A second refusal does not extend the time, and a provider that does not answer
or has an error starts nothing. The audit log has both steps: `auth.unconfirmed` names the tokens in `robotTokens` and their end
in `robotTokensUntil`, which is `null` when the provider gave another reason than the person and no time runs, and
`access.expired` names the ones that were revoked.

The page of a person, for an administrator who does not want to wait,

- ends their access at once: sessions, tokens, and bearer tokens that the identity provider issued before. A credential for a
  cluster ends within ten minutes. The active tokens that the person created for robots are revoked too, because whoever
  creates a token knows its value; the page says so before, and the answer and the audit log name each token and its robot.
  The robots stay with their teams, and so do their tokens from other people. A pipeline that used a revoked one needs a new
  token. After a new sign-in in the browser the person is back at once; a bearer token of the identity provider counts again
  when it was issued more than a minute after the end;
- hands their clusters to the teams or to another person;
- releases the user name when they own no cluster any more. Until then another account with the same name cannot sign in.
  Sessions and tokens of the person end with it, and so do bearer tokens that the identity provider issued before. The next
  account has the name at once with a sign-in in the browser, and with a bearer token that was issued more than a minute after
  the release. Tokens of robots stay, so end the access first when the person leaves.

What a person created inside a cluster (ServiceAccounts, roles) is a matter of its administrators.

### Self-service stays inside a budget

Developers choose a **profile**, not free numbers. The administrator defines profiles in the configuration: name, budget,
largest age, versions, storage classes, and what happens to volumes. A profile with storage names at least one class, because
a cluster without classes gets no volumes. Clusters of the console are deleted with their volumes and database, unlike the
default of the resource. A profile with `volumes: Retain` is refused at start, because kept volumes count against no limit; an
administrator can create such a cluster with `kubectl`. A profile also says what the Pods may reach and whether applications
can have an address, see "Network" below. `limits.clustersPerOwner` and `limits.totalPerOwner`
(CPU, memory, storage) bound one person over all their clusters. The check and the create run under one lock in PostgreSQL,
so parallel requests count one after the other. What needs no lock (permission, name, profile, team) is refused before it.

A name is 1 to 40 lowercase letters, digits and single dashes, starts and ends with a letter or digit, and does not end with
`-system`. A taken name answers `name_taken`, or `already_yours` when the cluster is the caller's own. When the Kubernetes API
does not answer a create in time, the console looks for the cluster and reports success if it is there.

When a cluster is gone, its name stays reserved for its last owner for seven days, because it is part of the addresses of
applications: nobody else receives their bookmarks and cookies. Another owner gets `name_taken` with `freeAt` in the details,
the full hour from which the name is free; the answer does not say whose it was. The same owner can use the name again at once.
The limits of the owner are checked before the name.

- The owner is the last one of the cluster: a person, a team, or a robot of a team. After a hand-over that is the team, so a
  member then creates the cluster for the team to get the name again.
- The time starts when the console finds the cluster gone, within a minute, also when it ended by itself or an administrator
  deleted it. While the console is down the start waits.
- After a release of a user name the next account with that name is somebody else and waits too.
- `limits.reservedNamesPerOwner` (200) bounds how many such names one person, team or robot keeps. At the bound the owner gets
  `limit_exceeded` for a further name, also when a cluster is handed to them. They can still use their own reserved names and
  delete clusters, and no reservation ends early. A pipeline with a new name for every run can need a higher value.
- An administrator (`clusters:admin`) sees the names on the page **Reserved names** and frees one there or with
  `DELETE /api/v1/names/<name>`; `GET /api/v1/names` lists them. Visitors of the old applications can then arrive at the new
  ones, so the page asks to talk to the last owner first. It is recorded as `cluster.name.free` and fails without the record.
- The rule holds for the console, not for `kubectl` on the host.

### Network

| In the profile | Meaning |
|---|---|
| `egress.internet` | `true`: Pods reach every public address, and no private network. `false`: only what `allow` opens. The console does not start with a profile that leaves it out |
| `egress.allow` | At most 32 address ranges, each with up to 8 ports; without ports every port is open |
| `routing.gateway` | `Shared`: applications can get an address on the Gateway of the installation. `None`, the default: they cannot |

The console checks the ranges at start with the rules of the resource ([the design](design.md), section 21). They go into the
cluster when it is created; a later change of the profile changes no existing cluster. Everybody who may read profiles sees the
ranges, over REST and MCP too. The operator applies `allow` only with `hostCIDRs`, and addresses need `appGateway`; the
conditions `EgressApplied` and `RoutingReady` of a cluster say when something is missing. While `EgressApplied` is not true,
`egressApplied` of the cluster is false over REST and MCP, and its page shows the reason beside the rules.

The page **New cluster** says for each profile what the Pods reach and whether applications can have an address. The page of
a cluster, REST and MCP (`egress`) say what this cluster has.

### Addresses and refused fields

The page of a cluster, REST and MCP show what the operator writes into the status:

- `applications`: the host names of accepted routes, at most 20, and how many there are. `null` when the profile gives no
  addresses. A new one can take two minutes to appear.
- `refused`: the fields that the host does not take now, with the kind, the number of objects and `advice`, what to do about
  them. At most 20.

Both come from inside the cluster, where the developer is the administrator. The console leaves out a host name that the
cluster cannot have and a field that is not a path. It takes only `<cluster>.<domain>` and `<label>--<cluster>.<domain>`, where the
chart passes `appGateway.domain` as `applications.domain`; without that domain it shows no host name. The page shows the names
as text and makes a link only of one that it has checked again. MCP gives them only in `get_cluster`,
under `untrusted`. The advice is a fixed text of the console.

### Lifetime

The profile sets it, not the caller. A profile needs `maxAge`, the greatest age, and can have `idleTimeout`, the time without
use, which is not above `maxAge`. Both go into `spec.lifetime` when the cluster is created. A later change of the profile
changes no existing cluster.

| `expiryReason` | The cluster is deleted | What helps |
|---|---|---|
| `MaxAge` | at its greatest age | Nothing moves this end. Copy what you need |
| `Idle` | when nobody has used it for `idleTimeout`, after a notice period | A new credential, **Keep**, or a new owner. That moves the end, at most to the greatest age |

**Keep** (`POST /api/v1/clusters/{name}/keep`, MCP `keep_cluster`, `fastcluster keep`) and the other two record the activity in
the annotation `fastcluster.franshub.io/last-activity`, at most once in five minutes. Reading does not count, and nothing that
happens in the cluster does. The interface shows **Keep** for a cluster with `idleTimeout`.

The page of the cluster, the list, REST and MCP show `expiresAt`, `expiryReason` and `expiring`, which is true when the end is
near. `fastcluster credential` then writes one line on standard error, when it gets a new credential. Standard output has only
the credential.

No cluster ends for `Idle` while the console is away, or while the identity provider, if there is one, does not serve its discovery document
(`/.well-known/openid-configuration`), because nobody could sign in to keep it. After an outage of more than three minutes
every notice period starts again. `fastcluster_console_lease_renewed` is 0 during that time, and the log says why. Two
limits: the console does not see a provider that serves the document but signs nobody in, and `MaxAge` goes on during every
outage.

### Notifications

With `notifications.webhook.url` the console sends a `POST` 7 days, 24 hours and 1 hour before a cluster ends, and one when it
has ended. A warning that is as long as the lifetime of the cluster or longer is left out. When somebody uses the cluster and
its end moves, the warnings begin again.

```json
{
  "id": "0199b0a4-7c1e-7d52-9a53-0d6f1f1f2a11",
  "event": "cluster.expiring",
  "at": "2026-03-01T09:00:00Z",
  "cluster": "demo",
  "uid": "5f0c2a0e-6f0b-4d43-8a55-6a1f0f3c2b1d",
  "owner": "ann@example.com",
  "ownerKind": "User",
  "team": "payments",
  "endsAt": "2026-03-02T09:00:00Z",
  "reason": "Idle",
  "warning": "24h",
  "link": "https://console.example.com/clusters/demo"
}
```

`warning` is `7d`, `24h` or `1h`. For `cluster.expired`, `warning` and `link` are `null`. `ownerKind` is `User`, `Team` or
`Robot`, and `team` can be `null`. The receiver decides whom to tell.

A receiver has to:

1. Compute HMAC-SHA256 over the **raw** body with the shared key, before it parses anything, and compare
   `sha256=<hex>` with the header `X-FastCluster-Signature` in constant time. Refuse the request when they differ.
2. Refuse a message whose `at` is more than two hours old. The signature alone does not say that a message is new.
3. Remember the `id` for that time and ignore a message that it has seen. After a crash the console can send one twice.
4. Answer with a 2xx status within ten seconds. Redirects are not followed, and the body of the answer is not read.
5. Escape `cluster`, `owner` and `team` before it puts them into HTML or a chat message. They come from other people and from
   the identity provider, and can hold markup.

Give each console a key of its own. The key is all that says which console a message comes from.

```python
import hashlib, hmac

def genuine(key: bytes, body: bytes, header: str) -> bool:
    want = "sha256=" + hmac.new(key, body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(want.encode(), header.encode())
```

The key is the content of the file without spaces and line ends around it, at least 32 characters, for example from
`openssl rand -hex 32`. The console reads the file for every message, so a new key needs no restart; let the receiver accept
both keys during the change.

After a failure the console tries again after 1, 5, 15 and 30 minutes, five times in all. A message that is almost two hours old
is not sent any more. In both cases the console writes `notification.failed` to
the audit log. `fastcluster_console_notifications_total` counts `delivered`, `retry` and `failed`. A failed message never holds a
deletion back.

## 4. Kubeconfig

The kubeconfig has the address of the cluster (`status.endpoint`), its certificate authority and an `exec` entry that runs
`fastcluster credential`. **There is no secret in it**, so it can be stored, shared and shown to a model. REST, MCP and the
interface give the same text. It needs `clusters:connect`.

For every command kubectl asks the program `fastcluster` for a credential, and the program gets one from
`POST /api/v1/clusters/{name}/credential` with the sign-in of the person, or with the token in `FC_TOKEN` when `FC_CONSOLE` names the console. It is valid for ten
minutes and for this cluster only. Issuing is audited without the token and counts as activity of the cluster. Section 19 of
[the design](design.md) has the details.

### The program `fastcluster`

| Command | What it does |
|---|---|
| `login --console https://console.example.com` | Shows a code to enter on the page `/login`. The sign-in lasts 12 hours. A new one replaces the old one |
| `logout` | Revokes the token and deletes it with the credentials |
| `list` | Shows the clusters that you may see, with state and end |
| `get NAME` | Shows one cluster: state, owner, addresses, end, and the conditions that need attention |
| `kubeconfig NAME [--wait]` | Adds the cluster to the kubeconfig of kubectl (`KUBECONFIG`, `~/.kube/config`) and selects it. `--output FILE` writes a file of its own, `-` standard output. With `--wait` it first waits until the cluster is ready |
| `credential NAME` | What kubectl runs. Prints an `ExecCredential` and never asks anything |
| `keep NAME` | Records that the cluster is still in use, and says when it ends now |
| `create NAME [--profile P] [--team T] [--reuse] [--wait]` | Creates a cluster. `--profile` is needed when there are several, `--team` when the administrator wants one; without them the command ends and names the choices. With `--reuse` it takes your cluster of this name if there is one with the same profile and team that works and does not end soon, and waits for the end of an old one that is being deleted. With `--wait` it waits until the cluster is ready |
| `delete NAME [--yes] [--wait]` | Asks for the name again. Without a terminal it needs `--yes`. With `--wait` it waits until the cluster is gone |
| `version` | Prints the version and the commit that the program was built from |

`--wait` lasts at most 600 seconds, or `--timeout SECONDS`; after that the exit code is 6. While your old cluster of the name is
still being deleted, `create` with `--wait` or `--reuse` waits for its end first, and without them the exit code is 6. `create`
compares the profile by its name: a cluster that is used again keeps the settings that the profile had when it was created.

`--reuse` refuses a cluster that ends in less than an hour because of its age, or that ends in less than five minutes because nobody
uses it; one that lives less than two hours needs half of its life. It also refuses one that is `Blocked` or paused. The message
says what to do, and the exit code is 7. A cluster that only does not answer is taken, because it normally comes back.

A cluster that is `Blocked` ends the wait with exit code 7 and the reason, when it stays so for ten seconds: a new cluster can be
blocked for a moment by the rest of the old one, and then goes on by itself.

Results are on standard output and messages on standard error. `list` and `get` take `--output json`. `get` prints one object
and `list` prints `{"items": […], "staleSince": null}`; `staleSince` is a time when the console has lost sight of the clusters.
New versions can add fields but do not change or remove these:

| Field | Meaning |
|---|---|
| `name`, `owner`, `ownerKind`, `own` | `ownerKind` is `User`, `Team` or `Robot`; `own` says whether the cluster is yours |
| `team`, `profile` | `null` when there is none |
| `phase`, `deleting` | `Provisioning`, `Ready`, `Blocked` or `Deleting`; `null` until the operator has seen the cluster. The phase stays `Ready` when a cluster fails later, so look at the condition `Ready` too |
| `endpoint` | The address of the API server, `null` until it is known |
| `applications` | `domain`, `hostnames` (at most 20) and their `count`. `null` when applications get no address |
| `createdAt`, `expiresAt`, `expiryReason` | Times in UTC. The reason is `MaxAge` or `Idle` |
| `conditions` | `type`, `status`, `reason`, `message` and `lastTransitionTime` of `Ready`, `NamespaceConflict`, `Expiring`, `SyncPaused`, `HostObjectsHeld`, `EgressApplied` and `RoutingReady`, as far as they are known |

Without `--console` the program takes `FC_CONSOLE`, then the console of the last sign-in. `FC_TOKEN` or `FC_TOKEN_FILE` replaces
the sign-in, for pipelines and agents. Such a token goes only to the console in `FC_CONSOLE`, whatever `--console` or a
kubeconfig says, so set both variables. Without `FC_CONSOLE` a command that needs the token ends with exit code 2.

The program takes the address and the certificate authority of a cluster from the console and writes the rest of the
kubeconfig itself. The address needs https and the authority has to be certificates. In a file with other clusters it
changes only the lines of its own entry and `current-context`; everything else stays to the letter, with its comments. When
that is not possible, for example in a file in JSON, the program leaves the file as it is and names `--output`.

The sign-in and the credentials are in `$XDG_CACHE_HOME/fastcluster/credentials.json`, or in `~/.cache`, on Windows in
`%LOCALAPPDATA%`. Only the user can read the file; one that others can read is not used. No other file and no message has a
secret, and there is no option for a token, so that none is in the arguments of a process. The program trusts the
certificate authorities of the system, and `SSL_CERT_FILE` on Linux. Without https it talks only to an address of this
machine, such as `http://127.0.0.1:8080`, not to the name `localhost`.

| Exit code | Meaning |
|---|---|
| 1 | Something else failed |
| 2 | Wrong usage, also a variable without a token |
| 3 | Sign in: no sign-in, one that has ended, or `sign_in_again` |
| 4 | The person or token may not do this |
| 5 | No such cluster, or you may not see it |
| 6 | Try again later: too many requests, a busy console, no network, not ready in time, an old cluster of the name that is still being deleted |
| 7 | Refused because of a limit or the name: a limit is reached, the name is taken, `--reuse` found a cluster with another profile or team, or one that ends soon or is paused, or the cluster is `Blocked`. The same command fails again until somebody makes room or you choose another name |

Exit code 7 is new in 0.1.1. The program 0.1.0 ends with 1 in these cases, and also when a kubeconfig is not ready yet, which is
6 now, and when `--team` is missing, which is 2 now.

## 5. Tokens

Created on the **Tokens** page for MCP and the REST API. The value has the prefix `fc_`, is shown once and stored as a SHA-256
hash. The tokens of robots are on the page **Robots**. Every token has an expiry date, a name and a subset of its owner's
permissions. `clusters:connect` is not selected by default. Revoking works at the next request on every
replica. The page also shows a ready MCP client configuration.

- **No reach to other people.** A token of a person works on their own clusters and on those that their teams own. A
  token never carries `clusters:admin`, `tokens:admin`, `audit:read`, `usage:read` or `teams:lead`. It is checked when a
  token is created and again whenever one is used. The usage of the owner stays readable with every token. The
  automation of administrators uses static tokens from the configuration.
- **Groups.** A token keeps the groups its owner had when creating it and gains none. A group that the owner loses is
  removed from it for good when the identity provider confirms the owner the next time, within an hour.
- **Sign-in.** A token of a person stops working when the identity provider no longer confirms the person
  (`sign_in_again`). After the next sign-in in the browser it works again. A token of a robot has no such check, but it ends 72
  hours after the provider has refused the person who made it, see "When a person leaves" in section 3.
- **Revoking for somebody else.** `tokens:admin` revokes one token or all active tokens of a person or a robot. Whoever
  manages a robot does the same for that robot.
- **Long lists.** The lists show every active token, and those that have ended among the newest 10 000.

A failed authentication counts against the client address, and above `server.authFailuresPerMinute` the answer is `429`. A
valid credential from the same address keeps working.

### Sign-in of the program

`fastcluster login` starts a sign-in without authentication and gets a **secret** and a **code** of eight letters. It shows
only the code. A person who is signed in opens **/login**, enters the code and sees the address and the machine that started
the sign-in, what the token allows and how long it lasts. **Confirm sign-in** or **Refuse** decides. The program then gets the
token for its secret.

- The token is one of the person as above: 12 hours, the cluster permissions that the person has, on the page **Tokens**.
  Confirming needs `tokens:write`.
- Only a browser session confirms, with the header of the interface like every change. A token cannot make another one here.
- Code and secret are different random values, stored as hashes, and work once and for ten minutes. The console never fills the
  code in from an address, so a link alone confirms nothing.
- The end of access, a release of the name or a person whom the identity provider refuses also ends a sign-in between
  confirmation and token.
- When the program runs at another address than the browser, the page shows that address in a red box, and the person has to
  tick that they ran the command there. Addresses of one IPv6 /64 count as the same; IPv4 and IPv6 do not. When a request
  comes through a proxy that `server.trustedProxies` does not name, the console says that it does not know the address and asks
  for the same tick. It recognizes such a proxy only by its forwarding header, so a load balancer in front must pass on the
  address of the client.
- A person can look at 20 codes in ten minutes. Starts, questions and wrong secrets are limited for each client address,
  starts over IPv6 for each /48. Requests from web pages (`Origin`) are refused. When 10 000 sign-ins wait, new ones get `503`, with a
  line in the log and the metric `fastcluster_console_logins_full_total`.
- A confirmation needs its audit record, like a new token.
- A token can always revoke itself, so `fastcluster logout` needs no further permission.

The person must check that they started the sign-in themselves: whoever confirms the code of somebody else gives that person their
own access.

## 6. MCP

`POST /mcp`, Streamable HTTP, stateless, the same bearer tokens and the same permission checks as REST.

| Tool | Changes state | Needs |
|---|---|---|
| `list_profiles` | no | `clusters:read` |
| `list_clusters`, `get_cluster` (status, budget use, addresses, refused fields, conditions, events) | no | `clusters:read` |
| `get_usage` (scope) | no | the rights of the scope, section 11 |
| `list_teams` | no | a sign-in or token; shows the teams of the caller |
| `create_cluster` (name, profile, team) | yes | `clusters:create` |
| `keep_cluster` (name) | yes | `clusters:update` |
| `hand_over_cluster` (name, team if it has none, and the name again as confirmation) | yes | `clusters:update`, `clusters:create` in the team |
| `delete_cluster` (name, and the name again as confirmation) | yes | `clusters:delete` |
| `get_kubeconfig` (no secret inside) | no | `clusters:connect` |

A refusal is a result of the tool with `isError` and the same `code`, `message` and `details` as in REST. Only a call that fits no tool
or has wrong arguments is an error of the protocol.

An agent works inside the cluster with `kubectl`, the kubeconfig, a token in `FC_TOKEN` and the console in `FC_CONSOLE`. No tool returns a credential. There is no "run any command" tool. Text that comes from a
virtual cluster is returned as data, shortened and marked as untrusted.

## 7. Audit

- **Console events**: sign-in with the `sub`, a failed one with a local account, its creation, groups, password, disabling, enabling, blocking, unlocking and deletion (`account.*`), a refusal with the groups that arrived, the first use of a user name by an account, cluster create
  (with the `egress` and `routing` that the cluster got), update, change of owner and delete, new credentials, a notification
  that was not delivered, token create and revoke, robot create and delete, end of access,
  release of a user name, a freed cluster name, a person whom the provider refuses, the end of the robot tokens of such a person, a confirmed or refused sign-in of the
  program, each with time, principal, how it authenticated (browser, token,
  MCP), client address and target. They go to standard output as JSON, to OTLP when configured, and to PostgreSQL, where the
  **Audit** page searches them. `audit.retentionDays` limits their age.
  The record comes before the change for a new token, for a cluster that is created for another owner, and for every change
  to a cluster of somebody else. Without the record nothing happens. When a token is then not created, `token.create.denied`
  has the same `id`. When the cluster exists, `cluster.created` adds its `uid`.
- **Virtual API events**: the API server of each virtual cluster writes Kubernetes audit events at level `Metadata` to standard output,
  so the host log pipeline collects who did what inside, with the id of the credential (`credential-id`) that the console records when it
  issues one. Request bodies are never recorded, because they can hold Secrets. The address of a request is, so the arguments of
  `kubectl exec` are in the log. Routine requests of the components are left out.

## 8. Interface

Pages: Clusters, Cluster, New cluster, Tokens, Sign in a program, Robots, People, Reserved names, Usage, Overview, Audit,
About. Long lists have pages of 25. On phones a cluster takes two lines of the list. Dark by default with a remembered light
theme, usable from 360 px width, checked with Playwright and axe.

- **Clusters** starts with what needs attention, the worst first: a cluster that does not work, one that ends soon, refused
  objects, a budget that is used from 90 %, an update. Then comes what is left for the person and for each team where they
  may create clusters, then the list. The address of the page keeps search, filters and sorting, so a link shows the same
  list. The menu of a row copies the command for `kubectl` and the endpoint, keeps the cluster, and creates another one with
  the same settings. Several clusters are never deleted at once.
- **Cluster** answers four questions first: is it healthy, how to use it, how full is it, when does it end. Below are the
  refused fields, what has happened, the network and the settings. The conditions and events of the host are under **Raw
  details**.
- **Connect** has the commands for a computer (macOS, Linux, Windows), for a pipeline, and the settings of an MCP client.
- **Overview** counts the clusters of the installation by state, team and profile, and lists those that are not in order,
  end soon, are idle, or have the largest unused budget now.

### Health

The console explains the conditions of a cluster in fixed words: what is wrong, what helps, and who acts, the person or an
administrator. REST and MCP give the same in `health`. `health.state` is `Ok`, `Starting`, `Updating`, `Attention`, `Broken`
or `Deleting`, the worst of its notes. A condition that the console does not know adds no note and stays visible under
**Raw details**. The message of the host is shown beside a note, as text.

### What has happened

The page of a cluster, and `GET /api/v1/clusters/{name}/timeline`, join the audit log of the console with the events of the
host: created, kept, owner changed, credentials, a request to delete it, an update of the control plane, warnings. Only
records with the UID of this cluster count, so an earlier cluster of the same name does not appear. Credentials and **Keep**
are one line for each day and person. The host keeps its events for about an hour, and the audit log ends with
`audit.retentionDays`.

| Reader | Sees |
|---|---|
| Whoever may read the cluster | What happened and when, "you" or "somebody else", their own credentials, the team that received it |
| With `audit:read` | Also who did it, the credentials of everybody, and the name of every new owner |

Addresses, names of tokens and refused attempts are only on the page **Audit**.

### Whom to ask

`support.text` and `support.url` of the configuration (`console.support` in the chart) name the people who help: up to 200
characters in one line, and an `https` or `mailto` address. The interface shows them wherever it says to ask an administrator,
in the footer, and on the sign-in page. Everybody who can open the sign-in page can read them.

When a person signs in and no access rule fits, the page shows them the user name and the groups that the identity provider
sent, so that they can tell an administrator what is missing. Only that browser can see them, for ten minutes. The audit log
keeps them with `auth.login_failed`. **About** shows a signed-in person the same, with their roles and those in each team.

## 9. REST API

| Route | Purpose |
|---|---|
| `GET /api/v1/info`, `GET /api/v1/me` | Version, features, whom to ask; the caller with groups, and roles everywhere and in each team |
| `GET /api/v1/sign-in-help` | How people sign in, whom to ask, and what this browser's refused sign-in brought. Without authentication |
| `GET /api/v1/profiles` | Profiles and what the caller has left |
| `GET, POST /api/v1/clusters` | List, create |
| `GET, DELETE /api/v1/clusters/{name}` | Read, delete |
| `POST /api/v1/clusters/{name}/keep` | Record that the cluster is still in use. Moves an end for `Idle` |
| `PUT /api/v1/clusters/{name}/owner` | `{"kind": "Team"}`, with a name when the cluster has no team, `{"kind": "Robot", "name": …}` or `{"kind": "User", "name": …}` |
| `GET /api/v1/clusters/{name}/events` | Events of the host |
| `GET /api/v1/clusters/{name}/timeline` | What has happened, section 8 |
| `GET /api/v1/clusters/{name}/kubeconfig` | The kubeconfig, without a secret |
| `POST /api/v1/clusters/{name}/credential` | A credential for ten minutes. POST, because it is audited and must not be cached |
| `GET /api/v1/usage`, `GET /api/v1/teams` | Quotas and usage, section 11 |
| `GET, POST /api/v1/tokens`, `DELETE /api/v1/tokens/{id}` | Tokens |
| `DELETE /api/v1/tokens?owner=<name>` | Revoke all active tokens of a person, or of a robot named `robot:<team>/<name>`. `kind=User` or `kind=Robot` says which one when a person has such a name |
| `POST /api/v1/logins`, `POST /api/v1/logins/token` | For a program without a browser: start a sign-in, and get the token. Without authentication |
| `POST /api/v1/logins/find`, `POST /api/v1/logins/decide` | Which sign-in waits for a code; confirm or refuse it. Only in a browser session |
| `GET, POST /api/v1/robots`, `DELETE /api/v1/robots/{team}/{name}` | Robots |
| `POST /api/v1/robots/{team}/{name}/tokens` | A token for a robot |
| `GET /api/v1/people`, `DELETE /api/v1/people/{name}/access` | Who has access; end sessions and tokens, with those that the person created for robots |
| `DELETE /api/v1/people/{name}/account` | Release a user name, or delete a local account |
| `POST /api/v1/sign-in` | Sign in with a local account: `{"name": …, "password": …}`, and `newPassword` with a one-time password. Sets the session cookie. Without authentication, only from the page of the console |
| `POST /api/v1/password` | Change the own password. Only in a browser session |
| `POST /api/v1/people` | Add a local account. The answer has the one-time password |
| `POST /api/v1/people/{name}/password`, `PUT /api/v1/people/{name}/groups` | New one-time password; groups of a local account |
| `POST /api/v1/people/{name}/disable`, `POST /api/v1/people/{name}/enable` | Disable or enable a local account |
| `POST /api/v1/people/{name}/unlock` | Unblock a sign-in after failed attempts. Also for a lead |
| `GET /api/v1/teams/{team}/blocked-sign-ins` | The people of a team whose sign-in is blocked, for a lead |
| `GET /api/v1/audit` | Search |
| `GET /api/openapi.json` | Contract, the source of the typed client of the interface |

Metrics, health and readiness listen on a separate port.

The lists come from a watch. Every 20 seconds the console compares what it holds with the Kubernetes API. When they have not
agreed for more than a minute, the answers of clusters and usage carry `staleSince` and the interface says so. Readiness does
not change, because everything that reads directly, such as deleting a cluster or revoking a token, still works.

## 10. Not built

Limits that an administrator sets in the interface, requests for higher ones with their approval, the history of usage, and CSV
export. Section 11 describes them where they would belong and marks them as deferred.

## 11. Quotas and usage

Three levels, one page **Usage**, the same numbers everywhere (interface, REST, MCP, metrics).

![FastCluster usage of a team: the quota, what is granted and used, and the members with clusters](assets/screens/usage.webp)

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
  `teams:lead` is what widens the cluster permissions to the personal clusters of other members; a `developer` of a team has
  their own clusters and the shared ones.
  The kubeconfig of personal clusters is never included.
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
| **Usage**, tabs *Mine*, *Team*, *All* | Bars with limit, granted and used; rows sorted by the highest share, which names its resource, or by CPU, memory or storage; used of granted for each resource; end and "no Pod since" of each cluster; what the schedulable nodes can allocate, shared with other workloads of the host; filter; warning from 80 %, error from 95 %. Deferred: CSV export |
| **Usage**, history (deferred) | Granted and used over 7, 30 and 90 days, one sample per hour, kept 90 days |
| **Usage**, a person or team | Their clusters, the limit and its origin. Deferred: requests |
| **Clusters** | What is left for the person and each team; columns team and used share, search by name, filters by team, owner, profile and state, sorting |
| **New cluster** | What is left for the person and the team before and after, and which limit refuses |
| **Overview** for administrators and auditors | Clusters by state, not in order, expiring in 24 hours, idle (no Pod for 7 days), quotas from 80 %, ten of each and a link to all; budgets against the nodes; sums by team and profile; the five largest unused budgets. Deferred: open requests |

Compared with cloud consoles: the list with a utilization share, sorting by the most used quota, a view of quotas at risk,
adjustment requests and history are taken over (the last two deferred). Prices, regions and account hierarchies deeper than team and
person are left out.

### REST and MCP

`GET /api/v1/usage?scope=me|owner:<name>|team:<name>|all` and `GET /api/v1/teams`. MCP gets `get_usage`, read only.
Deferred: `GET /api/v1/usage/history`, `PUT, DELETE /api/v1/limits/{kind}/{name}`, `GET, POST /api/v1/limit-requests`,
`POST /api/v1/limit-requests/{id}/decision`. A scope that the caller may not see answers `404`. Metrics: granted, used and limit per team, never per person.
