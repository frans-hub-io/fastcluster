# Pipelines and agents

A pipeline or an agent works with a token in place of a sign-in. Two kinds of token exist:

| | Token of a robot | Token of a person |
|---|---|---|
| For | Pipelines, and agents of a team | An agent that works for you |
| Made by | A lead of the team or an administrator, page **Robots** | You, page **Tokens** |
| Reaches | The clusters of that robot, nothing else | Your clusters and those of your teams, with the permissions that you choose |
| When the person leaves | Goes on, unless its creator is the one whose access ends | Ends |

The value starts with `fc_` and is shown once. Put it into the secret store of your pipeline.

## A pipeline

A lead of the team chooses **Create robot** on the page **Robots**, then **Create token** with these permissions:
`clusters:read`, `clusters:create`, `clusters:connect` and `clusters:delete`. A lead can give only permissions that they have in the
team themselves, so to give `create` and `connect` they need the role `developer` in it too.

![FastCluster robots: a robot of a team with its cluster and its token](assets/screens/robots.webp)

The pipeline needs the programs `fastcluster` and `kubectl` and two variables. It does not run `login`.

```sh
export FC_CONSOLE=https://console.example.com
export FC_TOKEN=...                # from the secret store

fastcluster create shop-ci --team payments --profile pipeline --wait
fastcluster kubeconfig shop-ci
kubectl apply -f application.yaml
kubectl rollout status deploy/web --timeout=180s
curl --fail https://web--shop-ci.apps.example.com
fastcluster delete shop-ci --yes
```

- A new address can need a moment, so let the pipeline repeat the first request.
- The cluster belongs to the robot. The members of the team can connect to it as well, for example to look at a failure.
- Use the same few names again and again. The name of a deleted cluster stays reserved for the robot for seven days, and one robot
  holds at most 200 of them, see [limits](limits.md#for-pipelines).
- The [exit codes](console.md#the-program-fastcluster) say whether to sign in, to ask for a right or to try again.

## An agent over MCP

The console has an MCP server at `/mcp`, with Streamable HTTP and the same tokens. Choose **Create token** on the page **Tokens** with
`clusters:read`, `clusters:create`, `clusters:update` and `clusters:connect`. `clusters:connect` is not selected by default, and only an
agent that has to delete clusters needs `clusters:delete`. The page also shows the configuration for the MCP client:

=== "mcpServers"

    ```json
    {
      "mcpServers": {
        "fastcluster": {
          "type": "http",
          "url": "https://console.example.com/mcp",
          "headers": {
            "Authorization": "Bearer <your token>"
          }
        }
      }
    }
    ```

=== "VS Code"

    ```json
    {
      "servers": {
        "fastcluster": {
          "type": "http",
          "url": "https://console.example.com/mcp",
          "headers": {
            "Authorization": "Bearer <your token>"
          }
        }
      }
    }
    ```

What an agent does from the task to the result:

| Step | Tool |
|---|---|
| See what it may create | `list_profiles` |
| Create a cluster | `create_cluster` with `name`, `profile` and `team` |
| Wait until the phase is `Ready` | `get_cluster` |
| Take the kubeconfig, which holds no secret | `get_kubeconfig` |
| Deploy and look, with `kubectl` and that kubeconfig | None: `kubectl` runs `fastcluster`, which needs `FC_CONSOLE` and `FC_TOKEN` |
| Read the address of the application | `get_cluster` |
| Give the cluster to the team | `hand_over_cluster` with the name again as `confirm` |

No tool returns a credential or runs a command. Text that comes from inside a cluster, the addresses included, is marked as
`untrusted`. [Console, REST and MCP](console.md#6-mcp) lists every tool and the permission that it needs.

## When a token ends

- At its expiry date, or when somebody revokes it on the page **Tokens** or **Robots**. That works at the next request.
- When an administrator ends the access of the person who made it. For a robot that includes the tokens that this person made, so its
  pipelines need new ones; the robot and its clusters stay.
- A token of a person also pauses when the identity provider no longer confirms the person, until the next sign-in in the browser.
