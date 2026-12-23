package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/diff"
	"github.com/dariuszporowski/go-surface/internal/testutil"
	"github.com/dariuszporowski/go-surface/surface"
)

func TestCommandDispatch(t *testing.T) {
	var got Options
	c := NewCommand(Metadata{"test", "rev", "date"}, func(_ context.Context, opts Options) error {
		got = opts
		return nil
	})
	c.SetArgs([]string{"old", "new", "--repo-path", "path with spaces", "--compare-imports"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	if got.Request == nil || got.Request.Old.Ref != "old" || got.Request.New.Ref != "new" || got.RepoPath != "path with spaces" || !got.CompareImports {
		t.Fatalf("incorrect dispatch: %+v", got)
	}
}

func TestGitURLCommandSources(t *testing.T) {
	const repository = "https://example.invalid/owner/repo.git"
	for _, tc := range []struct {
		args     []string
		old, new surface.Source
	}{
		{[]string{"v1", "main", "--repo-path", repository}, surface.GitSource(repository, "v1"), surface.GitSource(repository, "main")},
		{[]string{"v1", "--repo-path", repository}, surface.GitSource(repository, "v1"), surface.GitSource(repository, "HEAD")},
		{[]string{"--old-root", repository, "--old-ref", "refs/tags/v1", "--new-dir", "."}, surface.GitSource(repository, "refs/tags/v1"), surface.DirectorySource(".")},
		{[]string{"--old-root", ".", "--old-ref", "v1", "--new-root", "git@example.invalid:fork/repo.git", "--new-ref", "topic"},
			surface.GitSource(".", "v1"), surface.GitSource("git@example.invalid:fork/repo.git", "topic")},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var got Options
			command := NewCommand(Metadata{}, func(_ context.Context, options Options) error { got = options; return nil })
			command.SetArgs(tc.args)
			if err := command.Execute(); err != nil || got.Request == nil || got.Request.Old != tc.old || got.Request.New != tc.new {
				t.Fatalf("URL request mapping: %+v %v", got, err)
			}
			command = NewCommand(Metadata{}, func(context.Context, Options) error {
				t.Fatal("offline URL request reached comparison")
				return nil
			})
			command.SetArgs(append(slices.Clone(tc.args), "--offline"))
			if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "offline") {
				t.Fatalf("offline URL result: %v", err)
			}
		})
	}
}

func TestCommandContracts(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
		text string
	}{
		{[]string{"--help"}, 0, "Compare public Go"},
		{[]string{"--help"}, 0, "gsfc OLD_REF [NEW_REF]"},
		{[]string{"--version"}, 0, "test"},
		{[]string{"--report-schema-version"}, 0, "0\n"},
		{nil, 2, "requires OLD_REF"},
		{[]string{"old", "--repo-path", t.TempDir()}, 2, "resolve revision"},
		{[]string{"--unknown"}, 2, "unknown flag"},
		{[]string{"HEAD", "--fail-on="}, 2, "cannot be empty"},
		{[]string{"HEAD", "--mode="}, 2, "cannot be empty"},
		{[]string{"HEAD", "--scope="}, 2, "cannot be empty"},
		{[]string{"--old-ref", "HEAD", "--new-ref="}, 2, "--new-ref cannot be empty"},
		{[]string{"completion", "bash"}, 0, "__start_gsfc"},
		{[]string{"github", "--help"}, 0, "GitHub Action"},
		{[]string{"github", "request", "--output", filepath.Join(t.TempDir(), "request.json")}, 2, "adapter 1, not \"\""},
		{[]string{"github", "publish", "--adapter", "2"}, 2, "adapter 1, not \"2\""},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := Execute(context.Background(), tc.args, &out, &stderr, Metadata{"test", "rev", "date"})
			if code != tc.code || !strings.Contains(out.String()+stderr.String(), tc.text) {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, out.String(), stderr.String())
			}
			if code != 0 && out.Len() != 0 {
				t.Fatal("error contaminated stdout")
			}
		})
	}
}

// The Action adapter keeps working but is not advertised to CLI users.
func TestHelpHidesActionAdapter(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := Execute(context.Background(), []string{"--help"}, &out, &stderr, Metadata{"test", "rev", "date"}); code != 0 ||
		strings.Contains(out.String(), "Internal adapter") {
		t.Fatalf("code=%d help=%q", code, out.String())
	}
}

func TestCancellation(t *testing.T) {
	c := NewCommand(Metadata{}, func(ctx context.Context, _ Options) error { return ctx.Err() })
	c.SetArgs([]string{"old"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if code := ExitCode(c.ExecuteContext(ctx)); code != 130 {
		t.Fatalf("exit=%d", code)
	}
	if ExitCode(&ExitError{1, errors.New("policy")}) != 1 {
		t.Fatal("policy exit lost")
	}
	c = NewCommand(Metadata{}, func(ctx context.Context, _ Options) error { <-ctx.Done(); return ctx.Err() })
	c.SetArgs([]string{"old", "--timeout", "1ms"})
	if err := c.ExecuteContext(context.Background()); ExitCode(err) != 2 || !strings.Contains(err.Error(), "--timeout 1ms") {
		t.Fatalf("timeout: %v", err)
	}
}

func TestErrorAfterReport(t *testing.T) {
	defer func(original func(context.Context, surface.Request, ...surface.Option) (*surface.Result, error)) {
		compare = original
	}(compare)
	// The library turns a report that accompanies an operational error into
	// an error report; the command must still publish it and fail.
	contract := func(cause string) *surface.Result {
		var r diff.Result
		if err := json.Unmarshal(testutil.ContractJSON(t), &r); err != nil {
			t.Fatal(err)
		}
		if cause != "" {
			r.MarkExecutionFailure(cause, "injected failure after reporting")
		}
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var public surface.Result
		if err := json.Unmarshal(data, &public); err != nil {
			t.Fatal(err)
		}
		return &public
	}
	clean := contract("").ExitCode()
	for _, tc := range []struct {
		name   string
		report bool
		err    error
		code   int
		status surface.Status
		cause  string
	}{
		{"clean", true, nil, clean, surface.StatusComplete, ""},
		{"execution-error", true, errors.New("injected cleanup failure"), 2, surface.StatusError, "execution.error"},
		{"canceled", true, context.Canceled, 130, surface.StatusError, "execution.canceled"},
		{"no-report", false, errors.New("injected worker failure"), 2, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compare = func(_ context.Context, _ surface.Request, options ...surface.Option) (*surface.Result, error) {
				if len(options) != 1 {
					t.Fatal("the command must analyze in its owned worker")
				}
				if !tc.report {
					return nil, tc.err
				}
				return contract(tc.cause), tc.err
			}
			inputs, outputs := t.TempDir(), t.TempDir()
			saved := filepath.Join(outputs, "report.json")
			for _, destination := range [][]string{nil, {"--output", saved}} {
				var out, stderr bytes.Buffer
				args := append([]string{"--old-dir", inputs, "--new-dir", inputs, "--format=json"}, destination...)
				code := Execute(context.Background(), args, &out, &stderr, Metadata{"test", "rev", "date"})
				if code != tc.code || (tc.err != nil) != strings.Contains(stderr.String(), "gsfc:") {
					t.Fatalf("code=%d stderr=%q", code, stderr.String())
				}
				if tc.code == 2 && tc.cause != "" && !strings.Contains(stderr.String(), tc.cause) {
					t.Fatalf("error does not name the report diagnostic: %q", stderr.String())
				}
				data := out.Bytes()
				if destination != nil {
					var err error
					if data, err = os.ReadFile(saved); !tc.report && !errors.Is(err, os.ErrNotExist) || tc.report && err != nil {
						t.Fatalf("saved report: %v", err)
					}
					if out.Len() != 0 {
						t.Fatalf("file output also wrote stdout: %q", out.String())
					}
				}
				if !tc.report {
					if len(data) != 0 {
						t.Fatalf("fabricated report: %q", data)
					}
					continue
				}
				var got surface.Result
				if err := json.Unmarshal(data, &got); err != nil || got.Validate() != nil || got.Status != tc.status || len(got.Changes) != len(contract("").Changes) {
					t.Fatalf("report=%s, err=%v", data, err)
				}
				if tc.status != surface.StatusComplete && (got.APIChange != surface.APIChangeUnknown || got.Coverage.CompleteForSelection ||
					!slices.ContainsFunc(got.Diagnostics, func(d surface.Diagnostic) bool { return d.Code == tc.cause })) {
					t.Fatalf("error report certified completion: %s", data)
				}
			}
		})
	}
}

func TestUnknownFindingsExplained(t *testing.T) {
	result := surface.Result{Status: surface.StatusIncomplete, Summary: surface.Counts{Unknown: 2},
		Diagnostics: []surface.Diagnostic{{Code: diff.NestedModules, Message: "Only the root module was checked."}}}
	message := reportError(result, errors.New("exit status 2")).Error()
	if !strings.Contains(message, "unclassified API changes: 2") || strings.Contains(message, "exit status") || strings.Contains(message, diff.NestedModules) {
		t.Fatalf("misleading cause: %s", message)
	}
}

func TestSelectorValidationAndStructuredRequest(t *testing.T) {
	for _, args := range [][]string{
		{"--old-dir=a", "--new-dir=b", "--old-ref=x"},
		{"old", "new", "--new-dir=b"},
		{"--old-dir=a"},
		{"old", "--scope=package"},
		{"old", "--package=api"},
		{"old", "--scope=file", "--file-mode=isolated", "--old-file=a.go"},
		{"old", "--scope=file", "--file="},
		{"old", "--target="},
		{"old", "--target=bad"},
		{"old", "--format=yaml"},
		{"old", "--fail-on=ignore"},
		{"old", "--file-mode=isolated"},
	} {
		called := false
		command := NewCommand(Metadata{"test", "rev", "date"}, func(context.Context, Options) error { called = true; return nil })
		command.SetArgs(args)
		if err := command.Execute(); err == nil || called {
			t.Fatalf("invalid selectors dispatched: %v", args)
		}
	}
	request := surface.Request{
		Old: surface.DirectorySource("old space Ä"), New: surface.DirectorySource("new space Ä"),
		Mode: surface.ModeDirect, Load: surface.LoadOptions{Scope: surface.Scope{Kind: surface.ScopeFile, FileMode: new(surface.FileModeIsolated)}, OldFiles: []string{"old space.go"}, NewFiles: []string{"new space.go"}},
		Policy: surface.Policy{FailOn: surface.FailOnNever, Offline: true}, Contexts: []surface.BuildContext{{GOOS: "linux", GOARCH: "386", Tags: []string{"go_surface_extra"}}},
	}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	testutil.Write(t, root, "request.json", string(data))
	filename := filepath.Join(root, "request.json")
	var got Options
	command := NewCommand(Metadata{"test", "rev", "date"}, func(_ context.Context, options Options) error { got = options; return nil })
	command.SetArgs([]string{"--request", filename})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if got.Request.Old.Root != request.Old.Root || got.Request.Load.OldFiles[0] != "old space.go" ||
		got.Request.Policy.FailOn != "never" || got.Request.Contexts[0].GOARCH != "386" {
		t.Fatalf("structured mapping lost data: %+v", got.Request)
	}
	command = NewCommand(Metadata{"test", "rev", "date"}, func(context.Context, Options) error { t.Fatal("conflicting request dispatched"); return nil })
	command.SetArgs([]string{"--request", filename, "--offline"})
	if err := command.Execute(); err == nil {
		t.Fatal("request conflict accepted")
	}
	// Request files are complete; library defaults must not fill them in.
	for name, incomplete := range map[string]func(*surface.Request){
		"mode":      func(r *surface.Request) { r.Mode = "" },
		"scope":     func(r *surface.Request) { r.Load.Scope = surface.Scope{} },
		"fail-on":   func(r *surface.Request) { r.Policy.FailOn = "" },
		"file-mode": func(r *surface.Request) { r.Load.Scope.FileMode = nil },
	} {
		partial := request
		incomplete(&partial)
		data, err := json.Marshal(partial)
		if err != nil {
			t.Fatal(err)
		}
		testutil.Write(t, root, name+".json", string(data))
		command = NewCommand(Metadata{"test", "rev", "date"}, func(context.Context, Options) error { t.Fatalf("incomplete %s request dispatched", name); return nil })
		command.SetArgs([]string{"--request", filepath.Join(root, name+".json")})
		if err := command.Execute(); err == nil {
			t.Fatalf("incomplete %s request accepted", name)
		}
	}
}
