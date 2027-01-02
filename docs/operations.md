# Operate FastCluster

For the administrator of the host, after the [installation](install.md).

## Upgrade

1. Read the notes below for the version, and render the chart with your values first:
   `helm template fastcluster oci://ghcr.io/frans-hub-io/charts/fastcluster --version <new version> -n fastcluster --kube-version <version of the host> -f values.yaml > /dev/null`.
   It refuses values that the installation cannot serve and names them.
2. Look for clusters that are not in order: the columns `Ready`, `Current` and `Paused` of
   `kubectl get virtualclusters -o wide`, and the metric `fastcluster_updates_stalled` of the operator. Do not go by `Phase`, which
   stays `Ready` once a cluster has been ready. [Conditions](conditions.md) says what each state means. A stalled cluster holds a
   place in the update.
3. Follow "Before an upgrade" in [the host requirements](host-requirements.md).
4. `helm upgrade` with the same chart, version and values. The chart updates the resource definition too. The operator then updates the control planes, at most
   `maxConcurrentUpdates` at a time. The API server of a cluster is away for about a minute; its Pods go on.
5. Watch `kubectl get virtualclusters -w` and the alert on `fastcluster_updates_stopped`. Section 23 of the
   [design](design.md) says what to do when updates stop.

Go back to an older version only when its notes say that it can read what the newer one has written.

### To the first version with `v1beta1`

`v1beta1` is the only version of the API. There is no conversion from the `v1alpha1` of development builds: delete the
clusters of such an installation, uninstall the chart, delete the resource definition
`virtualclusters.fastcluster.franshub.io`, and install again.

Values files of development builds need these changes:

- Every profile has `egress.internet`, `true` or `false`.
- `routing.gateway: Shared` in a profile needs `appGateway`, and `egress.allow` needs `hostCIDRs`.
- The host of `console.publicUrl` is outside `apiGateway.domain` and `appGateway.domain`.
- The URL of the database in the Secret of `console.database` names `sslmode`, see [the installation guide](install.md), section 4.
- `maxAge` takes the place of `maxTtl`. `defaultTtl` is gone, and `idleTimeout` is new.

## Back up

| What | Why | How |
|---|---|---|
| The values of the chart and the Secrets of the console in the namespace `fastcluster` | To install again | Your secret store and Git |
| The PostgreSQL database of the console | People, robots, tokens, audit log, reserved names. It lets people keep their sign-in, so protect a copy like the original | The backup of PostgreSQL |
| The `VirtualCluster` objects | Who has which cluster, with which budget | `kubectl get virtualclusters -o yaml`, without `status` |
| The volumes of the control planes, `kubectl get pvc -A --field-selector metadata.name=state` | To read objects of a cluster after its volume is lost | Snapshots of the storage driver |
| The volumes of the applications, in `vc-<name>` | The data of the developers | Snapshots, or a backup inside the cluster that the developer makes |

**What a backup does not do.** FastCluster 0.1 cannot continue a cluster from a restored database. The syncer knows its database, and with
another one, an older copy of the same one included, it pauses: the running Pods go on, and nothing is created or deleted. The
cluster stays so until the known database is back or you delete the cluster. The pause protects the
Pods and volumes after an accident with the database. "A cluster is paused" below says what to do. So:

- keep what a cluster needs outside of it: manifests in Git, data in a backup;
- after the loss of a control plane volume, save the data in the volumes of `vc-<name>`, delete the cluster, create it again
  and deploy again.

!!! warning "Before you restore the database of the host"

    A restore of etcd of the host takes the records of the clusters back in time, while their own databases stay as they are. When the
    copy is older than about a minute, every cluster pauses: running Pods go on, and nothing is created or deleted on the host any
    more. FastCluster 0.1 has no command that ends such a pause, so plan to create the clusters again: save the data of clusters
    separately, and test your restore on an installation for tests first.

The Secret `fastcluster-credential-key` needs no backup. When it is gone the operator makes a new one, and `kubectl` gets new
credentials by itself.

## A cluster is paused

The column `Paused` of `kubectl get virtualclusters -o wide` shows it: the condition `SyncPaused` is true and its message has
the reason.

1. Ask whether somebody has replaced or restored the volume `state` in `vc-<name>-system`. If the original still exists, put
   it back; the cluster goes on by itself.
2. Otherwise save the data that is still needed and delete the cluster: `kubectl delete virtualcluster <name>`. With
   `deletionPolicy.persistentVolumeClaims: Delete`, the setting of every cluster of the console, its volumes go too. An administrator can
   change it to `Retain` before.

Its lifetime goes on during a pause.

## Volumes that were kept

`Retain` is the default of a cluster that you make with `kubectl`; clusters of the console always use `Delete`. When a cluster
with `Retain` is deleted, its workloads are removed and these namespaces stay:

- `vc-<name>-system`, always, with the database volume of the control plane;
- `vc-<name>`, when it has volume claims.

The name cannot be used again until you delete them. A new cluster of the name is `Blocked` until then. List them, save what you
need, and delete them, which deletes their claims:

```sh
kubectl get namespaces -l fastcluster.franshub.io/retained=true
kubectl delete namespace vc-demo-system vc-demo
```

## A person leaves

1. Disable the person at the identity provider. For a local account choose **Disable** on the page of the person instead: that already
   does all of step 2.
2. In the console, page **People**, open the person and choose **End access**. Sign-ins, tokens and the tokens that the person made for
   robots end at once, and a credential for a cluster within ten minutes. This is the immediate way; see below what happens without it.
3. Give the clusters to a team or to another person there.
4. Tell the new owners to look for what the person has left **inside** the clusters: ServiceAccounts with tokens, roles and
   bindings. The console does not see them. `kubectl get clusterrolebindings,rolebindings,serviceaccounts -A` lists them. When
   nobody can say what they are for, create a new cluster.

**What happens by itself.** This is about people of an identity provider. After step 1 the console learns of it when somebody uses a sign-in or a token of the person and the last
confirmation is too old, at the latest an hour after it.

| When | What ends |
|---|---|
| At that refusal | Sign-ins and tokens of the person. The audit event `auth.unconfirmed` names the tokens that the person made for robots, and `robotTokensUntil` says until when they go on; it is null when no period runs |
| 72 hours later, within the hour | Those tokens for robots, with the audit event `access.expired`. A sign-in of the person before that keeps them |
| Not by itself | The clusters of the person, apart from their lifetime, and what the person made inside clusters |

When nobody uses a sign-in or a token of the person any more, there is no refusal either, and the tokens for robots go on until
their expiry date. So step 2 is the way that is certain.

A provider also refuses after a new password or when its own session has ended. When `auth.unconfirmed` names tokens of a person who
still works with you, ask the person to sign in to the console, or replace the tokens before that time.

A console of version 0.1.0 did not record such a time. For people who left before the upgrade to 0.1.1, use **End access**: the
page **People** shows who made active tokens of robots.

## A forgotten password

An administrator opens the person on the page **People** and chooses **Reset password**. The person gets a new one-time password,
which works for 7 days, and their sessions end. Tokens go on.

When somebody else knows the password or has used the account, choose **Disable** instead: that revokes the tokens too. Then reset the password
and enable the account.

When no administrator can sign in, whoever may run commands in the Pods of the console gives an account a new one-time password:

```sh
kubectl -n fastcluster exec deploy/fastcluster-console -- /fastcluster-console reset-password admin
```

The command prints the password once. It works for 7 days. It does not enable a disabled account. The audit log has it as `account.reset_password`.

The Secret with the first password of the first administrator has no use after the first sign-in. The chart keeps it, and a change
of it changes no account.

### A blocked sign-in

After 5 failed attempts the sign-in to an account is blocked for 5 minutes, after 5 more for 30 minutes, and after 5 more until somebody
unlocks it. A browser in which the person has signed in before counts alone ([all rules](console.md#blocked-sign-in)). A lead unlocks the people of their team, an administrator everybody. When the only administrator is
blocked, whoever may run commands in the Pods of the console does it:

```sh
kubectl -n fastcluster exec deploy/fastcluster-console -- /fastcluster-console unlock admin
```

The password stays. Ask the person whether the attempts were theirs. The audit log has the addresses in `auth.login_failed` and
`account.lock`. When somebody else goes on, block those addresses at the Gateway.

## The audit log of a cluster

The virtual API server of each cluster writes who did what to its standard output, as audit events of Kubernetes. Collect them with
the logs of the host:

```sh
kubectl -n vc-demo-system logs statefulset/apiserver -c kube-apiserver | grep '"apiVersion":"audit.k8s.io/v1"'
```

An event has no content of an object. It does have the address of the request, and with it the arguments of a `kubectl exec`. So
let only those read these logs who may see what people type in commands.

## Rehearse the end of a cluster

A cluster ends after days, and you may want to see the warnings, the webhook and the deletion before that. On an installation
for tests set

```yaml
testing: {lifetimeHourMinutes: 1, deletesClustersEarly: true}
```

The chart refuses the first value without the second.

An hour in every lifetime, notice period and warning then lasts one minute: `idleTimeout: 8h` ends a cluster after eight
minutes without use. The console still writes 8h. Never set this on an installation with clusters that matter: their ends come nearer at
once, and what is over is deleted. While a rehearsal is on, every page of the console says so, the operator writes it to its log at the start, and
`fastcluster_lifetime_hour_seconds` is below 3600. Set an alert on that for installations that people work with.

## Remove FastCluster

```sh
kubectl delete virtualclusters --all
helm uninstall fastcluster -n fastcluster
kubectl delete crd virtualclusters.fastcluster.franshub.io
```

Wait until the first command is done. Without the operator nothing removes the namespaces of the clusters.

Clusters with `Retain` leave their [namespaces and volumes](#volumes-that-were-kept). These commands do not delete them.

With local accounts the Secret `fastcluster-console-first-administrator` stays too, so that an upgrade never makes another one:
`kubectl -n fastcluster delete secret fastcluster-console-first-administrator`.
