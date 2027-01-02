# Changelog

All notable changes to FastCluster are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project follows
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

### Added

- **Sign-in without an identity provider.** `console.signIn: [local]` lets people sign in with a name and a password that the console
  keeps; `[local, oidc]` offers both, and existing values work as before. The chart makes the first administrator with a random
  one-time password in a Secret, and the install notes name the command that prints it. Administrators add people on the page **People**, give
  them groups, reset passwords, disable, enable and delete accounts. Everybody with such an account changes the own password on **About**.
  `fastcluster login`, tokens, robots and MCP work for them as for everybody. One-time passwords of added and reset accounts end after 7 days.
  Failed sign-ins block an account in steps: for 5 minutes, for 30 minutes, and then until an administrator, or a lead of the team, unlocks it.
  A browser in which the person has signed in before counts alone, so strangers do not lock anybody out of it.
- `fastcluster-console reset-password <name>` gives a local account a new one-time password when no administrator can sign in, and
  `fastcluster-console unlock <name>` unblocks its sign-in.

### Changed

- The memory limit of the console in the chart is 320Mi instead of 256Mi, with room for hashing passwords.

### Security

- The console and the command line use rustls 0.23.49 with aws-lc-rs. TLS 1.3 connections prefer the hybrid post-quantum key exchange
  X25519MLKEM768 when the other side supports it, and a classical one otherwise.
- A pending sign-in to the console is an encrypted cookie in the browser instead of a row in the database, and each one is used once.
  Token requests to the identity provider wait for a turn, and a client has only a part of the turns. During a rolling update a sign-in
  that began on a new replica and comes back to an old one has to start again.

<!-- --8<-- [start:releases] -->
## 0.1.2 - 2027-01-01

### Security

- **The internet rule names the public IPv6 range.** Policies allow `2000::/3` instead of `::/0` with exceptions. Cilium 1.18 on a
  host without IPv6 takes `::/0` for every address outside the cluster, so that Pods with `egress.internet: true` reached private IPv4
  addresses as well. With Cilium 1.20, which the tests cover, they did not. The operator changes the policies of existing clusters by
  itself. IPv6 addresses outside `2000::/3`, such as the prefix `64:ff9b::/96` of a NAT64 gateway, are closed now.

### Fixed

- The chart can be installed by Flux from an `OCIRepository`. Flux adds the digest to the version of the chart, and the label
  `helm.sh/chart` was not valid then.

## 0.1.1 - 2026-12-31

### Security

- **Narrower rights of the operator.** The policies of the chart let it bind each role only to the ServiceAccount and in the
  namespace that need it, and the namespaces of virtual clusters must enforce the Pod Security level `baseline` or `restricted`. Its
  Services have no external addresses, and its claims and workloads name no volumes of the host.
- **A limit for writes.** The syncer of one cluster writes at most 32 MiB at once and 128 KiB per second after that to the host. New
  objects and changes above the limit arrive later, with the Event `CopyDelayed`, and a new Service gets the status 429 with the time to
  try again. The deletion and the closing of Pods and the tokens of running Pods do not wait. The metrics
  `fastcluster_syncer_copy_delays_total` and `fastcluster_syncer_host_write_bytes` show the delays and the writes.
- **A limit for the size of a Pod.** A new Pod takes at most 128 KiB on the host. A larger one is refused, and the message names its
  largest part. Pods that run already go on.
- **Audit events of virtual clusters.** Each virtual API server writes who did what to its standard output, with the id of the credential
  and without the content of objects. Arguments of `kubectl exec` are in these events.
- **Tokens of robots end with their maker.** 72 hours after the identity provider has refused a person, the console revokes the tokens
  that this person made for robots, unless the provider confirms the person again before. The console asks the provider only when
  somebody still uses a sign-in or a token of that person, so **End access** is the certain way, and it ends them at once. The audit
  log names the tokens at every refusal, and the time when one runs.
- **Dependencies.** `golang.org/x/net` 0.64.0 with the security fixes since 0.61.0. Every change and, once a week, `main` are checked
  for known vulnerabilities in the dependencies of the operator and the console.

### Console

- **Clusters** starts with what needs attention and who has to act, then with what is left for you and your teams. The address keeps
  search, filters and sorting, and the profile is a new filter. Each cluster has a menu: copy the `kubectl` command or the
  endpoint, connect, keep, and create another cluster with the same settings.
- **The page of a cluster** answers first whether it is healthy, how to use it, how full it is and when it ends. It explains the conditions in
  plain words, with what helps and who acts; `health` is also in the REST and MCP answers. The conditions and events of the
  host are under **Raw details**.
- **What has happened** on that page, and `GET /api/v1/clusters/{name}/timeline`: creation, keeping, owners, credentials, updates and
  warnings. Names of other people need `audit:read`.
- **Connect** has commands for macOS, Linux and Windows and for a pipeline, and the settings of an MCP client. It now says which token
  a pipeline needs: one of the robot that owns the cluster, or of a person who may connect to it.
- **Signed in without a role.** The page shows the user name and the groups that the identity provider sent, and so does the audit
  log. **About** shows groups, roles and teams.
- **Whom to ask.** `console.support` in the chart names the people, wherever the console says to ask an administrator.
- **Overview** counts clusters by team and profile and lists those that are not in order and the largest unused budgets. **Usage** shows
  used of granted for CPU, memory and storage and sorts by each.

### Program and MCP

- `fastcluster create --reuse` takes your cluster of the name when it has the same profile and team, and says what differs if not. It
  first waits until an old cluster of the name is gone. It does not take a cluster that is `Blocked`, paused or about to end, and says
  what to do. With `--wait`, `create` ends with the reason when the cluster stays `Blocked` for ten seconds.
- `fastcluster list` ends after 10,000 clusters, and the program removes invisible characters from text of the console.
- `fastcluster delete --wait` waits until the cluster is gone, and `fastcluster kubeconfig --wait` until it is ready.
- `fastcluster list` and `fastcluster get NAME`, with `--output json` for scripts in a documented form.
- **Exit codes.** 7 is new: refused because of a limit or the name of the cluster. A kubeconfig that is not ready yet is 6, and a
  missing `--team` is 2 and names your teams. All of these were 1.
- **MCP.** A refusal of the console is a result of the tool with `isError` and the same code, message and details as in the REST API.
  Until now it was an error of the protocol, which many clients do not show to the model.

### Operation and documentation

- `kubectl get virtualclusters` shows broken clusters: new columns `READY`, `TEAM` and `EXPIRES`, and with `-o wide` `CURRENT` and `PAUSED`.
- Every change is tested with an upgrade from the last release: the Pods, volumes and addresses of the applications stay, the
  console goes on with its database, and the program of the last release still works.
- New pages: the values of the chart, the conditions of a cluster, what the tests run on, sizing, and versions and support. The
  installation guide says what a private registry needs, and the pipeline recipe can run again after a cancelled run.
- Corrected: what `kubectl get virtualclusters` shows, what `Retain` leaves behind, which metrics a scraper reaches, and the network rule to
  the host API.

### Upgrade

- The control plane of every cluster restarts once, at most `maxConcurrentUpdates` at a time. Its API is away for about a minute, and
  its Pods go on.
- The standard output of the virtual API servers has more lines now. Look at your log pipeline and who may read it, and set a size limit
  for one line.
- Workloads whose Pods are larger than 128 KiB, for example with long texts in variables, start no new Pods after the upgrade. Move such
  texts into a ConfigMap before.
- Use **End access** for people who left before the upgrade: the time of 72 hours starts only at a refusal by version 0.1.1.
- Check scripts that compare the exit code of `fastcluster` with 1.

## 0.1.0 - 2026-12-31

The first release.

- **A cluster for each developer.** An own Kubernetes 1.37 control plane, a fixed budget for CPU, memory, storage and Pods, and the
  rights of an administrator inside. No rights on the host.
- **The API `fastcluster.franshub.io/v1beta1`.** One `VirtualCluster` object describes a cluster, its owner, budget, network and
  lifetime.
- **A console.** Sign-in with OIDC, profiles and limits, usage for each person and team, tokens, robots, reserved names and an audit
  log.
- **The program `fastcluster`.** It signs in with a code and gives `kubectl` credentials that last ten minutes. The kubeconfig holds no
  secret.
- **An MCP server.** Agents create clusters, read their state and hand them over, with the permissions of their token.
- **Addresses for applications.** An `HTTPRoute` in the virtual cluster gives an application a name on the Gateway of the host.
- **Clusters that end.** At their greatest age, or when nobody uses them, with warnings on the page, in the program and to a webhook.
- **Tested** on host Kubernetes 1.36 and 1.37 with Cilium, with a whole day of use as a person, a robot and an agent, and with the
  upstream conformance tests on 1.37.
<!-- --8<-- [end:releases] -->
