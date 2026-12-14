# go-surface

[![CI](https://github.com/dariuszporowski/go-surface/actions/workflows/ci.yml/badge.svg)](https://github.com/dariuszporowski/go-surface/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/dariuszporowski/go-surface/surface.svg)](https://pkg.go.dev/github.com/dariuszporowski/go-surface/surface)

go-surface compares two versions of a Go module and flags API changes
that could break a caller's build.

Run `gsfc v1.2.3` to compare a release tag with `HEAD`. To include
uncommitted edits, run `gsfc --old-ref v1.2.3 --new-dir .` instead.
Replace `v1.2.3` with a tag from your repository.

[Install the CLI](#installation) | [Run with Docker](#docker) |
[Check a pull request](#github-action) | [Use the Go library](#go-library)

If you installed a release, read the README at its tag. The `main` branch
may include fixes you don't have yet. For example,
the default check in [v0.2.0](https://github.com/dariuszporowski/go-surface/tree/v0.2.0)
can pass even when the old module is missing or a change to a generic type
or function breaks callers. Keep building the projects that depend on your
module.

```console
$ gsfc v1.2.3
Status: complete; public API: breaking; scope: module
Public changes: 1 breaking, 2 compatible, 0 informational, 0 unknown

Module . (example.com/greet)
  Minimum API bump: major (whole-module)
  Caveats: api-only-not-behavioral-or-numerical, baseline-version-unverified

example.com/greet
  breaking: Hello: changed from func(string) string to func(string, Options) string [type.changed]
gsfc: the API changes fail --fail-on breaking
```

## Installation

Install a stable release of Go 1.26.0 or newer and put `go` on `PATH`.
Even a prebuilt `gsfc` needs Go to load packages. If you prefer to skip
the local Go installation, use the [Docker image](#docker).

To install the latest stable CLI:

```sh
go install github.com/dariuszporowski/go-surface/cmd/gsfc@latest
```

From a go-surface checkout, run `go install ./cmd/gsfc`. If your shell
can't find `gsfc`, add Go's binary directory to `PATH`. Go uses `GOBIN`
if set. Otherwise, it uses the `bin` directory under `go env GOPATH`.

Prebuilt binaries for Linux, macOS and Windows on x64 or ARM64 are on the
[releases page](https://github.com/dariuszporowski/go-surface/releases). [Verify the archive](SECURITY.md#verifying-a-release)
before extracting `gsfc` (`gsfc.exe` on Windows). The archive also contains
the report schema, license and third-party notices. Each release includes
checksums and an SPDX software bill of materials for each archive.

## Quick start

Run these commands in the repository you want to check:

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
| `0` | The check finished and the changes pass your policy. |
| `1` | The check finished and found changes your policy rejects. |
| `2` | The check failed or could not finish. Read the error or report diagnostics before relying on the result. |
| `130` | The run was interrupted. |

The default is `--fail-on breaking`. Choose `--fail-on any` to flag
additions and informational changes too, such as a higher minimum Go
version. With `--fail-on never`, you can review API changes without
failing CI. Errors and incomplete checks always exit with `2`.

## Usage

Run `gsfc --help` for every flag.

### Choose the versions

A Git revision includes only committed code. A directory also includes
local edits, untracked files and generated code.

| Old | New | Example |
| --- | --- | --- |
| Git revision | Git revision | `gsfc v1.2.3 main` |
| Git revision | Directory | `gsfc --old-ref v1.2.3 --new-dir .` |
| Directory | Git revision | `gsfc --old-dir ../candidate --new-ref main` |
| Directory | Directory | `gsfc --old-dir ./before --new-dir ./after` |

- Git revisions can be tags, branches or commit IDs. Local repositories also
  accept abbreviated IDs and expressions such as `HEAD~1`. In
  `gsfc OLD_REF [NEW_REF]`, `NEW_REF` defaults to `HEAD`.
- Each side needs a `go.mod` or `go.work` at its root unless you select its
  modules with `--module`. Otherwise `gsfc` exits with `2`, so a wrong
  directory or an empty checkout cannot pass the check.
- `--repo-path` (default `.`) selects the Git repository for both sides, and
  `--old-root` and `--new-root` select one per side. The sides can come from
  different repositories, even without shared history.
- `--mode merge-base` shows what changed on the new branch since it diverged
  from the old one. The two revisions must have a single best common ancestor
  (the merge base). Use direct comparison if the branches have no merge base
  or have more than one.

go-surface reads local Git history without fetching. If a revision is
missing in CI, check out the full history (`fetch-depth: 0`). Reading Git
sources does not need a `git` executable; the Go command may still need one
to download dependencies directly from version control.

#### Remote repositories

A repository can also be a Git URL. go-surface then fetches only the requested
revisions and their history into a temporary repository:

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
- HTTPS access is anonymous. For private repositories, use SSH, with your key
  loaded in an SSH agent and the server in `known_hosts`, or a local clone.

### Choose what to analyze

By default, go-surface checks the modules listed in each version's `go.work`.
If there's no workspace, it checks the root module.

With `--module path/to/module`, go-surface checks only the modules you
list. For example, `--module . --module tools` checks the root module and
the nested tools module. In a workspace, list every member you want to check.

go-surface skips `main` and test-only packages. To check `internal`
packages directly, pass `--include-internal`. Internal types that callers
can reach through your public API always count. If neither version of a
module has an importable package, the check exits with `2`.

To analyze part of a module:

```sh
# Selected packages
gsfc v1.2.3 --scope package --package ./api/... --package ./client

# The declarations in selected files, loaded with the rest of their package
gsfc v1.2.3 --scope file --file api/client.go

# Two separate sets of files, each forming a complete package
gsfc --old-dir ./before --new-dir ./after --scope file --file-mode isolated --old-file api/old.go --new-file api/new.go
```

In each selected module, every package or file selector must match at least
one of the two versions. Use `--module` to narrow the comparison.

When you check a file with the rest of its package, moving a method to
another file in that package doesn't count as a removal. Deleting the
receiver type does, because callers lose the method too.

A partial check can find breaking changes. Only a whole-module check can
tell you the minimum version bump.

### Choose platforms and build tags

By default, `gsfc` uses the current `GOOS` and `GOARCH`, no extra build tags,
and cgo only if `CGO_ENABLED=1`. For example, to check two targets:

```sh
gsfc v1.2.3 --target linux/amd64 --target windows/arm64 --tags integration
```

`--cgo` enables cgo, which needs a C compiler for every target, usually set
with `CC`. Go settings such as `GOAMD64=v3` also apply, because they select
files with tags such as `amd64.v3`. A non-default setting shows in the context
ID of the report, for example `linux-amd64.v3-cgofalse`.

For different settings per build context, list the contexts in a JSON file and
pass it with `--contexts contexts.json`:

```json
[
  {"goos": "linux", "goarch": "amd64", "tags": ["integration"], "cgo": false},
  {"goos": "darwin", "goarch": "arm64", "tags": [], "cgo": true}
]
```

If Go cannot load a target, `gsfc` exits with `2`. Check the diagnostic for
a missing dependency, generated file or C compiler. Run any trusted
generation step yourself; go-surface never runs `go generate`.

### Modules and replace directives

Use `--mapping mapping.json` to pair modules that moved between directories
or to supply the old release version for version advice. You also need a
mapping if `go.mod` has a local `replace` path outside the repository:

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

- `modules` lists module directories relative to the root of each version.
  `key` names the pair in reports. `baselineVersion` lets the version advice
  take `v0` and prerelease versions into account. Module mappings cannot be
  combined with `--module`.
- `replacements` maps each `replace` path, as written in the old and the new
  `go.mod`, to a directory on your machine. In a workspace, Go uses `replace`
  directives from every member. Map external paths even when another member
  declares them and you are checking only one module.
- A local `replace` in `go.work` must point inside the source tree. An
  external directory mapping applies to `go.mod`, not `go.work`.

A changed module path is reported as a breaking change; go-surface does not
guess renames.

### Read the results

Each finding names the rule and explains what changed. Removing a public
function is `breaking`; adding one is usually `compatible`. A higher `go`
directive is `informational`. An `unknown` finding means go-surface could
not classify the change. See the [compatibility policy](docs/compatibility.md)
for the rules and exceptions.

If an exported function already returns a dependency's type, removing a
method from that type can break your callers. `--compare-imports` also
lists changes that affect only dependencies. Those changes count for
`--fail-on` but don't affect version advice.

For a complete, whole-module check, the usual minimum bump is `major` for
breaking changes, `minor` for compatible changes, and `none` otherwise.
See [version advice](docs/report.md#version-advice) for v0, prereleases and
other cases where the answer is `unknown`.

### Reports

- `--format` selects `text` (the default), `markdown` or `json`. JSON includes
  all findings, even when the check is incomplete; see the
  [JSON report reference](docs/report.md).
- `--output report.json` writes the report to a file outside the analyzed
  sources instead of standard output. Its parent directory must exist, and any
  existing file is replaced atomically.
- `--print-compatible` also lists compatible changes in text and Markdown
  reports. JSON reports always list every change.
- `--timeout 10m` stops an analysis that takes longer, with exit code `2`.
- `--request request.json` reads the whole comparison from a JSON file; see
  [request files](docs/report.md#request-files).

### Network use

The `go` command normally downloads missing dependencies using your
`GOPROXY`, `GOPRIVATE` and authentication settings. `--offline` rejects Git
URLs and disables Go module downloads. Dependencies must already be cached
or vendored. Workspaces use `vendor` beside `go.work`; other modules use
`vendor` beside `go.mod`. To block all network access from build tools, run
the check in an environment without network access.

## GitHub Action

The Action checks pull requests and merge queues and writes the result to
the job summary. Even if you pin the Action to a commit, it still needs a
published release to download and verify the binary.

In the example, replace `<commit-sha>` with the full commit SHA for the
Action release and `vX.Y.Z` with its tag. For fork pull requests, use a
fresh runner without secrets; see [Security](#security).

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

Omit `version` to install the latest stable `gsfc` on each run. To introduce
the check without blocking on API changes, set `fail-on: never`.

### Compared revisions

| Event | Old | New |
| --- | --- | --- |
| `pull_request` | Merge base of the base and head commits | Head commit of the pull request |
| `merge_group` | Base commit of the merge group | Head commit of the merge group |
| Other events | `base-ref` (required) | `head-ref` (required) |

On pull requests, `mode: direct` compares the two branch tips.
`mode: merge-result` compares the base with GitHub's test merge commit.
If either side is a directory, give the revision for the Git side explicitly:

```yaml
      - uses: dariuszporowski/go-surface@<commit-sha> # vX.Y.Z
        with:
          base-ref: ${{ github.event.pull_request.base.sha }}
          new-dir: .
```

### Install only

Set `install-only: true` to put the verified `gsfc` on `PATH`. Later steps
in the same job can choose their own comparisons:

```yaml
      - uses: dariuszporowski/go-surface@<commit-sha> # vX.Y.Z
        with:
          version: vX.Y.Z
          install-only: true
      - run: gsfc --old-ref v1.2.3 --new-dir . --format markdown >> "$GITHUB_STEP_SUMMARY"
```

In this mode, the Action reads only `version` and `token` and sets only
the `version` and `revision` outputs. If the Action can't install `gsfc`,
the step fails without adding anything to `PATH`.

### Inputs

For pull requests and merge groups, the default inputs are enough. Other
events need explicit sources. List inputs take JSON arrays, such as
`'["./api/...", "./client"]'`, and boolean inputs take `true` or `false`
(`True` and `TRUE` also work).

| Input | Description |
| --- | --- |
| `version` | `gsfc` release to install: `latest` (default) or an exact version, such as `v0.2.0`. |
| `token` | github.com token that downloads and verifies the release. Defaults to the job token on github.com; jobs elsewhere, such as on GitHub Enterprise, must pass a github.com token. |
| `install-only` | `true` to only install `gsfc` and add it to `PATH` for later steps, without an analysis; see [Install only](#install-only). Default: `false`. |
| `base-ref`, `head-ref` | Old and new Git revisions. |
| `mode` | `direct`, `merge-base` or `merge-result`. Pull requests default to `merge-base`, other events to `direct`. |
| `repo-path` | Git repository path or URL for both sides. Default: `.` |
| `old-root`, `new-root` | Git repository path or URL for one side. |
| `old-dir`, `new-dir` | Local directory for one side, instead of a Git revision. |
| `scope` | `module` (default), `package` or `file`. |
| `modules`, `packages`, `files` | Module directories, package patterns or files to analyze, as for `--module`, `--package` and `--file`. |
| `file-mode`, `old-files`, `new-files` | File mode (`package` or `isolated`) and the files of `isolated` mode, as for the CLI. |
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
| `analysis-complete` | `true` only when the analysis is complete and its report and outputs were written successfully. Breaking changes can still fail the step. |
| `breaking`, `compatible`, `informational`, `unknown` | Number of public API changes of each class. |
| `dependency-breaking`, `dependency-compatible`, `dependency-informational`, `dependency-unknown` | Number of dependency-only changes of each class. |
| `report-path` | Path of the JSON report. |
| `semver-type` | `major`, `minor` or `patch` (no API change) when one whole module was analyzed completely and its advice is known; otherwise empty. This is API-only advice, not a release recommendation. |
| `output` | The text report, truncated to 32 KiB. |
| `output-truncated`, `summary-truncated` | `true` when `output` or the job summary (128 KiB) was truncated. |
| `version`, `revision` | The installed `gsfc` release and its verified source commit. |

Use the step result to decide whether to proceed. Even with
`analysis-complete: true`, a breaking change can fail the step. The example
uses `if: always()` to upload the report even when the check fails.

`output` contains text from the analyzed code, such as constant values. Pass
it to a script through `env:` rather than writing `${{ }}` inside `run:`.

### Runners

- Linux, macOS and Windows runners on x64 or ARM64. Analysis targets do not
  need to match the runner.
- Go 1.26.0 or newer, for example from `actions/setup-go`.
- The GitHub CLI (`gh`) and `tar`, which GitHub-hosted runners include.
  Self-hosted runners also need runner version 2.327.1 or later.
- Only `contents: read` permission.

## Docker

The image `ghcr.io/dariuszporowski/go-surface` includes `gsfc` and Go for
Linux on x64 and ARM64. In CI, pin an exact version such as `0.2.0`.

The minor tag `0.2` tracks the newest stable release in that series.
The `latest` tag tracks the newest stable release overall. The workflow
updates these tags only after the published image and Action pass their
checks. Prereleases get only their version tag.

Mount the repository at `/src` and pass `gsfc` arguments after the image
name:

```sh
docker run --rm -v "$PWD:/src:ro" ghcr.io/dariuszporowski/go-surface:latest v1.2.3
```

The container runs as an unprivileged user and only reads the repository.
To save a report, redirect standard output on the host, for example
`--format json > report.json`. The container user cannot write to your
directories.

To run `gsfc` as if it were installed, add this function to your shell
profile on Linux or macOS. It mounts the current directory at the same path.
In a [linked worktree](https://git-scm.com/docs/git-worktree), it also
mounts the main repository's `.git` directory, which the worktree points to:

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

To avoid downloading dependencies on every run, mount a volume at `/go`.
That's the image's `GOPATH`, where Go keeps the module cache:

```sh
docker run --rm -v gsfc-go:/go -v "$PWD:/src:ro" ghcr.io/dariuszporowski/go-surface:latest v1.2.3
```

Once the volume holds the dependencies of both versions, or if the module
is vendored, you can also cut off the network: add `--network none` before
the image name and `--offline` after it.

- To check which version of Go the image uses, run
  `docker run --rm --entrypoint go ghcr.io/dariuszporowski/go-surface:latest version`
  before the comparison. If your module requires a newer Go release, the
  check will fail. Use a newer image or the binary.
- `--cgo` works; the image includes GCC.
- Private modules need `GOPRIVATE` and credentials passed into the
  container, and Git URLs over SSH need your SSH agent.
- [Verify the image](SECURITY.md#verifying-a-release) like a release archive.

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

- Empty `Request` fields take the CLI defaults: `ModeDirect`, `ScopeModule`,
  `FailOnBreaking`, and one build context for this machine with cgo disabled.
  The library does not read `CGO_ENABLED`.
- `Compare` can return both a result and an error. An `incomplete` or `error`
  result keeps the changes found so far and records what failed in
  `Diagnostics`. A nil result means no report was produced; errors that reject
  the request wrap `surface.ErrInvalidRequest`.
- `Compare` never modifies the request or the sources and is safe for
  concurrent use.
- By default, the analysis runs in the calling process. `surface.WithWorker`
  runs it in a child process instead, and a program that uses it must call
  `surface.RunWorker` at the start of `main`:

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

Treat untrusted pull requests as untrusted builds. Run them on a fresh,
low-privilege runner without secrets. In GitHub Actions, use `pull_request`
with `contents: read` and `persist-credentials: false`. Do not build fork
code with `pull_request_target` or on a persistent self-hosted runner.

Private temporary copies protect your checkout from routine changes. They
are not a sandbox: Go can download modules and run other tools, including a
C compiler if you enable cgo. go-surface uses the installed Go
(`GOTOOLCHAIN=local`), rejects settings such as `GOFLAGS` that could change
the check, and reports cleanup failures. Keep Go patched. For stronger
isolation, run the [Docker image](#docker) with a read-only mount and
`--network none`.

For Git URL inputs, prefer HTTPS or SSH. HTTPS access is anonymous; SSH
uses your agent and `known_hosts`. go-surface rejects embedded credentials
and ignores Git credential helpers and `GIT_SSH_COMMAND` for these inputs.
Use `GIT_ALLOW_PROTOCOL` to restrict the allowed schemes.

The Action checks the archive's SHA-256 checksum and verifies that this
repository's release workflow built it from the requested tag and commit on
a GitHub-hosted runner. It removes its token, Actions runtime and OIDC
variables, and workflow command-file variables from the analysis environment.
This prevents accidental leaks but is not isolation: other processes of the
job can still read them. Other variables you supply can still reach build
tools. With `install-only`, your later steps control the environment.

Text and JSON reports escape nonprinting characters and workflow-command
markers. Markdown reports also escape formatting from the analyzed sources.

Report vulnerabilities as described in the [security policy](SECURITY.md).

## Limitations

- go-surface compares source APIs. It does not detect changes in behavior,
  performance, serialization or binary compatibility, and it follows
  [conventional exceptions](docs/compatibility.md#exceptions), such as
  treating an added struct field as compatible.
- Only the selected modules, packages, platforms and build tags are checked.
- Git revisions cannot be read from partial clones, or when the tree contains
  submodules, `.go` files stored in Git LFS, broken or escaping symlinks, or
  file names invalid on your OS (even outside your `--package` or `--file`
  selection). For submodules or Git LFS, check out the files and compare the
  directory instead.
- A directory fails if it contains a symlink that is broken or points outside
  it, or a special file such as a socket.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for development and release notes.

## License

[MIT](LICENSE)
