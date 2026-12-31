# Changelog

All notable changes to FastCluster are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project follows
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

<!-- --8<-- [start:releases] -->
## 0.1.0 (unreleased)

The first release. It is in development: there are no published images, no chart and no program to download yet.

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
