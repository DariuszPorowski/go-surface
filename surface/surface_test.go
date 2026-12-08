package surface_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/testutil"
	"github.com/dariuszporowski/go-surface/surface"
)

// TestMain routes the worker first, as any program using WithWorker must, so
// the test binary can serve its own isolated analyses.
func TestMain(m *testing.M) {
	if code, ok := surface.RunWorker(); ok {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func module(t *testing.T, api string) string {
	t.Helper()
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module example.com/lib\n\ngo 1.26.0\n")
	testutil.Write(t, root, "lib/lib.go", "package lib\n\n"+api)
	return root
}

func TestCompare(t *testing.T) {
	old := module(t, "func Kept() {}\n\nfunc Removed() {}\n")
	new := module(t, "func Kept() {}\n\nfunc Added() {}\n")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reports := map[string][]byte{}
	for name, options := range map[string][]surface.Option{
		"in-process": nil,
		"worker":     {surface.WithWorker(executable)},
	} {
		t.Run(name, func(t *testing.T) {
			request := surface.Request{
				Old: surface.DirectorySource(old), New: surface.DirectorySource(new),
				Contexts: []surface.BuildContext{{Tags: []string{"zeta", "alpha"}}},
				Policy:   surface.Policy{Offline: true},
			}
			before, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			result, err := surface.Compare(context.Background(), request, options...)
			if err != nil || result == nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
			if after, _ := json.Marshal(request); !bytes.Equal(before, after) {
				t.Fatalf("Compare modified the request:\n%s\n%s", before, after)
			}
			if result.Status != surface.StatusComplete || result.APIChange != surface.APIChangeBreaking || result.ExitCode() != 1 {
				t.Fatalf("status=%s api=%s exit=%d", result.Status, result.APIChange, result.ExitCode())
			}
			if result.Scope.Kind != surface.ScopeModule || result.Policy.FailOn != surface.FailOnBreaking || result.Tool.Version == "" {
				t.Fatalf("defaults not applied: scope=%q failOn=%q tool=%+v", result.Scope.Kind, result.Policy.FailOn, result.Tool)
			}
			if len(result.Modules) != 1 || result.Modules[0].MinimumAPIBump != surface.BumpMajor {
				t.Fatalf("modules=%+v", result.Modules)
			}
			symbols := map[string]surface.Compatibility{}
			for _, change := range result.Changes {
				if change.Symbol != nil {
					symbols[*change.Symbol] = change.Compatibility
				}
			}
			if symbols["Removed"] != surface.CompatibilityBreaking || symbols["Added"] != surface.CompatibilityCompatible {
				t.Fatalf("changes=%v", symbols)
			}
			var buffer bytes.Buffer
			if err := surface.Render(&buffer, *result, surface.RenderOptions{Format: surface.FormatJSON}); err != nil {
				t.Fatal(err)
			}
			reports[name] = buffer.Bytes()
			var decoded surface.Result
			if err := json.Unmarshal(buffer.Bytes(), &decoded); err != nil || decoded.Validate() != nil {
				t.Fatalf("report does not round-trip: %v", err)
			}
			if !reflect.DeepEqual(decoded.Changes, result.Changes) {
				t.Fatal("rendered changes differ from the result")
			}
		})
	}
	if len(reports) == 2 && !bytes.Equal(reports["in-process"], reports["worker"]) {
		t.Fatalf("in-process and worker reports differ:\n%s\n%s", reports["in-process"], reports["worker"])
	}
}

func TestWorkerReportSurvivesStrayStdout(t *testing.T) {
	// apidiff prints a debugging line to stdout for these instantiations.
	old := module(t, "type S[T any] struct{ F T }\n\nvar A S[int]\nvar B S[string]\n")
	new := module(t, "type S[T any] struct{ F []T }\n\nvar A S[int]\nvar B S[string]\n")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	result, err := surface.Compare(context.Background(), surface.Request{
		Old: surface.DirectorySource(old), New: surface.DirectorySource(new), Policy: surface.Policy{Offline: true},
	}, surface.WithWorker(executable))
	if err != nil || result == nil || result.APIChange != surface.APIChangeBreaking {
		t.Fatalf("worker report lost: %+v %v", result, err)
	}
}

func TestCompareRejectsBeforeAnalysis(t *testing.T) {
	directory := t.TempDir()
	valid := surface.Request{Old: surface.DirectorySource(directory), New: surface.DirectorySource(directory)}
	invalid := func(change func(*surface.Request)) surface.Request {
		request := valid
		change(&request)
		return request
	}
	for name, request := range map[string]surface.Request{
		"missing-sources":      {},
		"invalid-mode":         invalid(func(r *surface.Request) { r.Mode = "sideways" }),
		"directory-merge-base": invalid(func(r *surface.Request) { r.Mode = surface.ModeMergeBase }),
		"invalid-fail-on":      invalid(func(r *surface.Request) { r.Policy.FailOn = "sometimes" }),
		"git-without-ref":      invalid(func(r *surface.Request) { r.Old = surface.GitSource(directory, "") }),
		"offline-git-url": invalid(func(r *surface.Request) {
			r.Old = surface.GitSource("https://example.invalid/repo.git", "main")
			r.Policy.Offline = true
		}),
		"package-scope":  invalid(func(r *surface.Request) { r.Load.Scope.Kind = surface.ScopePackage }),
		"foreign-engine": invalid(func(r *surface.Request) { r.Tool.Engine = "other" }),
		"invalid-tag":    invalid(func(r *surface.Request) { r.Contexts = []surface.BuildContext{{Tags: []string{"a b"}}} }),
	} {
		t.Run(name, func(t *testing.T) {
			if err := request.Validate(); !errors.Is(err, surface.ErrInvalidRequest) {
				t.Fatalf("Validate: %v", err)
			}
			if result, err := surface.Compare(context.Background(), request); result != nil || !errors.Is(err, surface.ErrInvalidRequest) {
				t.Fatalf("result=%v err=%v", result, err)
			}
		})
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	if result, err := surface.Compare(context.Background(), valid, surface.WithWorker("")); result != nil || err == nil {
		t.Fatalf("empty worker: result=%v err=%v", result, err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if result, err := surface.Compare(canceled, valid); result != nil || err == nil {
		t.Fatalf("canceled: result=%v err=%v", result, err)
	}
}

func TestCompareGitURL(t *testing.T) {
	sources := testutil.BuildMatrixSources(t, testutil.SourcePair{Old: "git", New: "git"},
		testutil.MatrixDirection{OldVariant: "with", NewVariant: "without"})
	before := testutil.Fingerprint(t, sources.Roots...)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, options := range map[string][]surface.Option{"in-process": nil, "worker": {surface.WithWorker(executable)}} {
		t.Run(name, func(t *testing.T) {
			request := surface.Request{
				Old: surface.GitSource(testutil.FileURL(t, sources.Old.Root), sources.Old.Ref),
				New: surface.GitSource(testutil.FileURL(t, sources.New.Root), sources.New.Ref),
			}
			result, err := surface.Compare(t.Context(), request, options...)
			if err != nil || result == nil {
				t.Fatalf("URL comparison: %v %v", result, err)
			}
			if result.Status != surface.StatusComplete || result.APIChange != surface.APIChangeBreaking ||
				result.ExitCode() != 1 || result.Inputs.Old.ID != sources.Old.Commit || result.Inputs.New.ID != sources.New.Commit {
				t.Fatalf("wrong URL result: %+v", result)
			}
		})
	}
	if after := testutil.Fingerprint(t, sources.Roots...); after != before {
		t.Fatal("URL library comparison changed caller sources")
	}
}

func TestRender(t *testing.T) {
	var result surface.Result
	if err := json.Unmarshal(testutil.ContractJSON(t), &result); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(result)
	for format, marker := range map[surface.Format]string{
		"":                     "Status: ",
		surface.FormatText:     "Status: ",
		surface.FormatMarkdown: "## Go API compatibility",
		surface.FormatJSON:     `"schemaVersion": 0`,
	} {
		var buffer bytes.Buffer
		if err := surface.Render(&buffer, result, surface.RenderOptions{Format: format}); err != nil || !strings.Contains(buffer.String(), marker) {
			t.Fatalf("format %q: err=%v output=%q", format, err, buffer.String())
		}
	}
	if after, _ := json.Marshal(result); !bytes.Equal(before, after) {
		t.Fatal("Render modified the result")
	}
	var buffer bytes.Buffer
	if err := surface.Render(&buffer, result, surface.RenderOptions{Format: "yaml"}); err == nil || buffer.Len() != 0 {
		t.Fatalf("unknown format: err=%v output=%q", err, buffer.String())
	}
	if err := surface.Render(&buffer, surface.Result{}, surface.RenderOptions{}); err == nil || buffer.Len() != 0 {
		t.Fatalf("invalid report rendered: err=%v output=%q", err, buffer.String())
	}
}

func TestRunWorkerIgnoresOrdinaryInvocation(t *testing.T) {
	if code, ok := surface.RunWorker(); ok || code != 0 {
		t.Fatalf("ordinary invocation routed to worker: code=%d", code)
	}
	t.Setenv("GO_SURFACE_INTERNAL_WORKER", "1")
	if _, ok := surface.RunWorker(); ok {
		t.Fatal("environment alone routed to worker")
	}
}
