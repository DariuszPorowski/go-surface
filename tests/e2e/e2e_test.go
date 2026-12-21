package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dariuszporowski/go-surface/internal/cmd"
	"github.com/dariuszporowski/go-surface/internal/diff"
	"github.com/dariuszporowski/go-surface/internal/testutil"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// reportSchema compiles the shipped report schema once for every executable
// report the suite produces.
var reportSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "schemas", "report-v0.schema.json"))
	if err != nil {
		return nil, err
	}
	var document any
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("report-v0.schema.json", document); err != nil {
		return nil, err
	}
	return compiler.Compile("report-v0.schema.json")
})

func executable(t testing.TB) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "gsfc.exe")
	command := exec.Command("go", "build", "-mod=readonly", "-o", binary, "./cmd/gsfc")
	command.Dir = root
	command.Env = append(os.Environ(), "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	if data, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, data)
	}
	return binary
}

func compare(t testing.TB, binary string, extraEnv []string, args ...string) (diff.Result, int) {
	t.Helper()
	command := exec.Command(binary, append([]string{"--format", "json", "--offline"}, args...)...)
	command.Env = append(os.Environ(), append(extraEnv, "GOTOOLCHAIN=local")...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	data, err := command.Output()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	var result diff.Result
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("missing typed result: exit %d, %s, %s", code, data, stderr.String())
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("invalid report: %v", err)
	}
	schema, err := reportSchema()
	if err != nil {
		t.Fatal(err)
	}
	var document any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(document); err != nil {
		t.Fatalf("report rejected by the shipped schema: %v", err)
	}
	return result, code
}

func module(t testing.TB, root, source string) {
	t.Helper()
	testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
	testutil.Write(t, root, "api.go", "package api\n"+source+"\n")
}

func TestSharedSemanticCorpusThroughExecutable(t *testing.T) {
	binary := executable(t)
	for _, item := range testutil.Cases(t) {
		if item.Owner != "O-SEMANTIC" {
			continue
		}
		t.Run(item.ID, func(t *testing.T) {
			old, new := t.TempDir(), t.TempDir()
			module(t, old, item.OldSource)
			module(t, new, item.NewSource)
			for directory, source := range item.Support {
				for _, root := range []string{old, new} {
					testutil.Write(t, root, directory+"/"+directory+".go", "package "+directory+"\n"+source+"\n")
				}
			}
			expected, expectedExit := item.Expected, 0
			switch expected {
			case "breaking":
				expectedExit = 1
			case "incomplete":
				// An unqualifiable relation is unknown and never certifies analysis.
				expected, expectedExit = string(diff.Unknown), 2
			}
			selections := [][]string{nil}
			if len(item.Support) > 0 {
				// Cross-package cases also take the selected-root file path.
				selections = append(selections, []string{"--scope", "file", "--file", "api.go"})
			}
			if item.Expected == "incomplete" {
				// A failure policy never suppresses unknown analysis.
				selections = append(selections, []string{"--fail-on", "never"})
			}
			if item.ID == f1CaseID {
				selections = append(selections, []string{"--scope", "package", "--package", "."}, []string{"--scope", "file", "--file", "api.go"},
					[]string{"--scope", "file", "--file-mode", "isolated", "--old-file", "api.go", "--new-file", "api.go"}, []string{"--fail-on", "any"})
				compileWitness(t, item)
			}
			for _, selection := range selections {
				result, code := compare(t, binary, nil, append([]string{"--old-dir", old, "--new-dir", new}, selection...)...)
				if string(result.APIChange) != expected || code != expectedExit {
					t.Fatalf("%v: expected %s/%d, got %s/%d: %+v", selection, expected, expectedExit, result.APIChange, code, result)
				}
				if expected == string(diff.Unknown) && (result.Status == diff.Complete || result.Modules[0].MinimumAPIBump != "unknown") {
					t.Fatalf("%v: unknown relation certified analysis: %+v", selection, result)
				}
				if item.ID == f1CaseID && !slices.ContainsFunc(result.Changes, func(change diff.Change) bool {
					return change.RuleID == item.Rule && change.Symbol != nil && *change.Symbol == "T" && change.Details.Member != nil && *change.Details.Member == "I"
				}) {
					t.Fatalf("%v: F1 lost its typed identity: %+v", selection, result.Changes)
				}
			}
			if item.ID == f1CaseID {
				result, code := compare(t, binary, nil, "--old-dir", old, "--new-dir", new, "--fail-on", "never")
				if code != 0 || result.Status != diff.Complete || result.APIChange != diff.Breaking {
					t.Fatalf("never must pass only complete known-breaking analysis: %d %+v", code, result)
				}
			}
		})
	}
}

// f1CaseID is the reproduced generic pointer implementation loss.
const f1CaseID = "CF-05-generic-pointer-sealed"

// compileWitness runs the case's consumer as a real external test against
// disposable copies of the old and new API with the installed Go toolchain: it
// must compile before and fail afterwards for the lost method.
func compileWitness(t *testing.T, item testutil.Case) {
	t.Helper()
	for _, side := range []struct {
		source string
		valid  bool
	}{{item.OldSource, true}, {item.NewSource, false}} {
		root := t.TempDir()
		module(t, root, side.source)
		testutil.Write(t, root, "api_test.go", "package api_test\nimport \"example.com/api\"\n"+item.Consumer+"\n")
		command := exec.Command("go", "test", "-mod=readonly", "./...")
		command.Dir = root
		command.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOFLAGS=")
		output, err := command.CombinedOutput()
		if side.valid && err != nil {
			t.Fatalf("old consumer does not compile: %v %s", err, output)
		}
		if !side.valid && (err == nil || !strings.Contains(string(output), "missing method extra")) {
			t.Fatalf("new consumer must fail for the lost method: %v %s", err, output)
		}
	}
}

func TestExplicitTargetsTagsAndCoverage(t *testing.T) {
	binary := executable(t)
	old, new := t.TempDir(), t.TempDir()
	for _, root := range []string{old, new} {
		module(t, root, "const Value=1")
		testutil.Write(t, root, "version.go", "//go:build go1.26\n\npackage api\nconst VersionSelected=true\n")
		testutil.Write(t, root, "api.s", "// assembly declaration input\n")
		testutil.Write(t, root, "generated.go", "// Code generated by fixture; DO NOT EDIT.\npackage api\nconst Generated=true\n")
		testutil.Write(t, root, "embed.go", "package api\nimport _ \"embed\"\n//go:embed asset.txt\nvar Asset string\n")
		testutil.Write(t, root, "asset.txt", "asset")
	}
	testutil.Write(t, new, "extra.go", "//go:build go_surface_extra\n\npackage api\nconst Extra=true\n")
	for _, tags := range []bool{false, true} {
		args := []string{"--old-dir", old, "--new-dir", new, "--target", "linux/386", "--target", runtime.GOOS + "/" + runtime.GOARCH}
		want := diff.None
		if tags {
			args = append(args, "--tags", "go_surface_extra")
			want = diff.Additive
		}
		result, code := compare(t, binary, nil, args...)
		if code != 0 || result.APIChange != want || len(result.Contexts) != 2 || result.Coverage.Analyzed != 2 {
			t.Fatalf("context/coverage mismatch: %d %+v", code, result)
		}
	}
	if err := os.Remove(filepath.Join(new, "asset.txt")); err != nil {
		t.Fatal(err)
	}
	result, code := compare(t, binary, nil, "--old-dir", old, "--new-dir", new)
	if code != 2 || result.APIChange != diff.Unknown || result.Coverage.CompleteForSelection {
		t.Fatal("missing embed input returned clean analysis")
	}
}

func TestNativeCgo(t *testing.T) {
	cc := os.Getenv("CC")
	if cc == "" {
		name := "gcc"
		if runtime.GOOS == "darwin" {
			name = "clang"
		}
		cc, _ = exec.LookPath(name)
	}
	if cc == "" {
		if os.Getenv("GO_SURFACE_REQUIRE_CGO") == "1" {
			t.Fatal("required native C compiler missing")
		}
		t.Skip("native cgo not qualified: install a GCC/Clang-compatible compiler and set CC; CI requires it")
	}
	compiler := exec.Command(cc, "--version")
	if data, err := compiler.CombinedOutput(); err != nil {
		t.Fatalf("C compiler prerequisite: %v %s", err, data)
	} else {
		t.Log(string(data))
	}
	binary := executable(t)
	old, new := t.TempDir(), t.TempDir()
	for _, side := range []struct{ root, value string }{{old, "1"}, {new, "2"}} {
		testutil.Write(t, side.root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, side.root, "api.go", "package api\n/* int stable_value=1; */\nimport \"C\"\nvar _=C.stable_value\nconst Value="+side.value+"\n")
	}
	result, code := compare(t, binary, []string{"CC=" + cc}, "--old-dir", old, "--new-dir", new, "--cgo=true")
	if code != 1 || result.APIChange != diff.Breaking || !result.Contexts[0].Cgo {
		t.Fatalf("valid native cgo failed: %d %+v", code, result)
	}
	result, code = compare(t, binary, []string{"CC=" + cc}, "--old-dir", old, "--new-dir", new, "--cgo=true", "--scope", "file", "--file", "api.go")
	if code != 1 || result.APIChange != diff.Breaking {
		t.Fatalf("missed change in the selected cgo source file: %d %+v", code, result)
	}
	result, code = compare(t, binary, []string{"CC=" + filepath.Join(t.TempDir(), "missing-compiler")}, "--old-dir", old, "--new-dir", new, "--cgo=true")
	if code != 2 || result.APIChange != diff.Unknown {
		t.Fatal("missing compiler returned false clean")
	}
}

func driverFixture(t *testing.T, spyRoot string) string {
	t.Helper()
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, spyRoot, "spy.go", `package main
import("errors";"fmt";"os";"os/exec";"os/signal";"path/filepath";"strings";"time")
func main(){
 root:=os.Getenv("GO_SURFACE_TEST_DRIVER_ROOT")
 if os.Getenv("GO_SURFACE_TEST_DRIVER_RESIST")=="1" {signal.Ignore(os.Interrupt)}
 if os.Getenv("GO_SURFACE_TEST_DRIVER_BLOCK")=="child" {
  for {if err:=os.WriteFile(filepath.Join(root,"heartbeat"),[]byte(time.Now().String()),0600);err!=nil {panic(err)};time.Sleep(20*time.Millisecond)}
 }
 lock:=filepath.Join(root,"active")
 owned:=false
 prefix:="aux "
 if strings.Contains(strings.Join(os.Args[1:]," "),"-deps=true") {
  prefix="start "
  err:=os.Mkdir(lock,0700)
  if err==nil {owned=true} else if errors.Is(err,os.ErrExist) {prefix="OVERLAP "} else {panic(err)}
 }
 file,err:=os.OpenFile(filepath.Join(root,"trace"),os.O_CREATE|os.O_APPEND|os.O_WRONLY,0600)
 if err!=nil {panic(err)}
 if _,err=file.WriteString(prefix+strings.Join(os.Args[1:]," ")+"\n");err!=nil {panic(err)}
 if err=file.Close();err!=nil {panic(err)}
 if os.Getenv("GOTOOLCHAIN")!="local" {panic("toolchain policy lost")}
 if os.Getenv("GO_SURFACE_TEST_DRIVER_BLOCK")=="1" && strings.Contains(strings.Join(os.Args[1:]," "),"-deps=true") {
  child:=exec.Command(os.Args[0])
  child.Env=append(os.Environ(),"GO_SURFACE_TEST_DRIVER_BLOCK=child")
  child.Stdout=os.Stdout;child.Stderr=os.Stderr
  if err:=child.Start();err!=nil {panic(err)}
  driverGroup,err:=exec.Command("/bin/ps","-o","pgid=","-p",fmt.Sprint(os.Getpid())).Output()
  if err!=nil {panic(err)}
  workerGroup,err:=exec.Command("/bin/ps","-o","pgid=","-p",fmt.Sprint(os.Getppid())).Output()
  if err!=nil {panic(err)}
  if os.Getenv("GO_SURFACE_TEST_DRIVER_STOP_OWNER")=="1" {
   owner:=fmt.Sprint(os.Getppid())
   if err:=exec.Command("/bin/kill","-STOP",owner).Run();err!=nil {panic(err)}
   defer func(){if err:=exec.Command("/bin/kill","-CONT",owner).Run();err!=nil {fmt.Fprintln(os.Stderr,err)}}()
  }
  groups:=filepath.Join(root,"groups")
  if err:=os.WriteFile(groups+".tmp",[]byte(strings.TrimSpace(string(driverGroup))+" "+strings.TrimSpace(string(workerGroup))),0600);err!=nil {panic(err)}
  if err:=os.Rename(groups+".tmp",groups);err!=nil {panic(err)}
  deadline:=time.Now().Add(time.Minute)
  for time.Now().Before(deadline) {
   if _,err:=os.Stat(root);os.IsNotExist(err) {return}
   time.Sleep(20*time.Millisecond)
  }
  return
 }
 c:=exec.Command(os.Getenv("GO_SURFACE_TEST_REAL_GO"),os.Args[1:]...)
 c.Stdin=os.Stdin;c.Stdout=os.Stdout;c.Stderr=os.Stderr
 err=c.Run()
 if owned {if e:=os.Remove(lock);e!=nil {panic(e)}}
 if err!=nil {if e,ok:=err.(*exec.ExitError);ok {os.Exit(e.ExitCode())};fmt.Fprintln(os.Stderr,err);os.Exit(2)}
}
`)
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	build := exec.Command(realGo, "build", "-o", filepath.Join(spyRoot, name), filepath.Join(spyRoot, "spy.go"))
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatalf("driver spy build: %v %s", err, data)
	}
	return realGo
}

func TestSequentialContextDrivers(t *testing.T) {
	binary := executable(t)
	spyRoot := t.TempDir()
	realGo := driverFixture(t, spyRoot)
	old, new := t.TempDir(), t.TempDir()
	for _, root := range []string{old, new} {
		testutil.Write(t, root, "go.work", "go 1.26.0\nuse (\n./a\n./b\n)\n")
		for _, member := range []string{"a", "b"} {
			testutil.Write(t, root, member+"/go.mod", "module example.com/"+member+"\n\ngo 1.26.0\n")
			testutil.Write(t, root, member+"/api.go", "package api\nconst Value=1\n")
		}
	}
	testutil.Write(t, spyRoot, "contexts.json", fmt.Sprintf(`[{"goos":%q,"goarch":%q,"tags":["first"],"cgo":false},{"goos":%q,"goarch":%q,"tags":["second"],"cgo":false}]`, runtime.GOOS, runtime.GOARCH, runtime.GOOS, runtime.GOARCH))
	result, code := compare(t, binary, []string{"PATH=" + spyRoot + string(os.PathListSeparator) + os.Getenv("PATH"), "GO_SURFACE_TEST_REAL_GO=" + realGo, "GO_SURFACE_TEST_DRIVER_ROOT=" + spyRoot},
		"--old-dir", old, "--new-dir", new, "--contexts", filepath.Join(spyRoot, "contexts.json"))
	if code != 0 || len(result.Modules) != 2 || result.Coverage.Analyzed != 4 {
		t.Fatalf("multi-pair coverage failed: %d %+v", code, result)
	}
	data, err := os.ReadFile(filepath.Join(spyRoot, "trace"))
	if err != nil {
		t.Fatal(err)
	}
	trace := string(data)
	if strings.Contains(trace, "OVERLAP") || strings.Count(trace, "start list -mod=readonly -tags=first") != 4 || strings.Count(trace, "start list -mod=readonly -tags=second") != 4 {
		t.Fatalf("context drivers must be serialized and both contexts exercised:\n%s", trace)
	}
	if _, err := os.Stat(filepath.Join(spyRoot, "active")); !os.IsNotExist(err) {
		t.Fatalf("driver ownership leaked: %v", err)
	}
}

// runIn executes the CLI from an unrelated working directory and returns
// stdout, the process exit code and stderr.
func runIn(t *testing.T, binary, dir string, args ...string) ([]byte, int, string) {
	t.Helper()
	command := exec.Command(binary, append([]string{"--format", "json", "--offline"}, args...)...)
	command.Dir = dir
	command.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	var stderr bytes.Buffer
	command.Stderr = &stderr
	data, err := command.Output()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	return data, code, stderr.String()
}

func TestSourceMatrixThroughExecutable(t *testing.T) {
	binary := executable(t)
	testutil.MatrixCells(t)
	var mu sync.Mutex
	projections := map[string]map[string]string{}
	t.Run("matrix", func(t *testing.T) {
		for _, pair := range testutil.SourcePairs() {
			for _, direction := range testutil.MatrixDirections() {
				t.Run(pair.Name+"/"+direction.Name, func(t *testing.T) {
					t.Parallel()
					sources := testutil.BuildMatrixSources(t, pair, direction)
					before := testutil.Fingerprint(t, sources.Roots...)
					scopes := testutil.SelectionScopes
					if direction.Name == "control" {
						scopes = []string{"module"}
					}
					for _, scope := range scopes {
						data, code, stderr := runIn(t, binary, sources.Workspace, sources.CLIArgs(scope)...)
						var result diff.Result
						if err := json.Unmarshal(data, &result); err != nil || result.Validate() != nil {
							t.Fatalf("%s: invalid typed report: %v %s %s", scope, err, data, stderr)
						}
						projection := testutil.CheckMatrixReport(t, data, code, sources, scope, direction)
						mu.Lock()
						key := scope + "/" + direction.Name
						if projections[key] == nil {
							projections[key] = map[string]string{}
						}
						projections[key][pair.Name] = projection
						mu.Unlock()
					}
					if pair.Name == "git-to-local" && direction.Name == "removal" {
						data, code, stderr := runIn(t, binary, sources.Workspace, append(sources.SourceArgs(), "--scope", "file", "--file", "pkg/missing.go")...)
						if code != 2 || stderr == "" {
							t.Fatalf("analysis error not reported: %d %s %s", code, data, stderr)
						}
					}
					if after := testutil.Fingerprint(t, sources.Roots...); after != before {
						t.Fatal("comparison changed caller sources, index, HEAD, refs or the fallback sentinel")
					}
				})
			}
		}
	})
	for key, byPair := range projections {
		want := len(testutil.SourcePairs())
		if len(byPair) != want {
			t.Fatalf("%s covered %d of %d source pairs", key, len(byPair), want)
		}
		for name, projection := range byPair {
			if projection != byPair["local-to-local"] {
				t.Errorf("%s: %s semantic projection differs from local-to-local:\n%s\n%s", key, name, projection, byPair["local-to-local"])
			}
		}
	}
	if len(projections) != len(testutil.SelectionScopes)*2+1 {
		t.Fatalf("matrix projections incomplete: %d", len(projections))
	}
}

func TestGitURLThroughExecutable(t *testing.T) {
	binary := executable(t)
	direction := testutil.MatrixDirections()[0]
	for _, pair := range testutil.SourcePairs() {
		if pair.Old != "git" && pair.New != "git" {
			continue
		}
		t.Run(pair.Name, func(t *testing.T) {
			sources := testutil.BuildMatrixSources(t, pair, direction)
			before := testutil.Fingerprint(t, sources.Roots...)
			for _, side := range []*testutil.MatrixSide{&sources.Old, &sources.New} {
				if side.Kind == "git" {
					side.Root = testutil.FileURL(t, side.Root)
				}
			}
			if pair.Name == "git-to-git" {
				sources.RepoPath = sources.Old.Root
			}
			for _, scope := range testutil.SelectionScopes {
				args := append(sources.CLIArgs(scope), "--offline=false")
				data, code, stderr := runIn(t, binary, sources.Workspace, args...)
				testutil.CheckMatrixReport(t, data, code, sources, scope, direction)
				if stderr != "" && code != 1 {
					t.Fatalf("URL comparison failed: %d %s", code, stderr)
				}
			}
			saved := filepath.Join(t.TempDir(), "report.json")
			data, code, stderr := runIn(t, binary, sources.Workspace, append(sources.CLIArgs("module"), "--offline=false", "--output", saved)...)
			if len(data) != 0 || code != 1 {
				t.Fatalf("URL output publication: %d %s %s", code, data, stderr)
			}
			data, err := os.ReadFile(saved)
			if err != nil {
				t.Fatal(err)
			}
			testutil.CheckMatrixReport(t, data, code, sources, "module", direction)
			if after := testutil.Fingerprint(t, sources.Roots...); after != before {
				t.Fatal("URL executable comparison changed caller sources")
			}
		})
	}
}

// actionAdapter runs the Go side of the GitHub Action from dir: `gsfc github
// request` turns GO_SURFACE_INPUT_* variables into a request file, which the
// analysis then reads, as the Action runs them.
func actionAdapter(t *testing.T, binary, dir string, inputs map[string]string) ([]byte, int, string) {
	t.Helper()
	request := filepath.Join(t.TempDir(), "request.json")
	command := exec.Command(binary, "github", "request", "--adapter", "1", "--output", request)
	command.Dir = dir
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); !strings.HasPrefix(name, "GO_SURFACE_INPUT_") && name != "GITHUB_EVENT_NAME" && name != "GITHUB_EVENT_PATH" {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "GOTOOLCHAIN=local")
	for name, value := range inputs {
		command.Env = append(command.Env, name+"="+value)
	}
	if data, err := command.CombinedOutput(); err != nil {
		t.Fatalf("github request: %v %s", err, data)
	}
	analysis := exec.Command(binary, "--request", request, "--format", "json")
	analysis.Dir = dir
	analysis.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	var stderr bytes.Buffer
	analysis.Stderr = &stderr
	data, err := analysis.Output()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = exit.ExitCode()
	}
	return data, code, stderr.String()
}

// TestActionAdapterThroughExecutable checks that the Go side of the GitHub
// Action reports what the CLI reports for every cell of the source matrix,
// for Git URLs and for a generic implementation loss.
func TestActionAdapterThroughExecutable(t *testing.T) {
	binary := executable(t)
	testutil.MatrixCells(t)
	same := func(t *testing.T, label string, adapter []byte, adapterCode int, cli []byte, cliCode int) {
		t.Helper()
		var viaAdapter, viaCLI diff.Result
		if err := json.Unmarshal(adapter, &viaAdapter); err != nil || viaAdapter.Validate() != nil {
			t.Fatalf("%s: invalid adapter report: %v %s", label, err, adapter)
		}
		if err := json.Unmarshal(cli, &viaCLI); err != nil {
			t.Fatalf("%s: invalid CLI report: %v %s", label, err, cli)
		}
		if adapterCode != cliCode || !reflect.DeepEqual(viaAdapter, viaCLI) {
			t.Fatalf("%s: adapter and CLI differ: exit %d/%d\nadapter: %+v\nCLI: %+v", label, adapterCode, cliCode, viaAdapter, viaCLI)
		}
	}
	t.Run("git-url", func(t *testing.T) {
		direction := testutil.MatrixDirections()[0]
		sources := testutil.BuildMatrixSources(t, testutil.SourcePair{Old: "git", New: "git"}, direction)
		before := testutil.Fingerprint(t, sources.Roots...)
		sources.Old.Root = testutil.FileURL(t, sources.Old.Root)
		sources.New.Root = testutil.FileURL(t, sources.New.Root)
		sources.RepoPath = sources.Old.Root
		inputs := sources.ActionInputs("module")
		inputs["GO_SURFACE_INPUT_OFFLINE"] = "false"
		data, code, stderr := actionAdapter(t, binary, sources.Workspace, inputs)
		if code != 1 {
			t.Fatalf("URL comparison: %d %s %s", code, data, stderr)
		}
		testutil.CheckMatrixReport(t, data, code, sources, "module", direction)
		if after := testutil.Fingerprint(t, sources.Roots...); after != before {
			t.Fatal("URL comparison changed caller sources")
		}
	})
	t.Run("matrix", func(t *testing.T) {
		for _, pair := range testutil.SourcePairs() {
			for _, direction := range testutil.MatrixDirections() {
				t.Run(pair.Name+"/"+direction.Name, func(t *testing.T) {
					t.Parallel()
					sources := testutil.BuildMatrixSources(t, pair, direction)
					before := testutil.Fingerprint(t, sources.Roots...)
					scopes := testutil.SelectionScopes
					if direction.Name == "control" {
						scopes = []string{"module"}
					}
					for _, scope := range scopes {
						data, code, stderr := actionAdapter(t, binary, sources.Workspace, sources.ActionInputs(scope))
						if len(data) == 0 {
							t.Fatalf("%s: no adapter report: %d %s", scope, code, stderr)
						}
						testutil.CheckMatrixReport(t, data, code, sources, scope, direction)
						cli, cliCode, _ := runIn(t, binary, sources.Workspace, append(sources.CLIArgs(scope), "--cgo=false")...)
						same(t, scope, data, code, cli, cliCode)
					}
					if after := testutil.Fingerprint(t, sources.Roots...); after != before {
						t.Fatal("adapter or CLI changed caller sources, index, HEAD, refs or the fallback sentinel")
					}
				})
			}
		}
	})
	t.Run("generic-implementation-loss", func(t *testing.T) {
		cases := testutil.Cases(t)
		loss := cases[slices.IndexFunc(cases, func(c testutil.Case) bool { return c.ID == "CF-05-generic-pointer-sealed" })]
		old, new := t.TempDir(), t.TempDir()
		module(t, old, loss.OldSource)
		module(t, new, loss.NewSource)
		inputs := map[string]string{"GO_SURFACE_INPUT_OLD_DIR": old, "GO_SURFACE_INPUT_NEW_DIR": new, "GO_SURFACE_INPUT_OFFLINE": "true"}
		data, code, stderr := actionAdapter(t, binary, t.TempDir(), inputs)
		cli, cliCode, _ := runIn(t, binary, t.TempDir(), "--old-dir", old, "--new-dir", new, "--cgo=false")
		same(t, loss.ID, data, code, cli, cliCode)
		var result diff.Result
		if err := json.Unmarshal(data, &result); err != nil || code != 1 ||
			!slices.ContainsFunc(result.Changes, func(change diff.Change) bool { return change.RuleID == loss.Rule }) {
			t.Fatalf("the generic implementation loss was missed: %d %s %s", code, data, stderr)
		}
	})
}

func TestSourceMatrixFailures(t *testing.T) {
	binary := executable(t)
	pairs, directions := testutil.SourcePairs(), testutil.MatrixDirections()
	mixed := testutil.BuildMatrixSources(t, pairs[1], directions[0])
	separate := testutil.BuildMatrixSources(t, pairs[4], directions[0])
	missing := filepath.Join(t.TempDir(), "missing object repository")
	commit := testutil.MatrixRepository(t, missing, "fixture-ref", "with", "missing blob")
	blob := testutil.Git(t, missing, "", "rev-parse", commit+":pkg/api.go")
	object := filepath.Join(missing, ".git", "objects", blob[:2], blob[2:])
	if err := os.Chmod(object, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(object); err != nil {
		t.Fatal(err)
	}
	contextless := [2]string{t.TempDir(), t.TempDir()}
	for _, root := range contextless {
		testutil.Write(t, root, "pkg/api.go", testutil.MatrixFiles("with")["pkg/api.go"])
	}
	roots := append(append(slices.Clone(mixed.Roots), separate.Roots...), missing)
	before := testutil.Fingerprint(t, roots...)
	gitSide, local := mixed.Old, mixed.New.Root
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"same-side-directory-and-ref", []string{"--old-dir", local, "--old-ref", gitSide.Ref, "--new-dir", local}},
		{"same-side-directory-and-root", []string{"--old-root", gitSide.Root, "--old-dir", local, "--new-dir", local}},
		{"missing-ref", []string{"--old-root", gitSide.Root, "--old-ref", "refs/heads/does-not-exist", "--new-dir", local}},
		{"missing-object", []string{"--old-root", missing, "--old-ref", "fixture-ref", "--new-dir", local}},
		{"regular-file-root", []string{"--old-dir", filepath.Join(local, "pkg", "api.go"), "--new-dir", local}},
		{"no-module-context", []string{"--old-dir", contextless[0], "--new-dir", contextless[1]}},
		{"missing-file", append(mixed.SourceArgs(), "--scope", "file", "--file", "pkg/missing.go")},
		{"build-excluded-file", append(mixed.SourceArgs(), "--scope", "file", "--file", "pkg/excluded.go")},
		{"incoherent-isolated", append(mixed.SourceArgs(), "--scope", "file", "--file-mode", "isolated", "--old-file", "pkg/api.go", "--new-file", "pkg/api.go")},
		{"directory-merge-base", []string{"--mode", "merge-base", "--old-root", gitSide.Root, "--old-ref", gitSide.Ref, "--new-dir", local}},
		{"unrelated-history-merge-base", []string{"--mode", "merge-base", "--old-root", separate.Old.Root, "--old-ref", separate.Old.Ref,
			"--new-root", separate.New.Root, "--new-ref", separate.New.Ref}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, code, stderr := runIn(t, binary, mixed.Workspace, tc.args...)
			if code != 2 || strings.TrimSpace(stderr) == "" {
				t.Fatalf("expected explicit error exit 2: %d %s %s", code, data, stderr)
			}
			if len(bytes.TrimSpace(data)) != 0 {
				var result diff.Result
				if err := json.Unmarshal(data, &result); err != nil || result.Validate() != nil ||
					result.Status == diff.Complete || result.APIChange != diff.Unknown {
					t.Fatalf("failure produced a clean or invalid report: %v %s", err, data)
				}
				for _, module := range result.Modules {
					if module.MinimumAPIBump != "unknown" {
						t.Fatalf("failure fabricated version advice: %+v", module)
					}
				}
			}
		})
	}
	if after := testutil.Fingerprint(t, roots...); after != before {
		t.Fatal("failed comparisons changed caller sources, index, HEAD or refs")
	}
}

func TestNativeInterruptCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("native Windows console-event delivery requires a separate supported harness; injected Job Object cancellation is covered by O-SOURCE")
	}
	binary := executable(t)
	old, new := t.TempDir(), t.TempDir()
	module(t, old, "const Value=1")
	module(t, new, "const Value=1")
	for _, scenario := range []struct {
		name, resist, stop string
		signal             os.Signal
		bound              time.Duration
	}{
		{"cooperative", "0", "0", os.Interrupt, 20 * time.Second},
		{"resistant-driver-and-descendant", "1", "0", os.Interrupt, 20 * time.Second},
		{"forced-separate-driver-group", "1", "1", os.Interrupt, 55 * time.Second},
		{"terminate", "0", "0", syscall.SIGTERM, 20 * time.Second},
		{"terminate-resistant-driver", "1", "0", syscall.SIGTERM, 20 * time.Second},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			temp, spyRoot := t.TempDir(), t.TempDir()
			realGo := driverFixture(t, spyRoot)
			unrelatedRoot := t.TempDir()
			unrelated := exec.Command(filepath.Join(spyRoot, "go"))
			unrelated.Env = append(os.Environ(), "GO_SURFACE_TEST_DRIVER_ROOT="+unrelatedRoot,
				"GO_SURFACE_TEST_DRIVER_BLOCK=child", "GO_SURFACE_TEST_DRIVER_RESIST=1")
			if err := unrelated.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				killErr := unrelated.Process.Kill()
				waitErr := unrelated.Wait()
				if killErr != nil {
					t.Errorf("unrelated session was not preserved: %v %v", killErr, waitErr)
				}
			})
			unrelatedHeartbeat := filepath.Join(unrelatedRoot, "heartbeat")
			waitForUnrelatedHeartbeat := func() {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				for {
					info, err := os.Stat(unrelatedHeartbeat)
					if err == nil && info.Size() > 0 {
						return
					}
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					if time.Now().After(deadline) {
						t.Fatal("unrelated session did not write a heartbeat within 5 seconds")
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			waitForUnrelatedHeartbeat()
			command := exec.Command(binary, "--old-dir", old, "--new-dir", new, "--offline")
			command.Env = append(os.Environ(), "GOTOOLCHAIN=local", "TMPDIR="+temp, "TEMP="+temp, "TMP="+temp,
				"PATH="+spyRoot+string(os.PathListSeparator)+os.Getenv("PATH"), "GO_SURFACE_TEST_REAL_GO="+realGo,
				"GO_SURFACE_TEST_DRIVER_ROOT="+spyRoot, "GO_SURFACE_TEST_DRIVER_BLOCK=1",
				"GO_SURFACE_TEST_DRIVER_RESIST="+scenario.resist, "GO_SURFACE_TEST_DRIVER_STOP_OWNER="+scenario.stop)
			var output bytes.Buffer
			command.Stdout = &output
			command.Stderr = &output
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				done <- command.Wait()
				close(done)
			}()
			t.Cleanup(func() {
				select {
				case <-done:
					return
				default:
				}
				// If setup fails before we send the signal, give gsfc a
				// chance to stop its worker and child processes.
				_ = command.Process.Signal(os.Interrupt)
				select {
				case <-done:
				case <-time.After(scenario.bound):
					_ = command.Process.Kill()
					<-done
				}
			})
			heartbeat := filepath.Join(spyRoot, "heartbeat")
			deadline := time.Now().Add(15 * time.Second)
			for {
				if _, err := os.Stat(heartbeat); err == nil {
					if groups, err := os.ReadFile(filepath.Join(spyRoot, "groups")); err == nil {
						values := strings.Fields(string(groups))
						if len(values) != 2 || values[0] == values[1] {
							t.Fatalf("fixture must exercise a separate Go-driver process group: %s", groups)
						}
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("Go-driver descendant did not start within 15 seconds")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := command.Process.Signal(scenario.signal); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 130 {
					t.Fatalf("handled %s must return 130: %v %s", scenario.signal, err, output.String())
				}
			case <-time.After(scenario.bound):
				killErr := command.Process.Kill()
				waitErr := <-done
				t.Fatalf("Go-driver group did not finish bounded cancellation: %v %v %s", killErr, waitErr, output.String())
			}
			time.Sleep(100 * time.Millisecond)
			before, err := os.ReadFile(heartbeat)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(150 * time.Millisecond)
			after, err := os.ReadFile(heartbeat)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("separate Go-driver-group descendant survived cancellation")
			}
			// Require a fresh write after cancellation, not two samples taken
			// on a fixed schedule that the unrelated process might miss.
			if err := os.Remove(unrelatedHeartbeat); err != nil {
				t.Fatal(err)
			}
			waitForUnrelatedHeartbeat()
			owned, err := filepath.Glob(filepath.Join(temp, "go-surface-*"))
			if err != nil || len(owned) != 0 {
				t.Fatalf("owned snapshots remain: %v %v", owned, err)
			}
		})
	}
}

func TestConformanceRegistry(t *testing.T) {
	root := filepath.Join("..", "..")
	for _, item := range testutil.Cases(t) {
		check := item.Check
		if item.Owner == "O-SEMANTIC" {
			check = "internal/compat/consumer_test.go#TestCompilerBackedConformance"
		}
		// A Go check names a test function; a check of the GitHub Action's
		// JavaScript tests names a test or suite title.
		path, name, ok := strings.Cut(check, "#")
		declaration := "func " + name + "("
		if strings.HasSuffix(path, ".test.mjs") {
			declaration = "'" + name + "'"
		} else if !strings.HasSuffix(path, "_test.go") {
			ok = false
		}
		if !ok || !strings.HasPrefix(item.Owner, "O-") {
			t.Fatalf("case has no executable owner: %+v", item)
		}
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil || !strings.Contains(string(content), declaration) {
			t.Fatalf("case points at unavailable check %s: %v", check, err)
		}
	}
}

func TestReadmeDocumentation(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(data), "\r\n", "\n")
	}
	command := cmd.NewCommand(cmd.Metadata{Version: "dev", Revision: "unknown", Date: "unknown"}, nil)
	command.InitDefaultHelpFlag()
	command.InitDefaultVersionFlag()
	flags := regexp.MustCompile(`--([a-z][a-z-]*)`)
	for _, name := range []string{"README.md", "docs/report.md", "docs/compatibility.md", "SECURITY.md"} {
		for line := range strings.SplitSeq(read(name), "\n") {
			if !strings.HasPrefix(line, "gsfc ") {
				continue
			}
			for _, match := range flags.FindAllStringSubmatch(line, -1) {
				if command.Flags().Lookup(match[1]) == nil && command.PersistentFlags().Lookup(match[1]) == nil {
					t.Fatalf("%s advertises nonexistent CLI flag %s", name, match[0])
				}
			}
		}
	}
	// The documented typed-details guarantees must match the enforced table
	// exactly, and rules documented as optional must not be enforced.
	text := read("docs/report.md")
	header := "| Rule IDs | Always present in `details` |"
	_, detailsTable, ok := strings.Cut(text, header)
	if !ok {
		t.Fatal("typed-details table missing from docs/report.md")
	}
	detailsTable, prose, _ := strings.Cut(detailsTable, "\n\n")
	code := regexp.MustCompile("`([^`]+)`")
	documented := map[string][]string{}
	for row := range strings.SplitSeq(detailsTable, "\n") {
		cells := strings.Split(row, "|")
		if len(cells) != 4 || strings.TrimSpace(cells[1]) == "---" {
			continue
		}
		var fields []string
		for _, match := range code.FindAllStringSubmatch(cells[2], -1) {
			fields = append(fields, match[1])
		}
		for _, match := range code.FindAllStringSubmatch(cells[1], -1) {
			documented[match[1]] = fields
		}
	}
	enforced := maps.Clone(diff.RuleDetails)
	enforced["requirement.*"] = []string{"old", "new"}
	if !maps.EqualFunc(documented, enforced, slices.Equal[[]string]) {
		t.Fatalf("docs/report.md typed-details table %v differs from the enforced table %v", documented, enforced)
	}
	optional, _, _ := strings.Cut(prose, "They carry")
	for _, match := range code.FindAllStringSubmatch(optional, -1) {
		if _, enforced := diff.RuleDetails[match[1]]; enforced {
			t.Fatalf("docs/report.md documents enforced rule %s as optional", match[1])
		}
	}
}

func BenchmarkMultiModuleExecutable(b *testing.B) {
	binary := executable(b)
	old, new := b.TempDir(), b.TempDir()
	for _, root := range []string{old, new} {
		testutil.Write(b, root, "go.work", "go 1.26.0\nuse (\n./a\n./b\n)\n")
		for _, name := range []string{"a", "b"} {
			testutil.Write(b, root, name+"/go.mod", "module example.com/"+name+"\n\ngo 1.26.0\n")
			testutil.Write(b, root, name+"/api.go", "package api\nconst Value=1\n")
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		result, code := compare(b, binary, nil, "--old-dir", old, "--new-dir", new)
		if code != 0 || len(result.Modules) != 2 {
			b.Fatalf("multi-module comparison failed: %d %+v", code, result)
		}
	}
}
