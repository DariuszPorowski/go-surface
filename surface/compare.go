package surface

import (
	"context"
	"errors"
	"os"

	"github.com/dariuszporowski/go-surface/internal/diff"
)

// Option configures [Compare].
type Option interface {
	apply(*settings)
}

type optionFunc func(*settings)

func (f optionFunc) apply(s *settings) { f(s) }

type settings struct {
	worker    string
	useWorker bool
}

// WithWorker runs the analysis in a child process started from executable,
// instead of in the calling process. Before [Compare] removes the temporary
// copies of the sources, it waits for every process the worker started to
// stop, and terminates any that keep running. If it cannot confirm that they
// stopped, it reports an error and keeps the copies. The executable must call
// [RunWorker] at the start of main; pass the result of [os.Executable] to
// reuse the current program.
//
// It also keeps the standard output of the calling process clean. The analysis
// uses golang.org/x/exp/apidiff, which can print debugging lines there.
func WithWorker(executable string) Option {
	return optionFunc(func(s *settings) { s.worker, s.useWorker = executable, true })
}

// Engine seams that tests replace to inject outcomes.
var (
	analyzeInProcess = diff.CompareInProcess
	analyzeInWorker  = diff.Compare
)

// Compare analyzes request and returns its report.
//
// Empty fields of request take defaults first: Mode becomes [ModeDirect],
// Load.Scope.Kind [ScopeModule], Load.Scope.FileMode [FileModePackage] for
// [ScopeFile], Policy.FailOn [FailOnBreaking], and Tool the identity of the
// linked go-surface module. An invalid request returns an error wrapping
// [ErrInvalidRequest] and a nil Result.
//
// By default the analysis runs in the calling process; use [WithWorker] for
// process isolation. Compare reads the sources through temporary copies,
// never modifies the sources or request, and is safe for concurrent use.
//
// A non-nil Result is a validated report and may accompany a non-nil error: a
// [StatusIncomplete] report explains the unavailable analysis in its
// Diagnostics, and an operational failure after reporting yields a
// [StatusError] report. A [StatusComplete] report is never accompanied by an
// error. A nil Result means no report was produced, including when ctx is
// canceled. Use [Result.ExitCode] to apply the failure policy.
func Compare(ctx context.Context, request Request, options ...Option) (*Result, error) {
	var s settings
	for _, option := range options {
		if option != nil {
			option.apply(&s)
		}
	}
	if s.useWorker && s.worker == "" {
		return nil, errors.New("worker executable must not be empty")
	}
	internal, err := request.engine()
	if err != nil {
		return nil, err
	}
	var result *diff.Result
	if s.useWorker {
		result, err = analyzeInWorker(ctx, internal, s.worker)
	} else {
		result, err = analyzeInProcess(ctx, internal)
	}
	if result == nil {
		return nil, err
	}
	if err != nil && result.Status == diff.Complete {
		if errors.Is(err, context.Canceled) {
			result.MarkExecutionFailure("execution.canceled", "analysis was canceled after reporting")
		} else {
			result.MarkExecutionFailure("execution.error", "analysis returned an error after a complete report")
		}
	}
	public := publicResult(*result)
	return &public, err
}

// RunWorker serves the analysis that [Compare] delegated through [WithWorker]
// when the current process was started as that worker, and reports the exit
// code the process must terminate with. For any other invocation it returns
// ok == false without side effects. Call it before parsing flags:
//
//	func main() {
//		if code, ok := surface.RunWorker(); ok {
//			os.Exit(code)
//		}
//		// ...
//	}
func RunWorker() (code int, ok bool) {
	args := os.Args
	if len(args) > 0 {
		args = args[1:]
	}
	if !diff.IsWorker(args, os.Getenv) {
		return 0, false
	}
	// Only the report may reach stdout. Analysis dependencies such as apidiff
	// can print debugging lines, so send any other output to stderr.
	stdout := os.Stdout
	os.Stdout = os.Stderr
	return diff.ExecuteWorker(os.Stdin, stdout, os.Stderr), true
}
