# Your first cluster

From the sign-in to an application that your team can open, for a developer. You need the address of the console from your
administrator, here `https://console.example.com`, and `kubectl`. No FastCluster yet?
[Try it on your computer](try.md) or [install it for a team](install.md).

## 1. Create it

Open the console, sign in with single sign-on or with the name and the password that your administrator gave you, and choose **New cluster**. Choose a team, a profile and a name, here `demo`,
and **Create cluster**. A profile sets the budget and the lifetime, and says what the Pods reach and whether applications can have a
web address. The example below needs one with storage and web addresses.

![FastCluster new cluster: team, who uses it, what is left of the limits, and the profiles](assets/screens/new-cluster.webp)

The control plane of the cluster starts. When it runs, the page of the cluster says `Ready`.

## 2. Connect

The program `fastcluster` gives `kubectl` its credentials. [Install it](releases.md#install-the-program) for Linux, macOS or
Windows, sign it in and add the cluster to your kubeconfig:

```sh
fastcluster login --console https://console.example.com
fastcluster kubeconfig demo
kubectl get nodes
```

- `login` shows a code. Open `https://console.example.com/login`, enter it and choose **Confirm sign-in**. Confirm only a code that
  you asked for yourself. The sign-in lasts 12 hours.
- `kubeconfig` adds the cluster and selects it. The entry holds no secret: `kubectl` runs `fastcluster` for a credential that lasts
  ten minutes, so the program must be in the `PATH`.

You are the administrator of the cluster. **Connect** on its page shows these steps too, with the kubeconfig as a file:

![FastCluster connect dialog: sign in with the program, then use the kubeconfig, which holds no secret](assets/screens/connect.webp)

## 3. Deploy

This is [the example application](https://github.com/frans-hub-io/fastcluster/blob/main/examples/application.yaml), a web server
with a volume and a route:

```yaml
--8<-- "examples/application.yaml"
```

Replace `apps.example.com` with the domain on the page of your cluster, and `demo` when your cluster has another name. The parent of
the route is always `shared` in the namespace `fastcluster`; it stands for the Gateway of the installation, and you do not find it in
your cluster.

```sh
kubectl apply -f application.yaml
kubectl rollout status deploy/web
```

## 4. Open it

The page of the cluster shows the addresses, a minute or two later:

![FastCluster cluster page: health, how to connect, how much of the budget is in use, and when the cluster ends](assets/screens/cluster.webp)

`https://demo.apps.example.com` and `https://web--demo.apps.example.com` answer with "hello from demo". A host name is always the
name of the cluster, or a label, two dashes and that name. If the first page says that no server is available, load it again after a
few seconds.

If something does not start, look at the page: it lists the fields that the host refuses, with what to do about each.
[What is not supported](limits.md) has the whole list.

## 5. Share it with the team

So far only you connect. **Hand over to the team** on the page of the cluster gives it to everybody who may connect in the team. You
keep your access as a member, but you cannot take the cluster back. A colleague then runs the same two commands:

```sh
fastcluster login --console https://console.example.com
fastcluster kubeconfig demo
```

## 6. The end of the cluster

The page says when the cluster ends and why.

| Reason | What helps |
|---|---|
| Nobody uses it | A `kubectl` command, **Keep** on the page, or `fastcluster keep demo` |
| It reaches its greatest age | Nothing. Copy what you need |

The page and the program warn you before the end. Then the cluster goes **with its volumes and all its data**, and its addresses no longer
answer. So keep manifests in Git, and data that you need in a backup outside the cluster.

When you are done earlier, delete it: `fastcluster delete demo`, or **Delete** on its page. The name stays reserved for the last owner
for seven days.

## On the phone

The console works on a phone too, for example to keep a cluster or to see its state.

![FastCluster console on a phone: the list of clusters](assets/screens/clusters-phone.webp){ width="290" }
![FastCluster console on a phone: the page of a cluster](assets/screens/cluster-phone.webp){ width="290" }

Next: [Pipelines and agents](pipelines-and-agents.md).
