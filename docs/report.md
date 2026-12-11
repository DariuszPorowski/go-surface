# JSON report reference

The CLI (`gsfc --format json`), the Action (`report-path`) and the Go library
([`surface.Result`](https://pkg.go.dev/github.com/dariuszporowski/go-surface/surface#Result))
use the same JSON format. The [schema](../schemas/report-v0.schema.json) is
also in each release archive. `gsfc --report-schema-version` prints `0`.
Pin the go-surface version if you parse reports: before v1.0.0, a minor
release can change the format.

## Reading a report

Check the CLI exit code or Action step result before using a report to
approve a change. The file can exist after a failed run. Its `status` tells
you what the analysis covered:

| Status | Meaning | Exit code |
| --- | --- | --- |
| `complete` | The whole selection was analyzed. The exit code follows the `failOn` policy. | `0` or `1` |
| `incomplete` | Part of the selection could not be analyzed or a change could not be classified. Read `diagnostics` and any `unknown` findings. | `2` |
| `error` | Nothing could be analyzed, or the run failed afterwards, for example while removing temporary files. | `2` |

Read `changes` for individual findings, including the ones confirmed before
an incomplete or failed check. In those two cases, `apiChange` and version
advice are `unknown`, even if the report already lists a breaking change.
`summary` counts changes to the selected API, including dependency types it
exposes. `dependencySummary` counts changes confined to dependencies.

## Top-level fields

| Field | Description |
| --- | --- |
| `schemaVersion` | Always `0`. |
| `tool` | `version` and `revision` of the program that wrote the report, and the `engine` (`go-surface-compat`) and `policy` (`go-public-source-v0`) identities. |
| `status` | `complete`, `incomplete` or `error`. |
| `apiChange` | `none`, `compatible`, `breaking` or `unknown`. It is `unknown` unless `status` is `complete`. |
| `inputs` | `old` and `new` each record the source `kind` (`git` or `directory`) and the `requested` side and ref. `anchorId` is the requested commit, or `null` for a directory. `id` identifies the commit or directory contents actually compared. In `merge-base` mode, the old `id` is the merge base. |
| `scope` | The selection: `kind`, `fileMode` and `selectors`. |
| `policy` | `failOn`, `compareImports` and `offline`. |
| `contexts` | The analyzed build contexts: `id`, `goVersion`, `goos`, `goarch`, `cgo` and `tags`. The `id` also names a non-default architecture setting, such as `amd64.v3` for `GOAMD64=v3`. |
| `coverage` | Counts module and build-context pairs as `requested`, `analyzed` or `unavailable`. `completeForSelection` tells you whether the check covered the full selection; `wholeModules` tells you whether that selection covered entire modules. |
| `modules` | For each module: `key`, `oldPath`, `newPath`, `status`, `apiChange`, `minimumApiBump` and `versionAdvice`. |
| `changes` | The findings, in a stable order. |
| `diagnostics` | Why the analysis is incomplete or failed: `code`, `message`, and the affected build `context`, if any. |
| `summary`, `dependencySummary` | Counts of `breaking`, `compatible`, `informational` and `unknown` findings. |

## Findings

Each entry in `changes` has these fields:

| Field | Description |
| --- | --- |
| `id` | Stable identifier of the finding (a SHA-256 hex digest). |
| `ruleId` | The rule, such as `declaration.removed`. See the [compatibility policy](compatibility.md). |
| `compatibility` | `breaking`, `compatible`, `informational` or `unknown`. |
| `module` | Key of the module the finding belongs to. |
| `package` | Import path of the changed package, or `null` for module-level findings. |
| `symbol` | The changed package-level name, or `null`. |
| `origin` | `direct` (a selected package), `exposed-dependency` (a dependency that your API exposes) or `dependency-only` (reported with `compareImports`). |
| `contexts` | IDs of the build contexts in which the finding was observed. |
| `oldLocation`, `newLocation` | Where to find the declaration on each `side`: `file` is relative to the module and uses forward slashes. `line` and `column` start at 1; the column counts bytes. A missing location is `null`. |
| `details` | Typed facts about the change; see below. |
| `reason` | A human-readable explanation. |

### Details

Every finding has a `details` object, which can contain `old`, `new`,
`typeParameter`, `oldConstraint`, `newConstraint` and `member`. The rules in
this table always include the listed fields; both the JSON Schema and
go-surface reject a report in which one of them is missing.

| Rule IDs | Always present in `details` |
| --- | --- |
| `package.added`, `module.added` | `new` |
| `package.removed`, `module.removed` | `old` |
| `package.name.changed`, `package.path.changed`, `module.path.changed`, `constant.value.changed`, `requirement.*` | `old`, `new` |
| `type.parameter.arity.changed` | `old`, `new` (decimal counts) |
| `type.parameter.constraint.narrowed`, `type.parameter.constraint.widened` | `typeParameter`, `oldConstraint`, `newConstraint` |
| `type.constraint.narrowed`, `type.constraint.widened`, `type.constraint.changed` | `oldConstraint`, `newConstraint` |
| `field.added`, `field.removed`, `member.added`, `member.removed`, `method.added`, `method.value.removed`, `method.pointer.removed` | `member` |

Any other rule can omit any detail field, so treat its details as optional.
This includes `apidiff.unclassified`, `declaration.added`,
`declaration.removed`, `declaration.kind.changed`,
`declaration.function-to-variable`, `type.changed`,
`type.comparability.lost`, `interface.method.added`, `interface.sealed`,
`interface.implementation.lost`, `interface.implementation.unqualified`,
`channel.direction.changed`, `channel.direction.widened` and
`numeric.underlying.widened`. They carry `old`, `new` or `member` only when
the subject is declared in the compared package. For field and method
findings, `old` and `new` give the member's type on each side that has it.

## Version advice

For a stable v1 or later module, `minimumApiBump` is `major` for a breaking
change, `minor` for a compatible change and `none` otherwise. It covers the
API only: a bug fix can still need a patch release when the bump is `none`.

`minimumApiBump` is `unknown` when the analysis is incomplete, when the
selection is not whole modules, or when the baseline version is `v0` or a
prerelease, where semantic versioning leaves the decision to you.

`versionAdvice` explains the advice: its `basis` (`api-only-stable-v1-plus`),
the `baselineVersion` from the [mapping file](../README.md#modules-and-replace-directives)
(or `null`), its `scope` (`whole-module` or `selection`) and its `caveats`:

| Caveat | Meaning |
| --- | --- |
| `api-only-not-behavioral-or-numerical` | Always present: the advice considers only the API. |
| `baseline-version-unverified` | No baseline version was given, so the advice assumes a stable v1+ release. |
| `incomplete-analysis` | The analysis is incomplete, so the advice is `unknown`. |
| `partial-module-coverage` | Only part of the module was selected, so the advice is `unknown`. |
| `unstable-version-policy-caller-owned` | The baseline is `v0` or a prerelease, so the advice is `unknown`. |

## Diagnostics

| Code | Meaning |
| --- | --- |
| `analysis.unavailable` | A module could not be analyzed in a build context, for example because of a missing dependency, generated file or C compiler. |
| `execution.worker` | The analysis process failed after it reported. |
| `execution.lifecycle` | go-surface could not confirm that analysis processes had stopped, so it kept their temporary files. |
| `execution.cleanup` | Temporary files could not be removed. Look for `go-surface-sources-*` directories in the system temporary directory. |
| `execution.error` | The analysis returned an error after a complete report. |
| `execution.canceled` | The analysis was canceled after it reported. |
| `execution.failed` | In the GitHub Action, the analysis process exited with an error after it wrote a complete report. |

## Request files

`gsfc --request request.json` reads a whole comparison from a file that
contains the JSON form of
[`surface.Request`](https://pkg.go.dev/github.com/dariuszporowski/go-surface/surface#Request).
Unknown fields are rejected, and comparison flags cannot be combined with
`--request`; output flags such as `--format` and `--output` still apply.

Set both sources, `mode`, `load.scope.kind` and `policy.failOn`. File scope
also requires `load.scope.fileMode`. The library can fill in those mode and
policy defaults; a request file must spell them out. Omit `contexts` or leave
it empty to use this machine with cgo disabled.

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
