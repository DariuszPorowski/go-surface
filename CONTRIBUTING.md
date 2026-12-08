# Contributing

## Development

Install Go 1.26.0 or newer and [Task](https://taskfile.dev). To run all
tests, you also need Node.js 24, Git and network access to GitHub.

```sh
task test   # all tests; the Action tests also need Node.js 24
task check  # needs golangci-lint and govulncheck on PATH
task build  # local binary; needs GoReleaser on PATH
task image  # snapshot archives and container images; needs Docker with buildx
```

### GitHub Action

[action.yml](action.yml) runs [scripts/action.mjs](scripts/action.mjs) through a
SHA-pinned [actions/github-script](https://github.com/actions/github-script),
which provides Node.js and the Actions toolkit (`core`, `exec` and
`getOctokit`), so the Action has no dependencies to install, build or bundle.

Run the [Action tests](tests/action) with `task action:test`. Each test
process fetches the pinned github-script bundle into its own temporary
directory and runs the script with the real toolkit. The tests serve a local
build of `gsfc` through a fake GitHub API and stand in for the attestation
verifier. The Go tests cover the CLI and library, including the Action's
`gsfc github request` and `gsfc github publish` commands.

The script passes `--adapter` to those commands, and `gsfc` refuses an
adapter version other than its own. When you change their flags or the
`GO_SURFACE_INPUT_*` variables, increase `GITHUB_ADAPTER` in
`scripts/action.mjs` and `githubAdapter` in `internal/cmd/github.go`
together.

## Releases

Versions follow semantic versioning. Until v1.0.0, a minor release can change
the CLI, the library API, the JSON report (schema version `0`) and the
compatibility policy (`go-public-source-v0`).

On branch pushes and pull requests, CI runs tests and checks with the Go
toolchain in `go.mod`. The `go` directive there is the oldest Go that
go-surface supports, the previous major release, and `go vet` reports
standard library APIs newer than it. After each major Go release, raise
`minimumGo` in `internal/diff/load.go`, the `go` directive in `go.mod` and the
version in the docs together.

A `vX.Y.Z` tag starts the [release workflow](.github/workflows/release.yml).
It repeats the checks, and [GoReleaser](.goreleaser.yml) builds a snapshot
without write access: archives for Linux, macOS and Windows on amd64 and
arm64, and the [container image](Dockerfile) for Linux on amd64 and arm64.
The workflow runs the amd64 image and installs the archive for each
operating system through the Action. Then GoReleaser builds the release
again, pushes the image to `ghcr.io/dariuszporowski/go-surface` and creates a
draft release. The workflow attests each asset and the image, verifies the
attestations, publishes the draft, and finally runs the published Action and
image.

A tag such as `v0.1.0-rc.1` publishes a prerelease. The Action's default
`version: latest` skips prereleases, and the image gets no `latest` tag.

To build the archives locally without publishing, run `task snapshot`, then
`task release:check` to check the native archive through the Action.
`task image` also builds the image for each platform, tagged
`ghcr.io/dariuszporowski/go-surface:0.0.0-snapshot-amd64` and `-arm64`. The
local check uses a test verifier; the release workflow verifies real GitHub
attestations before publication.

### Publishing a release

Check the visibility of `DariuszPorowski/go-surface` before tagging. The
release workflow requires that repository to be public so users can
download the assets and verify their attestations.

Before the first public release, enable private vulnerability reporting so
the link in [SECURITY.md](SECURITY.md) works. Protect the release branch
and restrict who can create or change `v*` tags.

1. Check that CI passed for the `main` commit that you want to release. CI does
   not build release archives, so also run `task snapshot` and
   `task release:check` on that commit.
2. For the first release, and after changes to the release workflow,
   `.goreleaser.yml`, the `Dockerfile` or the Action, rehearse with a
   prerelease tag first, such as `v0.1.0-rc.1`, and check that every job of
   its release workflow run passes. GitHub creates the container package as
   private, so the first image smoke test fails: make the `go-surface`
   package public in its settings, then re-run the failed jobs.
3. Tag the commit and push the tag:

   ```sh
   git tag -a v0.1.0 -m v0.1.0
   git push origin v0.1.0
   ```

4. Follow the release workflow run, for example with `gh run watch`. When it
   passes, check the release:

   ```sh
   gh release view v0.1.0
   go install github.com/dariuszporowski/go-surface/cmd/gsfc@v0.1.0
   gsfc --version
   docker run --rm ghcr.io/dariuszporowski/go-surface:0.1.0 --version
   ```

Never move or delete a tag after you push it: the Go module proxy and checksum
database may already have recorded it. If a release fails, fix the problem and
release the next version, such as `v0.1.0-rc.2` or `v0.1.1`.

The image tags move as soon as the release job pushes the image, before the
draft is published. If that job fails after the push, for example on a
network error, re-run it: GoReleaser replaces its draft and pushes the image
again.

## Security

Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).
