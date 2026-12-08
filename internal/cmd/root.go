package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dariuszporowski/go-surface/internal/report"
	"github.com/dariuszporowski/go-surface/surface"
	"github.com/spf13/cobra"
)

type Metadata struct {
	Version  string
	Revision string
	Date     string
}

type Runner func(context.Context, Options) error

type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string { return e.Err.Error() }
func (e *ExitError) Unwrap() error { return e.Err }

func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, context.Canceled) {
		return 130
	}
	if exit, ok := errors.AsType[*ExitError](err); ok {
		return exit.Code
	}
	return 2
}

func NewCommand(metadata Metadata, runner Runner) *cobra.Command {
	var opts Options
	var schema bool
	var flags comparisonFlags
	c := &cobra.Command{
		Use:           "gsfc OLD_REF [NEW_REF]",
		Short:         "Compare public Go APIs and report breaking changes",
		SilenceErrors: true,
		SilenceUsage:  true,
		Version:       fmt.Sprintf("%s (revision %s, built %s)", metadata.Version, metadata.Revision, metadata.Date),
		Args: func(_ *cobra.Command, args []string) error {
			if schema {
				if len(args) != 0 {
					return errors.New("--report-schema-version does not accept source arguments")
				}
				return nil
			}
			if len(args) > 2 || (len(args) > 0 && args[0] == "") || (len(args) == 2 && args[1] == "") {
				return errors.New("accepts OLD_REF and optionally NEW_REF (default HEAD), or explicit sources")
			}
			return nil
		},
		RunE: func(c *cobra.Command, args []string) error {
			if schema {
				_, err := fmt.Fprintln(c.OutOrStdout(), surface.SchemaVersion)
				return err
			}
			if err := flags.normalize(c, args, &opts, metadata); err != nil {
				return err
			}
			ctx := c.Context()
			if flags.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, flags.timeout)
				defer cancel()
			}
			var err error
			if runner != nil {
				err = runner(ctx, opts)
			} else {
				err = runComparison(ctx, c.OutOrStdout(), opts)
			}
			if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("the analysis did not finish within --timeout %s", flags.timeout)
			}
			return err
		},
	}
	c.SetVersionTemplate("{{.Version}}\n")
	c.Long = `Compare public Go APIs between two versions of a module and report
breaking and compatible changes.

Each side of the comparison is a Git revision or a local directory:

  Git revision     committed files only, from a local repository or a Git URL
                   (OLD_REF NEW_REF with --repo-path, or --old-ref/--new-ref
                   with --old-root/--new-root)
  Local directory  files on disk, including uncommitted edits
                   (--old-dir/--new-dir)

Sources are read into temporary copies; your repositories and directories are
never modified. Git URLs are fetched into temporary repositories. --offline
rejects Git URLs and disables Go module downloads.

Analysis needs stable Go 1.26.0 or newer on PATH. Reading a Git revision
does not require a git executable, but Go may need one to download modules.
Treat untrusted code as you would when building it.

Exit codes: 0 passed, 1 the API change fails --fail-on, 2 error or incomplete
analysis, 130 interrupted.`
	c.Example = `  # Compare a release tag with HEAD of the current repository
  gsfc v1.2.3

  # Compare a release with the files on disk, including uncommitted edits
  gsfc --old-ref v1.2.3 --new-dir .

  # Compare two directories and save a JSON report
  gsfc --old-dir ./before --new-dir ./after --format json --output report.json

  # Check selected packages for two platforms
  gsfc v1.2.3 main --scope package --package ./api/... --target linux/amd64 --target windows/amd64

  # Compare two tags of a remote repository
  gsfc v1.2.3 v1.3.0 --repo-path https://github.com/owner/repo.git`
	c.Flags().StringVar(&opts.RepoPath, "repo-path", ".", "Git repository path or URL for both sides")
	c.Flags().BoolVar(&opts.CompareImports, "compare-imports", false, "Also report dependency API changes that the public API does not expose")
	c.Flags().BoolVar(&opts.PrintCompatible, "print-compatible", false, "Include compatible changes in text and Markdown output")
	c.Flags().BoolVar(&schema, "report-schema-version", false, "Print the JSON report schema version and exit")
	flags.bind(c, &opts)
	c.AddCommand(githubCommand(metadata))
	return c
}

func Execute(ctx context.Context, args []string, out, stderr io.Writer, metadata Metadata) int {
	c := NewCommand(metadata, nil)
	c.SetArgs(args)
	c.SetOut(out)
	c.SetErr(stderr)
	err := c.ExecuteContext(ctx)
	if err != nil {
		// Every line is escaped and prefixed, so error text cannot start a
		// terminal or workflow-command line of its own.
		for line := range strings.SplitSeq(err.Error(), "\n") {
			if _, writeErr := fmt.Fprintln(stderr, "gsfc:", report.Literal(line)); writeErr != nil {
				return 2
			}
		}
	}
	return ExitCode(err)
}
