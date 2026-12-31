# Versions and support

## Releases

FastCluster follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html). A release has the chart, the images and the program
with one version number, see [releases](releases.md). The [release notes](release-notes.md) say what changed.

**Fixes go into the latest release.** Older releases get none, so upgrade to get a fix.

## The API

The API is `fastcluster.franshub.io/v1beta1`. It can still change before 1.0. When a release needs you to change objects or values,
its release notes or [operation](operations.md#upgrade) say what to do.

## Upgrades

[Operation](operations.md#upgrade) has the steps. Rehearse an upgrade on an installation for tests before the one that people work
with. Go back to an older version only when its notes say that it can read what the newer one has written.

## Program and console

The tests run the program and the console of the same release. Keep them on the same version.

## Kubernetes

| | Versions |
|---|---|
| Host | 1.36 and 1.37, see [tested with](tested.md) for what runs on each |
| Virtual clusters | 1.37 |

The chart also installs on a newer host minor. A minor is supported when it is listed here, after the tests have run on it.

## Help

- Questions and bugs: [issues on GitHub](https://github.com/frans-hub-io/fastcluster/issues).
- Vulnerabilities: the [security policy](https://github.com/frans-hub-io/fastcluster/blob/main/SECURITY.md), not a public issue.
- Contact: [info@franshub.io](mailto:info@franshub.io).
