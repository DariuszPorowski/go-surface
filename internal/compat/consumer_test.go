package compat

import (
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
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "consumer.go", "package consumer\nimport \"example.com/api\"\n"+source, 0)
	if err != nil {
		return err
	}
	config := types.Config{GoVersion: api.GoVersion(), Importer: consumerImporter{api}}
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

func TestPrivateProducerArguments(t *testing.T) {
	const (
		box    = "type Box[T any] struct{V id[T]};"
		hidden = box + "type hidden int;"
		wrap   = hidden + "type wrap[T any] int;func X()wrap[hidden]{return 0};"
		sealed = "type hidden int;func(hidden)seal(){};func X()hidden{return 0};func A[T any,U interface{~int;seal()}]"
		call   = "func f(){api.F(1)}"
		infer  = "func box[T any](T)(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}"
	)
	for _, tc := range []struct {
		name, api, arg, client, want string
	}{
		{"exported pattern", wrap + "type Public[T any]=wrap[T];", "hidden",
			"func box[T any](api.Public[T])(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}", "breaking"},
		{"unused alias argument", wrap + "type Public[T,U any]=wrap[T];", "hidden",
			"func box[T any](api.Public[T,int])(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}", "breaking"},
		{"named alias argument", wrap + "type Token struct{};type Public[T any,U Token]=wrap[T];", "hidden",
			"func box[T any](api.Public[T,api.Token])(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}", "breaking"},
		{"pointer alias", hidden + "type wrap[T any] int;type Public[T any]=*wrap[T];func X()*wrap[hidden]{return nil};", "hidden",
			"func box[T any](api.Public[T])(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}", "breaking"},
		{"generic alias source", "type wrap[T any] int;type Public[T any]=wrap[T];func A[T any]()wrap[id[T]]{return 0};", "int",
			"func unwrap[T any](api.Public[T])(v T){return};func f(){api.F(unwrap(api.A[int]()))}", "breaking"},
		{"alias after substitution", "type wrap[T any] int;type Only interface{id[int]};type Public[T Only]=wrap[T];func A[T any]()wrap[id[T]]{return 0};", "int",
			"func unwrap[T api.Only](api.Public[T])(v T){return};func f(){api.F(unwrap(api.A[int]()))}", "breaking"},
		{"alternate alias", "type wrap[T any] int;type First[T ~string]=wrap[T];type Public[T any]=wrap[T];func A[T any]()wrap[id[T]]{return 0};", "int",
			"func unwrap[T any](api.Public[T])(v T){return};func f(){api.F(unwrap(api.A[int]()))}", "breaking"},
		{"generic alias constraint", "type wrap[T any] int;type Public[T ~string]=wrap[T];func A[T any]()wrap[id[T]]{return 0};", "int", call, "none"},
		{"private alias", hidden + "type other[T any] int;type wrap[T any]=other[T];func G(wrap[hidden]){};", "hidden", call, "none"},
		{"different instance", box + "type hidden[T any] int;func X()hidden[string]{return 0};", "hidden[int]", call, "none"},
		{"exact instance", box + "type hidden[T any] int;func X()hidden[int]{return 0};", "hidden[int]", infer, "breaking"},
		{"private field", box, "struct{x int}", call, "none"},
		{"private method", box, "interface{m()}", call, "none"},
		{"alias of whole argument", hidden + "type Public=struct{v hidden};", "Public",
			"func f(){api.F(api.Box[api.Public]{}.V)}", "breaking"},
		{"alias inside argument", hidden + "type Public=struct{v hidden};", "[]Public",
			"func f(){api.F(api.Box[[]api.Public]{}.V)}", "breaking"},
		{"inferred whole argument", box + "func X()struct{x int}{panic(0)};", "struct{x int}", infer, "breaking"},
		{"restricted alias", wrap + "type Public[T ~string]=wrap[T];", "hidden", call, "none"},
		{"nested exported pattern", hidden + "type wrap[T any] int;type Public[T any]=wrap[[]T];func X()wrap[[]hidden]{return 0};", "hidden",
			"func box[T any](api.Public[T])(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}", "breaking"},
		{"struct pattern", hidden + "type Public[T any]=struct{x T};func X()struct{x hidden}{panic(0)};", "hidden",
			"func box[T any](api.Public[T])(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}", "breaking"},
		{"alias discards argument", hidden + "type Public[T any]=int;func X()Public[hidden]{return 0};", "hidden", call, "none"},
		{"source constraint", box + "type hidden[T any] int;func X[T ~string]()hidden[T]{return 0};", "hidden[int]", call, "none"},
		{"generic source", box + "type hidden[T any] int;func X[T ~int]()hidden[T]{return 0};", "hidden[int]",
			"func box[T any](T)(b api.Box[T]){return};func f(){api.F(box(api.X[int]()).V)}", "breaking"},
		{"private receiver method", "type h[T any] struct{V id[T]};type outer[T any] struct{h[T]};func(outer[T])V()int{return 1};func A[T any]()outer[T]{panic(0)};",
			"int", "func f(){api.F(1);_=api.A[int]().V()}", "none"},
		{"recursive interface", box + "type I interface{M()I};", "interface{I}",
			"func f(){api.F(api.Box[interface{api.I}]{}.V)}", "breaking"},
		{"unrelated open argument", "type Box[T ~string,U any] struct{V id[T]};", "int", call, "none"},
		{"private with open argument", "type hidden int;type Box[T,U any] struct{V id[T]};", "hidden", call, "none"},
		{"selection cannot infer argument", hidden + "func A[T any]()Box[T]{panic(0)};", "hidden", call, "none"},
		{"nested inference needs a source", hidden + "type priv[T any] int;func X[T any]()priv[T]{return 0};", "priv[hidden]", call, "none"},
		{"context infers argument", hidden + "func A[T any]()id[T]{return 0};", "hidden",
			"func apply[R any](mk func()R,use func(R)){use(mk())};func f(){apply(api.A,api.F)}", "breaking"},
		{"context through named argument", "type hidden int;type Box[T any] struct{};func A[T any]()Box[id[T]]{panic(0)};", "hidden",
			"func h[R any](func()api.Box[R],func(R)){};func f(){h(api.A,api.F)}", "breaking"},
		{"context through struct", "type hidden int;func A[T any]()struct{V id[T]}{panic(0)};", "hidden",
			"func h[R any](func()struct{V R},func(R)){};func f(){h(api.A,api.F)}", "breaking"},
		{"context with extra argument", "type hidden int;func A[T,U any](U)id[T]{return 0};", "hidden",
			"func h[R any](func(int)R,func(R)){};func f(){h(api.A,api.F)}", "breaking"},
		{"unspellable struct context", "type hidden int;func A[T any]()struct{V id[T];x int}{panic(0)};", "hidden", call, "none"},
		{"cannot write unused argument", sealed + "()id[T]{return 0};", "int", call, "none"},
		{"unusable private input", sealed + "(w[U])id[T]{return 0};type w[T any] int;", "int", call, "none"},
		{"can infer used argument", sealed + "(U)id[T]{return 0};", "int",
			"func f(){api.F(api.A[int](api.X()))}", "breaking"},
		{"can name unused argument", sealed + "()id[T]{return 0};type Public=hidden;", "int",
			"func f(){api.F(api.A[int,api.Public]())}", "breaking"},
		{"dependent argument", "type Box[T any,U ~[]T] struct{V id[T]};", "int",
			"func f(){api.F(api.Box[int,[]int]{}.V)}", "breaking"},
		{"empty constraint", "type Box[T any,U interface{~int;~string}] struct{V id[T]};", "int", call, "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "type id[T any] int;"
			old := checkAPI(t, id+tc.api+"func F(id["+tc.arg+"]){}")
			current := checkAPI(t, id+tc.api+"func F(int){}")
			if err := checkConsumer(old, tc.client); err != nil {
				t.Fatal(err)
			}
			if err := checkConsumer(current, tc.client); (err != nil) != (tc.want == "breaking") {
				t.Fatalf("client after change: %v", err)
			}
			if events := Changes(old, current, Modules{}); classification(events) != tc.want ||
				(tc.want != "none" && (len(events) != 1 || events[0].Symbol != "F" || events[0].RuleID != "type.changed")) {
				t.Errorf("want %s, got %+v", tc.want, events)
			}
		})
	}
}

// Compare F alone: changes to other declarations must not mask a missed
// break or count as evidence that F itself broke a caller.
func TestSurvivingProducer(t *testing.T) {
	const (
		id      = "type id[T any] int;"
		box     = id + "type hidden int;type Box[T any] struct{V id[T]};"
		embed   = id + "type hidden[T any] struct{V id[T]};func A[T any]()"
		partial = id + "func A[T,U any](U)id[T]{return 0};"
		fixed   = id + "func A[T any](int)id[T]{return 0};"
	)
	onlyF := func(pkg *types.Package) Exposure {
		return Expose([]*types.Package{pkg}, func(o types.Object) bool { return o.Name() == "F" })
	}
	for _, tc := range []struct {
		name, before, after, arg, client, want string
	}{
		{"shorter list", partial, fixed, "int", "func f(){api.F(api.A[int](1))}", "breaking"},
		{"longer list", fixed, partial, "int", "func f(){api.F(api.A[int](1))}", "breaking"},
		{"single type suffix", id + "func A[T any,U int]()id[T]{return 0};", id + "func A[T any]()id[T]{return 0};",
			"int", "func f(){api.F(api.A[int]())}", "breaking"},
		{"generic to ordinary", id + "func A[T any](T)id[T]{return 0};", id + "func A(int)id[int]{return 0};",
			"int", "func f(){api.F(api.A(1))}", "breaking"},
		{"contextual result", id + "func A[T any]()id[T]{return 0};", id + "func A()id[int]{return 0};",
			"int", "func h[R any](func()R,func(R)){};func f(){h(api.A,api.F)}", "breaking"},
		{"context requires whole signature", id + "func A[T any]()id[T]{return 0};", id + "func A(int)id[int]{return 0};", "int", "", "none"},
		{"moved result", id + "func A[T any]()(id[T],int){return 0,0};", id + "func A[T any]()(int,id[T]){return 0,0};",
			"int", "func h[T any,G interface{~func()(T,int)|~func()(int,T)}](func(T),G){};func f(){h(api.F,api.A[int])}", "breaking"},
		{"cannot infer suffix", id + "func A[T,U any]()id[T]{return 0};", id + "func A[T any]()id[T]{return 0};", "int", "", "none"},
		{"conflicting suffix", id + "func A[T,U any](U)id[U]{return 0};", id + "func A[T any](string)id[T]{return 0};", "int", "", "none"},
		{"named suffix", id + "type N int;func A[T any,U N](U)id[T]{return 0};", id + "type N int;func A[T any](N)id[T]{return 0};",
			"int", "func f(){api.F(api.A[int](api.N(1)))}", "breaking"},
		{"dropped import", `import "time";` + box, box, "time.Time",
			`import "time";func f(){api.F(api.Box[time.Time]{}.V)}`, "breaking"},
		{"changed source", box + "func X()hidden{return 0};", box + "func X()int{return 0};", "hidden", "", "none"},
		{"replaced source", box + "func X()hidden{return 0};", box + "func Y()hidden{return 0};", "hidden", "", "none"},
		{"new source only", box, box + "func X()hidden{return 0};", "hidden", "func f(){api.F(1)}", "none"},
		{"wrapped result", id + "func A[T any]()id[T]{return 0};", id + "func A[T any]()*id[T]{return nil};", "int",
			"func h[T any,R interface{~int|~*T}](func(T),func()R){};func f(){h(api.F,api.A[int])}", "breaking"},
		{"slice result", id + "func A[T any]()id[T]{return 0};", id + "func A[T any]()[]id[T]{return nil};", "int",
			"func h[T any,R interface{~int|~[]T}](func(T),func()R){};func f(){h(api.F,api.A[int])}", "breaking"},
		{"added concrete source", id, id + "func A()id[int]{return 0};", "int", "func f(){api.F(1)}", "none"},
		{"concrete shadow", embed + "[1]struct{hidden[int];V int}{panic(0)};", embed + "[]struct{hidden[int];V int}{panic(0)};", "int",
			"func f(){api.F(1);var _ int=api.A[int]()[0].V}", "none"},
		{"shadowed field", embed + "[1]struct{hidden[T];V int}{panic(0)};", embed + "[]struct{hidden[T];V int}{panic(0)};", "int",
			"func f(){api.F(1);var _ int=api.A[int]()[0].V}", "none"},
		{"moved field", embed + "[1]struct{V id[T]}{panic(0)};", embed + "[]struct{W id[T]}{panic(0)};", "int", "", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sig := "func F(id[" + tc.arg + "]){}"
			old, current := checkAPI(t, tc.before+sig), checkAPI(t, tc.after+"func F(int){}")
			if tc.client != "" {
				if err := checkConsumer(old, tc.client); err != nil {
					t.Fatal(err)
				}
				if tc.want == "breaking" && tc.arg == "int" {
					if err := checkConsumer(checkAPI(t, tc.after+sig), tc.client); err != nil {
						t.Fatalf("producer change alone breaks the client: %v", err)
					}
				}
				if err := checkConsumer(current, tc.client); (err != nil) != (tc.want == "breaking") {
					t.Fatalf("client after change: %v", err)
				}
			}
			events := ChangesSelected(old, current, onlyF(old), onlyF(current), Modules{})
			if classification(events) != tc.want || (tc.want == "breaking" &&
				(len(events) != 1 || events[0].Symbol != "F" || events[0].RuleID != "type.changed")) {
				t.Errorf("want %s, got %+v", tc.want, events)
			}
		})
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
