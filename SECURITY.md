# Security policy

## Supported versions

Security fixes go into the latest release. Before v1.0.0, getting a fix may
require upgrading to a new minor version.

## Reporting a vulnerability

Report vulnerabilities privately through
[GitHub private vulnerability reporting](https://github.com/dariuszporowski/go-surface/security/advisories/new).
Include the affected version, steps to reproduce the problem and its likely
impact. Keep those details out of public issues. We'll respond as soon as
possible and credit you in the advisory unless you prefer to remain unnamed.

## Verifying a release

Every release asset has a build provenance attestation. Before extracting an
archive, verify it with the GitHub CLI. Run this in the download directory,
with the file name and tag of your download:

```sh
gh attestation verify go-surface_0.1.0_linux_amd64.tar.gz --repo DariuszPorowski/go-surface --signer-workflow DariuszPorowski/go-surface/.github/workflows/release.yml --source-ref refs/tags/v0.1.0 --deny-self-hosted-runners
```

Type the owner as `DariuszPorowski`: `--signer-workflow` is case-sensitive.

Do not use a download that fails verification. The Action runs the same
check on every install, including `install-only`, and also checks the tag's
commit with `--source-digest`.

Container images have the same attestation. Verify an image tag before you
run it:

```sh
gh attestation verify oci://ghcr.io/dariuszporowski/go-surface:0.1.0 --repo DariuszPorowski/go-surface --signer-workflow DariuszPorowski/go-surface/.github/workflows/release.yml --source-ref refs/tags/v0.1.0 --deny-self-hosted-runners
```

The image also carries an SPDX SBOM. Each image's `gsfc` is the binary from
the Linux archive of the same release.

## Security model

See [Security](README.md#security) in the README for isolation limits and
guidance on analyzing untrusted code.
