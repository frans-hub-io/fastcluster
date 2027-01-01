# Releases and verification

Every release is built from a tag `vX.Y.Z` on `main` by the
[release workflow](https://github.com/frans-hub-io/fastcluster/blob/main/.github/workflows/release.yml). Before it publishes, it
runs on the same commit the unit and integration tests, the end-to-end tests on host Kubernetes 1.37, the test of a whole day of
use on 1.37 and 1.36, and the build and check of the packages. The upstream [conformance tests](conformance.md) run separately. Then the workflow follows the [installation guide](install.md) on a new cluster with what it has published. Release
candidates, `vX.Y.Z-rc.N`, go the same way and are marked as pre-releases.

## What a release has

| Artifact | Where |
|---|---|
| Helm chart | `oci://ghcr.io/frans-hub-io/charts/fastcluster` |
| Operator and syncer, for linux/amd64 and linux/arm64 | `docker.io/franshub/fastcluster`, the same at `ghcr.io/frans-hub-io/fastcluster` |
| Console, for linux/amd64 and linux/arm64 | `docker.io/franshub/fastcluster-console`, the same at `ghcr.io/frans-hub-io/fastcluster-console` |
| The program `fastcluster`, SBOMs, checksums, licences of third parties | [GitHub releases](https://github.com/frans-hub-io/fastcluster/releases) |

The tag of a version never changes. `latest` and the minor version, such as `0.1`, move with each release, but not with a candidate. The
chart names every image by its digest, also those of Kubernetes, CoreDNS and kine.

## Install the program

With [Homebrew](https://brew.sh) on macOS or Linux:

```sh
brew install frans-hub-io/tap/fastcluster
```

`brew upgrade fastcluster` brings a newer release. The [tap](https://github.com/frans-hub-io/homebrew-tap) looks for one every day.

### Without Homebrew

Take the archive for your computer from the [release](https://github.com/frans-hub-io/fastcluster/releases/latest):

| Computer | Archive |
|---|---|
| Linux, x86-64 or ARM | `fastcluster_0.1.2_linux_amd64.tar.gz`, `fastcluster_0.1.2_linux_arm64.tar.gz` |
| Mac with Apple silicon or Intel | `fastcluster_0.1.2_darwin_arm64.tar.gz`, `fastcluster_0.1.2_darwin_amd64.tar.gz` |
| Windows, x86-64 | `fastcluster_0.1.2_windows_amd64.zip` |

On Linux and macOS, with the name of your archive:

```sh
VERSION=0.1.2
ARCHIVE=fastcluster_${VERSION}_linux_amd64.tar.gz
curl -fLO "https://github.com/frans-hub-io/fastcluster/releases/download/v$VERSION/$ARCHIVE"
curl -fLO "https://github.com/frans-hub-io/fastcluster/releases/download/v$VERSION/SHA256SUMS"
grep " $ARCHIVE\$" SHA256SUMS | shasum -a 256 -c
tar -xzf "$ARCHIVE" fastcluster
sudo install -m 0755 fastcluster /usr/local/bin/fastcluster
fastcluster version
```

`fastcluster version` prints the version and the commit. The program must be in the `PATH`, because `kubectl` runs it.

### macOS and Windows warn about the program

The programs have no certificate of Apple or Microsoft. Check the signature of the release instead, as described below, and then
let your system run the program:

- **macOS** blocks a program that a browser has downloaded: "Apple could not verify". A download with `curl`, as above, is not
  blocked. For one from a browser remove the mark: `xattr -d com.apple.quarantine fastcluster`.
- **Windows** can show "Windows protected your PC". In PowerShell check the archive, remove the mark from it, and unpack it into a
  directory in your `Path`:

    ```powershell
    Get-FileHash fastcluster_0.1.2_windows_amd64.zip   # the same as in SHA256SUMS
    Unblock-File fastcluster_0.1.2_windows_amd64.zip
    Expand-Archive fastcluster_0.1.2_windows_amd64.zip -DestinationPath "$HOME\bin"
    ```

On a computer that your company manages, its rules can still refuse a program without such a certificate. Ask your administrator
then, or build it with Rust 1.99 from a clone of the repository: `cargo install --locked --path console/cli`.

## Check the signatures

The images, the chart and `SHA256SUMS` are signed with [Sigstore](https://www.sigstore.dev/). The signature names the workflow and
the tag. You need [cosign](https://docs.sigstore.dev/cosign/) 3:

```sh
VERSION=0.1.2
IDENTITY="https://github.com/frans-hub-io/fastcluster/.github/workflows/release.yml@refs/tags/v$VERSION"
ISSUER=https://token.actions.githubusercontent.com

for artifact in ghcr.io/frans-hub-io/charts/fastcluster docker.io/franshub/fastcluster docker.io/franshub/fastcluster-console; do
  cosign verify --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" "$artifact:$VERSION"
done
```

For the files of a release, download `SHA256SUMS` and `SHA256SUMS.sigstore.json` with them:

```sh
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity "$IDENTITY" --certificate-oidc-issuer "$ISSUER" SHA256SUMS
shasum -a 256 --ignore-missing -c SHA256SUMS
```

The images are pinned in the values of the chart, so a chart with a good signature names the images that belong to it.

## SBOMs and provenance

Every image has SBOMs in SPDX and CycloneDX for each architecture as attestations, and the release has the same files and one for the
source. The images, the chart and the files have a provenance of the build. The [GitHub CLI](https://cli.github.com/) checks it:

```sh
gh attestation verify oci://docker.io/franshub/fastcluster:$VERSION --repo frans-hub-io/fastcluster
gh attestation verify oci://ghcr.io/frans-hub-io/charts/fastcluster:$VERSION --repo frans-hub-io/fastcluster
gh attestation verify fastcluster_${VERSION}_linux_amd64.tar.gz --repo frans-hub-io/fastcluster
```
