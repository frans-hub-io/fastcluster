# Install FastCluster

From an empty host cluster to the first virtual cluster, for the administrator of the host. Plan an hour, most of it for DNS,
certificates and, if you use one, the identity provider. [The operation guide](operations.md) is for the time after that.

This guide installs version 0.1.2 from the published chart. [Releases](releases.md) says how to check its signature. The nodes load images
from `docker.io`, `registry.k8s.io` and `ghcr.io`. If they cannot, see [private registries](#private-registries).

## 1. What you need

| Part | For |
|---|---|
| Kubernetes 1.36 or 1.37 with Cilium 1.20 | Everything. The [host requirements](host-requirements.md) are the full list with a check for each point. Go through its first four sections before you install |
| A StorageClass with durable volumes | One volume of 5 GiB for the database of each cluster, and the volumes of the developers |
| A Gateway of Gateway API 1.5 or newer, standard channel, whose proxies run as Pods on the Pod network. The [tests](tested.md) use 1.7.0 with Traefik | The addresses of the clusters, the applications and the console |
| Two domains for nothing else, here `api.example.com` and `apps.example.com`, and a host name for the console outside both, here `console.example.com` | The same. A console inside one of the two domains is refused |
| PostgreSQL | The console |
| An identity provider with OIDC, if you want single sign-on | Sign-in. Without one the console keeps accounts with a password itself |
| Helm 3 or newer and `kubectl` | The installation |

Only for a first look? [Try it on your computer](try.md) needs none of this. Without the console you need only the first two: an
administrator then makes clusters with `kubectl` from [this example](../examples/virtualcluster.yaml).

## 2. The Gateway

One Gateway with three listeners on port 443 is enough. DNS: `*.api.example.com`, `*.apps.example.com` and
`console.example.com` point to it.

| Listener | Protocol | Takes routes from namespaces with | Certificate |
|---|---|---|---|
| `api`, `*.api.example.com` | `TLS`, mode `Passthrough` | `fastcluster.franshub.io/system: "true"` | None. Each cluster has its own certificate |
| `apps`, `*.apps.example.com` | `HTTPS` | `fastcluster.franshub.io/workload: "true"` | For `*.apps.example.com` |
| `console`, `console.example.com` | `HTTPS` | `kubernetes.io/metadata.name: fastcluster` | For `console.example.com` |

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata: {name: shared, namespace: gateway}
spec:
  gatewayClassName: traefik
  listeners:
    - name: api
      port: 443
      protocol: TLS
      hostname: "*.api.example.com"
      tls: {mode: Passthrough}
      allowedRoutes: {namespaces: {from: Selector, selector: {matchLabels: {fastcluster.franshub.io/system: "true"}}}}
    - name: apps
      port: 443
      protocol: HTTPS
      hostname: "*.apps.example.com"
      tls: {certificateRefs: [{name: apps}]}
      allowedRoutes: {namespaces: {from: Selector, selector: {matchLabels: {fastcluster.franshub.io/workload: "true"}}}}
    - name: console
      port: 443
      protocol: HTTPS
      hostname: console.example.com
      tls: {certificateRefs: [{name: console}]}
      allowedRoutes: {namespaces: {from: Selector, selector: {matchLabels: {kubernetes.io/metadata.name: fastcluster}}}}
```

Some Gateways, Traefik among them, want the port on which the proxy itself listens, for example 8443, in place of 443. The people
outside need port 443: the kubeconfig and the links in the console have no other port.

Limit what the Gateway can reach with [this egress policy](../examples/gateway-egress.yaml), and check
it as the [host requirements](host-requirements.md) describe. The policy also lets the Gateway reach the console; take
that rule out when the console has another way.

## 3. How people sign in

`console.signIn` names the ways:

| Value | People sign in with |
|---|---|
| `[local]` | A name and a password. Administrators add people in the console |
| `[oidc]`, or nothing | The identity provider |
| `[local, oidc]` | Either |

You can start with `local` and add an identity provider later. A name belongs to one account, so a person who changes from one way to
the other keeps the clusters only through a [change of owner](console.md#local-accounts).

### Local accounts

There is nothing to prepare. The chart makes the first administrator, `admin`, with a random one-time password in the Secret
`fastcluster-console-first-administrator`, once. To choose the password yourself, make a Secret with the key `password`, 12 to 256
characters, and name it in `console.firstAdministrator.existingSecret`. Do that also when a tool renders the chart without
access to the cluster, as Argo CD does: the chart then cannot see the password that it made before. The console reads the
password only when its database has had no first administrator yet. This one-time password has no end; those of people whom an
administrator adds later work for 7 days.

With local accounts, setting `console.trustedProxies` is a step of the installation: the console limits failed sign-ins for each address,
and behind a proxy that it does not know everybody has the same one. The console writes a warning in its log when it gets
requests of such a proxy.

### An identity provider

Register a client for the console:

| Setting | Value |
|---|---|
| Type | Confidential, authorization code |
| Redirect address | `https://console.example.com/auth/callback` |
| Scopes | `openid profile email groups offline_access` |
| Claims | A stable user name, and the groups of the person |

The console needs a refresh token, because it asks the provider about every person once an hour. Many providers give one
only for the scope `offline_access`. Without it people sign in again every hour.

The user name becomes the owner of clusters. It has letters, digits and `. _ % + @ -`. `console.oidc.usernameClaim` and
`console.oidc.groupsClaim` name other claims than the usual ones.

## 4. Secrets

Enter these lines one after another, not as one block: `read` waits for the value.

```sh
kubectl create namespace fastcluster
printf 'URL of the database: '; read -rs value
printf %s "$value" | kubectl -n fastcluster create secret generic console-database --from-file=url=/dev/stdin
printf 'Secret of the client: '; read -rs value
printf %s "$value" | kubectl -n fastcluster create secret generic console-oidc --from-file=client-secret=/dev/stdin
unset value
openssl rand -hex 32 | tr -d '\n' | kubectl -n fastcluster create secret generic console-webhook --from-file=key=/dev/stdin
```

Leave out `console-oidc` without an identity provider, and `console-webhook` without notifications.

So the values are neither in a file nor in the history of the shell. The receiver of the webhook needs the same key:
`kubectl -n fastcluster get secret console-webhook -o jsonpath='{.data.key}' | base64 -d`. Both sides sign with exactly these 64 characters.

The URL of the database is `postgres://<user>:<password>@<host>:5432/<database>?sslmode=verify-full`. The database is empty; the console
makes its tables. With `verify-full` the console connects only over TLS and only to a server whose certificate names `<host>`. It does not start with
a URL without `sslmode`; for a connection without TLS write `disable`. When a
private authority has signed that certificate, add the authority as PEM to the Secret with `--from-file=ca.crt=<file>` and end the URL
with `&sslrootcert=/etc/fastcluster-console/database/ca.crt`.

When the identity provider or the webhook has a certificate of a private authority, add that authority as PEM
to its Secret with `--from-file=ca.crt=<file>` and set `caKey: ca.crt`.

The operator makes the Secret `fastcluster-credential-key` itself, and the Pods of the console wait for it.

## 5. Values

```yaml
hostCIDRs: [10.244.0.0/16, 198.51.100.0/24]
apiGateway:
  listener: gateway/shared/api
  domain: api.example.com
  pods: gateway/app.kubernetes.io/name=traefik
appGateway:
  listener: gateway/shared/apps
  domain: apps.example.com
  pods: gateway/app.kubernetes.io/name=traefik
console:
  enabled: true
  replicas: 2
  publicUrl: https://console.example.com
  trustedProxies: [10.244.7.0/28]
  httpRoute:
    parentRefs: [{name: shared, namespace: gateway, sectionName: console}]
  database: {existingSecret: console-database}
  oidc:
    issuer: https://idp.example.com
    clientId: fastcluster-console
    existingSecret: console-oidc
    scopes: [openid, profile, email, groups, offline_access]
  notifications:
    webhook: {url: "https://hooks.example.com/fastcluster", existingSecret: console-webhook}
  access:
    - {subject: "group:payments", role: developer, scopes: [payments]}
    - {subject: "group:payments-leads", role: team-lead, scopes: [payments]}
    - {subject: "group:platform", role: admin, global: true}
  profiles:
    - name: small
      description: One developer, short experiments
      budget: {cpu: "2", memory: 4Gi, storage: 10Gi, pods: 30}
      maxAge: 30d
      idleTimeout: 7d
      storageClasses: [{name: standard, default: true}]
      egress: {internet: true}
      routing: {gateway: Shared}
  limits:
    clustersPerOwner: 3
    totalPerOwner: {cpu: "6", memory: 12Gi, storage: 30Gi}
    clustersPerTeam: 10
    totalPerTeam: {cpu: "20", memory: 40Gi, storage: 100Gi}
```

With local accounts only, put this in place of `oidc`:

```yaml
console:
  signIn: [local]
```

The chart gives the first administrator the role `admin` by itself, so `access` needs only the teams. Its groups are the ones that
you choose for each person on the page **People**.

[Chart values](values.md) lists every value.

What people get wrong most often:

- **`hostCIDRs`** has the Pod range, the node range and every other address of the platform. Developers' Pods never reach them. A
  profile with `egress.allow` is refused without it. With `egress.internet` Pods reach no private address in any case, but public addresses
  of your nodes and Pods belong to the internet as long as this list does not name them.
- **`listener`** is `<namespace>/<name of the Gateway>/<name of the listener>`, and **`pods`** is
  `<namespace>/<label selector>` of the proxies. A profile with `routing.gateway: Shared` is refused without `appGateway`.
- **`trustedProxies`** has the addresses of the proxies of the Gateway, and no others: the console takes the address of the client from
  what they send. Many network plugins can give the Pods of one namespace a small range of their own; the example assumes one. Without
  the setting the console sees one address for everybody, in the audit log and for the limit of failed sign-ins.
- **`egress.internet`** is needed in every profile and has no default.
- **`access`** makes the teams: a team exists when a binding names it in `scopes`. A lead has no right to create or to connect;
  somebody who leads and works is in both groups.
- **Setting `console.profiles` replaces the profile of the chart** and does not add to it. The same holds for every list.

[Console settings](../console/README.md) explains every setting of the console.

## 6. Install and check

```sh
helm upgrade --install fastcluster oci://ghcr.io/frans-hub-io/charts/fastcluster --version 0.1.2 \
  -n fastcluster -f values.yaml --wait --timeout 5m
```

| Check | Expected |
|---|---|
| `kubectl -n fastcluster get pods` | The operator and two Pods of the console are ready |
| `kubectl get validatingadmissionpolicies \| grep fastcluster` | The policies of the chart |
| `kubectl -n fastcluster get httproute fastcluster-console -o yaml` | The Gateway has accepted the route |
| `https://console.example.com` in a browser | The page **Sign in** |
| With local accounts, `kubectl -n fastcluster logs deploy/fastcluster-console \| grep trustedProxies` after the first visit in the browser | No line |
| With local accounts, the command that `helm` printed | The one-time password of `admin`. The first sign-in asks for a new one |
| Sign in as an administrator, page **About** | Your name, and the roles that your groups give. With the role `none` your groups do not match `console.access` |

Then let only the Gateway and your monitoring connect to the console, with
[this ingress policy](../examples/console-ingress.yaml). It has the namespace and the labels of the proxies on port 8080 and the
namespace of the monitoring on port 9090; change them to yours. The chart does not make this policy, because it does not know who
connects in your cluster. `kubectl port-forward` and the probes of the kubelet come from the node, which most network plugins always let through.

When the Pods of the console do not start, read `kubectl -n fastcluster logs -l app.kubernetes.io/name=fastcluster-console`: the
console names the setting that it refuses.

## 7. The first cluster

Sign in as a developer, with a local account after **Add person** on the page **People**, choose **New cluster**, and wait until its page says `Ready`. Then
[install the program](releases.md#install-the-program) on the computer of the developer:

```sh
fastcluster login --console https://console.example.com
fastcluster kubeconfig demo
kubectl get nodes
```

| Check | Expected |
|---|---|
| `kubectl get virtualcluster demo -o wide` on the host | `Ready` |
| `kubectl get virtualcluster demo -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'` | `RoutingReady` and `EgressApplied` are `True`; `SyncPaused` is not |
| The commands of [the README](../README.md) that deploy an application | It answers at `https://web--demo.apps.example.com`, and the page of the cluster has the link |
| A Pod in each of two clusters | They do not reach each other, see [the host requirements](host-requirements.md) |

`vc` is only a short name: `kubectl get vc` and `kubectl get virtualcluster` are the same. If another product on the host uses
`vc` as well, `kubectl` takes one of the two, so write `virtualclusters.fastcluster.franshub.io` in scripts.

To see a cluster end without waiting for days, rehearse it, see [the operation guide](operations.md).

## Private registries

An installation uses six images: the operator, which is also the syncer, the console, kube-apiserver, kube-controller-manager,
kine and CoreDNS. `helm show values oci://ghcr.io/frans-hub-io/charts/fastcluster --version <version>` names them with their digests.

**The nodes must be able to pull the control plane images and the syncer without a pull secret on the Pod.** `imagePullSecrets` of
the chart reaches the operator and console Pods only; the Pods of virtual clusters get none. The syncer runs the image of the
operator. So use a registry that your nodes may pull from anonymously, or give the nodes the credentials, in the container runtime
or with a credential provider of the kubelet. The tests do not cover private registries.

1. Copy the six images with a tool that keeps the digest of a multi-architecture image, for example
   `crane copy <source> <target>`.
2. Set the new places in your values. The released chart keeps the tags and digests of `image` and `console.image`:

    ```yaml
    image: {repository: registry.example.com/franshub/fastcluster}
    console:
      image: {repository: registry.example.com/franshub/fastcluster-console}
    controlPlane:
      images:
        apiServer: registry.example.com/kube-apiserver:<tag>@<digest>
        controllerManager: registry.example.com/kube-controller-manager:<tag>@<digest>
        kine: registry.example.com/kine:<tag>@<digest>
        dns: registry.example.com/coredns:<tag>@<digest>
    ```

3. Before every upgrade copy the images of the new version and change `controlPlane.images`: a value of yours stays, so without
   this the control planes would keep the old images.

The chart itself can be copied too: `helm pull` it and `helm push` it to your registry.

Images of developers are a matter of their clusters. A developer adds a pull secret inside the virtual cluster, as in any cluster.
