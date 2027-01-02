---
hide:
  - navigation
---

<div class="fc-hero" markdown>

# FastCluster documentation

**A Kubernetes cluster for each developer, inside the one you already have.** Anna needs a place to try a new operator. She opens a web page,
chooses **New cluster**, and about a minute later is the administrator of her own cluster. Whatever she breaks there, nobody else notices, and the
cluster is deleted by itself when she no longer uses it. FastCluster is open source (Apache-2.0). Version 0.1.2 is the
newest release, see [what changed](release-notes.md).

<div class="fc-hero__actions" markdown>
[Try it on your computer :material-arrow-right:](try.md){ .md-button .md-button--primary }
[Install for a team](install.md){ .md-button }
[What is it?](concepts.md){ .md-button }
</div>

</div>

![FastCluster console: the clusters of a developer and of the team, with state, owner, budget, use and end](assets/screens/clusters.webp)

## Why FastCluster

<div class="grid cards fc-cards" markdown>

-   :material-kubernetes:{ .fc-card__icon } **A whole cluster**

    Pods, Services, volumes, custom resources, webhooks and operators, with a control plane of its own, and `kubectl` works as with any
    cluster.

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

-   :material-stethoscope:{ .fc-card__icon } **[Conditions](conditions.md)**

    What a cluster says about itself, what to do and who acts.

-   :material-ruler-square:{ .fc-card__icon } **[Sizing](sizing.md)**

    What clusters request outside their budgets, and volumes per node.

-   :material-list-status:{ .fc-card__icon } **[Tested with](tested.md)** and **[versions](versions.md)**

    What the tests run on, and which versions get fixes.

-   :material-code-braces:{ .fc-card__icon } **[Chart values](values.md)**

    Every value of the Helm chart with its default.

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

- The commands are for version 0.1.2; see the [release notes](release-notes.md). [Releases](releases.md) says where the images, the
  chart and the program are and how to check their signatures.
- Examples use the console `https://console.example.com`, `api.example.com` for the addresses of clusters and `apps.example.com` for
  applications. The program `fastcluster` reads `FC_CONSOLE` and `FC_TOKEN`.
- Example addresses are `198.51.100.0/24` and `203.0.113.0/24`; `10.244.0.0/16` stands for the Pod range of the host.
- Contact: [info@franshub.io](mailto:info@franshub.io). To report a vulnerability, see the
  [security policy](https://github.com/frans-hub-io/fastcluster/blob/main/SECURITY.md).
