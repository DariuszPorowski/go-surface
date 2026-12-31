# go-surface

[![CI](https://github.com/dariuszporowski/go-surface/actions/workflows/ci.yml/badge.svg)](https://github.com/dariuszporowski/go-surface/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/dariuszporowski/go-surface/surface.svg)](https://pkg.go.dev/github.com/dariuszporowski/go-surface/surface)

go-surface compares two versions of a Go module and flags public API changes
that could break a caller's build.

[Install the CLI](#installation) | [Quick start](#quick-start) |
[Check a pull request](#github-action) | [Run with Docker](#docker) |
[Use the Go library](#go-library)

`gsfc v1.2.3` compares a release tag with `HEAD`. Here, `Hello` now
requires a second argument, so calls like `Hello("Sam")` no longer compile.

```console
$ gsfc v1.2.3
Status: complete; public API: breaking; scope: module
Compared: v1.2.3 (3aaf9d894548) with HEAD (c3265d143558)
Build contexts: linux-amd64-cgofalse
Public changes: 1 breaking, 2 compatible, 0 informational, 0 unknown

Module . (example.com/greet)
  Minimum API bump: major (whole-module)
  Caveats: api-only-not-behavioral-or-numerical

example.com/greet
  breaking: Hello: changed from func(string) string to func(string, Options) string [type.changed]
gsfc: the API changes fail --fail-on breaking
```

## Installation

Even a prebuilt `gsfc` runs `go` to load packages. Put stable Go 1.26.0 or
newer on `PATH`, or use the [Docker image](#docker), which includes Go.

Install the latest stable CLI:

```sh
go install github.com/dariuszporowski/go-surface/cmd/gsfc@latest
```

> [!IMPORTANT]
> The default check in [v0.3.0](https://github.com/dariuszporowski/go-surface/tree/v0.3.0)
> and earlier can pass even when an interface loses methods because it stops
> embedding another one, or a field changes from a generic type to a basic
> type such as `int`. `--compare-imports` fails for most modules. For the
> fixes, run `go install ./cmd/gsfc` from a go-surface checkout on `main`.
> Keep building the projects that depend on your module.

If your shell can't find `gsfc`, add Go's binary directory to `PATH`.
That's `GOBIN` if set, otherwise the `bin` directory under `go env GOPATH`.

The [releases page](https://github.com/dariuszporowski/go-surface/releases)
has Linux, macOS and Windows binaries for x64 and ARM64. Read the README
at your release tag and [verify the archive](SECURITY.md#verifying-a-release)
before extracting `gsfc` (`gsfc.exe` on Windows). Each archive includes
the report schema, license and third-party notices. Releases include
checksums and an SPDX software bill of materials per archive.

## Quick start

Run these commands in your repository. Replace `v1.2.3` with your release
tag and use your own branch names.

```sh
# Compare a release tag with HEAD
gsfc v1.2.3

# Compare a release with the files on disk, including uncommitted edits
gsfc --old-ref v1.2.3 --new-dir .

# Review a branch like a pull request: compare from the common ancestor
gsfc main my-feature --mode merge-base
```

| Exit code | Meaning |
| --- | --- |
| `0` | The check finished and the changes passed your policy. |
| `1` | The check finished and your policy rejected a change. |
| `2` | The check failed or didn't finish. Read the error or report diagnostics. |
| `130` | The run was interrupted. |

The default, `--fail-on breaking`, rejects only breaking changes.
`--fail-on any` also rejects additions and informational changes, such as
a higher minimum Go version. Use `--fail-on never` to review changes without
blocking CI. Errors and incomplete checks still exit with `2`.

## Usage

Run `gsfc --help` for the full list of flags.

<details>
<summary>Git revisions, local directories, remote repositories and offline use</summary>

### Choose the versions

Git revisions include only committed files. Directories also include
local edits, untracked files and generated code.

| Old | New | Example |
| --- | --- | --- |
| Git revision | Git revision | `gsfc v1.2.3 main` |
| Git revision | Directory | `gsfc --old-ref v1.2.3 --new-dir .` |
| Directory | Git revision | `gsfc --old-dir ../candidate --new-ref main` |
| Directory | Directory | `gsfc --old-dir ./before --new-dir ./after` |

- `gsfc OLD_REF [NEW_REF]` accepts tags, branches and commit IDs. `NEW_REF`
  defaults to `HEAD`. Local repositories also accept abbreviated IDs and
  expressions such as `HEAD~1`.
- Each side needs a `go.mod` or `go.work` at its root unless you select
  modules with `--module`. Otherwise `gsfc` exits with `2`.
- `--repo-path` (default `.`) sets the repository for both sides. Use
  `--old-root` and `--new-root` for different repositories, even if they
  share no history.
- `--mode merge-base` shows changes since the new branch diverged from
  the old one. Use direct comparison unless the branches have exactly
  one best common ancestor.

go-surface reads local history without fetching or running `git`. If CI
can't find a revision, check out the full history (`fetch-depth: 0`).
Go may still need Git to download dependencies directly from version control.

#### Remote repositories

For Git URLs, go-surface fetches only the requested revisions and their
history into a temporary repository:

```sh
gsfc v1.2.3 v1.3.0 --repo-path https://github.com/owner/repo.git
gsfc --old-root https://github.com/owner/repo.git --old-ref v1.2.3 --new-dir .
```

- Supported URLs: `https://`, `ssh://`, `git@host:owner/repo.git`, `git://`,
  `http://` and `file://`. HTTP servers must support Git's smart HTTP
  protocol.
- Revisions can be `HEAD`, a branch, a tag, a full ref such as
  `refs/pull/42/head`, or a full commit ID. Expressions such as `HEAD~1` and
  abbreviated commit IDs need a local repository.
- HTTPS access is anonymous. For private repositories, use a local clone
  or SSH with your key in an SSH agent and the server in `known_hosts`.

### Network use

By default, `go` downloads missing dependencies using your `GOPROXY`,
`GOPRIVATE` and authentication settings. `--offline` rejects Git URLs and
disables module downloads. Dependencies must already be cached or vendored.
Workspaces use `vendor` beside `go.work`; individual modules use `vendor`
beside `go.mod`. To block network access from build tools too, run the
check in an environment without networking.

</details>

<details>
<summary>Module mappings, package and file selection, platforms and build tags</summary>

### Choose what to analyze

By default, go-surface checks the modules listed in each version's `go.work`.
If there's no workspace, it checks the root module and names any nested
modules it skipped. `--module path/to/module` replaces that selection. List
every module you want to check, for example `--module . --module tools` for
the root and the nested tools module.

go-surface skips `main` and test-only packages. Use `--include-internal`
to check `internal` packages directly. Internal types exposed through the
public API always count. If neither version of a module has an importable
package, the check exits with `2`.

To analyze part of a module:

```sh
# Selected packages
gsfc v1.2.3 --scope package --package ./api/... --package ./client

# The declarations in selected files, loaded with the rest of their package
gsfc v1.2.3 --scope file --file api/client.go

# Two separate sets of files, each forming a complete package
gsfc --old-dir ./before --new-dir ./after --scope file --file-mode isolated --old-file api/old.go --new-file api/new.go
```

Each package or file selector must match at least one version in every
selected module. Use `--module` to narrow the comparison.

When you load a file with its package, moving a method between files in
that package doesn't count as a removal. Deleting its receiver type does.

Partial checks can find breaking changes. Only a whole-module check can
tell you the minimum version bump.

### Choose platforms and build tags

`gsfc` defaults to the current `GOOS` and `GOARCH`, no extra build tags
and cgo only if `CGO_ENABLED=1`. To check two targets:

```sh
gsfc v1.2.3 --target linux/amd64 --target windows/arm64 --tags integration
```

`--cgo` requires a C compiler for each target, usually set with `CC`.
Settings such as `GOAMD64=v3` select files tagged `amd64.v3` and appear
in the report's context ID, for example `linux-amd64.v3-cgofalse`.

To vary settings by build context, pass a JSON file with `--contexts contexts.json`:

```json
[
  {"goos": "linux", "goarch": "amd64", "tags": ["integration"], "cgo": false},
  {"goos": "darwin", "goarch": "arm64", "tags": [], "cgo": true}
]
```

If Go can't load a target, `gsfc` exits with `2`. Check the diagnostic for
a missing dependency, generated file or C compiler. Run trusted generation
steps yourself. go-surface never runs `go generate`.

### Modules and replace directives

Use `--mapping mapping.json` when a module moves or the old revision isn't
the release tag that version advice should start from. A mapping is required
for a local `replace` path in `go.mod` that points outside the repository:

```json
{
  "modules": [
    {"key": "api", "old": "api", "new": "api/v2", "baselineVersion": "v1.4.0"}
  ],
  "replacements": [
    {"old": "../shared", "new": "../shared", "oldDirectory": "/src/v1/shared", "newDirectory": "/src/v2/shared"}
  ]
}
```

- `modules` pairs directories relative to each version's root. `key` names
  the pair in reports. Don't combine module mappings with `--module`.
- `baselineVersion` lets the advice account for `v0` and prereleases. You
  don't need it if the old revision is a release tag such as `v0.3.0` or,
  for the module in `tools`, `tools/v0.3.0`.
- `replacements` maps each `replace` path in the old and new `go.mod` to a
  local directory. Go uses `replace` directives from every workspace member,
  so map all external paths even when checking just one module.
- A local `replace` in `go.work` must point inside the source tree. An
  external directory mapping applies to `go.mod`, not `go.work`.

go-surface reports a new module path, such as one that gains `/v2`, as one
breaking change and compares the packages at the same place in the module.
It doesn't infer other renames.

</details>

### Read the results

Each finding explains what changed and names the rule from the
[compatibility policy](docs/compatibility.md). Removing a public function
is `breaking`; adding one is usually `compatible`. Raising the `go`
directive is `informational`. An `unknown` finding means go-surface
couldn't classify the change.

Changes to types your API exposes count even if a dependency defines them.
`--compare-imports` also lists changes that affect only dependencies.
Those count for `--fail-on` but don't affect version advice.

After a full module check, the usual minimum bump is `major` for breaking
changes, `minor` for compatible changes and `none` otherwise.
See [version advice](docs/report.md#version-advice) for v0, prereleases
and other cases where the answer is `unknown`.

### Reports

- `--format` selects `text` (default), `markdown` or `json`. [JSON reports](docs/report.md)
  include every finding, even if the check stops early.
- `--print-compatible` includes compatible changes in text and Markdown.
- `--output report.json` writes to a file outside the analyzed sources
  instead of standard output. The parent directory must exist. `gsfc`
  replaces an existing file atomically.
- `--timeout 10m` stops the check after ten minutes with exit code `2`.
- `--request request.json` reads all comparison settings from a
  [request file](docs/report.md#request-files).

## GitHub Action

The Action checks pull requests and merge queues and writes the result to
the job summary. Replace `<commit-sha>` with the full commit SHA of a
published release and `vX.Y.Z` with its tag. Pinning the Action alone
doesn't pin the `gsfc` binary it downloads and verifies.

For pull requests from forks, use a fresh runner without secrets.
See [Security](#security).

```yaml
name: API compatibility
on:
  pull_request:
  merge_group:
    types: [checks_requested]
permissions:
  contents: read
jobs:
  api:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          fetch-depth: 0 # go-surface needs the history of both revisions
          persist-credentials: false
      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7.1.0
        with:
          go-version: stable # go-surface needs Go 1.26.0 or newer
      - uses: dariuszporowski/go-surface@<commit-sha> # vX.Y.Z
        id: api
        with:
          version: vX.Y.Z # gsfc release to install; default: latest
          fail-on: breaking
      - uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2
        if: always() && steps.api.outputs.report-path != ''
        with:
          name: api-report
          path: ${{ steps.api.outputs.report-path }}
```

Omit `version` to install the latest stable `gsfc` on each run. Set
`fail-on: never` to report API changes without blocking a merge.

<details>
<summary>Action reference: revisions, install-only mode, inputs, outputs and runners</summary>

### Compared revisions

| Event | Old | New |
| --- | --- | --- |
| `pull_request` | Merge base of the base and head commits | Head commit of the pull request |
| `merge_group` | Base commit of the merge group | Head commit of the merge group |
| Other events | `base-ref` (required) | `head-ref` (required) |

On pull requests, `mode: direct` compares the two branch tips.
`mode: merge-result` compares the base with GitHub's test merge commit.
When comparing a Git revision with a directory, specify the revision:

```yaml
      - uses: dariuszporowski/go-surface@<commit-sha> # vX.Y.Z
        with:
          base-ref: ${{ github.event.pull_request.base.sha }}
          new-dir: .
```

### Install only

Set `install-only: true` to put the verified `gsfc` on `PATH` and run
your own comparisons later in the job:

```yaml
      - uses: dariuszporowski/go-surface@<commit-sha> # vX.Y.Z
        with:
          version: vX.Y.Z
          install-only: true
      - run: gsfc --old-ref v1.2.3 --new-dir . --format markdown >> "$GITHUB_STEP_SUMMARY"
```

This mode reads only `version` and `token` and sets only the `version` and
`revision` outputs. If installation fails, the step leaves `PATH` unchanged.

### Inputs

Only pull requests and merge groups have default sources. For lists, use
JSON arrays such as `'["./api/...", "./client"]'`. For booleans, use
`true` or `false` (`True` and `TRUE` also work).

| Input | Description |
| --- | --- |
| `version` | `gsfc` release to install: `latest` (default) or an exact version, such as `v0.2.0`. |
| `token` | Token for downloading and verifying the release. Defaults to the job token on github.com. Elsewhere, including GitHub Enterprise Server, supply a github.com token. |
| `install-only` | `true` to add `gsfc` to `PATH` without running a check. See [Install only](#install-only). Default: `false`. |
| `base-ref`, `head-ref` | Old and new Git revisions. |
| `mode` | `direct`, `merge-base` or `merge-result`. Pull requests default to `merge-base`, other events to `direct`. |
| `repo-path` | Git repository path or URL for both sides. Default: `.` |
| `old-root`, `new-root` | Git repository path or URL for one side. |
| `old-dir`, `new-dir` | Local directory for one side, instead of a Git revision. |
| `scope` | `module` (default), `package` or `file`. |
| `modules`, `packages`, `files` | Module directories, package patterns or files to analyze, as for `--module`, `--package` and `--file`. |
| `file-mode`, `old-files`, `new-files` | File mode (`package` or `isolated`) and the files to compare in `isolated` mode. |
| `targets`, `tags`, `cgo` | `GOOS/GOARCH` targets, build tags, and `true` to enable cgo. |
| `contexts`, `contexts-file` | Build contexts as JSON or a file path, instead of `targets`, `tags` and `cgo`. |
| `mapping`, `mapping-file` | [Mapping](#modules-and-replace-directives) as JSON or a file path. |
| `include-internal` | `true` to also analyze internal packages. |
| `compare-imports` | `true` to also report dependency-only API changes. |
| `offline` | `true` to reject Git URLs and disable module downloads during the analysis. Installing `gsfc` still uses the network. |
| `fail-on` | `breaking` (default), `any` (also compatible and informational changes) or `never`. Errors always fail the step. |
| `print-compatible` | `false` to leave compatible changes out of the job summary. Default: `true`. |
| `report-path` | A new file outside the analyzed sources, in an existing directory. Defaults to a file in `RUNNER_TEMP`. |

### Outputs

| Output | Description |
| --- | --- |
| `status` | `complete`, `incomplete` or `error`. |
| `api-change` | `none`, `compatible`, `breaking` or `unknown`. |
| `analysis-complete` | `true` only if the analysis finished and the Action wrote the report and outputs successfully. |
| `breaking`, `compatible`, `informational`, `unknown` | Number of public API changes of each class. |
| `dependency-breaking`, `dependency-compatible`, `dependency-informational`, `dependency-unknown` | Number of dependency-only changes of each class. |
| `report-path` | Path of the JSON report. |
| `semver-type` | `major`, `minor` or `patch` (no API change) for a complete check of one whole module with known version advice. Empty otherwise. This is API-only advice, not a release recommendation. |
| `output` | The text report, truncated to 32 KiB. |
| `output-truncated`, `summary-truncated` | `true` when `output` or the job summary (128 KiB) was truncated. |
| `version`, `revision` | The installed `gsfc` release and its verified source commit. |

Use the step result to decide whether to proceed. A breaking change can
fail the step even with `analysis-complete: true`. The example uses
`if: always()` to upload the report even on failure.

`output` contains text from the analyzed code, such as constant values. Pass
it to a script through `env:` rather than writing `${{ }}` inside `run:`.

### Runners

- Linux, macOS or Windows on x64 or ARM64. You can check other targets.
- Go 1.26.0 or newer, for example from `actions/setup-go`.
- The GitHub CLI (`gh`) and `tar`, which GitHub-hosted runners include.
  Self-hosted runners also need runner version 2.327.1 or later.
- Only `contents: read` permission.

</details>

## Docker

`ghcr.io/dariuszporowski/go-surface` includes `gsfc` and Go for Linux on
x64 and ARM64. [Verify the image](SECURITY.md#verifying-a-release), mount
your repository at `/src` and pass `gsfc` arguments after the image name:

```sh
docker run --rm -v "$PWD:/src:ro" ghcr.io/dariuszporowski/go-surface:latest v1.2.3
```

In CI, pin an exact version such as `0.2.0`. The container runs as an
unprivileged user and can't write to the read-only mount. To save a report,
redirect output on the host with `--format json > report.json`.

<details>
<summary>Image tags, worktrees, dependency caching and offline use</summary>

`0.2` tracks the newest stable release in that series and `latest` tracks
the newest stable release overall. Both tags move only after the published
image and Action pass their checks. Prereleases get only their version tag.

On Linux or macOS, add this function to your shell profile to run `gsfc`
through Docker. It mounts the current directory at the same path and, for
a [linked worktree](https://git-scm.com/docs/git-worktree), also mounts
the main repository's `.git` directory:

```sh
gsfc() {
  common=$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || common=
  case $common in "$PWD"/*) common= ;; esac
  docker run --rm -v "$PWD:$PWD:ro" ${common:+-v "$common:$common:ro"} -w "$PWD" \
    ghcr.io/dariuszporowski/go-surface:latest "$@"
}
```

On Windows, mount the main checkout and compare branch names, or create
worktrees with `git worktree add --relative-paths` (Git 2.48 or newer).

To reuse the module cache between runs, mount a volume at `/go`, the
image's `GOPATH`:

```sh
docker run --rm -v gsfc-go:/go -v "$PWD:/src:ro" ghcr.io/dariuszporowski/go-surface:latest v1.2.3
```

Once both versions' dependencies are cached or vendored, you can run
offline. Add `--network none` before the image name and `--offline` after it.

- Check the image's Go version with
  `docker run --rm --entrypoint go ghcr.io/dariuszporowski/go-surface:latest version`
  before comparing. If your module requires a newer Go release, use a
  newer image or the binary.
- The image includes GCC for `--cgo`.
- For private modules, pass `GOPRIVATE` and credentials to the container.
  Git URLs over SSH also need your SSH agent.

</details>

## Go library

[`github.com/dariuszporowski/go-surface/surface`](https://pkg.go.dev/github.com/dariuszporowski/go-surface/surface)
is the package behind `gsfc`. Add it to your project:

```sh
go get github.com/dariuszporowski/go-surface@latest
```

Compare a release with local edits and print the result as Markdown:

```go
result, err := surface.Compare(ctx, surface.Request{
	Old: surface.GitSource(".", "v1.2.3"),
	New: surface.DirectorySource("."),
})
if result == nil {
	log.Fatal(err) // the request is invalid, or no report was produced
}
if err := surface.Render(os.Stdout, *result, surface.RenderOptions{Format: surface.FormatMarkdown}); err != nil {
	log.Fatal(err)
}
os.Exit(result.ExitCode()) // 0, 1 or 2, as for gsfc
```

- `Request` defaults to `ModeDirect`, `ScopeModule`, `FailOnBreaking` and
  one build context for this machine with cgo disabled. Unlike the CLI,
  the library ignores `CGO_ENABLED`.
- `Compare` can return both a result and an error. An `incomplete` or `error`
  result keeps the findings so far and explains the failure in `Diagnostics`.
  A nil result means there's no report. Invalid requests return errors that
  wrap `surface.ErrInvalidRequest`.
- `Compare` is safe for concurrent use and never modifies the request or
  sources.
- Analysis runs in the calling process by default and can print debugging
  lines to standard output. To use a child process with `surface.WithWorker`,
  call `surface.RunWorker` at the start of `main`:

  ```go
  func main() {
      if code, ok := surface.RunWorker(); ok {
          os.Exit(code)
      }
      // ...
  }
  ```

Until v1.0.0, minor releases may change the library API.

## Security

Run untrusted pull requests on a fresh, low-privilege runner without
secrets, just as you would for a build. In GitHub Actions, use `pull_request`
with `contents: read` and `persist-credentials: false`. Never build fork
code with `pull_request_target` or on a persistent self-hosted runner.

Private temporary copies protect your checkout from routine changes.
They aren't a sandbox. Go can download modules and run other tools,
including a C compiler if you enable cgo. Keep Go patched. go-surface uses
the installed Go (`GOTOOLCHAIN=local`), rejects settings such as `GOFLAGS`
that could change the check, and reports cleanup failures. For stronger
isolation, run the [Docker image](#docker) with a read-only mount and
`--network none`.

For Git URL inputs, prefer HTTPS or SSH. HTTPS access is anonymous; SSH
uses your agent and `known_hosts`. go-surface rejects embedded credentials
and ignores Git credential helpers and `GIT_SSH_COMMAND` for these inputs.
Use `GIT_ALLOW_PROTOCOL` to restrict the allowed schemes.

The Action checks the archive's SHA-256 checksum and verifies that this
repository's release workflow built it from the requested tag and commit
on a GitHub-hosted runner.

Before analysis, the Action removes its token, Actions runtime and OIDC
variables, and workflow command-file variables from the environment.
This guards against accidental leaks, but other processes in the job can
still read them. Build tools can see other variables you supply. With
`install-only`, your later steps control the environment.

Text and JSON reports escape nonprinting characters and workflow-command
markers. Markdown reports also escape formatting from the analyzed sources.

Report vulnerabilities as described in the [security policy](SECURITY.md).

## Limitations

- go-surface checks only the source API for the modules, packages, platforms
  and build tags you select. It doesn't check behavior, performance,
  serialization or binary compatibility. The [compatibility exceptions](docs/compatibility.md#exceptions)
  include treating an added struct field as compatible.
- Git comparisons don't support partial clones, submodules, `.go` files
  in Git LFS, broken symlinks, symlinks outside the tree or file names
  invalid on your OS. These limits apply even outside your `--package` or
  `--file` selection. For submodules or Git LFS, check out the files and
  compare the directory instead.
- Directory comparisons reject broken symlinks, symlinks pointing outside
  the directory and special files such as sockets.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for development and release notes.

## License

[MIT](LICENSE)
