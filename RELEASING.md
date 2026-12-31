# Releasing FastCluster

For maintainers. What a release contains and how to check it is in [docs/releases.md](docs/releases.md).

## 1. Prepare

1. Write the new version into every file:

   ```sh
   python3 .github/scripts/release.py bump 0.2.0
   ```

   It changes the chart, the console, the program, the interface, the OpenAPI document and the commands in the guides, adds a section
   to `CHANGELOG.md`, and sets the release that `test/e2e/upgrade.sh` starts from. It prints the lines that still name the version
   before. Read them: some are history, some are sentences about the newest release that you have to write again.
2. Write the section in `CHANGELOG.md`. It becomes the notes on GitHub. Say when every control plane restarts, and what an administrator
   has to do before the upgrade.
3. `python3 .github/scripts/release.py check` finds a file with another version. CI runs it too.
4. Test the upgrade from the last release on a machine with Docker, kind, helm and jq:

   ```sh
   make e2e-upgrade
   ```

   `FROM=<version> make e2e-upgrade` starts from another release. It makes a kind cluster of its own and deletes it after a success; after a
   failure the cluster stays for a look. CI runs the same test in the job `upgrade`. The label `upgrade-break` on a
   pull request runs it once more and replaces a Pod during the upgrade: that run has to fail.
5. Merge when `ci passed`, `day passed` and `package passed` are green. The label `host-1.36` on the pull request runs the day on the
   older host, and the label `conformance` runs the tests of Kubernetes, which take hours.

## 2. A candidate

```sh
git tag v0.2.0-rc.1 && git push origin v0.2.0-rc.1
```

The tag has to be on `main`. The release workflow runs all tests, publishes the images, the program and the chart under the version of
the candidate, follows the installation guide with them, and makes a pre-release. It does not move `latest`. Try the upgrade of an
installation that people use before you go on.

A new package on GitHub is private at first. Then the job "the guide on kind with what is published" fails and names it. Make it
public in the settings of the package, and run the failed jobs again.

## 3. The release

1. Replace `(unreleased)` in `CHANGELOG.md` with the date and merge it.
2. Tag that commit `v0.2.0` and push the tag.
3. Check the release as a stranger does, with [the commands of the guide](docs/releases.md#check-the-signatures).
4. Run the workflow `docs` on `main`. The site has no versions, so it shows the newest state of `docs/`.

## When it fails

- Every tag builds everything again. The files of a release come from the same commit as those of its candidate, but they are not the
  same bytes.
- A published version is never written again. The scripts refuse to publish different content under a version that exists. After a
  failure of the network run the failed jobs again; after a failure of the code the version is used up. Correct it and release the next
  number.
