# Tested with

The versions that the automated tests of the repository use. Other versions can work; no test says so.

## Host

| Part | Version | What runs on it |
|---|---|---|
| Kubernetes 1.37 | 1.37.0, on kind 0.33.0 with one control plane node and two workers | All tests |
| Kubernetes 1.36 | 1.36.4, on kind | The test of a whole day of use: sign-in, clusters, applications and the end, as a person, a robot and an agent. It runs for every release |
| Cilium | 1.20.5 | All tests on kind |
| Gateway API | 1.7.0, standard channel | The tests of addresses and of the console |
| Gateway | Traefik 3.8.2, chart 43.3.0 | The same |
| Storage | The default class of kind | The tests with volumes |

Cilium is installed for the tests with these settings. The others are its defaults:

```yaml
kubeProxyReplacement: true
ipam: {mode: kubernetes}
policyCIDRMatchMode: [nodes]
envoy: {enabled: false}
hubble: {enabled: false}
operator: {replicas: 1}
```

The nodes of kind run without kube-proxy. `k8sServiceHost` and `k8sServicePort` point to the API server.

## Console

| Part | Version |
|---|---|
| PostgreSQL | 16 in the tests of the server, 18.1 in the end-to-end tests |
| Sign-in | Accounts of the console, and Dex 2.46.1 as an identity provider. Other providers with OIDC are not tested |

## Virtual clusters

| Part | Version |
|---|---|
| Kubernetes | 1.37.4, the only one |
| kine, with SQLite | 0.17.9 |
| CoreDNS | 1.15.0 |

[Conformance](conformance.md) has the result of the upstream Kubernetes tests, which run on demand and on host Kubernetes 1.37.

The workflows with the tests are in
[`.github/workflows`](https://github.com/frans-hub-io/fastcluster/tree/main/.github/workflows), and the versions in
`test/e2e` of the repository.
