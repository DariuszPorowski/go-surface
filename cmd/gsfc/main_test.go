package main

import (
	"encoding/json"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/diff"
	"github.com/dariuszporowski/go-surface/internal/testutil"
)

// TestEntrypointLayout keeps cmd/gsfc/main.go the only executable entrypoint and
// owner of injectable version metadata and process exit, confines command
// construction and flag binding to internal/cmd, and keeps surface the only
// public library package.
func TestEntrypointLayout(t *testing.T) {
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".go") {
			t.Errorf("repository root must not contain Go files; the library is surface/ and the entrypoint cmd/gsfc/main.go: %s", entry.Name())
		}
	}
	fset := token.NewFileSet()
	entries, err = os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var production []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".go") && !strings.HasSuffix(entry.Name(), "_test.go") {
			production = append(production, entry.Name())
		}
	}
	if !slices.Equal(production, []string{"main.go"}) {
		t.Fatalf("cmd/gsfc must contain only the main.go entrypoint: %v", production)
	}
	entry, err := parser.ParseFile(fset, "main.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	injected := map[string]bool{}
	for _, decl := range entry.Decls {
		if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.VAR {
			for _, spec := range gen.Specs {
				value := spec.(*ast.ValueSpec)
				for i, name := range value.Names {
					if i < len(value.Values) {
						if literal, ok := value.Values[i].(*ast.BasicLit); ok && literal.Kind == token.STRING {
							injected[name.Name] = true
						}
					}
				}
			}
		}
	}
	for _, name := range []string{"version", "commit", "date"} {
		if !injected[name] {
			t.Errorf("cmd/gsfc/main.go must declare string variable %s for -X main.%s injection", name, name)
		}
	}
	err = filepath.WalkDir(repo, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := entry.Name()
		if entry.IsDir() {
			if path != repo && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "dist" || name == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		relative, err := filepath.Rel(repo, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return err
		}
		if strings.HasPrefix(relative, "scripts/") && buildIgnored(file) {
			// Release tooling run with "go run scripts/<name>.go" is excluded
			// from every build, so it is neither an entrypoint nor product code.
			return nil
		}
		if file.Name.Name == "main" && relative != "cmd/gsfc/main.go" {
			t.Errorf("%s is an additional executable entrypoint", relative)
		}
		if public := file.Name.Name != "main" && !strings.HasPrefix(relative, "internal/"); public && strings.TrimSuffix(relative, "/"+name) != "surface" {
			t.Errorf("%s is a public library package other than surface", relative)
		}
		private := strings.HasPrefix(relative, "internal/cmd/")
		for _, spec := range file.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if !private && (imported == "github.com/spf13/cobra" || imported == "github.com/spf13/pflag") {
				t.Errorf("%s binds commands or flags outside internal/cmd", relative)
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			if selector, ok := node.(*ast.SelectorExpr); ok && selector.Sel.Name == "Exit" {
				if ident, ok := selector.X.(*ast.Ident); ok && ident.Name == "os" && relative != "cmd/gsfc/main.go" {
					t.Errorf("%s calls os.Exit; only cmd/gsfc/main.go terminates the process", relative)
				}
			}
			if spec, ok := node.(*ast.TypeSpec); ok && spec.Name.Name == "Options" && strings.HasPrefix(relative, "internal/diff/") {
				t.Errorf("%s declares CLI Options in the comparison engine", relative)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// buildIgnored reports whether file carries the "//go:build ignore" constraint.
func buildIgnored(file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			break
		}
		for _, comment := range group.List {
			if !constraint.IsGoBuild(comment.Text) {
				continue
			}
			expr, err := constraint.Parse(comment.Text)
			if tag, ok := expr.(*constraint.TagExpr); err == nil && ok && tag.Tag == "ignore" {
				return true
			}
		}
	}
	return false
}

func TestLinkedReleaseMetadata(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "gsfc.exe")
	flags := "-X main.version=v9.8.7 -X main.commit=0123abc -X main.date=2026-01-02T03:04:05Z"
	build := exec.Command("go", "build", "-mod=readonly", "-buildvcs=false", "-ldflags", flags, "-o", binary, ".")
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, output)
	}
	output, err := exec.Command(binary, "--version").Output()
	if err != nil || string(output) != "v9.8.7 (revision 0123abc, built 2026-01-02T03:04:05Z)\n" {
		t.Fatalf("linked release metadata lost: %v %q", err, output)
	}
}

func TestBinaryDoesNotTouchSource(t *testing.T) {
	root := t.TempDir()
	testutil.Git(t, root, "", "init", "--quiet")
	headPath := filepath.Join(root, ".git", "HEAD")
	head, err := os.ReadFile(headPath)
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "gsfc.exe")
	build := exec.Command("go", "build", "-mod=readonly", "-o", binary, ".")
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, output)
	}
	info := exec.Command("go", "version", "-m", binary)
	info.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	buildInfo, err := info.CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	versionOutput, err := exec.Command(binary, "--version").CombinedOutput()
	if err != nil || (strings.Contains(string(buildInfo), "vcs.modified=true") && !strings.Contains(string(versionOutput), "+dirty")) {
		t.Fatalf("dirty source provenance lost: %v %s", err, versionOutput)
	}
	sentinel := filepath.Join(root, "source.go")
	if err := os.WriteFile(sentinel, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(binary, "HEAD~1", "--repo-path", root)
	output, err := run.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 || !strings.Contains(string(output), "resolve revision") {
		t.Fatalf("refusal: %v %s", err, output)
	}
	content, err := os.ReadFile(sentinel)
	if err != nil || string(content) != "unchanged" {
		t.Fatalf("source changed: %q %v", content, err)
	}
	afterHead, err := os.ReadFile(headPath)
	if err != nil || string(head) != string(afterHead) {
		t.Fatal("early comparison touched repository metadata")
	}
	for _, flag := range []string{"--help", "--version", "--report-schema-version"} {
		probe := exec.Command(binary, flag)
		probe.Dir = root
		probe.Env = []string{"PATH=" + filepath.Dir(binary), "SYSTEMROOT=" + os.Getenv("SYSTEMROOT")}
		if output, err := probe.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", flag, err, output)
		}
	}
	oldDir, newDir := filepath.Join(t.TempDir(), "old space Ä"), filepath.Join(t.TempDir(), "new space Ä")
	for _, side := range []struct{ root, value string }{{oldDir, "1"}, {newDir, "2"}} {
		testutil.Write(t, side.root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, side.root, "api.go", "package api\nconst Value="+side.value+"\n")
	}
	for _, tc := range []struct {
		name  string
		args  []string
		code  int
		scope string
	}{
		{"default-breaking", nil, 1, "module"},
		{"never", []string{"--fail-on=never"}, 0, "module"},
		{"package", []string{"--scope=package", "--package=."}, 1, "package"},
		{"file", []string{"--scope=file", "--file=api.go"}, 1, "file"},
		{"isolated", []string{"--scope=file", "--file-mode=isolated", "--old-file=api.go", "--new-file=api.go"}, 1, "file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--old-dir", oldDir, "--new-dir", newDir, "--offline", "--cgo=false", "--format=json"}, tc.args...)
			command := exec.Command(binary, args...)
			command.Dir = root
			var stderr strings.Builder
			command.Stderr = &stderr
			output, err := command.Output()
			code := 0
			if err != nil {
				exit, ok := err.(*exec.ExitError)
				if !ok {
					t.Fatal(err)
				}
				code = exit.ExitCode()
			}
			if code != tc.code {
				t.Fatalf("exit=%d want=%d stderr=%s output=%s", code, tc.code, stderr.String(), output)
			}
			var result diff.Result
			if err := json.Unmarshal(output, &result); err != nil || result.Validate() != nil || result.Status != diff.Complete ||
				result.APIChange != diff.Breaking || result.Scope.Kind != tc.scope {
				t.Fatalf("invalid result: %v %s", err, output)
			}
			if tc.name == "isolated" && (len(result.Scope.Selectors.OldFiles) != 1 || len(result.Scope.Selectors.NewFiles) != 1) {
				t.Fatal("isolated provenance lost")
			}
		})
	}
	outputPath := filepath.Join(t.TempDir(), "report.json")
	command := exec.Command(binary, "--old-dir", oldDir, "--new-dir", newDir, "--offline", "--format=json", "--output", outputPath, "--fail-on=never")
	if output, err := command.CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("file output: %v %s", err, output)
	}
	content, err = os.ReadFile(outputPath)
	if err != nil || !json.Valid(content) {
		t.Fatal("file report missing")
	}
	command = exec.Command(binary, "--old-dir", oldDir, "--new-dir", newDir, "--output", filepath.Join(oldDir, "api.go"), "--fail-on=never")
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "outside analyzed source") {
		t.Fatalf("source output protection: %v %s", err, output)
	}
	// Explicitly mapped external replacement directories are analyzed inputs:
	// neither an existing source file nor a fresh file inside them may receive a
	// report, while a report outside every input still succeeds.
	mappedRoot := t.TempDir()
	mappedOld, mappedNew := filepath.Join(mappedRoot, "old"), filepath.Join(mappedRoot, "new")
	externalOld, externalNew := filepath.Join(mappedRoot, "external old"), filepath.Join(mappedRoot, "external new")
	for _, side := range []struct{ root, dependency, value string }{{mappedOld, externalOld, "1"}, {mappedNew, externalNew, "2"}} {
		testutil.Write(t, side.root, "go.mod", "module example.com/api\n\ngo 1.26.0\nrequire example.com/dep v0.0.0\nreplace example.com/dep => ../dependency\n")
		testutil.Write(t, side.root, "api.go", "package api\nimport \"example.com/dep\"\nconst Value = dep.Value\n")
		testutil.Write(t, side.dependency, "go.mod", "module example.com/dep\n\ngo 1.26.0\n")
		testutil.Write(t, side.dependency, "dep.go", "package dep\nconst Value = "+side.value+"\n")
	}
	mapping, err := json.Marshal(diff.Mapping{Replacements: []diff.ReplacementMapping{{Old: "../dependency", New: "../dependency", OldDirectory: externalOld, NewDirectory: externalNew}}})
	if err != nil {
		t.Fatal(err)
	}
	mappingFile := filepath.Join(t.TempDir(), "mapping.json")
	if err := os.WriteFile(mappingFile, mapping, 0600); err != nil {
		t.Fatal(err)
	}
	mapped := []string{"--old-dir", mappedOld, "--new-dir", mappedNew, "--mapping", mappingFile, "--offline", "--format=json", "--fail-on=never"}
	mappedReport := filepath.Join(t.TempDir(), "mapped.json")
	if output, err := exec.Command(binary, append(mapped, "--output", mappedReport)...).CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("report outside mapped inputs: %v %s", err, output)
	}
	var mappedResult diff.Result
	if data, err := os.ReadFile(mappedReport); err != nil || json.Unmarshal(data, &mappedResult) != nil || mappedResult.Validate() != nil ||
		mappedResult.Status != diff.Complete || mappedResult.APIChange != diff.Breaking {
		t.Fatalf("mapped comparison report: %v %+v", err, mappedResult)
	}
	before := testutil.Fingerprint(t, mappedOld, mappedNew, externalOld, externalNew)
	for _, destination := range []string{filepath.Join(externalOld, "dep.go"), filepath.Join(externalOld, "fresh.json"),
		filepath.Join(externalNew, "go.mod"), filepath.Join(externalNew, "fresh.json")} {
		output, err := exec.Command(binary, append(mapped, "--output", destination)...).CombinedOutput()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 || !strings.Contains(string(output), "outside analyzed source") {
			t.Fatalf("mapped dependency output protection %s: %v %s", destination, err, output)
		}
	}
	if after := testutil.Fingerprint(t, mappedOld, mappedNew, externalOld, externalNew); after != before {
		t.Fatal("report output changed a mapped dependency input")
	}
	command = exec.Command(binary, "--old-dir", oldDir, "--new-dir", newDir, "--timeout=1ns", "--fail-on=never")
	if err := command.Run(); err == nil {
		t.Fatal("timeout suppressed by never")
	}
}
