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

[action.yml](action.yml) runs [action/index.mjs](action/index.mjs) with
[actions/github-script](https://github.com/actions/github-script), pinned
to a commit SHA. It supplies Node.js and the Actions toolkit (`core`, `exec`
and `getOctokit`). You don't need to install, build or bundle dependencies
for the Action.

Run the [Action tests](tests/action) with `task action:test`. Each test
process fetches the pinned github-script bundle into its own temporary
directory and runs the script with the real toolkit. A fake GitHub API
serves a local build of `gsfc`. The tests also simulate the attestation
verifier.
The Go tests cover the CLI and library, including the Action's
`gsfc github request` and `gsfc github publish` commands.

The script passes `--adapter` to those commands, and `gsfc` refuses an
adapter version other than its own. When you change their flags or the
`GO_SURFACE_INPUT_*` variables, increase `GITHUB_ADAPTER` in
`action/index.mjs` and `githubAdapter` in `internal/cmd/github.go`
together.

## Releases

Versions follow semantic versioning. Until v1.0.0, a minor release can change
the CLI, the library API, the JSON report (schema version `0`) and the
compatibility policy (`go-public-source-v0`).

On branch pushes and pull requests, CI runs the native tests with the Go
toolchain specified in `go.mod`. A separate Linux job builds every package
and runs the compatibility tests with the exact minimum version from the
`go` directive. The `Required CI` job passes only if the full qualification
workflow succeeds.

After each major Go release, update `minimumGo` in `internal/diff/load.go`,
the `go` directive in `go.mod` and the minimum version in the docs together.

A `vX.Y.Z` tag starts the [release workflow](.github/workflows/release.yml).
The tagged commit must have passed CI on a push to `main`. The workflow
runs the checks again and uses [GoReleaser](.goreleaser.yml) to build a
snapshot without write access. The snapshot includes archives for Linux,
macOS and Windows on amd64 and arm64, plus the Linux
[container image](Dockerfile) for both architectures. The workflow runs
the amd64 image and uses the Action to install the archive on each OS.

GoReleaser then rebuilds the release, pushes the image to
`ghcr.io/dariuszporowski/go-surface` with only its version tag and creates a
draft release. The workflow generates and verifies attestations for every
asset and the image before publishing the draft.

After publication, the workflow runs the image and checks how the CLI and
Action handle a known breaking change to a function signature. The installed
CLI must reject it. Even with `fail-on: never`, the Action must report the
break and recommend a major API bump.

Once those checks pass, the workflow can point the minor tag and `latest`
at the verified image digest. Only one job updates these tags at a time.
It checks the published stable versions first so a backport or rerun can't
move either tag back to an older release.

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

In GitHub, open **Settings > Rules > Rulesets**:

- Once `Required CI` has run, add it to the default branch's required status
  checks. Defining the job in the workflow doesn't make it a merge
  requirement. Keep the existing review and up-to-date branch requirements.
- Allow only release maintainers to create `v*` tags. Restrict updates and
  deletions separately so permission to create a tag doesn't also grant
  permission to move or delete it. Keep immutable releases enabled.

Keep private vulnerability reporting enabled so the link in
[SECURITY.md](SECURITY.md) works.

1. Check that CI passed for the `main` commit that you want to release. CI does
   not build release archives, so also run `task snapshot` and
   `task release:check` on that commit.
2. Rehearse with a prerelease before announcing changes to compatibility
   rules. Do the same after changing the release workflow, `.goreleaser.yml`,
   the `Dockerfile` or the Action. Push a prerelease tag such as
   `v0.1.0-rc.1` and check that every job scheduled for the prerelease
   passes. GitHub creates the container package as private, so the first
   image smoke test fails. Make the `go-surface` package public in its
   settings, then rerun the failed jobs.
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

Never move or delete a tag after you push it. The Go module proxy and
checksum database may already have recorded it. If a fix requires a new
commit, release the next version, such as `v0.1.0-rc.2` or `v0.1.1`.

If a job fails before publication, rerun that job. GoReleaser can replace
the draft. Once published, the release is immutable. Rerun only the failed
smoke tests or tag promotion job. You can retry promotion without rebuilding
the image.

## Security

Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).
