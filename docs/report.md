# JSON report reference

The CLI (`gsfc --format json`), the Action (`report-path`) and the Go library
([`surface.Result`](https://pkg.go.dev/github.com/dariuszporowski/go-surface/surface#Result))
use the same JSON format. Each release archive includes the [schema](../schemas/report-v0.schema.json).
`gsfc --report-schema-version` prints `0`.

If you parse reports, pin the go-surface version. Before v1.0.0, a minor
release can change the format.

## Reading a report

Even a failed run can produce a report. Before approving a change, check
the CLI exit code or the Action step result alongside the report's `status`:

| Status | Meaning | Exit code |
| --- | --- | --- |
| `complete` | go-surface checked everything you selected. The `failOn` policy determines the exit code. | `0` or `1` |
| `incomplete` | go-surface couldn't check part of the selection or classify a change. Read `diagnostics` and any `unknown` findings. | `2` |
| `error` | The analysis couldn't run or a later step failed, such as removing temporary files. | `2` |

For `incomplete` and `error` reports, `changes` keeps the findings so far.
Even if one is breaking, `apiChange` and version advice for the whole run
are `unknown`.

`summary` counts changes to the selected API, including the dependency
types it exposes. `dependencySummary` counts changes that affect only
dependencies.

## Top-level fields

| Field | Description |
| --- | --- |
| `schemaVersion` | Always `0`. |
| `tool` | Program `version` and `revision`, comparison `engine` (`go-surface-compat`) and `policy` (`go-public-source-v0`). |
| `status` | `complete`, `incomplete` or `error`. |
| `apiChange` | `none`, `compatible`, `breaking` or `unknown`. It is `unknown` unless `status` is `complete`. |
| `inputs` | Each source (`old` and `new`) records its `kind` (`git` or `directory`) and the `requested` side and ref. `anchorId` is the requested commit or `null` for a directory. `id` identifies the commit or directory contents compared. In `merge-base` mode, the old `id` is the merge base. |
| `scope` | The selection: `kind`, `fileMode` and `selectors`. |
| `policy` | `failOn`, `compareImports` and `offline`. |
| `contexts` | The analyzed build contexts: `id`, `goVersion`, `goos`, `goarch`, `cgo` and `tags`. The `id` also names a non-default architecture setting, such as `amd64.v3` for `GOAMD64=v3`. |
| `coverage` | Counts each module and build context pair in `requested` and either `analyzed` or `unavailable`. `completeForSelection` means the check covered everything you selected. `wholeModules` means you selected entire modules. |
| `modules` | For each module: `key`, `oldPath`, `newPath`, `status`, `apiChange`, `minimumApiBump` and `versionAdvice`. |
| `changes` | The findings, in a stable order. |
| `diagnostics` | Why the analysis is incomplete or failed, or which modules the default selection left out: `code`, `message`, and the affected build `context`, if any. |
| `summary`, `dependencySummary` | Counts of `breaking`, `compatible`, `informational` and `unknown` findings. |

`coverage.requested` is the number of modules times the number of build
contexts. For two modules in three contexts, `coverage.analyzed + coverage.unavailable`
must equal six, even for an incomplete check. The JSON Schema can't verify
these totals, so call `Result.Validate` when reading a saved report.

## Findings

Each entry in `changes` describes one finding.

| Field | Description |
| --- | --- |
| `id` | Stable identifier of the finding (a SHA-256 hex digest). |
| `ruleId` | The rule, such as `declaration.removed`. See the [compatibility policy](compatibility.md). |
| `compatibility` | `breaking`, `compatible`, `informational` or `unknown`. |
| `module` | Key of the affected module. |
| `package` | Import path of the changed package, or `null` for module-level findings. |
| `symbol` | The changed package-level name, or `null`. |
| `origin` | `direct` (a selected package), `exposed-dependency` (a dependency that your API exposes) or `dependency-only` (reported with `compareImports`). |
| `contexts` | IDs of the build contexts where the change occurs. |
| `oldLocation`, `newLocation` | Declaration location on each `side`, or `null` if missing. `file` is relative to the module and uses forward slashes. `line` and `column` start at 1. Columns count bytes. |
| `details` | Rule-specific fields. |
| `reason` | A human-readable explanation. |

### Details

Every finding has a `details` object. It can contain `old`, `new`,
`typeParameter`, `oldConstraint`, `newConstraint` and `member`. Both
go-surface and the JSON Schema reject reports missing a required field:

| Rule IDs | Always present in `details` |
| --- | --- |
| `package.added`, `module.added` | `new` |
| `package.removed`, `module.removed` | `old` |
| `package.name.changed`, `module.path.changed`, `constant.value.changed`, `requirement.*` | `old`, `new` |
| `type.parameter.arity.changed` | `old`, `new` (decimal counts) |
| `type.parameter.constraint.narrowed`, `type.parameter.constraint.widened` | `typeParameter`, `oldConstraint`, `newConstraint` |
| `type.constraint.narrowed`, `type.constraint.widened`, `type.constraint.changed` | `oldConstraint`, `newConstraint` |
| `field.added`, `field.removed`, `member.added`, `member.removed`, `method.added`, `method.value.removed`, `method.pointer.removed` | `member` |

For all other rules, every detail field is optional. These include
`apidiff.failed`, `apidiff.unclassified`, `declaration.added`,
`declaration.removed`, `declaration.kind.changed`,
`declaration.function-to-variable`, `type.changed`,
`type.comparability.lost`, `type.comparability.unqualified`,
`interface.method.added`, `interface.sealed`,
`interface.implementation.lost`, `interface.implementation.unqualified`,
`channel.direction.changed`, `channel.direction.widened` and
`numeric.underlying.widened`. They carry `old`, `new` or `member` where it
applies. For field and method findings, `old` and `new` give the member's
type on each side that has it.

## Version advice

For a stable module at v1 or later, `minimumApiBump` is `major` for a
breaking change, `minor` for a compatible change and `none` otherwise.
A bug fix can still warrant a patch release when the API bump is `none`.

`minimumApiBump` is `unknown` for incomplete checks and partial modules.
It's also `unknown` for a `v0` or prerelease baseline, where you decide
how to version the change.

`versionAdvice` records the `basis` (`api-only-stable-v1-plus`),
`baselineVersion`, `scope` (`whole-module` or `selection`) and `caveats`.
The baseline version comes from the [mapping file](../README.md#modules-and-replace-directives)
or from the old revision if that's a release tag, such as `v1.2.3` for the
root module or `tools/v1.2.3` for the module in `tools`. A module in
`tools/v2` uses `tools/v2.1.0` only if its module path ends in `/v2`.
Otherwise the tag prefix includes the full directory. If no baseline is
available, the field is `null`.

| Caveat | Meaning |
| --- | --- |
| `api-only-not-behavioral-or-numerical` | Always present: the advice considers only the API. |
| `baseline-version-unverified` | The baseline version is unknown, so the advice assumes a stable v1+ release. |
| `incomplete-analysis` | The analysis is incomplete, so the advice is `unknown`. |
| `partial-module-coverage` | Only part of the module was selected, so the advice is `unknown`. |
| `unstable-version-policy-caller-owned` | The baseline is `v0` or a prerelease, so the advice is `unknown`. |

## Diagnostics

| Code | Meaning |
| --- | --- |
| `selection.nested-modules` | For each side without a `go.work`, the message names nested modules the default check skipped. The other side may have selected them. The check can still be complete. Use `--module` to select modules explicitly, or `--module .` to check only the root without this notice. |
| `analysis.unavailable` | A module could not be analyzed in a build context, for example because of a missing dependency, generated file or C compiler. |
| `execution.worker` | The analysis process failed after it reported. |
| `execution.lifecycle` | go-surface could not confirm that analysis processes had stopped, so it kept their temporary files. |
| `execution.cleanup` | Temporary files could not be removed. Look for `go-surface-sources-*` directories in the system temporary directory. |
| `execution.error` | The analysis returned an error after a complete report. |
| `execution.canceled` | The analysis was canceled after it reported. |
| `execution.failed` | In the GitHub Action, the analysis process exited with an error after it wrote a complete report. |

## Request files

`gsfc --request request.json` reads comparison settings in the format of
[`surface.Request`](https://pkg.go.dev/github.com/dariuszporowski/go-surface/surface#Request).
The CLI rejects unknown fields. With `--request`, you can use output flags
such as `--format` and `--output`, but not comparison flags.

Set both sources, `mode`, `load.scope.kind` and `policy.failOn`. File scope
also requires `load.scope.fileMode`. The library can supply defaults for
the mode, scope and policy, but a request file must specify them. Omit
`contexts` or leave it empty to use this machine with cgo disabled.

```json
{
  "old": {"kind": "git", "root": ".", "ref": "v1.2.3"},
  "new": {"kind": "directory", "root": "."},
  "mode": "direct",
  "load": {"scope": {"kind": "package", "selectors": {"packages": ["./api/..."]}}},
  "contexts": [{"goos": "linux", "goarch": "amd64"}],
  "policy": {"failOn": "breaking"}
}
```
