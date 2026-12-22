package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/dariuszporowski/go-surface/internal/diff"
	"github.com/dariuszporowski/go-surface/internal/report"
	"github.com/dariuszporowski/go-surface/surface"
	"github.com/spf13/cobra"
)

// Options carries parsed command-line state; the library consumes only Request.
type Options struct {
	RepoPath        string
	CompareImports  bool
	PrintCompatible bool
	Request         *surface.Request
	Format          string
	Output          string
}

type comparisonFlags struct {
	oldDir, newDir, oldRoot, newRoot, oldRef, newRef            string
	requestFile, mappingFile, contextsFile                      string
	mode, scope, fileMode, failOn                               string
	modules, packages, files, oldFiles, newFiles, targets, tags []string
	offline, cgo, internal                                      bool
	timeout                                                     time.Duration
}

func readJSON[T any](filename string, target *T) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	return errors.Join(decodeJSON(file, target), file.Close())
}

func decodeJSON[T any](r io.Reader, target *T) error {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&target); err != nil {
		return err
	}
	if target == nil {
		return errors.New("JSON null is not a structured input")
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
}

func (f *comparisonFlags) bind(c *cobra.Command, opts *Options) {
	flags := c.Flags()
	flags.StringVar(&f.oldDir, "old-dir", "", "Old side: local directory (files on disk, including uncommitted edits)")
	flags.StringVar(&f.newDir, "new-dir", "", "New side: local directory (files on disk, including uncommitted edits)")
	flags.StringVar(&f.oldRoot, "old-root", "", "Old side: Git repository path or URL (default --repo-path)")
	flags.StringVar(&f.newRoot, "new-root", "", "New side: Git repository path or URL (default --repo-path)")
	flags.StringVar(&f.oldRef, "old-ref", "", "Old side: Git revision (instead of OLD_REF)")
	flags.StringVar(&f.newRef, "new-ref", "", "New side: Git revision (instead of NEW_REF; default HEAD)")
	flags.StringVar(&f.mode, "mode", "direct", "Comparison mode: direct, or merge-base to start from the common ancestor")
	flags.StringVar(&f.scope, "scope", "module", "What to analyze: module, package or file")
	flags.StringArrayVar(&f.modules, "module", nil, "Module directory relative to the source root; repeatable (default: root module or go.work members)")
	flags.StringArrayVar(&f.packages, "package", nil, "Package pattern for --scope package, such as ./api/...; repeatable")
	flags.StringArrayVar(&f.files, "file", nil, "File relative to the source root for --scope file; repeatable")
	flags.StringVar(&f.fileMode, "file-mode", "package", "How --scope file loads files: package (with sibling files) or isolated")
	flags.StringArrayVar(&f.oldFiles, "old-file", nil, "Old file for --file-mode isolated, relative to the module; repeatable")
	flags.StringArrayVar(&f.newFiles, "new-file", nil, "New file for --file-mode isolated, relative to the module; repeatable")
	flags.StringArrayVar(&f.targets, "target", nil, "Build target as GOOS/GOARCH; repeatable (default: this machine)")
	flags.StringSliceVar(&f.tags, "tags", nil, "Build tags, comma-separated")
	flags.BoolVar(&f.cgo, "cgo", false, "Enable cgo (needs a C compiler; default: CGO_ENABLED or false)")
	flags.BoolVar(&f.offline, "offline", false, "Reject Git URLs and disable Go module downloads; dependencies must be cached or vendored")
	flags.BoolVar(&f.internal, "include-internal", false, "Also analyze internal packages")
	flags.StringVar(&f.failOn, "fail-on", "breaking", "When to exit 1: breaking (breaking changes), any (any change, even informational) or never")
	flags.StringVar(&opts.Format, "format", "text", "Report format: text, json or markdown")
	flags.StringVar(&opts.Output, "output", "", "Write the report to this file instead of stdout (outside the analyzed sources)")
	flags.StringVar(&f.requestFile, "request", "", "Read the complete comparison from a JSON request file")
	flags.StringVar(&f.mappingFile, "mapping", "", "JSON file that pairs modules or maps local replace directives")
	flags.StringVar(&f.contextsFile, "contexts", "", "JSON file listing build contexts (instead of --target, --tags and --cgo)")
	flags.DurationVar(&f.timeout, "timeout", 0, "Stop the analysis after this long, such as 10m (default: no limit)")
}

func (f comparisonFlags) normalize(c *cobra.Command, args []string, opts *Options, metadata Metadata) error {
	if !slices.Contains([]string{"text", "json", "markdown"}, opts.Format) {
		return errors.New("format must be text, json or markdown")
	}
	if f.timeout < 0 {
		return errors.New("timeout cannot be negative")
	}
	var request surface.Request
	if f.requestFile != "" {
		if len(args) > 0 {
			return errors.New("--request conflicts with positional revisions")
		}
		for _, name := range []string{"repo-path", "old-dir", "new-dir", "old-root", "new-root", "old-ref", "new-ref", "mode", "scope", "module", "package", "file", "file-mode", "old-file", "new-file", "target", "tags", "cgo", "offline", "include-internal", "fail-on", "compare-imports", "mapping", "contexts"} {
			if c.Flags().Changed(name) {
				return fmt.Errorf("--request conflicts with --%s", name)
			}
		}
		if err := readJSON(f.requestFile, &request); err != nil {
			return fmt.Errorf("read request: %w", err)
		}
		// A request file is complete: unlike library callers, it gets no
		// defaults beyond the host build context.
		scope := request.Load.Scope
		if request.Mode == "" || scope.Kind == "" || request.Policy.FailOn == "" || (scope.Kind == surface.ScopeFile && scope.FileMode == nil) {
			return errors.New("request must set mode, load.scope.kind, policy.failOn and, for file scope, load.scope.fileMode")
		}
	} else {
		if f.mode == "" || f.scope == "" || f.failOn == "" {
			return errors.New("--mode, --scope and --fail-on cannot be empty")
		}
		// An empty value, such as an unset CI variable, must not fall back to
		// a default side such as HEAD.
		for _, name := range []string{"repo-path", "old-dir", "new-dir", "old-root", "new-root", "old-ref", "new-ref"} {
			if c.Flags().Changed(name) && c.Flags().Lookup(name).Value.String() == "" {
				return fmt.Errorf("--%s cannot be empty", name)
			}
		}
		if len(args) > 0 {
			if f.oldDir != "" || f.newDir != "" || f.oldRef != "" || f.newRef != "" {
				return errors.New("positional revisions conflict with explicit sources")
			}
			f.oldRef = args[0]
			f.newRef = "HEAD"
			if len(args) == 2 {
				f.newRef = args[1]
			}
		}
		if f.oldRoot == "" {
			f.oldRoot = opts.RepoPath
		}
		if f.newRoot == "" {
			f.newRoot = opts.RepoPath
		}
		if (f.oldDir != "" && (f.oldRef != "" || c.Flags().Changed("old-root"))) ||
			(f.newDir != "" && (f.newRef != "" || c.Flags().Changed("new-root"))) {
			return errors.New("directory and Git sources conflict on the same side")
		}
		if f.oldDir == "" && f.oldRef == "" {
			return errors.New("requires OLD_REF or explicit --old-dir/--old-ref")
		}
		if f.newDir == "" && f.newRef == "" {
			if f.oldDir != "" {
				return errors.New("mixed directory/Git comparison requires explicit --new-ref")
			}
			f.newRef = "HEAD"
		}
		request.Old = surface.GitSource(f.oldRoot, f.oldRef)
		request.New = surface.GitSource(f.newRoot, f.newRef)
		if f.oldDir != "" {
			request.Old = surface.DirectorySource(f.oldDir)
		}
		if f.newDir != "" {
			request.New = surface.DirectorySource(f.newDir)
		}
		request.Mode = surface.Mode(f.mode)
		request.Policy = surface.Policy{FailOn: surface.FailOn(f.failOn), CompareImports: opts.CompareImports, Offline: f.offline}
		request.Load = surface.LoadOptions{
			Scope:           surface.Scope{Kind: surface.ScopeKind(f.scope), Selectors: surface.Selectors{Modules: f.modules, Packages: f.packages, Files: f.files}},
			IncludeInternal: f.internal, OldFiles: f.oldFiles, NewFiles: f.newFiles,
		}
		if f.scope == "file" || c.Flags().Changed("file-mode") {
			request.Load.Scope.FileMode = new(surface.FileMode(f.fileMode))
		}
		if f.mappingFile != "" {
			if err := readJSON(f.mappingFile, &request.Load.Mapping); err != nil {
				return fmt.Errorf("read mapping: %w", err)
			}
		}
		if f.contextsFile != "" {
			for _, name := range []string{"target", "tags", "cgo"} {
				if c.Flags().Changed(name) {
					return fmt.Errorf("--contexts conflicts with --%s", name)
				}
			}
			if err := readJSON(f.contextsFile, &request.Contexts); err != nil {
				return fmt.Errorf("read contexts: %w", err)
			}
			if len(request.Contexts) == 0 {
				return errors.New("contexts must not be empty")
			}
		} else {
			if !c.Flags().Changed("cgo") {
				if value := os.Getenv("CGO_ENABLED"); value != "" {
					if value != "0" && value != "1" {
						return errors.New("CGO_ENABLED must be 0 or 1")
					}
					f.cgo = value == "1"
				}
			}
			if len(f.targets) == 0 {
				f.targets = []string{""}
			}
			for _, target := range f.targets {
				build := surface.BuildContext{Cgo: f.cgo, Tags: slices.Clone(f.tags)}
				if target != "" {
					parts := strings.Split(target, "/")
					if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
						return errors.New("target must be GOOS/GOARCH")
					}
					build.GOOS, build.GOARCH = parts[0], parts[1]
				} else if c.Flags().Changed("target") {
					return errors.New("target cannot be empty")
				}
				request.Contexts = append(request.Contexts, build)
			}
		}
	}
	request.Tool = surface.Tool{Version: metadata.Version, Revision: metadata.Revision, Engine: diff.EngineID, Policy: diff.PolicyID}
	if err := request.Validate(); err != nil {
		return err
	}
	opts.Request = &request
	return nil
}

// compare is a package-private seam; tests replace it to hand the command a
// result together with an error.
var compare = surface.Compare

// protectedRoots lists the caller-owned locations request reads.
func protectedRoots(ctx context.Context, request surface.Request) ([]string, error) {
	source := func(s surface.Source) diff.Source { return diff.Source{Kind: string(s.Kind), Root: s.Root, Ref: s.Ref} }
	replacements := make([]diff.ReplacementMapping, 0, len(request.Load.Mapping.Replacements))
	for _, mapping := range request.Load.Mapping.Replacements {
		replacements = append(replacements, diff.ReplacementMapping(mapping))
	}
	return diff.ProtectedRoots(ctx, source(request.Old), source(request.New), replacements)
}

func runComparison(ctx context.Context, out io.Writer, opts Options) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	request := *opts.Request
	var roots []string
	if opts.Output != "" {
		roots, err = protectedRoots(ctx, request)
		if err != nil {
			return err
		}
		if _, err = report.OutputPath(opts.Output, roots); err != nil {
			return err
		}
	}
	// The CLI keeps analysis in an owned worker process of its own executable.
	result, analysisErr := compare(ctx, request, surface.WithWorker(executable))
	if result == nil {
		return analysisErr
	}
	presentation := surface.RenderOptions{Format: surface.Format(opts.Format), PrintCompatible: opts.PrintCompatible}
	render := func(w io.Writer) error { return surface.Render(w, *result, presentation) }
	var outputErr error
	if opts.Output != "" {
		outputErr = report.Publish(opts.Output, roots, render)
	} else {
		outputErr = render(out)
	}
	if err := errors.Join(reportError(*result, analysisErr), outputErr); err != nil {
		return err
	}
	if code := result.ExitCode(); code != 0 {
		return &ExitError{Code: code, Err: fmt.Errorf("the API changes fail --fail-on %s", result.Policy.FailOn)}
	}
	return nil
}

// reportError explains an error that came with a report by the report's
// diagnostics and unknown findings, which say more than the worker's exit
// status. Cancellation is kept as is, so that it still exits with 130.
func reportError(result surface.Result, err error) error {
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	lines := []string{"the analysis is incomplete:"}
	if result.Status == surface.StatusError {
		lines[0] = "the analysis failed:"
	}
	if unknown := result.Summary.Unknown + result.DependencySummary.Unknown; unknown > 0 {
		lines = append(lines, fmt.Sprintf("  unclassified API changes: %d; review the unknown findings in the report", unknown))
	}
	for _, diagnostic := range result.Diagnostics {
		if diagnostic.Code == diff.NestedModules {
			continue
		}
		line := "  " + diagnostic.Code + ": " + diagnostic.Message
		if diagnostic.Context != nil {
			line += " [" + *diagnostic.Context + "]"
		}
		lines = append(lines, line)
	}
	if len(lines) == 1 {
		return err
	}
	return errors.New(strings.Join(lines, "\n"))
}
