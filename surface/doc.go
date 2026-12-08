// Package surface compares the public Go source API of two module revisions
// and classifies every change as breaking, compatible, informational or
// unknown.
//
// It is the library behind the gsfc command and the go-surface GitHub Action:
// both build a [Request], call [Compare] and present the [Result] with
// [Render].
//
//	result, err := surface.Compare(ctx, surface.Request{
//		Old: surface.GitSource(".", "v1.2.3"),
//		New: surface.DirectorySource("."),
//	})
//	if result == nil {
//		return err // no report was produced
//	}
//	switch result.ExitCode() {
//	case 1:
//		// the API changes fail the policy: a breaking change by default
//	case 2:
//		// incomplete analysis or error; see err and result.Diagnostics
//	}
//
// # Prerequisites
//
// Analysis runs the installed go command (stable Go 1.26.0 or newer) and never
// downloads a toolchain. Git sources do not need a Git executable. Each source
// is copied into a private temporary directory, so caller checkouts are never
// modified. Git URLs fetch the requested refs and their history into temporary
// repositories; local paths never fetch, and offline policy rejects Git URLs.
// The copies are not a sandbox: analysis runs the go command on the sources,
// as a build does.
//
// # Reports
//
// The JSON fields of [Request] are the ones gsfc --request reads. A request
// file must specify the mode, scope kind, failure policy and, for file
// scope, the file mode; [Compare] supplies defaults for these fields.
// [Result] marshals to the JSON report in schemas/report-v0.schema.json.
// A complete report covers only the selected sources and build contexts.
// Use tests for runtime behavior and a separate check for binary compatibility.
//
// # Process isolation
//
// By default [Compare] analyzes in the calling process. [WithWorker] moves
// the analysis into a child process and waits for its go commands to stop
// before removing temporary files. If it cannot confirm they have stopped,
// it reports an error and keeps those files. A program that uses
// [WithWorker] must call [RunWorker] at the start of main.
package surface
