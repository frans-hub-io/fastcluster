# Conformance

The upstream Kubernetes conformance tests show what a virtual cluster supports. A virtual cluster is not a certified Kubernetes
distribution: it leaves out what belongs to the nodes of the host, so some tests fail by design.

## How the tests run

`test/conformance/run.sh` makes one virtual cluster with a large budget and Pod Security `baseline`. It runs the image
`registry.k8s.io/conformance:v1.37.4`, the version of the virtual API server, as a Pod on the host with the kubeconfig of the
virtual cluster. Every test with the mark `[Conformance]` runs, none is left out:

| Run | Tests |
|---|---|
| `parallel` | 432 without the mark `[Serial]`, six at a time |
| `serial` | 29 with it, and the test that makes 200 Services at once, one after the other |

To repeat it on a local kind cluster:

```sh
make image
test/e2e/setup.sh
test/conformance/run.sh parallel results
```

The script writes the JUnit report and the log into the directory and compares the result with
[the list of known failures](../test/conformance/known.txt), which has their reasons. It fails when another
test fails. In GitHub Actions the workflow `conformance` runs it for a pull request that gets the label `conformance`; it takes about
an hour and is not part of every push.

## Result

Kubernetes v1.37.4, on kind with Cilium in GitHub Actions, 2026-12-31:

| Run | Ran | Passed | Failed |
|---|---|---|---|
| `parallel` | 433 | 376 | 57 |
| `serial` | 29 | 19 | 10 |

The test that makes 200 Services at once ran in `parallel` then, so that run has 433 tests there, one more than the table above.
Of the 67 failures 66 are in the list of known ones. The other one, "should be able to convert a non homogeneous list of
CRs", could not create its Service, because the cluster had reached its limit of 200 Services at that moment: six tests share one
virtual cluster. It passed in the run before. The test that makes 200 Services at once now runs in
`serial`. Two tests of the list passed this time.

The host of these runs has Kubernetes 1.37. A later run on the same day, `parallel` and `serial`, had no failure outside the list.

## What is not supported

| What the tests expect otherwise | Tests |
|---|---|
| A Pod with seLinuxOptions is refused | 19 |
| Projected volumes of the types clusterTrustBundle and podCertificate are refused | 13 |
| Privileged containers are refused | 2 |
| The network and the ports of the node belong to the host: hostNetwork, hostPort and a nodeName of the developer are refused | 6 |
| A Service of the type NodePort gets no port on the nodes | 4 |
| Runtime classes belong to the host | 2 |
| Nodes are a view of the host: a node that the developer creates is removed | 1 |
| The resources of a running Pod cannot change | 3 |
| A Secret or ConfigMap that is deleted stays in the volumes of running Pods | 4 |
| /etc/hosts has no full name of a Pod with a subdomain; DNS has it | 1 |
| The token of a Pod does not name its node | 1 |
| A Service goes a moment after the request to delete it, when its address on the host is free | 1 |
| The scheduler and the nodes are those of the host: labels, taints and resources that a developer gives a node have no effect | 7 |
| Does not find the cluster at rest after the failed tests of scheduling before it | 2 |
| Passes or fails from run to run | 2 |

The other tests pass. They cover workloads, Services with cluster addresses, DNS, volumes, custom resources, admission
webhooks, aggregated API servers, RBAC, quotas, logs, exec and port-forward.

The cluster of the tests has Pod Security `baseline`. With `restricted`, more Pods are refused.
What the design leaves out and these tests do not cover is in [the list of limits](limits.md).
