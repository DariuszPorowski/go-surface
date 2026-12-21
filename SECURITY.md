# Security policy

## Supported versions

Security fixes go into the latest release. Before v1.0.0, you may need
to upgrade to a new minor version to get a fix.

## Reporting a vulnerability

[Report vulnerabilities privately on GitHub](https://github.com/dariuszporowski/go-surface/security/advisories/new).
Include the affected version, steps to reproduce the problem and its likely
impact. Keep those details out of public issues.

We'll respond as soon as possible and credit you in the advisory unless
you prefer to remain unnamed.

## Verifying a release

Every release asset has a build provenance attestation. Before extracting
an archive, verify it with the GitHub CLI. In your download directory,
run this command with your archive's file name and release tag:

```sh
gh attestation verify gsfc_linux_amd64.tar.gz --repo DariuszPorowski/go-surface --signer-workflow DariuszPorowski/go-surface/.github/workflows/release.yml --source-ref refs/tags/v0.2.0 --deny-self-hosted-runners
```

Use `DariuszPorowski` exactly as shown. `--signer-workflow` is case-sensitive.

Do not use a download that fails verification. The Action runs the same
check on every install, including `install-only`, and also checks the tag's
commit with `--source-digest`.

Container images have the same attestation. Verify the tag before running
the image:

```sh
gh attestation verify oci://ghcr.io/dariuszporowski/go-surface:0.2.0 --repo DariuszPorowski/go-surface --signer-workflow DariuszPorowski/go-surface/.github/workflows/release.yml --source-ref refs/tags/v0.2.0 --deny-self-hosted-runners
```

Each image includes an SPDX software bill of materials and the same `gsfc`
binary as the release's Linux archive.

## Security model

See the [isolation limits and precautions for untrusted code](README.md#security).
