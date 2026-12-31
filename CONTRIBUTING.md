# Contributing

## Development

Install Go 1.26.0 or newer and [Task](https://taskfile.dev). The full test
suite also needs Node.js 24, Git and access to GitHub.

```sh
task test   # all tests; the Action tests also need Node.js 24
task check  # needs golangci-lint and govulncheck on PATH
task build  # local binary; needs GoReleaser on PATH
task image  # snapshot archives and container images; needs Docker with buildx
```

### GitHub Action

[action.yml](action.yml) pins [actions/github-script](https://github.com/actions/github-script)
to a commit SHA. It runs [action/index.mjs](action/index.mjs) with Node.js
and the Actions toolkit (`core`, `exec` and `getOctokit`), so there's
nothing to install, build or bundle for the Action.

Run the [Action tests](tests/action) with `task action:test`. Each test
process downloads the pinned bundle to its own temporary directory and
uses the real toolkit. The tests simulate attestation verification and
serve a local `gsfc` build through a fake GitHub API.

The Go tests cover the CLI and library, including `gsfc github request`
and `gsfc github publish`. The Action passes `--adapter` to both commands.
`gsfc` rejects any version other than its own. If you change their flags
or the `GO_SURFACE_INPUT_*` variables, bump `GITHUB_ADAPTER` in
`action/index.mjs` and `githubAdapter` in `internal/cmd/github.go` together.

## Releases

go-surface follows semantic versioning. Before v1.0.0, a minor release can
change the CLI, library API, JSON report (schema version `0`) or
compatibility policy (`go-public-source-v0`).

CI runs on pull requests and on pushes to `main`. To check a branch without a
pull request, start the `ci` workflow manually.

CI runs native tests on Ubuntu (linux/amd64) with the toolchain in `go.mod`.
A separate job builds all packages and runs compatibility tests with the
exact minimum version in the `go` directive. `Required CI` passes only if
all CI qualification jobs succeed.

After each major Go release, update `minimumGo` in `internal/diff/load.go`,
the `go` directive in `go.mod` and the minimum version in the docs together.

To update [apidiff](https://pkg.go.dev/golang.org/x/exp/apidiff), run
`go get golang.org/x/exp@latest`. Dependabot can't, because the module has no
tagged versions. `internal/compat` works around some of its bugs, so check
whether the comments there still apply.

A `vX.Y.Z` tag starts the [release workflow](.github/workflows/release.yml).
The commit must have passed CI on a push to `main`.

1. The workflow reruns the CI checks and adds native tests on macOS
   (darwin/arm64) and Windows (windows/amd64). It uses
   [GoReleaser](.goreleaser.yml) to build a snapshot without write access.
   The snapshot includes archives for Linux, macOS and Windows and a Linux
   [container image](Dockerfile), all for amd64 and arm64. The workflow runs
   the amd64 image and uses the Action to install the archive on each OS.
2. GoReleaser rebuilds the release, pushes the image to
   `ghcr.io/dariuszporowski/go-surface` with only its version tag and creates
   a draft. The workflow generates and verifies attestations for every
   asset and the image before publishing.
3. After publication, the workflow runs the image and checks a known
   breaking change to a function signature. The installed CLI must reject
   it. With `fail-on: never`, the Action must still report the break and
   recommend a major API bump.
4. Once those checks pass, a single job updates the minor tag and `latest`
   to point to the verified image digest. Updates run one at a time and
   check published stable versions first so a backport or rerun can't move
   either tag backwards.

A tag such as `v0.1.0-rc.1` publishes a prerelease. The Action's default
`version: latest` skips prereleases, and the image gets no `latest` tag.

For local builds, `task image` builds both platforms and tags the images
`ghcr.io/dariuszporowski/go-surface:0.0.0-snapshot-amd64` and `-arm64`.

### Publishing a release

Before tagging, check that `DariuszPorowski/go-surface` is public so users
can download assets and verify attestations. In GitHub, open
**Settings > Rules > Rulesets**:

- After `Required CI` first runs, make it a required status check on the
  default branch. Keep the review and up-to-date branch requirements.
- Limit `v*` tag creation to release maintainers. Restrict updates and
  deletions separately. Keep immutable releases enabled.

Keep private vulnerability reporting enabled so the link in
[SECURITY.md](SECURITY.md) works.

1. Confirm CI passed on the `main` commit you want to release. CI doesn't
   build archives. Run `task snapshot` to build them locally without
   publishing, then `task release:check` to install the native archive
   through the Action. This uses a test verifier, not GitHub attestations.
2. Rehearse with a prerelease before announcing compatibility rule changes
   or after changing the release workflow, `.goreleaser.yml`, the `Dockerfile`
   or the Action. Push a tag such as `v0.1.0-rc.1` and check that every
   scheduled job passes. GitHub creates the container package as private,
   so the first image smoke test fails. Make the `go-surface` package
   public in its settings, then rerun the failed jobs.
3. Tag the commit and push the tag:

   ```sh
   git tag -a v0.1.0 -m v0.1.0
   git push origin v0.1.0
   ```

4. Follow the workflow with `gh run watch`. Once it passes, check the release:

   ```sh
   gh release view v0.1.0
   go install github.com/dariuszporowski/go-surface/cmd/gsfc@v0.1.0
   gsfc --version
   docker run --rm ghcr.io/dariuszporowski/go-surface:0.1.0 --version
   ```

Never move or delete a tag after you push it. The Go module proxy and
checksum database may already have recorded it. If a fix requires a new
commit, release the next version, such as `v0.1.0-rc.2` or `v0.1.1`.

If a job fails before publication, rerun it. GoReleaser can replace the draft.
After publication, the release is immutable. Rerun only failed smoke tests
or the tag promotion job. Promotion doesn't require rebuilding the image.

## Security

Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).
