# Try it on your computer

From nothing to your first virtual cluster in the console, in about ten minutes. You do not need a server, a domain or an identity
provider, only Docker, [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation), [Helm](https://helm.sh/docs/intro/install/)
and [kubectl](https://kubernetes.io/docs/tasks/tools/). On macOS: `brew install kind helm kubectl`, and start Docker.

--8<-- "README.md:try"

## If something does not work

- **It stopped in the middle.** Start `bash try.sh` again: it removes what was left and begins anew.
- **The console does not open.** Ports 8800 and 8801 of your computer must be free, and the window with `bash try.sh` open.
- **A cluster does not become Ready.** Its page says why. Most often Docker has too little memory.

## What next

- [Concepts](concepts.md): what a virtual cluster is and who sees what.
- [Installation](install.md): FastCluster for a team, on your own host cluster.
- [Your first cluster](first-cluster.md): for a developer whose team already has FastCluster.
