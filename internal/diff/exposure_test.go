package diff

import (
	"context"
	"slices"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/testutil"
)

func exposureFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range map[string]string{
		"go.work":     "go 1.26.0\nuse (\n ./api\n ./dep\n ./leaf\n)\n",
		"api/go.mod":  "module example.com/api\n\ngo 1.26.0\nrequire example.com/dep v0.0.0\n",
		"api/api.go":  "package api\nimport \"example.com/dep\"\nfunc New() dep.T { return dep.T{} }\nfunc PrivateUse() int { return dep.Unused }\n",
		"dep/go.mod":  "module example.com/dep\n\ngo 1.26.0\nrequire example.com/leaf v0.0.0\n",
		"dep/api.go":  "package dep\nimport \"example.com/leaf\"\ntype T = leaf.T\nconst Unused = 1\n",
		"leaf/go.mod": "module example.com/leaf\n\ngo 1.26.0\n",
		"leaf/api.go": "package leaf\ntype T struct { Field hidden; Next *T }\ntype hidden struct { Public int }\nconst Unused = 2\n",
	} {
		testutil.Write(t, root, name, content)
	}
	return root
}

func TestTransitivePublicExposure(t *testing.T) {
	root := exposureFixture(t)
	build, err := ResolveContext(context.Background(), BuildContext{}, true)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadModule(context.Background(), Snapshot{Root: root}, ModuleMapping{Key: "api", Old: "api", New: "api"}, LoadOptions{Scope: Scope{Kind: "module"}, Context: build, Offline: true}, "old")
	if err != nil {
		t.Fatal(err)
	}
	exposure := PublicExposure(loaded.Packages)
	for _, name := range []string{"T", "hidden"} {
		if !exposure["example.com/leaf"][name].Held {
			t.Fatalf("leaf %s is not exposed with values clients can hold", name)
		}
	}
	if _, found := exposure["example.com/dep"]["Unused"]; found {
		t.Fatal("private dependency inventory promoted to public exposure")
	}
	if _, found := exposure["example.com/leaf"]["Unused"]; found {
		t.Fatal("private dependency inventory promoted to public exposure")
	}
	if loaded.All["example.com/dep"].Types.Scope().Lookup("Unused") == nil {
		t.Fatal("optional inventory has incomplete type information")
	}
}

func analyzeFixturePair(t *testing.T, oldRoot, newRoot string, load LoadOptions, imports bool) *Result {
	t.Helper()
	old, new, cleanup, err := ResolvePair(context.Background(), Source{"directory", oldRoot, ""}, Source{"directory", newRoot, ""}, "direct")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Error(err)
		}
	}()
	build, err := ResolveContext(context.Background(), BuildContext{}, true)
	if err != nil {
		t.Fatal(err)
	}
	result, err := AnalyzeSnapshots(context.Background(), old, new, Request{
		Old: Source{"directory", oldRoot, ""}, New: Source{"directory", newRoot, ""}, Mode: "direct",
		Load: load, Contexts: []BuildContext{build}, Policy: Policy{FailOn: "breaking", Offline: true, CompareImports: imports},
		Tool: Tool{"test", "fixture", EngineID, PolicyID},
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestExposurePipeline(t *testing.T) {
	for _, tc := range []struct {
		name             string
		exposed, imports bool
		want             APIChange
		dependencyBreaks int
	}{
		{"exposed", true, false, Breaking, 0},
		{"unused-default", false, false, None, 0},
		{"unused-inventory", false, true, None, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldRoot, newRoot := exposureFixture(t), exposureFixture(t)
			if tc.exposed {
				testutil.Write(t, newRoot, "leaf/api.go", "package leaf\ntype T struct { Next *T }\ntype hidden struct { Public int }\nconst Unused = 2\n")
			} else {
				testutil.Write(t, newRoot, "api/api.go", "package api\nimport \"example.com/dep\"\nfunc New() dep.T { return dep.T{} }\nfunc PrivateUse() int { return 1 }\n")
				testutil.Write(t, newRoot, "dep/api.go", "package dep\nimport \"example.com/leaf\"\ntype T = leaf.T\n")
			}
			result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "module", Selectors: Selectors{Modules: []string{"api"}}}}, tc.imports)
			if result.APIChange != tc.want || result.DependencySummary.Breaking != tc.dependencyBreaks {
				t.Fatalf("public=%s dependency=%+v changes=%+v", result.APIChange, result.DependencySummary, result.Changes)
			}
			if tc.exposed {
				found := false
				for _, change := range result.Changes {
					found = found || change.Origin == Exposed
				}
				if !found {
					t.Fatal("lost exposed provenance")
				}
			}
		})
	}
	// A generic implementation lost in an exposed dependency keeps exposed
	// provenance; an unexposed generic type in the same package is not reported.
	oldRoot, newRoot := exposureFixture(t), exposureFixture(t)
	for _, side := range []struct{ root, methods string }{{oldRoot, "seal()"}, {newRoot, "seal(); extra()"}} {
		testutil.Write(t, side.root, "api/api.go", "package api\nimport \"example.com/dep\"\nfunc New() dep.T { return dep.T{} }\nfunc PrivateUse() int { return dep.Unused }\nfunc Make() *dep.G[int] { return nil }\nfunc Use(dep.I) {}\n")
		testutil.Write(t, side.root, "dep/generic.go", "package dep\ntype I interface{ "+side.methods+" }\ntype G[A any] struct{}\nfunc (*G[A]) seal() {}\ntype Unexposed[A any] struct{}\nfunc (*Unexposed[A]) seal() {}\n")
	}
	result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "module", Selectors: Selectors{Modules: []string{"api"}}}}, false)
	lost := 0
	for _, change := range result.Changes {
		if change.Symbol != nil && *change.Symbol == "Unexposed" {
			t.Fatalf("unexposed generic type leaked into public facts: %+v", change)
		}
		if change.RuleID == "interface.implementation.lost" && change.Origin == Exposed && change.Symbol != nil && *change.Symbol == "G" &&
			change.Details.Member != nil && *change.Details.Member == "I" {
			lost++
		}
	}
	if result.APIChange != Breaking || result.Status != Complete || lost != 1 {
		t.Fatalf("exposed generic implementation loss: %+v", result)
	}
}

// TestExposedUnexportedTypesAcrossScopes runs the corpus witnesses whose
// change lies in an unexported type that the exported API exposes through
// every selection: each must agree with its compiled consumer witness.
func TestExposedUnexportedTypesAcrossScopes(t *testing.T) {
	cases := map[string]testutil.Case{}
	for _, item := range testutil.Cases(t) {
		cases[item.ID] = item
	}
	selections := map[string]func() LoadOptions{
		"module": func() LoadOptions { return LoadOptions{Scope: Scope{Kind: "module"}} },
		"package": func() LoadOptions {
			return LoadOptions{Scope: Scope{Kind: "package", Selectors: Selectors{Packages: []string{"."}}}}
		},
		"file": func() LoadOptions {
			return LoadOptions{Scope: Scope{Kind: "file", FileMode: new("package"), Selectors: Selectors{Files: []string{"api.go"}}}}
		},
		"isolated": func() LoadOptions {
			return LoadOptions{Scope: Scope{Kind: "file", FileMode: new("isolated")}, IsolatedOld: []string{"api.go"}, IsolatedNew: []string{"api.go"}}
		},
	}
	for _, id := range []string{"CF-03-exposed-unexported-method", "CF-03-exposed-unexported-method-added", "CF-04-exposed-unexported-field",
		"CF-04-exposed-unexported-private-field", "CF-04-unnamed-struct-unexported-field", "CF-05-exposed-unexported-implementation",
		"CF-05-embedded-unexported-implementation-moved", "CF-05-promoted-field-implementation"} {
		item, ok := cases[id]
		if !ok {
			t.Fatalf("corpus case %s is missing", id)
		}
		for name, selection := range selections {
			t.Run(id+"/"+name, func(t *testing.T) {
				t.Parallel()
				oldRoot, newRoot := t.TempDir(), t.TempDir()
				for _, side := range []struct{ root, source string }{{oldRoot, item.OldSource}, {newRoot, item.NewSource}} {
					testutil.Write(t, side.root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
					testutil.Write(t, side.root, "api.go", "package api\n"+side.source+"\n")
				}
				result := analyzeFixturePair(t, oldRoot, newRoot, selection(), false)
				found := item.Rule == ""
				for _, change := range result.Changes {
					found = found || change.RuleID == item.Rule
				}
				if result.Status != Complete || string(result.APIChange) != item.Expected || !found {
					t.Fatalf("want %s with rule %q, got %s/%s: %+v", item.Expected, item.Rule, result.Status, result.APIChange, result.Changes)
				}
			})
		}
	}
}

func TestPrivateInstanceSelection(t *testing.T) {
	old, current := t.TempDir(), t.TempDir()
	for _, side := range []struct{ root, field string }{{old, "T"}, {current, "[]T"}} {
		testutil.Write(t, side.root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, side.root, "internal/dep/dep.go", "package dep\ntype g[T any] struct{ v "+side.field+" }\nfunc New[T any]() g[T] { return g[T]{} }\n")
		for file, decl := range map[string]string{
			"slice.go": "var A = dep.New[[]int]()", "int.go": "var B = dep.New[int]()",
			"any.go": "var V = dep.New[any]()", "interface.go": "var W = dep.New[interface{ M() }]()",
		} {
			testutil.Write(t, side.root, file, "package api\nimport \"example.com/api/internal/dep\"\n"+decl+"\n")
		}
	}
	for file, want := range map[string]APIChange{"slice.go": None, "int.go": Breaking, "any.go": Breaking, "interface.go": Breaking} {
		scope := Scope{Kind: "file", FileMode: new("package"), Selectors: Selectors{Files: []string{file}}}
		result := analyzeFixturePair(t, old, current, LoadOptions{Scope: scope}, false)
		if result.APIChange != want || (want == Breaking && (len(result.Changes) != 1 || result.Changes[0].RuleID != "type.comparability.lost")) {
			t.Errorf("%s: want %s, got %s: %+v", file, want, result.APIChange, result.Changes)
		}
	}
}

func TestDependencyInventoryExcludesCommands(t *testing.T) {
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	for _, root := range []string{oldRoot, newRoot} {
		testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, root, "api.go", "package api\nfunc Hello() {}\n")
		testutil.Write(t, root, "cmd/tool/main.go", "package main\nimport _ \"example.com/api/internal/tool\"\nfunc main() {}\n")
		testutil.Write(t, root, "internal/tool/tool.go", "package tool\n")
	}
	testutil.Write(t, oldRoot, "internal/tool/tool.go", "package tool\nfunc OnlyForTheCommand() {}\n")
	result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "module"}}, true)
	if result.ExitCode() != 0 || len(result.Changes) != 0 {
		t.Fatalf("command-only change affected an importable API check: %+v", result.Changes)
	}
}

func TestReplacedDependencyType(t *testing.T) {
	for name, extra := range map[string]struct{ old, new, common string }{
		"new":      {},
		"existing": {old: "type source interface{ Read() }\n"},
		"retained": {old: "type source interface{ Read() }\n", new: "type reader interface{ Read() }\n"},
		"still exposed": {new: "type reader interface{ Read() }\n",
			common: "import \"iter\"\nfunc (Client) Readers() iter.Seq[reader] { return nil }\n"},
	} {
		roots := make([]string, 2)
		for i, source := range []string{"type reader interface{ Read() }\nfunc (Client) Use(reader) {}\n" + extra.old, "type source interface{ Read(); Close() }\nfunc (Client) Use(source) {}\n" + extra.new} {
			roots[i] = t.TempDir()
			testutil.Write(t, roots[i], "go.mod", "module example.com/api\n\ngo 1.26.0\n")
			testutil.Write(t, roots[i], "api.go", "package api\nimport \"example.com/api/internal/dep\"\nfunc New() dep.Client { return dep.Client{} }\n")
			testutil.Write(t, roots[i], "internal/dep/dep.go", "package dep\n"+extra.common+"type Client struct{}\n"+source)
		}
		result := analyzeFixturePair(t, roots[0], roots[1], LoadOptions{Scope: Scope{Kind: "module"}}, false)
		if len(result.Changes) != 1 || result.Changes[0].RuleID != "interface.method.added" || result.Changes[0].Origin != Exposed || result.APIChange != Breaking {
			t.Errorf("%s interface with another method: %+v", name, result.Changes)
		}
	}
}

func TestNestedDependencyReplacement(t *testing.T) {
	for name, use := range map[string][2]string{
		"unnamed result": {
			"func(Client) Get() interface{ Use(reader) } { return nil }",
			"func(Client) Get() interface{ Use(source) } { return nil }",
		},
		"unnamed parameter": {
			"func(Client) Set(interface{ Use(reader) }) {}",
			"func(Client) Set(interface{ Use(source) }) {}",
		},
		"exported replacement": {
			"func(Client) Use(reader) {}",
			"func(Client) Use(Source) {}",
		},
		"renamed result field": {
			"func(Client) Box() oldBox { return oldBox{} }",
			"func(Client) Box() newBox { return newBox{} }",
		},
		"promoted result field": {
			"func(Client) Box() oldOuter { return oldOuter{} }",
			"func(Client) Box() newOuter { return newOuter{} }",
		},
		"renamed result method": {
			"func(Client) Get() *oldClient { return nil }",
			"func(Client) Get() *newClient { return nil }",
		},
		"promoted pointer method on anonymous result": {
			"func(Client) Get() struct{ oldClient } { panic(0) }",
			"func(Client) Get() struct{ newClient } { panic(0) }",
		},
		"promoted value method on anonymous result": {
			"func(Client) Get() struct{ oldValue } { panic(0) }",
			"func(Client) Get() struct{ newValue } { panic(0) }",
		},
	} {
		t.Run(name, func(t *testing.T) {
			roots := [2]string{t.TempDir(), t.TempDir()}
			for i, root := range roots {
				testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
				testutil.Write(t, root, "api.go", "package api\nimport \"example.com/api/internal/dep\"\nvar V dep.Client\n")
				testutil.Write(t, root, "internal/dep/dep.go", `package dep
type Client struct{}
type reader interface{ Read() }
type source interface{ Read(); Close() }
type Source interface{ Read(); Close() }
type oldBox struct{ Next *oldBox; Value reader }
type newBox struct{ Next *newBox; Value source }
type oldOuter struct{ oldBox }
type newOuter struct{ newBox }
type oldClient struct{}
type newClient struct{}
func (*oldClient) Use(reader) {}
func (*newClient) Use(source) {}
type oldValue int
type newValue int
func (oldValue) Use(reader) {}
func (newValue) Use(source) {}
`+use[i]+"\n")
			}
			result := analyzeFixturePair(t, roots[0], roots[1], LoadOptions{Scope: Scope{Kind: "module"}}, false)
			if len(result.Changes) != 1 || result.APIChange != Breaking || result.Changes[0].Origin != Exposed ||
				result.Changes[0].RuleID != "interface.method.added" || result.Changes[0].Details.Member == nil || *result.Changes[0].Details.Member != "Close" {
				t.Fatalf("expected an exposed Close requirement: %+v", result.Changes)
			}
		})
	}
}

func TestEmbeddedDependencyInterface(t *testing.T) {
	for _, tc := range []struct {
		name, old, current string
		want               APIChange
	}{
		{"existing use", "func(Client) Use(reader){}", "func(Client) Use(source){}", Breaking},
		{"new use", "", "func(Client) Added(source){}", Additive},
		{"shadowed field", "func(Client) Box() oldBox { panic(0) }", "func(Client) Box() newBox { panic(0) }", Additive},
		{"ambiguous field", "func(Client) Box() oldPair { panic(0) }", "func(Client) Box() newPair { panic(0) }", Additive},
		{"shadowed method", "func(Client) Get() struct{methodOld; Use int} { panic(0) }", "func(Client) Get() struct{methodNew; Use int} { panic(0) }", Additive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots := [2]string{t.TempDir(), t.TempDir()}
			for i, root := range roots {
				testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
				testutil.Write(t, root, "api.go", "package api\nimport \"example.com/api/internal/dep\"\nvar V dep.Client\n")
				testutil.Write(t, root, "internal/dep/dep.go", `package dep
type Client struct{}
type reader interface{ Read() }
type source interface{ Read(); `+[]string{"", "Close()"}[i]+` }
func(Client) New() struct{ source } { panic(0) }
type hiddenOld struct{ Value reader }
type hiddenNew struct{ Value source }
type methodOld struct{}
type methodNew struct{}
func (*methodOld) Use(reader) {}
func (*methodNew) Use(source) {}
type oldBox struct{ hiddenOld; Value int }
type newBox struct{ hiddenNew; Value int }
type other struct{ Value int }
type oldPair struct{ hiddenOld; other }
type newPair struct{ hiddenNew; other }
`+[]string{tc.old, tc.current}[i]+"\n")
			}
			result := analyzeFixturePair(t, roots[0], roots[1], LoadOptions{Scope: Scope{Kind: "module"}}, false)
			if result.APIChange != tc.want {
				t.Fatalf("want %s, got %s: %+v", tc.want, result.APIChange, result.Changes)
			}
			if tc.want == Breaking && (len(result.Changes) != 1 || result.Changes[0].RuleID != "interface.method.added" ||
				result.Changes[0].Origin != Exposed || result.Changes[0].Details.Member == nil || *result.Changes[0].Details.Member != "Close") {
				t.Fatalf("expected just the new Close requirement: %+v", result.Changes)
			}
		})
	}
}

func TestReplacedDependencyTypeOnPrivateReceiver(t *testing.T) {
	old, current := t.TempDir(), t.TempDir()
	for _, side := range []struct{ root, param string }{{old, "reader"}, {current, "source"}} {
		testutil.Write(t, side.root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, side.root, "api.go", "package api\nimport \"example.com/api/internal/dep\"\nvar V = dep.New()\n")
		testutil.Write(t, side.root, "internal/dep/dep.go", `package dep
type client struct{}
func New() client { return client{} }
type reader interface{ Read() }
type source interface{ Read(); Close() }
func (client) Use(`+side.param+`) {}
`)
	}
	result := analyzeFixturePair(t, old, current, LoadOptions{Scope: Scope{Kind: "module"}}, true)
	if len(result.Changes) != 1 || result.Changes[0].Origin != Exposed || result.Changes[0].RuleID != "interface.method.added" ||
		result.APIChange != Breaking || result.DependencySummary.Breaking != 0 {
		t.Fatalf("missed new Close requirement on V.Use: %+v", result.Changes)
	}
}

// Callers can get a private type from any package that they import, not just
// from the one that declares it.
func TestReplacedPrivateInstance(t *testing.T) {
	const producer = "func New() id[int] { return 0 }"
	module := LoadOptions{Scope: Scope{Kind: "module"}}
	for _, tc := range []struct {
		name, dir, old, current, oldAPI, newAPI string
		options                                 LoadOptions
		want                                    bool
	}{
		{"API returns it", "internal/dep", producer, "func Make() id[int] { return 0 }", "var X = dep.New()", "var X = dep.Make()", module, true},
		{"internal function returns it", "internal/dep", producer, producer, "", "", module, false},
		{"internal function returns it to the same module", "internal/dep", producer, producer, "", "",
			LoadOptions{Scope: Scope{Kind: "package", Selectors: Selectors{Packages: []string{"."}}}, IncludeInternal: true}, true},
		{"exported function returns it", "dep", producer, producer, "", "", module, true},
		{"only the new API returns it", "internal/dep", producer, producer, "", "var X = dep.New()", module, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots := [2]string{t.TempDir(), t.TempDir()}
			for i, root := range roots {
				testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
				testutil.Write(t, root, "api.go", "package api\nimport \"example.com/api/"+tc.dir+"\"\nvar V dep.Client\n"+[]string{tc.oldAPI, tc.newAPI}[i]+"\n")
				testutil.Write(t, root, tc.dir+"/dep.go", "package dep\ntype id[T any] int\ntype Client struct{}\nfunc (Client) Use("+[]string{"id[int]", "int"}[i]+") {}\n"+[]string{tc.old, tc.current}[i]+"\n")
			}
			result := analyzeFixturePair(t, roots[0], roots[1], tc.options, false)
			found := slices.ContainsFunc(result.Changes, func(c Change) bool { return c.RuleID == "type.changed" && c.Compatibility == Incompatible })
			if found != tc.want || result.Status != Complete {
				t.Fatalf("want a break of Use: %t, got %s: %+v", tc.want, result.Status, result.Changes)
			}
		})
	}
}

// The public package of a dependency can return a type of an internal one. An
// inventory compares the internal package for its own sake, whoever imports it.
func TestReplacedPrivateInstanceInDependency(t *testing.T) {
	for _, tc := range []struct {
		name, facade string
		origin       Origin
	}{
		{"public package returns it", "var New = x.New", Exposed},
		{"internal package returns it", "", DependencyOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots := [2]string{t.TempDir(), t.TempDir()}
			for i, root := range roots {
				testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n")
				testutil.Write(t, root, "api.go", "package api\nimport \"example.com/dep\"\nvar V dep.Client\n")
				testutil.Write(t, root, "dep/go.mod", "module example.com/dep\n\ngo 1.26.0\n")
				testutil.Write(t, root, "dep/dep.go", "package dep\nimport \"example.com/dep/internal/x\"\ntype Client = x.Client\n"+tc.facade+"\n")
				testutil.Write(t, root, "dep/internal/x/x.go", "package x\ntype id[T any] int\ntype Client struct{}\nfunc (Client) Use("+[]string{"id[int]", "int"}[i]+") {}\nfunc New() id[int] { return 0 }\n")
			}
			result := analyzeFixturePair(t, roots[0], roots[1], LoadOptions{Scope: Scope{Kind: "module"}}, true)
			if !slices.ContainsFunc(result.Changes, func(c Change) bool {
				return c.RuleID == "type.changed" && c.Compatibility == Incompatible && c.Origin == tc.origin && *c.Symbol == "Client" && *c.Details.Member == "Use"
			}) || (tc.origin == DependencyOnly && result.APIChange != None) {
				t.Fatalf("want a break of Use as %s, got %s: %+v", tc.origin, result.APIChange, result.Changes)
			}
		})
	}
}

func TestNewDependencyMethodDoesNotReplaceParameter(t *testing.T) {
	for _, name := range []string{"source", "Source"} {
		t.Run(name, func(t *testing.T) {
			checkNewDependencyMethod(t, name)
		})
	}
}

func checkNewDependencyMethod(t *testing.T, name string) {
	t.Helper()
	old, current := t.TempDir(), t.TempDir()
	for _, root := range []string{old, current} {
		testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, root, "api.go", "package api\nimport \"example.com/api/internal/dep\"\nvar V dep.Client\n")
		testutil.Write(t, root, "internal/dep/dep.go", "package dep\ntype Client struct{}\ntype reader interface{Read()}\nfunc(Client) Use(reader){}\nfunc Other("+name+"){}\n")
	}
	testutil.Write(t, old, "internal/dep/source.go", "package dep\ntype "+name+" interface{Read()}\n")
	testutil.Write(t, current, "internal/dep/source.go", "package dep\ntype "+name+" interface{Read();Close()}\nfunc(Client) Added("+name+"){}\n")
	result := analyzeFixturePair(t, old, current, LoadOptions{Scope: Scope{Kind: "module"}}, true)
	if result.APIChange != Additive || result.Summary != (Counts{Compatible: 1}) || result.DependencySummary.Breaking == 0 {
		t.Fatalf("first exposure via new method counted as a replacement: %+v", result.Changes)
	}
}

func TestDependencyFirstExposed(t *testing.T) {
	old, current := t.TempDir(), t.TempDir()
	for _, root := range []string{old, current} {
		testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, root, "api.go", "package api\nimport \"example.com/api/internal/box\"\nfunc Keep(){ _ = box.T{} }\n")
	}
	testutil.Write(t, old, "internal/box/box.go", "package box\ntype T struct{}\nfunc(T) Close(){}\ntype reader interface{ Read() }\nfunc(T) Use(reader){}\n")
	testutil.Write(t, current, "internal/box/box.go", "package box\ntype T struct{}\ntype source interface{ Read(); Seek() }\nfunc(T) Use(source){}\n")
	testutil.Write(t, current, "new.go", "package api\nimport \"example.com/api/internal/box\"\nfunc Added() box.T { return box.T{} }\n")
	for _, inventory := range []bool{false, true} {
		r := analyzeFixturePair(t, old, current, LoadOptions{Scope: Scope{Kind: "module"}}, inventory)
		if r.APIChange != Additive || r.Modules[0].MinimumAPIBump != "minor" || r.Summary != (Counts{Compatible: 1}) {
			t.Fatalf("previously private dependency counted as public: %+v", r.Changes)
		}
		if (r.DependencySummary.Breaking == 2) != inventory || (r.ExitCode() == 1) != inventory {
			t.Fatalf("inventory=%t: %+v", inventory, r)
		}
	}
}

// Moving a constraint from a dependency to the standard library changes no
// type argument a caller can pass, so the dependency the API stops using and
// the package it starts using are not API changes.
func TestConstraintMovedToStandardLibrary(t *testing.T) {
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	testutil.Write(t, oldRoot, "go.mod", "module example.com/api\n\ngo 1.26.0\n\nrequire example.com/constraints v0.0.0\n\nreplace example.com/constraints => ./constraints\n")
	testutil.Write(t, oldRoot, "api.go", "package api\nimport \"example.com/constraints\"\nfunc Max[T constraints.Ordered](a, b T) T { return max(a, b) }\n")
	testutil.Write(t, oldRoot, "constraints/go.mod", "module example.com/constraints\n\ngo 1.26.0\n")
	testutil.Write(t, oldRoot, "constraints/constraints.go", "package constraints\ntype Signed interface{~int|~int8|~int16|~int32|~int64}\n"+
		"type Unsigned interface{~uint|~uint8|~uint16|~uint32|~uint64|~uintptr}\ntype Integer interface{Signed|Unsigned}\n"+
		"type Float interface{~float32|~float64}\ntype Ordered interface{Integer|Float|~string}\n")
	testutil.Write(t, newRoot, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
	testutil.Write(t, newRoot, "api.go", "package api\nimport \"cmp\"\nfunc Max[T cmp.Ordered](a, b T) T { return max(a, b) }\n")
	result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "module"}}, true)
	if result.ExitCode() != 0 || result.APIChange != None || result.Summary != (Counts{Informational: 2}) {
		t.Fatalf("constraint move reported as an API change: %+v", result.Changes)
	}
}

func TestSelectedFileWithLineDirectives(t *testing.T) {
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	for _, root := range []string{oldRoot, newRoot} {
		testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, root, "api.go", "package api\n")
	}
	testutil.Write(t, oldRoot, "api.go", "package api\n//line schema.txt:12\nfunc Hello() {}\n")
	result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{
		Kind: "file", FileMode: new("package"), Selectors: Selectors{Files: []string{"api.go"}},
	}}, false)
	if result.ExitCode() != 1 || len(result.Changes) != 1 {
		t.Fatalf("missed removed declaration: %+v", result.Changes)
	}
	loc := result.Changes[0].OldLocation
	if loc == nil || loc.File != "api.go" || loc.Line != 3 {
		t.Fatalf("want the declaration's location in api.go, got %+v", loc)
	}
}

func TestFileSelectedDependencyEffects(t *testing.T) {
	oldRoot, newRoot := t.TempDir(), t.TempDir()
	for _, root := range []string{oldRoot, newRoot} {
		testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, root, "api.go", "package api\nfunc New() T { return T{} }\n")
		testutil.Write(t, root, "types.go", "package api\ntype T struct{ Field int }\nconst Unrelated = 1\n")
	}
	testutil.Write(t, newRoot, "types.go", "package api\ntype T struct{}\nconst Unrelated = 2\n")
	result := analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "file", FileMode: new("package"), Selectors: Selectors{Files: []string{"api.go"}}}}, false)
	if result.APIChange != Breaking || result.Modules[0].MinimumAPIBump != "unknown" {
		t.Fatalf("file dependency effect lost: %+v", result)
	}
	for _, change := range result.Changes {
		if change.Symbol != nil && *change.Symbol == "Unrelated" {
			t.Fatal("unrelated sibling change leaked into selected-file facts")
		}
	}
	// A generic implementation reached from the selected file is reported; an
	// exported sibling generic type the file does not reach is not.
	oldRoot, newRoot = t.TempDir(), t.TempDir()
	for _, side := range []struct{ root, methods string }{{oldRoot, "seal()"}, {newRoot, "seal(); extra()"}} {
		testutil.Write(t, side.root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, side.root, "api.go", "package api\nfunc Make() *G[int] { return nil }\nfunc Use(I) {}\n")
		testutil.Write(t, side.root, "types.go", "package api\ntype I interface{ "+side.methods+" }\ntype G[A any] struct{}\nfunc (*G[A]) seal() {}\ntype Sibling[A any] struct{}\nfunc (*Sibling[A]) seal() {}\n")
	}
	result = analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "file", FileMode: new("package"), Selectors: Selectors{Files: []string{"api.go"}}}}, false)
	lost := 0
	for _, change := range result.Changes {
		if change.Symbol != nil && *change.Symbol == "Sibling" {
			t.Fatalf("unreached sibling generic type leaked into selected-file facts: %+v", change)
		}
		if change.RuleID == "interface.implementation.lost" && change.Origin == Direct && change.Symbol != nil && *change.Symbol == "G" {
			lost++
		}
	}
	if result.APIChange != Breaking || lost != 1 {
		t.Fatalf("file-selected generic implementation loss: %+v", result)
	}
	// A method of a function-local interface is not package API, even when the
	// local type shadows an exposed package-level name.
	oldRoot, newRoot = t.TempDir(), t.TempDir()
	for _, root := range []string{oldRoot, newRoot} {
		testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		testutil.Write(t, root, "api.go", "package api\ntype Option func(*Client)\ntype Client struct{}\n"+
			"func Configure(v any) {\n\ttype Option interface{ Apply(*Client) }\n\tif o, ok := v.(Option); ok {\n\t\to.Apply(&Client{})\n\t}\n}\n")
	}
	result = analyzeFixturePair(t, oldRoot, newRoot, LoadOptions{Scope: Scope{Kind: "file", FileMode: new("package"), Selectors: Selectors{Files: []string{"api.go"}}}}, false)
	if result.Status != Complete || result.APIChange != None {
		t.Fatalf("function-local receiver: %+v", result)
	}
}

// A file selection covers the declarations in the selected file on either
// side, compared with the whole package on the other side.
func TestFileSelectionFollowsDeclarations(t *testing.T) {
	scope := func(file string) LoadOptions {
		return LoadOptions{Scope: Scope{Kind: "file", FileMode: new("package"), Selectors: Selectors{Files: []string{file}}}}
	}
	module := func(files map[string]string) string {
		root := t.TempDir()
		testutil.Write(t, root, "go.mod", "module example.com/api\n\ngo 1.26.0\n")
		for name, content := range files {
			testutil.Write(t, root, name, content)
		}
		return root
	}
	// Renaming the selected file keeps its declarations in the package.
	result := analyzeFixturePair(t, module(map[string]string{"api.go": "package api\nfunc Hello() {}\n"}),
		module(map[string]string{"renamed.go": "package api\nfunc Hello() {}\n"}), scope("api.go"), false)
	if result.Status != Complete || result.APIChange != None {
		t.Fatalf("renamed file: %+v", result.Changes)
	}
	// A file with only T.Keep selects that method, not T's other members.
	types := "package api\ntype T struct{ Field int }\nfunc (T) Unrelated() {}\n"
	keep := "package api\nfunc (T) Keep() {}\n"
	result = analyzeFixturePair(t, module(map[string]string{"types.go": types, "keep.go": keep}),
		module(map[string]string{"types.go": "package api\ntype T struct{}\n", "keep.go": keep}), scope("keep.go"), false)
	if result.Status != Complete || result.APIChange != None {
		t.Fatalf("unselected members of the receiver: %+v", result.Changes)
	}
	result = analyzeFixturePair(t, module(map[string]string{"types.go": types, "keep.go": keep}),
		module(map[string]string{"types.go": types, "keep.go": "package api\nfunc (T) Keep(int) {}\n"}), scope("keep.go"), false)
	if result.APIChange != Breaking || len(result.Changes) != 1 || *result.Changes[0].Details.Member != "Keep" {
		t.Fatalf("selected method change: %+v", result.Changes)
	}
	for _, files := range []map[string]string{
		{"types.go": "package api\n"},
		{"types.go": "package api\n", "keep.go": "package api\n"},
	} {
		result = analyzeFixturePair(t, module(map[string]string{"types.go": types, "keep.go": keep}), module(files), scope("keep.go"), false)
		if result.ExitCode() != 1 || len(result.Changes) != 1 || result.Changes[0].RuleID != "declaration.removed" {
			t.Fatalf("lost receiver of selected method: %+v", result.Changes)
		}
	}
}
