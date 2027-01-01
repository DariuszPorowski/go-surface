package compat

import (
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/testutil"
)

func checkAPI(t testing.TB, source string) *types.Package {
	t.Helper()
	return checkSnapshot(t, source, nil)
}

// universe resolves imports within one snapshot: its own packages first, then
// one shared standard-library importer so identities stay consistent.
type universe struct {
	packages map[string]*types.Package
	std      types.Importer
}

func (u universe) Import(path string) (*types.Package, error) {
	if pkg := u.packages[path]; pkg != nil {
		return pkg, nil
	}
	return u.std.Import(path)
}

// checkSnapshot type-checks source as example.com/api in a fresh universe in
// which each support entry is the package example.com/api/<directory>, as a
// separately loaded snapshot would see it.
func checkSnapshot(t testing.TB, source string, support map[string]string) *types.Package {
	t.Helper()
	return checkVersion(t, "go1.26", source, support)
}

func checkVersion(t testing.TB, language, source string, support map[string]string) *types.Package {
	t.Helper()
	snapshot := universe{packages: map[string]*types.Package{}, std: importer.Default()}
	check := func(path, name, source string) *types.Package {
		if !strings.HasPrefix(source, "package ") {
			source = "package " + name + "\n" + source
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name+".go", source, 0)
		if err != nil {
			t.Fatal(err)
		}
		config := types.Config{GoVersion: language, Importer: snapshot}
		pkg, err := config.Check(path, fset, []*ast.File{file}, nil)
		if err != nil {
			t.Fatalf("invalid API fixture: %v\n%s", err, source)
		}
		snapshot.packages[path] = pkg
		return pkg
	}
	for _, directory := range slices.Sorted(maps.Keys(support)) {
		check("example.com/api/"+directory, directory, support[directory])
	}
	return check("example.com/api", "api", source)
}

// consumerImporter resolves the API package and everything it imports from the
// API's own snapshot, so consumers see the same package identities.
type consumerImporter struct{ api *types.Package }

func (i consumerImporter) Import(path string) (*types.Package, error) {
	seen := map[*types.Package]bool{}
	var find func(*types.Package) *types.Package
	find = func(pkg *types.Package) *types.Package {
		if seen[pkg] {
			return nil
		}
		seen[pkg] = true
		if pkg.Path() == path {
			return pkg
		}
		for _, imported := range pkg.Imports() {
			if found := find(imported); found != nil {
				return found
			}
		}
		return nil
	}
	if pkg := find(i.api); pkg != nil {
		return pkg, nil
	}
	return importer.Default().Import(path)
}

func checkConsumer(api *types.Package, source string) error {
	return checkClient("go1.26", api, source)
}

func checkClient(version string, api *types.Package, source string) error {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "consumer.go", "package consumer\nimport \"example.com/api\"\n"+source, 0)
	if err != nil {
		return err
	}
	config := types.Config{GoVersion: version, Importer: consumerImporter{api}}
	_, err = config.Check("example.com/consumer", fset, []*ast.File{file}, nil)
	return err
}

func classification(events []Event) string {
	class := "none"
	for _, event := range events {
		if event.Compatibility == Breaking {
			return "breaking"
		}
		if event.Compatibility == Unknown {
			return "unknown"
		}
		if event.Compatibility == Compatible {
			class = "compatible"
		}
	}
	return class
}

func checkSelectedClient(t *testing.T, old, new *types.Package, client, want string, names ...string) {
	t.Helper()
	if err := checkConsumer(old, client); err != nil {
		t.Fatalf("old client %s: %v", client, err)
	}
	if err := checkConsumer(new, client); (err != nil) != (want == "breaking") {
		t.Fatalf("new client %s: unexpected result: %v", client, err)
	}
	for _, name := range names {
		events := ChangesSelected(old, new, only(old, name), only(new, name), Modules{})
		if classification(events) != want || len(events) > 1 || len(events) == 1 && events[0].Symbol != name {
			t.Errorf("%s selecting %s: got %+v, want %s", client, name, events, want)
		}
	}
}

func TestSelectedProducerPaths(t *testing.T) {
	const prefix = `type id[T any] int;`
	for _, tc := range []struct{ old, new, expr, want string }{
		{`func A[T,U any]()id[T]{return 0}`, `func A[T,U any]()id[U]{return 0}`, `api.A[int,int]()`, "breaking"},
		{`func A[T,U any]()[1]id[T]{panic(0)}`, `func A[T,U any]()[]id[T]{panic(0)}`, `api.A[int,int]()[0]`, "breaking"},
		{`func A[T,U any]()map[int]id[T]{panic(0)}`, `func A[T,U any]()[]id[T]{panic(0)}`, `api.A[int,string]()[0]`, "breaking"},
		{`func A[T,U any]()[1]id[T]{panic(0)}`, `func A[T,U any]()map[int]id[T]{panic(0)}`, `api.A[int,string]()[0]`, "breaking"},
		{`func A[T,U any]()*[1]id[T]{panic(0)}`, `func A[T,U any]()[]id[T]{panic(0)}`, `api.A[int,string]()[0]`, "breaking"},
		{`func A[T,U any]()map[int]id[T]{panic(0)}`, `func A[T,U any]()*[1]id[T]{panic(0)}`, `api.A[int,string]()[0]`, "breaking"},
		{`func A[T,U any]()[]id[T]{panic(0)}`, `func A[T,U any]()map[id[T]]int{panic(0)}`, `api.A[int,string]()[0]`, "none"},
		{`type row[T any] struct{V id[T]};func A[T,U any]()row[T]{panic(0)}`,
			`type row[T any] struct{V int;W id[T]};func A[T,U any]()row[T]{panic(0)}`, `api.A[int,int]().V`, "none"},
	} {
		old := checkAPI(t, prefix+tc.old+`;func F(id[int]){}`)
		new := checkAPI(t, prefix+tc.new+`;func F(int){}`)
		checkSelectedClient(t, old, new, `func f(){api.F(`+tc.expr+`)}`, tc.want, "F")
	}
	const use = prefix + `func(id[T])seal(){};type sealer interface{seal()};func Use(sealer){};`
	checkSelectedClient(t, checkAPI(t, use+`func F()id[int]{return 0}`), checkAPI(t, use+`func F()int{return 0}`),
		`func f(){api.Use(api.F())}`, "breaking", "F")
}

func TestConsumerInference(t *testing.T) {
	const id = `type id[T any] int;`
	for _, tc := range []struct{ signature, client, want string }{
		{`func F[P any](%s) P{panic(0)}`, `func zero[A,R any](func(A)R)(v A){return};func f(){api.F(zero(api.F[int]))}`, "breaking"},
		{`func F[P any](%s,P){}`, `func zero[A,B any](func(A,B))(v A){return};func f(){api.F(zero(api.F[*int]),nil)}`, "breaking"},
		{`func F[P any](%s,...P){}`, `func zero[A,B any](func(A,...B))(v A){return};func f(){api.F(zero(api.F[int]))}`, "breaking"},
		{`func F[P int](%s){}`, `func f(){api.F(1)}`, "none"},
	} {
		old := checkAPI(t, id+fmt.Sprintf(tc.signature, "id[P]"))
		new := checkAPI(t, id+fmt.Sprintf(tc.signature, "int"))
		checkSelectedClient(t, old, new, tc.client, tc.want, "F")
	}
}

func TestConstraintInference(t *testing.T) {
	const prefix = `type id[T any] int;func(id[T])seal(){};`
	for _, tc := range []struct{ use, client, want string }{
		{`func Use[T interface{seal()},Q any](T){}`, `func f(){_=api.F()}`, "none"},
		{`func Use[Q any,T interface{seal()}](T){}`, `func f(){api.Use[string](api.F())}`, "breaking"},
		{`func Use[S ~[]E,E interface{seal()}](S){}`, `func slice[T any](T)[]T{return nil};func f(){api.Use(slice(api.F()))}`, "breaking"},
	} {
		old := checkAPI(t, prefix+tc.use+`;func F()id[int]{return 0}`)
		new := checkAPI(t, prefix+tc.use+`;func F()int{return 0}`)
		checkSelectedClient(t, old, new, tc.client, tc.want, "F")
	}
}

func TestSelectedProducerArguments(t *testing.T) {
	const prefix = `type id[T any] int;`
	old := checkAPI(t, prefix+`func A[T ~int,U ~string]()id[T]{return 0};func F(id[int]){}`)
	new := checkAPI(t, prefix+`func A[T ~string,U ~int]()id[U]{return 0};func F(int){}`)
	const client = `func f(){_=api.A[int,string]()}`
	if checkConsumer(old, client) != nil || checkConsumer(new, client) == nil {
		t.Fatal("the change to A alone should reject the old instantiation")
	}
	checkSelectedClient(t, old, new, `func f(){api.F(1)}`, "none", "F")

	specialized := checkAPI(t, prefix+`func A(int)id[int]{return 0};func F(int){}`)
	checkSelectedClient(t, checkAPI(t, prefix+`func A[T any](T)id[T]{return 0};func F(id[int]){}`),
		specialized, `func f(){api.F(api.A(1))}`, "breaking", "F")
	checkSelectedClient(t, checkAPI(t, prefix+`func A[T,U any](T)id[T]{return 0};func F(id[int]){}`),
		specialized, `func f(){api.F(1)}`, "none", "F")

	const req = `import "example.com/api/internal/box";type id[T any] int;func A[T any]()box.Box[id[T]]{panic(0)};`
	for _, tc := range []struct{ field, client, want string }{
		{"V", `func f(){api.F(api.A[int]().V)}`, "breaking"},
		{"v", `func f(){api.F(1)}`, "none"},
	} {
		support := map[string]string{"internal/box": "package box;type Box[T any] struct{" + tc.field + " T}"}
		checkSelectedClient(t, checkSnapshot(t, req+`func F(id[int]){}`, support), checkSnapshot(t, req+`func F(int){}`, support), tc.client, tc.want, "F")
	}
}

func TestSelectedAccessorPaths(t *testing.T) {
	const prefix = `type id[T any] int;type box[T any] struct{v T};func A[T any]()box[id[T]]{panic(0)};`
	const open = `func Open[T any](box[T])T{panic(0)};`
	const client = `func f(){api.F(api.Open(api.A[int]()))}`
	old := checkAPI(t, prefix+open+`func F(id[int]){}`)
	new := checkAPI(t, prefix+open+`func F(int){}`)
	checkSelectedClient(t, old, new, client, "breaking", "F")
	renamed := strings.Replace(open, "Open", "Other", 1)
	if checkConsumer(checkAPI(t, prefix+renamed+`func F(id[int]){}`), client) == nil {
		t.Fatal("removing Open alone should reject the client")
	}
	checkSelectedClient(t, old, checkAPI(t, prefix+renamed+`func F(int){}`), `func f(){api.F(1)}`, "none", "F")
}

func TestWholeAccessorInstance(t *testing.T) {
	const pair = `type id[T any] int;type pair[T,U any] struct{};func Open[T any](pair[T,T])T{panic(0)};`
	const phantom = `type id[T any] int;type hidden int;type Box[T any,U hidden] struct{};func A[P any]()Box[id[P],hidden]{panic(0)};`
	for _, tc := range []struct{ api, client, want string }{
		{pair + `func A()pair[id[int],string]{panic(0)};`, `func f(){_=api.A();api.F(1)}`, "none"},
		{pair + `func A()pair[id[int],id[int]]{panic(0)};`, `func f(){api.F(api.Open(api.A()))}`, "breaking"},
		{phantom, `func f(){_=api.A[int]();api.F(1)}`, "none"},
		{phantom + `type Public=hidden;`, `func use[R any](api.Box[R,api.Public],func(R)){};func f(){use(api.A[int](),api.F)}`, "breaking"},
	} {
		checkSelectedClient(t, checkAPI(t, tc.api+`func F(id[int]){}`), checkAPI(t, tc.api+`func F(int){}`), tc.client, tc.want, "F")
	}
}

func TestSelectedPrivateReplacements(t *testing.T) {
	const prefix = `import "iter";type id[T any] int;type pair[K,V any] struct{k K;v V};`
	snapshot := func(f, g string) *types.Package {
		return checkAPI(t, prefix+`func F()iter.Seq[pair[`+f+`]]{return nil};func G()iter.Seq[pair[`+g+`]]{return nil}`)
	}
	old := snapshot("id[int],id[string]", "id[int],id[string]")
	const client = `func f(){x:=api.F();x=api.G();_=x}`
	for _, tc := range []struct{ g, want string }{
		{"id[int],int", "breaking"},
		{"int,id[string]", "none"},
	} {
		checkSelectedClient(t, old, snapshot("int,id[string]", tc.g), client, tc.want, "F", "G")
	}
}

func TestCompilerBackedConformance(t *testing.T) {
	families := map[string]bool{}
	for _, fixture := range testutil.Cases(t) {
		if fixture.Owner != "O-SEMANTIC" {
			continue
		}
		t.Run(fixture.ID, func(t *testing.T) {
			if fixture.Consumer == "" || fixture.Witness == "" {
				t.Fatal("missing independent evidence")
			}
			old, new := checkSnapshot(t, fixture.OldSource, fixture.Support), checkSnapshot(t, fixture.NewSource, fixture.Support)
			if err := checkConsumer(old, fixture.Consumer); err != nil {
				t.Fatalf("old consumer invalid: %v", err)
			}
			consumerErr := checkConsumer(new, fixture.Consumer)
			if (fixture.Expected == "breaking" || fixture.Expected == "incomplete") && consumerErr == nil {
				t.Fatal("breaking case lacks old-valid/new-invalid witness")
			}
			if (fixture.Expected == "none" || fixture.Expected == "compatible") && fixture.Exception == "" && consumerErr != nil {
				t.Fatalf("positive consumer invalid: %v", consumerErr)
			}
			events := Changes(old, new, Modules{})
			// An incomplete case is a relation the checker cannot qualify; it
			// must be reported as unknown, never as clean or compatible.
			want := fixture.Expected
			if want == "incomplete" {
				want = "unknown"
			}
			if got := classification(events); got != want {
				t.Fatalf("class=%s want=%s events=%+v", got, want, events)
			}
			// The selected-root path used for file selections and exposed API
			// must reach the same classification as the direct path.
			oldExposure, newExposure := Expose([]*types.Package{old}, nil), Expose([]*types.Package{new}, nil)
			if selected := ChangesSelected(old, new, oldExposure, newExposure, Modules{}); classification(selected) != want {
				t.Fatalf("selected path class=%s want=%s events=%+v", classification(selected), want, selected)
			}
			if fixture.Rule != "" {
				found := false
				for _, event := range events {
					found = found || event.RuleID == fixture.Rule
				}
				if !found {
					t.Fatalf("missing typed rule %s: %+v", fixture.Rule, events)
				}
			}
			families[fixture.Family] = true
		})
	}
	for _, family := range []string{"CF-01", "CF-02", "CF-03", "CF-04", "CF-05", "CF-06", "CF-07", "CF-19"} {
		if !families[family] {
			t.Errorf("unqualified semantic family %s", family)
		}
	}
}
