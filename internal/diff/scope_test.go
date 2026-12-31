package diff

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/testutil"
)

func TestPackageBoundaries(t *testing.T) {
	for _, tc := range []struct {
		path     string
		internal bool
	}{
		{"internal/api", true}, {"example.com/api/internal", true}, {"example.com/notinternal/api", false}, {"example.com/internal/api", true},
	} {
		if internalPath(tc.path) != tc.internal {
			t.Errorf("%s", tc.path)
		}
	}
	loaded, err := loadFixture(t, map[string]string{
		"api.go":             "package api\n",
		"nested/go.mod":      "module example.com/nested\n\ngo 1.26.0\n",
		"nested/api.go":      "package nested\nconst Value=1\n",
		"notinternal/api.go": "package notinternal\nconst Value=1\n",
		"internal/api.go":    "package internal\nconst Value=1\n",
		"tool/main.go":       "package main\nfunc main(){}\n",
		"testonly/x_test.go": "package testonly\nconst Value=1\n",
	}, LoadOptions{Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Packages) != 2 || loaded.Packages["notinternal"] == nil {
		t.Fatalf("incorrect public package boundary: %+v", loaded.Packages)
	}
}

func TestFileContextAndIsolated(t *testing.T) {
	files := map[string]string{"api.go": "package api\nfunc New() T { return T{} }\n", "type.go": "package api\ntype T struct{ Field int }\n"}
	loaded, err := loadFixture(t, files, LoadOptions{Offline: true, Scope: Scope{Kind: "file", Selectors: Selectors{Files: []string{"api.go"}}}})
	if err != nil || len(loaded.Packages) != 1 {
		t.Fatalf("package context failed: %v", err)
	}
	if loaded.Packages[""].Types.Scope().Lookup("T") == nil {
		t.Fatal("sibling context omitted")
	}
	_, err = loadFixture(t, files, LoadOptions{Offline: true, Scope: Scope{Kind: "file", FileMode: new("isolated")}, IsolatedOld: []string{"api.go"}})
	if err == nil {
		t.Fatal("incoherent isolated set accepted")
	}
	loaded, err = loadFixture(t, files, LoadOptions{Offline: true, Scope: Scope{Kind: "file", FileMode: new("isolated")}, IsolatedOld: []string{"api.go", "type.go"}})
	if err != nil || len(loaded.Packages) != 1 {
		t.Fatalf("coherent isolated set failed: %v", err)
	}
	// A file selector matches only its own path, not a selected file with the
	// same name in another directory.
	options := LoadOptions{Offline: true, Scope: Scope{Kind: "file", Selectors: Selectors{Files: []string{"api.go", "sub/api.go"}}}}
	loaded, err = loadFixture(t, map[string]string{"sub/api.go": "package sub\nconst Value = 1\n"}, options)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateSelection(loaded, loaded, options); err == nil || !strings.Contains(err.Error(), `"api.go"`) {
		t.Fatalf("missing file selector accepted: %v", err)
	}
	for _, file := range []string{"internal/api.go", "tool/main.go"} {
		options.Scope.Selectors.Files = []string{file}
		loaded, err := loadFixture(t, map[string]string{"internal/api.go": "package api\n", "tool/main.go": "package main\nfunc main(){}\n"}, options)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateSelection(loaded, loaded, options); err == nil || !strings.Contains(err.Error(), "skipped by default") {
			t.Errorf("missing package policy explanation for %s: %v", file, err)
		}
	}
}

func TestModuleDiscovery(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.work", "go 1.26.0\nuse (\n ./a\n ./b\n)\n")
	snapshot := Snapshot{Root: root}
	if _, err := DiscoverModules(snapshot, snapshot, LoadOptions{}); err == nil {
		t.Fatal("missing go.work members must not be reported as absent modules")
	}
	for _, name := range []string{"a", "b"} {
		testutil.Write(t, root, name+"/go.mod", "module example.com/"+name+"\n")
	}
	mappings, err := DiscoverModules(snapshot, snapshot, LoadOptions{})
	if err != nil || len(mappings) != 2 {
		t.Fatalf("workspace discovery: %+v %v", mappings, err)
	}
	request := Request{Old: Source{"directory", root, ""}, New: Source{"directory", root, ""}, Mode: "direct", Policy: Policy{FailOn: "breaking"},
		Load: LoadOptions{Scope: Scope{Kind: "module"}, Mapping: Mapping{Modules: []ModuleMapping{{Key: ".", Old: "../escape", New: "."}}}}}
	if request.Validate() == nil {
		t.Fatal("escaping module mapping accepted")
	}
	request.Load.Mapping.Modules, request.Load.Scope.Selectors.Modules = nil, []string{"../escape"}
	if request.Validate() == nil {
		t.Fatal("escaping module selector accepted")
	}
	options := LoadOptions{Scope: Scope{Kind: "module"}, Context: BuildContext{GOOS: "linux", GOARCH: "amd64"}, Offline: true}
	absent, err := LoadModule(context.Background(), snapshot, ModuleMapping{Key: ".", Old: ".", New: "."}, options, "old")
	if err != nil || absent != nil {
		t.Fatalf("objectively absent module: %v", err)
	}
	// A side without go.mod or go.work, such as a wrong directory, is an
	// error unless the modules are selected explicitly.
	module := Snapshot{Root: t.TempDir()}
	testutil.Write(t, module.Root, "go.mod", "module example.com/api\n")
	empty := Snapshot{Root: t.TempDir()}
	if _, err := DiscoverModules(empty, module, LoadOptions{}); err == nil || !strings.Contains(err.Error(), "old side") {
		t.Fatalf("a side without a module was accepted: %v", err)
	}
	if mappings, err := DiscoverModules(empty, module, LoadOptions{Scope: Scope{Selectors: Selectors{Modules: []string{"."}}}}); err != nil || len(mappings) != 1 {
		t.Fatalf("explicit module selection: %+v %v", mappings, err)
	}
}

func TestBaselineVersionFromTag(t *testing.T) {
	baseline := func(tag, dir, path string, mapping Mapping) string {
		old := Snapshot{Root: t.TempDir(), Tag: tag}
		testutil.Write(t, old.Root, dir+"/go.mod", "module example.com/api"+path+"\n")
		options := LoadOptions{Mapping: mapping}
		if len(mapping.Modules) == 0 {
			options.Scope.Selectors.Modules = []string{dir}
		}
		mappings, err := DiscoverModules(old, Snapshot{}, options)
		if err != nil || len(mappings) != 1 {
			t.Fatalf("%s: %+v %v", tag, mappings, err)
		}
		if mappings[0].BaselineVersion == nil {
			return ""
		}
		return *mappings[0].BaselineVersion
	}
	for _, tc := range []struct{ tag, dir, path, want string }{
		{"v0.3.0", ".", "", "v0.3.0"}, {"v2.0.0-rc.1", ".", "/v2", "v2.0.0-rc.1"}, {"v2.1.0", "v2", "/v2", "v2.1.0"},
		{"tools/v0.4.0", "tools", "/tools", "v0.4.0"}, {"tools/v2.1.0", "tools/v2", "/tools/v2", "v2.1.0"},
		// A directory named v2 is not necessarily the module's major suffix.
		{"v1.5.0", "v2", "/other", ""}, {"v2/v1.5.0", "v2", "/other", "v1.5.0"},
		{"tools/v3.1.0", "tools/v2", "/tools/v3", ""}, {"tools/v2/v3.1.0", "tools/v2", "/tools/v3", "v3.1.0"},
		// Moving tags and tags of another module are no baseline.
		{"", ".", "", ""}, {"v1", ".", "", ""}, {"release/v1.2.3", ".", "", ""}, {"v1.2.3", "tools", "/tools", ""},
		{"tools/v0.4.0", ".", "", ""}, {"v1.5.0", "v2", "/v2", ""}, {"v2.0.0", ".", "", ""},
	} {
		if got := baseline(tc.tag, tc.dir, tc.path, Mapping{}); got != tc.want {
			t.Errorf("%s gives module %s in %s the baseline %q, want %q", tc.tag, tc.path, tc.dir, got, tc.want)
		}
	}
	mapped := Mapping{Modules: []ModuleMapping{{Key: ".", Old: ".", New: ".", BaselineVersion: new("v1.4.0")}}}
	if got := baseline("v1.2.3", ".", "", mapped); got != "v1.4.0" {
		t.Errorf("tag replaced the mapped baseline: %q", got)
	}
}

func TestNestedModulesDiagnostic(t *testing.T) {
	old, root := t.TempDir(), t.TempDir()
	for _, dir := range []string{"", "tools/", "testdata/ignored/", "_ignored/", "vendor/ignored/"} {
		testutil.Write(t, root, dir+"go.mod", "module example.com/api/"+dir+"m\n\ngo 1.26.0\n")
	}
	testutil.Write(t, root, "api.go", "package api\n")
	for _, dir := range []string{"", "tools/", "legacy/"} {
		testutil.Write(t, old, dir+"go.mod", "module example.com/api/"+dir+"m\n\ngo 1.26.0\n")
	}
	testutil.Write(t, old, "api.go", "package api\n")
	result := analyzeFixturePair(t, old, root, LoadOptions{Scope: Scope{Kind: "module"}}, false)
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].Code != NestedModules || !strings.HasSuffix(result.Diagnostics[0].Message, "old: legacy, tools; new: tools") ||
		result.Status != Complete || result.ExitCode() != 0 {
		t.Fatalf("nested module skipped silently: %+v", result.Diagnostics)
	}
	selected := analyzeFixturePair(t, root, root, LoadOptions{Scope: Scope{Kind: "module", Selectors: Selectors{Modules: []string{"."}}}}, false)
	testutil.Write(t, root, "go.work", "go 1.26.0\nuse .\n")
	workspace := analyzeFixturePair(t, root, root, LoadOptions{Scope: Scope{Kind: "module"}}, false)
	if len(selected.Diagnostics)+len(workspace.Diagnostics) != 0 {
		t.Fatalf("deliberate selection questioned: %+v %+v", selected.Diagnostics, workspace.Diagnostics)
	}
	// The old side still leaves out a module that the new workspace selects.
	testutil.Write(t, root, "go.work", "go 1.26.0\nuse (\n .\n ./tools\n)\n")
	testutil.Write(t, root, "tools/tools.go", "package tools\n")
	mixed := analyzeFixturePair(t, old, root, LoadOptions{Scope: Scope{Kind: "module"}}, false)
	if len(mixed.Diagnostics) != 1 || !strings.HasSuffix(mixed.Diagnostics[0].Message, "old: legacy, tools") {
		t.Fatalf("module skipped on one side: %+v", mixed.Diagnostics)
	}
	reverse := analyzeFixturePair(t, root, old, LoadOptions{Scope: Scope{Kind: "module"}}, false)
	if len(reverse.Diagnostics) != 1 || !strings.HasSuffix(reverse.Diagnostics[0].Message, "new: legacy, tools") {
		t.Fatalf("wrong side of the comparison: %+v", reverse.Diagnostics)
	}
}

func TestRepeatedContexts(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
	testutil.Write(t, root, "api.go", "package api\n")
	source := Source{Kind: "directory", Root: root}
	request := Request{Old: source, New: source, Mode: "direct",
		Load: LoadOptions{Scope: Scope{Kind: "module"}}, Contexts: []BuildContext{{}, {GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}},
		Policy: Policy{FailOn: "breaking", Offline: true}, Tool: Tool{"test", "fixture", EngineID, PolicyID}}
	result, err := CompareInProcess(t.Context(), request)
	if err != nil || len(result.Contexts) != 1 || result.Status != Complete {
		t.Fatalf("repeated context: %+v %v", result, err)
	}
	// These differ, although their IDs don't.
	request.Contexts = []BuildContext{{Tags: []string{"a+b"}}, {Tags: []string{"a", "b"}}}
	if result, err := CompareInProcess(t.Context(), request); err == nil {
		t.Fatalf("skipped a context with other tags: %+v", result.Contexts)
	}
}

// A new module path is a single finding. The module's types stay comparable,
// so the other changes remain visible.
func TestModulePathChange(t *testing.T) {
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	for _, side := range []struct{ root, path, field string }{{oldRoot, "example.com/api", "; Removed int"}, {newRoot, "example.com/api/v2", ""}} {
		testutil.Write(t, side.root, "go.mod", "module "+side.path+"\n\ngo 1.26.0\n")
		testutil.Write(t, side.root, "api.go", fmt.Sprintf(`package api
import (
	"fmt"
	"%[1]s/internal/mark"
	"%[1]s/store"
)
type Client struct { Store *store.Store }
func (Client) Do(store.Option, interface{ mark.Sealed }) fmt.Stringer { return nil }
type Level int
func (Level) seal() {}
type Leveled interface { ~int; seal() }
func Set[T interface { ~int; seal() }](T) {}
`, side.path))
		testutil.Write(t, side.root, "store/store.go", "package store\ntype Store struct { Path string"+side.field+" }\ntype Option func(*Store)\n")
		testutil.Write(t, side.root, "internal/mark/mark.go", "package mark\ntype Sealed interface { seal() }\n")
	}
	for _, scope := range []Scope{{Kind: "module"}, {Kind: "file", FileMode: new("package"), Selectors: Selectors{Files: []string{"api.go"}}}} {
		// Comparing imports adds the standard library, including unsafe.
		result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: scope}, true)
		var rules []string
		for _, change := range result.Changes {
			rules = append(rules, change.RuleID)
		}
		slices.Sort(rules)
		if !slices.Equal(rules, []string{"field.removed", "module.path.changed"}) {
			t.Errorf("%s scope: %+v", scope.Kind, result.Changes)
		}
	}
}

// A new major version can depend on the previous one, for example to share
// types. The packages of the compared module take precedence.
func TestModulePathChangeWithOldDependency(t *testing.T) {
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	testutil.Write(t, oldRoot, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
	testutil.Write(t, newRoot, "v1/go.mod", "module example.com/api\n\ngo 1.26.0\n")
	testutil.Write(t, newRoot, "go.mod", "module example.com/api/v2\n\ngo 1.26.0\nrequire example.com/api v1.0.0\nreplace example.com/api => ./v1\n")
	for _, side := range []struct{ root, path, field string }{
		{oldRoot, "example.com/api", "; Removed int"}, {filepath.Join(newRoot, "v1"), "example.com/api", "; Removed int"}, {newRoot, "example.com/api/v2", ""},
	} {
		testutil.Write(t, side.root, "api.go", "package api\nimport \""+side.path+"/internal/core\"\nfunc New() core.Core { return core.Core{} }\n")
		testutil.Write(t, side.root, "internal/core/core.go", "package core\ntype Core struct { ID string"+side.field+" }\n")
	}
	for _, root := range []string{oldRoot, filepath.Join(newRoot, "v1")} {
		testutil.Write(t, root, "use.go", "package api\ntype T struct{}\nfunc Use(T) {}\n")
	}
	testutil.Write(t, newRoot, "use.go", "package api\nimport v1 \"example.com/api\"\ntype T struct{}\nfunc Use(v1.T) {}\n")
	load := LoadOptions{Scope: Scope{Kind: "module", Selectors: Selectors{Modules: []string{"."}}}}
	for range 5 {
		result := analyzeFixturePair(t, oldRoot, newRoot, load, false)
		for rule, symbol := range map[string]string{"field.removed": "Core", "type.changed": "Use"} {
			if !slices.ContainsFunc(result.Changes, func(c Change) bool { return c.RuleID == rule && *c.Symbol == symbol }) {
				t.Fatalf("compared the dependency instead of the module: %+v", result.Changes)
			}
		}
	}
}

func TestModulePathChangeWithIndependentDependency(t *testing.T) {
	old, current := t.TempDir(), t.TempDir()
	const codec = "example.com/api/v2/codec"
	for _, side := range []struct{ root, path, extra string }{
		{old, "example.com/api", "Field int"},
		{current, "example.com/api/v2", ""},
	} {
		testutil.Write(t, side.root, "go.mod", "module "+side.path+"\n\ngo 1.26.0\nrequire "+codec+" v0.0.0\nreplace "+codec+" => ./codec\n")
		testutil.Write(t, side.root, "api.go", "package api\nimport \""+codec+"\"\nfunc New() codec.T { return codec.T{} }\n")
		testutil.Write(t, side.root, "codec/go.mod", "module "+codec+"\n\ngo 1.26.0\n")
		testutil.Write(t, side.root, "codec/codec.go", "package codec\ntype T struct{"+side.extra+"}\n")
	}
	testutil.Write(t, old, "codec/unused.go", "package codec\nfunc Unused() {}\n")
	load := LoadOptions{Scope: Scope{Kind: "module", Selectors: Selectors{Modules: []string{"."}}}}
	result := analyzeFixturePair(t, old, current, load, true)
	for rule, origin := range map[string]Origin{"field.removed": Exposed, "declaration.removed": DependencyOnly} {
		if !slices.ContainsFunc(result.Changes, func(c Change) bool {
			return c.RuleID == rule && c.Origin == origin && c.Package != nil && *c.Package == codec
		}) {
			t.Errorf("missing %s in %s: %+v", rule, codec, result.Changes)
		}
	}
}

func TestRootModuleToWorkspace(t *testing.T) {
	old, current := t.TempDir(), t.TempDir()
	testutil.Write(t, old, "go.mod", "module example.com/original\n\ngo 1.26.0\n")
	testutil.Write(t, old, "api.go", "package original\nfunc Hello() {}\n")
	// The root module is no longer selected, even if its files remain.
	testutil.Write(t, current, "go.mod", "module example.com/original\n\ngo 1.26.0\n")
	testutil.Write(t, current, "go.work", "go 1.26.0\nuse ./client\n")
	testutil.Write(t, current, "client/go.mod", "module example.com/client\n\ngo 1.26.0\n")
	testutil.Write(t, current, "client/client.go", "package client\n")
	for _, pair := range [][2]string{{old, current}, {current, old}} {
		result := analyzeFixturePair(t, pair[0], pair[1], LoadOptions{Scope: Scope{Kind: "module"}}, false)
		if result.Status != Complete || result.APIChange != Breaking || len(result.Modules) != 2 {
			t.Fatalf("workspace transition missed a selected module: %+v", result)
		}
	}
}

func TestWorkspaceLoadingAndRequirements(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.work", "go 1.26.0\nuse (\n ./api\n ./dep\n)\n")
	testutil.Write(t, root, "api/go.mod", "module example.com/api\n\ngo 1.26.0\nrequire example.com/dep v0.0.0\n")
	testutil.Write(t, root, "api/api.go", "package api\nimport \"example.com/dep\"\nfunc New() dep.T { return dep.T{} }\n")
	testutil.Write(t, root, "dep/go.mod", "module example.com/dep\n\ngo 1.26.0\n")
	testutil.Write(t, root, "dep/api.go", "package dep\ntype T struct{Field int}\n")
	build, err := ResolveContext(context.Background(), BuildContext{}, true)
	if err != nil {
		t.Fatal(err)
	}
	module, err := LoadModule(context.Background(), Snapshot{Root: root}, ModuleMapping{Key: "api", Old: "api", New: "api"}, LoadOptions{Context: build, Offline: true, Scope: Scope{Kind: "module"}}, "old")
	if err != nil || module.All["example.com/dep"] == nil {
		t.Fatalf("workspace dependency: %v", err)
	}
	// If no selector matches, nothing is loaded at all.
	for _, loaded := range []*LoadedModule{module, {}} {
		err := ValidateSelection(loaded, loaded, LoadOptions{Scope: Scope{Kind: "package", Selectors: Selectors{Packages: []string{"does-not-exist"}}}})
		if err == nil || !strings.Contains(err.Error(), `"does-not-exist"`) {
			t.Fatalf("error does not name the unmatched selector: %v", err)
		}
	}
	newRoot := t.TempDir()
	testutil.Write(t, newRoot, "go.mod", "module example.com/api\n\ngo 1.26.0\nreplace example.com/unused => ./unused\n")
	newManifest, err := readManifest(newRoot)
	if err != nil {
		t.Fatal(err)
	}
	oldManifest, err := readManifest(module.Root)
	if err != nil {
		t.Fatal(err)
	}
	oldManifest.Go.Version = "1.26"
	changes := RequirementChanges(&LoadedModule{Key: ".", Manifest: oldManifest}, &LoadedModule{Key: ".", Manifest: newManifest}, build.ID)
	if len(changes) != 3 {
		t.Fatalf("requirement observations: %+v", changes)
	}
	// Go assumes go 1.16 for a go.mod without a go directive.
	oldManifest.Go = nil
	changes = RequirementChanges(&LoadedModule{Key: ".", Manifest: oldManifest}, &LoadedModule{Key: ".", Manifest: newManifest}, build.ID)
	if !slices.ContainsFunc(changes, func(c Change) bool { return c.RuleID == "requirement.go" && *c.Details.Old == "1.16" }) {
		t.Fatalf("implicit go 1.16 not compared: %+v", changes)
	}
}

func TestExternalReplacementMapping(t *testing.T) {
	source, dependency := t.TempDir(), t.TempDir()
	testutil.Write(t, source, "go.mod", "module example.com/api\n\ngo 1.26.0\nrequire example.com/dep v0.0.0\nreplace example.com/dep => ../external\n")
	testutil.Write(t, source, "api.go", "package api\nimport \"example.com/dep\"\nfunc New() dep.T { return dep.T{} }\n")
	testutil.Write(t, dependency, "go.mod", "module example.com/dep\n\ngo 1.26.0\n")
	testutil.Write(t, dependency, "api.go", "package dep\ntype T struct{ Field int }\n")
	build, err := ResolveContext(context.Background(), BuildContext{}, true)
	if err != nil {
		t.Fatal(err)
	}
	a, _, cleanup, err := ResolvePair(context.Background(), Source{"directory", source, ""}, Source{"directory", source, ""}, "direct")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Error(err)
		}
	}()
	options := LoadOptions{Context: build, Offline: true, Scope: Scope{Kind: "module"}}
	if _, err := LoadModule(context.Background(), a, ModuleMapping{Key: ".", Old: ".", New: "."}, options, "old"); err == nil {
		t.Fatal("unmapped external access accepted")
	}
	options.Mapping.Replacements = []ReplacementMapping{{Old: "../external", New: "../external", OldDirectory: dependency, NewDirectory: dependency}}
	original, err := os.ReadFile(filepath.Join(a.Root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadModule(context.Background(), a, ModuleMapping{Key: ".", Old: ".", New: "."}, options, "old")
	if err != nil || loaded.All["example.com/dep"] == nil {
		t.Fatalf("mapped dependency: %v", err)
	}
	for range 2 {
		after, err := os.ReadFile(filepath.Join(a.Root, "go.mod"))
		if err != nil || !bytes.Equal(original, after) {
			t.Fatal("mapped execution polluted the next context's declared manifest")
		}
		reloaded, err := LoadModule(context.Background(), a, ModuleMapping{Key: ".", Old: ".", New: "."}, options, "old")
		if err != nil || len(RequirementChanges(loaded, reloaded, build.ID)) != 0 {
			t.Fatalf("repeated context changed requirement facts: %v", err)
		}
	}

}

func TestModuleOutsideWorkspace(t *testing.T) {
	old, current := t.TempDir(), t.TempDir()
	for _, root := range []string{old, current} {
		testutil.Write(t, root, "go.work", "go 1.26.0\nuse ./api\n")
		testutil.Write(t, root, "api/go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, root, "api/api.go", "package api\n")
		testutil.Write(t, root, "tools/go.mod", "module example.com/tools\n\ngo 1.26.0\n")
	}
	testutil.Write(t, old, "tools/tools.go", "package tools\nfunc Old() {}\n")
	testutil.Write(t, current, "tools/tools.go", "package tools\n")
	result := analyzeFixturePair(t, old, current, LoadOptions{Scope: Scope{Kind: "module", Selectors: Selectors{Modules: []string{"tools"}}}}, false)
	if result.Status != Complete || result.APIChange != Breaking {
		t.Fatalf("module outside go.work was not analyzed: %+v", result.Diagnostics)
	}
}

func TestVendoredExternalReplacement(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	for name, content := range map[string]string{
		"go.mod":                        "module example.com/api\n\ngo 1.26.0\n\nrequire example.com/dep v1.0.0\n\nreplace example.com/dep => ../dep\n",
		"api.go":                        "package api\nimport \"example.com/dep\"\nconst API = dep.Value\n",
		"vendor/modules.txt":            "# example.com/dep v1.0.0 => ../dep\n## explicit; go 1.26.0\nexample.com/dep\n# example.com/dep => ../dep\n",
		"vendor/example.com/dep/dep.go": "package dep\nconst Value = 1\n",
	} {
		testutil.Write(t, root, name, content)
	}
	result := analyzeFixturePair(t, root, root, LoadOptions{Scope: Scope{Kind: "module"}}, false)
	if result.Status != Complete {
		t.Fatalf("vendored module with an external replace was not analyzed: %+v", result.Diagnostics)
	}
}

func TestWorkspaceMemberReplacements(t *testing.T) {
	workspace, dependency := t.TempDir(), t.TempDir()
	testutil.Write(t, workspace, "go.work", "go 1.26.0\nuse (\n./api\n./shared\n)\n")
	testutil.Write(t, workspace, "api/go.mod", "module example.com/api\n\ngo 1.26.0\nrequire example.com/dep v1.0.0\n")
	testutil.Write(t, workspace, "api/api.go", "package api\nimport \"example.com/dep\"\nconst API = dep.Value\n")
	manifest := "module example.com/shared\n\ngo 1.26.0\nreplace example.com/dep => ../../dep\n"
	testutil.Write(t, workspace, "shared/go.mod", manifest)
	testutil.Write(t, dependency, "go.mod", "module example.com/dep\n\ngo 1.26.0\n")
	testutil.Write(t, dependency, "dep.go", "package dep\nconst Value = 1\n")
	build, err := ResolveContext(t.Context(), BuildContext{}, true)
	if err != nil {
		t.Fatal(err)
	}
	selection := ModuleMapping{Key: "api", Old: "api", New: "api"}
	options := LoadOptions{Scope: Scope{Kind: "module"}, Context: build, Offline: true}
	if _, err := LoadModule(t.Context(), Snapshot{Root: workspace}, selection, options, "old"); err == nil || !strings.Contains(err.Error(), "directory mapping") {
		t.Fatalf("want an explicit mapping for the other workspace member, got %v", err)
	}
	options.Mapping.Replacements = []ReplacementMapping{{"../../dep", "../../dep", dependency, dependency}}
	loaded, err := LoadModule(t.Context(), Snapshot{Root: workspace}, selection, options, "old")
	if err != nil || loaded.All["example.com/dep"] == nil {
		t.Fatalf("mapped workspace dependency was not loaded: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "shared", "go.mod")); err != nil || string(data) != manifest {
		t.Fatalf("workspace member manifest was not restored: %v", err)
	}
}

func TestDefaultWorkspaceWithContainedReplacement(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "go.work", "go 1.26.0\nuse ./api\nreplace example.com/dep => ./localdep\n")
	testutil.Write(t, root, "api/go.mod", "module example.com/api\n\ngo 1.26.0\nrequire example.com/dep v1.0.0\n")
	testutil.Write(t, root, "api/api.go", "package api\nimport \"example.com/dep\"\nconst API = dep.Value\n")
	testutil.Write(t, root, "localdep/go.mod", "module example.com/dep\n\ngo 1.26.0\n")
	testutil.Write(t, root, "localdep/dep.go", "package dep\nconst Value = 1\n")
	result := analyzeFixturePair(t, root, root, LoadOptions{Scope: Scope{Kind: "module"}}, false)
	if result.ExitCode() != 0 || len(result.Modules) != 1 || result.Modules[0].Key != "api" {
		t.Fatalf("contained go.work replacement changed module selection: %+v", result)
	}
}

func TestPackageLifecyclePipeline(t *testing.T) {
	for _, tc := range []struct {
		name, oldPath, newPath, oldExtra, newExtra string
		rule                                       string
		class                                      APIChange
	}{
		{"empty-package-added", "example.com/api", "example.com/api", "", "package extra\n", "package.added", Additive},
		{"empty-package-removed", "example.com/api", "example.com/api", "package extra\n", "", "package.removed", Breaking},
		{"module-identity", "example.com/before", "example.com/after", "", "", "module.path.changed", Breaking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRoot, newRoot := t.TempDir(), t.TempDir()
			for _, side := range []struct{ root, path, extra string }{{oldRoot, tc.oldPath, tc.oldExtra}, {newRoot, tc.newPath, tc.newExtra}} {
				testutil.Write(t, side.root, "go.mod", "module "+side.path+"\n\ngo 1.26.0\n")
				testutil.Write(t, side.root, "api.go", "package api\n")
				if side.extra != "" {
					testutil.Write(t, side.root, "extra/api.go", side.extra)
				}
			}
			result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "module"}}, false)
			found := 0
			for _, change := range result.Changes {
				if change.RuleID == tc.rule {
					found++
					if change.Symbol != nil || change.OldLocation != nil || change.NewLocation != nil {
						t.Fatalf("invented lifecycle symbol/location: %+v", change)
					}
				}
			}
			if found != 1 || result.APIChange != tc.class {
				t.Fatalf("missing lifecycle fact: %+v", result)
			}
		})
	}
	// A package selector that matches on one side only keeps its lifecycle
	// fact when an unrelated package on both sides does not type-check.
	for _, tc := range []struct {
		name, oldExtra, newExtra, rule string
		class                          APIChange
	}{
		{"package-scope-added", "", "package extra\nconst Value = 1\n", "package.added", Additive},
		{"package-scope-removed", "package extra\nconst Value = 1\n", "", "package.removed", Breaking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRoot, newRoot := t.TempDir(), t.TempDir()
			for _, side := range []struct{ root, extra string }{{oldRoot, tc.oldExtra}, {newRoot, tc.newExtra}} {
				testutil.Write(t, side.root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
				testutil.Write(t, side.root, "api.go", "package api\n")
				testutil.Write(t, side.root, "broken/broken.go", "package broken\nvar X MissingType\n")
				if side.extra != "" {
					testutil.Write(t, side.root, "extra/api.go", side.extra)
				}
			}
			result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "package", Selectors: Selectors{Packages: []string{"./extra"}}}}, false)
			found := 0
			for _, change := range result.Changes {
				if change.RuleID == tc.rule {
					found++
				}
			}
			if result.Status != Complete || found != 1 || result.APIChange != tc.class {
				t.Fatalf("asymmetric package selection: %+v", result)
			}
		})
	}
}

func TestPartialContextRetainsProvenFindings(t *testing.T) {
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	for _, root := range []string{oldRoot, newRoot} {
		testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, root, "api.go", "package api\n")
		testutil.Write(t, root, "broken.go", "//go:build broken\n\npackage api\nvar X MissingType\n")
	}
	testutil.Write(t, oldRoot, "api.go", "package api\nconst Removed = 1\n")
	old, new, cleanup, err := ResolvePair(context.Background(), Source{"directory", oldRoot, ""}, Source{"directory", newRoot, ""}, "direct")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Error(err)
		}
	}()
	good, err := ResolveContext(context.Background(), BuildContext{}, true)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := ResolveContext(context.Background(), BuildContext{Tags: []string{"broken"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	result, err := AnalyzeSnapshots(context.Background(), old, new, Request{
		Old: Source{"directory", oldRoot, ""}, New: Source{"directory", newRoot, ""}, Mode: "direct",
		Load: LoadOptions{Scope: Scope{Kind: "module"}}, Contexts: []BuildContext{good, bad},
		Policy: Policy{FailOn: "never", Offline: true}, Tool: Tool{"test", "fixture", EngineID, PolicyID},
	})
	if err == nil || result == nil || result.Status != Incomplete || result.APIChange != Unknown ||
		result.Summary.Breaking == 0 || result.ExitCode() != 2 || result.Coverage.Analyzed != 1 ||
		result.Coverage.Unavailable != 1 {
		t.Fatalf("partial context incorrectly certified or lost facts: %+v %v", result, err)
	}
	for _, diagnostic := range result.Diagnostics {
		if strings.Contains(diagnostic.Message, old.Root) || strings.Contains(diagnostic.Message, new.Root) {
			t.Fatal("diagnostic leaked an owned temporary root")
		}
	}
}
