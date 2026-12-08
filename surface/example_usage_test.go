package surface_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/dariuszporowski/go-surface/surface"
)

// Gate a release: compare the last tag with the working tree, publish a
// Markdown summary and exit with the policy outcome.
func ExampleCompare() {
	result, err := surface.Compare(context.Background(), surface.Request{
		Old: surface.GitSource(".", "v1.2.3"),
		New: surface.DirectorySource("."),
	})
	switch {
	case errors.Is(err, surface.ErrInvalidRequest):
		log.Fatalf("fix the request: %v", err)
	case result == nil:
		log.Fatalf("no report was produced: %v", err)
	}
	if err := surface.Render(os.Stdout, *result, surface.RenderOptions{Format: surface.FormatMarkdown}); err != nil {
		log.Fatal(err)
	}
	os.Exit(result.ExitCode())
}

// Review a pull request: compare selected packages from the merge base for
// several platforms, failing on any API change.
func ExampleCompare_pullRequest() {
	result, err := surface.Compare(context.Background(), surface.Request{
		Old:  surface.GitSource(".", "origin/main"),
		New:  surface.GitSource(".", "HEAD"),
		Mode: surface.ModeMergeBase,
		Load: surface.LoadOptions{Scope: surface.Scope{
			Kind:      surface.ScopePackage,
			Selectors: surface.Selectors{Packages: []string{"./api/..."}},
		}},
		Contexts: []surface.BuildContext{
			{GOOS: "linux", GOARCH: "amd64"},
			{GOOS: "windows", GOARCH: "amd64"},
		},
		Policy: surface.Policy{FailOn: surface.FailOnAny, Offline: true},
	})
	if result == nil {
		log.Fatal(err)
	}
	for _, change := range result.Changes {
		if change.Compatibility == surface.CompatibilityBreaking {
			fmt.Println(change.RuleID, change.Reason)
		}
	}
}

// Isolate the analysis in a child process of the current program, which must
// route the worker before anything else in main.
func ExampleWithWorker() {
	if code, ok := surface.RunWorker(); ok {
		os.Exit(code)
	}
	executable, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	result, err := surface.Compare(context.Background(), surface.Request{
		Old: surface.DirectorySource("before"),
		New: surface.DirectorySource("after"),
	}, surface.WithWorker(executable))
	if result == nil {
		log.Fatal(err)
	}
	fmt.Println(result.Status)
}
