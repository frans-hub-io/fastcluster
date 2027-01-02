# What is FastCluster

## The problem

Three developers share one Kubernetes cluster. Anna wants to try a new version of a database operator. It brings its own resource types, and
those exist once for the whole cluster, so her test breaks the work of Ben. Chris runs a load test and takes all the memory. Nobody
may be an administrator, because one wrong command would hit everybody.

The usual ways out have a price:

| Way | What is wrong with it |
|---|---|
| A namespace for each developer | No rights to install operators, resource types or anything else that is there once per cluster |
| A real cluster for each developer | Money and minutes for every one, and somebody has to look after all of them |
| One test cluster for everybody | One person breaks it, all wait |

## What FastCluster does

Anna opens a web page, chooses **New cluster**, and about a minute later has a Kubernetes cluster that is only hers. In it she is the administrator: she
can install operators, create namespaces and delete everything. Ben and Chris have their own and notice nothing.

These clusters are not new machines. They live inside one Kubernetes cluster that you already have:

```text
+----------------------------------+
| YOUR KUBERNETES CLUSTER (host)   |
|                                  |
| +------------------------------+ |
| | cluster "anna"               | |
| | Anna decides, 4 CPU, 8 GiB   | |
| +------------------------------+ |
| +------------------------------+ |
| | cluster "ben"                | |
| | Ben decides, 2 CPU, 4 GiB    | |
| +------------------------------+ |
| +------------------------------+ |
| | cluster "ci"                 | |
| | for a pipeline, 2 CPU        | |
| +------------------------------+ |
|                                  |
| The same machines run them all   |
+----------------------------------+
```

- **Each cluster has a fixed size.** The load test of Chris can use up his own cluster, not the one of Anna.
- **Each cluster ends by itself**, for example after a day without use. Nobody has to clean up.
- **`kubectl`, Helm and your other tools work as always.** They see an ordinary cluster.

## When to use it

- A developer needs a place to try things without asking anybody.
- Every pull request gets a clean cluster for its tests, which is gone afterwards.
- An AI agent should work with Kubernetes, but not with yours.
- A course needs twenty equal clusters for one day.

It is made for development and tests, not for production: all clusters share the machines of the host.

**See it yourself:** [Try it on your computer](try.md), about ten minutes.

## Words that you will meet

| Word | Meaning | In the example |
|---|---|---|
| **Host** | The Kubernetes cluster that you already have | The big box |
| **Virtual cluster** | A cluster inside the host | `anna`, `ben`, `ci` |
| **Budget** | The most that a cluster can use | 4 CPU, 8 GiB |
| **Profile** | A size prepared by the administrator. People choose it from a list | `small`, `large` |
| **Owner** | Whose cluster it is: a person, a team or a robot | Anna |
| **Team** | Several people who share clusters | `payments` |
| **Robot** | An account for a pipeline or an agent. It uses a token and has no password | `ci` |
| **End** | When the cluster is deleted, with everything in it | In 22 hours if unused |

## What happens inside

You do not need this to use FastCluster. It helps when you look after the host.

--8<-- "README.md:how"

[Console, REST and MCP](console.md#3-who-may-do-what) has the rules for owners, teams, robots and lifetimes.
[Design](design.md) says how the parts work and why.
