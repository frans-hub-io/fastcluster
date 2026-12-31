# Concepts

--8<-- "README.md:how"

## Words

| Word | Meaning |
|---|---|
| **Host** | The Kubernetes cluster of the administrator. It runs the Pods of every virtual cluster |
| **Virtual cluster** | A Kubernetes API of its own on the host. Everybody who may connect is its administrator |
| **Budget** | CPU, memory, storage and Pods that a cluster has at most. It is reserved from the limit of the owner or the team |
| **Profile** | A choice that the administrator prepares: budget, lifetime, storage classes, network. People choose a profile, not numbers |
| **Owner** | A person, a team or a robot. A cluster of a person is for that person; one of a team or a robot is for the team too |
| **Team** | A group of people that the administrator names in the access settings, usually from the identity provider |
| **Robot** | An identity of a team for a pipeline or an agent. It has tokens and never signs in |
| **End** | Every cluster of the console ends, at its greatest age or earlier when nobody uses it. Its data goes with it |

[Console, REST and MCP](console.md#3-who-may-do-what) has the rules for owners, teams, robots and lifetimes.
[Design](design.md) says how the parts work and why.
