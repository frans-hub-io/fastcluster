# Sizing

What the parts of FastCluster ask the host for, outside the budgets of the clusters. The numbers are the **requests and limits in
the code**, added up. They are not a measurement: how much a cluster uses depends on what runs in it.

## One cluster

The control plane of a cluster is in the namespace `vc-<name>-system`.

| Pod | Count | CPU request | Memory request | CPU limit | Memory limit |
|---|---|---|---|---|---|
| `apiserver`: kube-apiserver and kine | 1 | 150m | 448Mi | 3 | 2048Mi |
| `controller-manager` | 1 | 50m | 96Mi | 1 | 512Mi |
| `syncer` | 1 | 50m | 96Mi | 1 | 512Mi |
| `coredns` | 2 | 2 × 25m | 2 × 32Mi | 2 × 500m | 2 × 170Mi |
| **Together** | **5** | **300m** | **704Mi** | **6** | **3412Mi** |

It also has one volume of 5 GiB for its database, or the size in `spec.controlPlane.storage`, and two namespaces.

The Pods of developers are in `vc-<name>` and count against the budget of the cluster.

## Many clusters

With the default volume, and before the first Pod of a developer:

| Clusters | Pods | CPU requested | Memory requested | Database volumes | Namespaces |
|---|---|---|---|---|---|
| 10 | 50 | 3 | 6.9 GiB | 50 GiB | 20 |
| 50 | 250 | 15 | 34.4 GiB | 250 GiB | 100 |
| 100 | 500 | 30 | 68.8 GiB | 500 GiB | 200 |
| 200 | 1000 | 60 | 137.5 GiB | 1000 GiB | 400 |

The tables say what the scheduler reserves. No test runs this many clusters on one host, so add clusters in steps and watch the host.

## Once for the installation

| Part | For each replica: request | Memory limit |
|---|---|---|
| Operator, value `resources` | 50m CPU, 64Mi | 256Mi |
| Console, value `console.resources` | 25m CPU, 64Mi | 320Mi |

PostgreSQL, the identity provider if you use one, and the Gateway are yours and come on top.

## Volumes per node

Each cluster has one database volume, attached to the node that runs its API server. Volumes of developers are attached to the
nodes of their Pods. Storage drivers, those of cloud providers above all, allow only a certain number of volumes on a node, and
this number can fill a node before CPU or memory does. See what your nodes allow:

```sh
kubectl get csinode -o custom-columns='NODE:.metadata.name,DRIVERS:.spec.drivers[*].name,VOLUMES:.spec.drivers[*].allocatable.count'
```

## What else grows with clusters

- Objects in the database of the host and identities of the network plugin: see [capacity](host-requirements.md#capacity) and
  [network](host-requirements.md#network).
- Updates: at most `maxConcurrentUpdates` control planes are replaced at the same time.
