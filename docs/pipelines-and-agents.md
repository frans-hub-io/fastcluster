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

The pipeline needs the programs `fastcluster` and `kubectl` and two variables. It does not run `login`. Set `FC_CONSOLE` to
`https://console.example.com` and `FC_TOKEN` to the token from the secret store. Then:

```sh
set -eu
fastcluster create shop-ci --team payments --profile pipeline --reuse
trap 'fastcluster delete shop-ci --yes --wait || [ $? -eq 5 ]' EXIT
trap 'exit 1' INT TERM

fastcluster kubeconfig shop-ci --wait
timeout 120 sh -c 'until kubectl get --raw /readyz; do sleep 2; done'
kubectl apply -f application.yaml
kubectl rollout status deploy/web --timeout=180s
curl --fail --retry 30 --retry-delay 2 --retry-all-errors https://web--shop-ci.apps.example.com
```

- **It can run again.** With `--reuse` a cluster that a cancelled run left is taken when it has the same profile and team; if
  not, the command says what differs. While an old cluster is still being deleted, `--reuse` first waits until it is gone.
- **It takes no cluster that is of no use.** `--reuse` ends with exit code 7, and says what to do, when the cluster is `Blocked` or
  paused, or ends in less than an hour (for a cluster that lives less than two hours, half of its life). When it ends only because
  nobody uses it, five minutes are enough, because the first `kubectl` command moves that end.
- **It cleans up.** The first `trap` runs the deletion at the end, also after a failure or when the cluster does not become ready,
  and the pipeline keeps the exit code of the failure. Exit code 5 means that there is no cluster to delete. The second one makes a
  cancelled run clean up too. Both come after `create`, so a run deletes nothing when it did not get the cluster. A run that is
  killed at once (`SIGKILL`) cleans nothing up; if your pipeline system has steps that run in any case, put the deletion there, only
  for runs whose `create` succeeded.
- **It starts clean only after a cleanup.** A cluster that is used again still has what the last run deployed. If that matters, run
  `fastcluster delete shop-ci --yes --wait || [ $? -eq 5 ]` before `create` too.
- **One run at a time for each name.** Two runs with the same name share one cluster, and the first to end deletes it. Let your
  pipeline system run them one after the other, or give each of a few parallel runs its own name.
- New addresses, of the cluster and of the application, can need a moment, so the recipe repeats the first request to each.
- `fastcluster get shop-ci --output json` has the phase, the end and the addresses for a script, for example
  `jq -r .applications.domain`.
- The cluster belongs to the robot. The members of the team can connect to it as well, for example to look at a failure.
- Use the same few names again and again. The name of a deleted cluster stays reserved for the robot for seven days, and one robot
  holds at most 200 of them, see [limits](limits.md#for-pipelines).
- The [exit codes](console.md#the-program-fastcluster) tell apart what to do: sign in, ask for a right, try again later (6), or
  make room or choose another name (7).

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

When the console refuses something, the answer of the tool has `isError` and, as `structuredContent` and as text, the same
`code`, `message` and `details` as the REST API, for example `limit_exceeded` with the limit and what is used, or `name_taken`
with the time from which the name is free. Only a call that fits no tool or has wrong arguments is an error of the protocol.

No tool returns a credential or runs a command. Text that comes from inside a cluster, the addresses included, is marked as
`untrusted`. [Console, REST and MCP](console.md#6-mcp) lists every tool and the permission that it needs.

## When a token ends

- At its expiry date, or when somebody revokes it on the page **Tokens** or **Robots**. That works at the next request.
- When an administrator ends the access of the person who made it. For a robot that includes the tokens that this person made, so its
  pipelines need new ones; the robot and its clusters stay.
- 72 hours after the identity provider has refused the person who made a token for a robot, unless the person signs in again before.
- At once when the local account of that person is disabled or deleted.
- A token of a person also pauses when the identity provider no longer confirms the person, until the next sign-in in the browser.
