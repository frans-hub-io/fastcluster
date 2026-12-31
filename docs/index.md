---
hide:
  - navigation
---

<div class="fc-hero" markdown>

# FastCluster documentation

FastCluster gives each developer a Kubernetes cluster of their own inside a shared host cluster, with a fixed resource budget. The
developer is `cluster-admin` in the virtual cluster and has no rights on the host. People create clusters in a console, pipelines with
a token, agents over MCP. FastCluster is open source (Apache-2.0) and in development: there is no release yet, and you build the
images yourself.

<div class="fc-hero__actions" markdown>
[Get started :material-arrow-right:](first-cluster.md){ .md-button .md-button--primary }
[Concepts](concepts.md){ .md-button }
[Reference](console.md){ .md-button }
</div>

</div>

![FastCluster console: the clusters of a developer and of the team, with state, owner, budget, use and end](assets/screens/clusters.webp)

## Why FastCluster

<div class="grid cards fc-cards" markdown>

-   :material-kubernetes:{ .fc-card__icon } **A whole cluster**

    Pods, Services, volumes, custom resources, webhooks and operators, with a control plane of its own. Ready in about a minute, and
    `kubectl` works as with any cluster.

-   :material-gauge:{ .fc-card__icon } **A fixed budget**

    CPU, memory, storage and Pods for each cluster, and limits for each person and team. The administrator prepares profiles, and
    people choose one.

-   :material-web:{ .fc-card__icon } **Addresses for applications**

    An `HTTPRoute` gives an application a web address on the Gateway of the host, where the profile allows it.

-   :material-account-group-outline:{ .fc-card__icon } **Teams, robots and agents**

    A cluster belongs to a person, a team or a robot. Pipelines and agents use tokens with chosen permissions; an MCP server is built
    in.

-   :material-key-outline:{ .fc-card__icon } **Short credentials**

    The kubeconfig holds no secret. `kubectl` gets a credential for one cluster and ten minutes, after a sign-in with your identity
    provider.

-   :material-timer-sand:{ .fc-card__icon } **Clusters that end**

    A cluster ends at its greatest age or when nobody uses it, after warnings. Forgotten clusters do not fill the host.

</div>

## For developers

<div class="grid cards fc-cards" markdown>

-   :material-rocket-launch-outline:{ .fc-card__icon } **[First cluster](first-cluster.md)**

    Create a cluster, deploy an application, open it and share it with the team.

-   :material-robot-outline:{ .fc-card__icon } **[Pipelines and agents](pipelines-and-agents.md)**

    Tokens of robots for pipelines, and the MCP server for agents.

-   :material-cancel:{ .fc-card__icon } **[What is not supported](limits.md)**

    What a virtual cluster does not do, and what to use instead.

</div>

## For administrators

<div class="grid cards fc-cards" markdown>

-   :material-ship-wheel:{ .fc-card__icon } **[Installation](install.md)**

    From an empty host cluster to the first virtual one.

-   :material-server-outline:{ .fc-card__icon } **[Host requirements](host-requirements.md)**

    What the host must provide, with a check for each point.

-   :material-update:{ .fc-card__icon } **[Operation](operations.md)**

    Upgrades, backup, paused clusters and people who leave.

-   :material-tune-variant:{ .fc-card__icon } **[Settings of the console](console-settings.md)**

    Access, profiles, limits, tokens and notifications.

</div>

## Reference

<div class="grid cards fc-cards" markdown>

-   :material-monitor-dashboard:{ .fc-card__icon } **[Console, REST and MCP](console.md)**

    Permissions, lifetimes, the program `fastcluster`, routes and tools.

-   :material-check-decagram-outline:{ .fc-card__icon } **[Conformance](conformance.md)**

    The result of the upstream Kubernetes tests, with every known failure.

-   :material-sitemap-outline:{ .fc-card__icon } **[Design](design.md)**

    How the parts work and why.

</div>

## Conventions in these pages

- The first release will be 0.1.0; see the [release notes](release-notes.md). Until then the commands use images that you build and
  push to a registry of your own, here `registry.example.com`.
- Examples use the console `https://console.example.com`, `api.example.com` for the addresses of clusters and `apps.example.com` for
  applications. The program `fastcluster` reads `FC_CONSOLE` and `FC_TOKEN`.
- Example addresses are `198.51.100.0/24` and `203.0.113.0/24`; `10.244.0.0/16` stands for the Pod range of the host.
- Contact: [info@franshub.io](mailto:info@franshub.io). To report a vulnerability, see the
  [security policy](https://github.com/frans-hub-io/fastcluster/blob/main/SECURITY.md).
