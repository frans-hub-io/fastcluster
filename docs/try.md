# Try it on your computer

In ten minutes you have FastCluster on your computer, create a virtual cluster with a few clicks and start an application in it. You do
not need a server, a domain or an account anywhere.

Install these four programs first: Docker, [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation) (runs Kubernetes in Docker),
[Helm](https://helm.sh/docs/intro/install/) and [kubectl](https://kubernetes.io/docs/tasks/tools/). On macOS: `brew install kind helm kubectl`,
and start Docker.

--8<-- "README.md:try"

## If something does not work

- **It stopped in the middle.** Start `bash try.sh` again: it removes what was left and begins anew.
- **The console does not open.** Ports 8800 and 8801 of your computer must be free, and the window with `bash try.sh` open.
- **A cluster does not become Ready.** Its page says why. Most often Docker has too little memory.

## What next

- [What is FastCluster](concepts.md): the idea, with an example, and the words that you will meet.
- [Installation](install.md): FastCluster for a team, on your own host cluster.
- [Your first cluster](first-cluster.md): for a developer whose team already has FastCluster.
