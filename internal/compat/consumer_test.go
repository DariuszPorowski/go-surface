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

// only exposes what the named declaration of pkg does.
func only(pkg *types.Package, name string) Exposure {
	return Expose([]*types.Package{pkg}, func(o types.Object) bool { return o.Name() == name })
}

// The type id[T] is private, and F(id[arg]) changes to F(int). Callers notice
// if the rest of the API, which stays the same, still gives them an id[arg].
// An unknown result means that they might, so it needs a client that breaks.
func TestReplacedPrivateType(t *testing.T) {
	const (
		box    = "type Box[T any] struct{V id[T]};"
		hidden = box + "type hidden int;"
		wrap   = "type wrap[T any] int;"
		seal   = "type hidden int;func(hidden)seal(){};"
		call   = "func f(){api.F(1)}"
		infer  = "func box[T any](T)(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}"
		apply  = "func h[R any](func()R,func(R)){};func f(){h(api.A,api.F)}"
		unwrap = "func unwrap[T any](api.Public[T])(v T){return};func f(){api.F(unwrap(api.A[int]()))}"
	)
	// More types than the search tries.
	many := "func A[T any,U interface{~int;seal()}](U)id[T]{return 0};func X()h6{return 0};"
	for i := range maxArgumentCandidates + 1 {
		many += fmt.Sprintf("type h%[1]d int;func(h%[1]d)seal(){};", i)
	}
	unused := strings.Repeat("_,", 30)
	for _, tc := range []struct {
		name, api, arg, client, want string
	}{
		{"written argument", box, "int", "func f(){api.F(api.Box[int]{}.V)}", "breaking"},
		{"private argument", hidden, "hidden", call, "none"},
		{"private field in the argument", box, "struct{x int}", call, "none"},
		{"private method in the argument", box, "interface{m()}", call, "none"},
		{"private argument of another parameter", "type hidden int;type Box[T,U any] struct{V id[T]};", "hidden", call, "none"},
		{"argument from a value", hidden + "func X()hidden{return 0};", "hidden", infer, "unknown"},
		{"argument from a generic value", box + "type hidden[T any] int;func X[T ~int]()hidden[T]{return 0};", "hidden[int]",
			"func box[T any](T)(b api.Box[T]){return};func f(){api.F(box(api.X[int]()).V)}", "unknown"},
		{"value of another instance", box + "type hidden[T any] int;func X()hidden[string]{return 0};", "hidden[int]", call, "none"},
		{"constraint excludes the value", box + "type hidden[T any] int;func X[T ~string]()hidden[T]{return 0};", "hidden[int]", call, "none"},
		{"no value of the argument", hidden + "func A[T any]()Box[T]{panic(0)};", "hidden", call, "none"},
		{"no value of a nested argument", hidden + wrap + "func X[T any]()wrap[T]{return 0};", "wrap[hidden]", call, "none"},
		{"alias names the argument", hidden + "type Public=struct{v hidden};", "[]Public", "func f(){api.F(api.Box[[]api.Public]{}.V)}", "breaking"},
		{"alias pattern names the argument", box + wrap + "type Public[T any]=wrap[T];", "wrap[int]", "func f(){api.F(api.Box[api.Public[int]]{}.V)}", "breaking"},
		{"alias ignores a parameter", box + wrap + "type Public[T any,U ~string]=wrap[T];", "wrap[int]", "func f(){api.F(api.Box[api.Public[int,string]]{}.V)}", "breaking"},
		{"alias of a slice type", box + wrap + "type Public[S ~[]E,E any]=wrap[S];", "wrap[[]string]", "func f(){api.F(api.Box[api.Public[[]string,string]]{}.V)}", "breaking"},
		{"alias of a pointer with a method", box + wrap + "type Public[P interface{*E;M()},E any]=wrap[P];type T struct{};func(*T)M(){};", "wrap[*T]", "func f(){api.F(api.Box[api.Public[*api.T,api.T]]{}.V)}", "breaking"},
		{"alias names another interface", box + "type Public[T any]=interface{m()T};", "interface{m(string)}", call, "none"},
		{"alias of nested arguments", hidden + "type Public[T any]=[]T;", strings.Repeat("[]", 64) + "hidden", call, "none"},
		{"argument embeds a private interface", box + "type hidden interface{M()};", "interface{hidden}", "func f(){api.F(api.Box[interface{M()}]{}.V)}", "breaking"},
		{"alias names the type", "type hidden int;type Public[T any]=id[T];", "hidden", "func h[T any](func(api.Public[T])){};func f(){h(api.F)}", "unknown"},
		{"alias of a wrapper", wrap + "type Public[T any]=wrap[T];func A[T any]()wrap[id[T]]{return 0};", "int", unwrap, "unknown"},
		{"alias of a struct", "type Public[T any]=struct{x T};func A[T any]()struct{x id[T]}{panic(0)};", "int", unwrap, "unknown"},
		{"alias of nested slices", "type Public[T any]=[]T;func A()" + strings.Repeat("[]", 64) + "id[int]{return nil};", "int",
			"func f(){api.F(api.A()" + strings.Repeat("[0]", 64) + ")}", "breaking"},
		{"alias fits a named struct", "type Public[T any]=struct{x T};type S[T any] struct{x id[T]};func A[T any]()S[T]{panic(0)};", "int", unwrap, "unknown"},
		{"alias with the caller's argument", wrap + "type Public[T any,U interface{M()}]=wrap[T];func A()wrap[id[int]]{return 0};", "int",
			"type Token int;func(Token)M(){};func unwrap[T any](api.Public[T,Token])(v T){return};func f(){api.F(unwrap(api.A()))}", "unknown"},
		{"alias with a dependent argument", hidden + wrap + "type Public[T any,U ~[]T]=wrap[T];func X()wrap[hidden]{return 0};", "hidden",
			"func box[T any](api.Public[T,[]T])(b api.Box[T]){return};func f(){api.F(box(api.X()).V)}", "unknown"},
		{"alias ignores its argument", hidden + "type Public[T any]=int;func X()Public[hidden]{return 0};", "hidden", call, "none"},
		{"function unwraps", wrap + "func Unwrap[T any](wrap[T])T{panic(0)};func A()wrap[id[int]]{return 0};", "int", "func f(){api.F(api.Unwrap(api.A()))}", "unknown"},
		{"chain unwraps", wrap + "type pack[T any] int;func Convert[T any](wrap[T])pack[T]{return 0};func Unwrap[T any](pack[T])T{panic(0)};func A()wrap[id[int]]{return 0};", "int",
			"func f(){api.F(api.Unwrap(api.Convert(api.A())))}", "unknown"},
		{"nothing unwraps", hidden + wrap + "type alias[T any]=wrap[T];func A(alias[hidden]){};func B()wrap[id[hidden]]{return 0};", "hidden", call, "none"},
		{"function only wraps", wrap + "func Make[T any]()wrap[T]{return 0};func A()wrap[id[int]]{return 0};", "int", call, "none"},
		{"struct type fits an unnamed struct", wrap + "type S[T any] struct{v wrap[T]};func A()struct{v wrap[id[int]]}{panic(0)};", "int",
			"func unwrap[T any](api.S[T])(v T){return};func f(){api.F(unwrap(api.A()))}", "unknown"},
		{"interface reads a private method", "type Source[T any] interface{next()T};type Ints struct{};func(Ints)next()id[int]{return 0};", "int",
			"func read[T any](api.Source[T])(v T){return};func f(){api.F(read(api.Ints{}))}", "unknown"},
		{"function reads a promoted private method", "func Read[T any](interface{next()T})T{panic(0)};type base struct{};func(*base)next()id[int]{return 0};type Ints struct{base};", "int",
			"func f(){api.F(api.Read(&api.Ints{}))}", "unknown"},
		{"nothing reads the private method", "type Ints struct{};func(Ints)next()id[int]{return 0};func A()interface{next()id[int]}{return nil};", "int", call, "none"},
		{"nothing reads the private field", "type S struct{v id[int]};func A()struct{v id[int]}{panic(0)};func B[T any]()struct{v id[T]}{panic(0)};", "int", call, "none"},
		{"function reads a method with the name of the field", "func Read[T any](interface{v()T})T{panic(0)};func A()struct{v id[int]}{panic(0)};", "int", call, "none"},
		{"struct type reads an unnamed struct", "type S[T any] struct{v T};func A()struct{v id[int]}{panic(0)};", "int",
			"func read[T any](api.S[T])(v T){return};func f(){api.F(read(api.A()))}", "unknown"},
		{"function reads an unnamed struct", "type s[T any] struct{v T};func Read[T any](s[T])T{panic(0)};func A()struct{v id[int]}{panic(0)};", "int",
			"func f(){api.F(api.Read(api.A()))}", "unknown"},
		{"slice type fits a list", "type hidden int;type L[T any] []id[T];", "hidden",
			"func list[R any](func(R))(v []R){return};func named[T any](l api.L[T])api.L[T]{return l};func f(){api.F(named(list(api.F))[0])}", "unknown"},
		{"interface fits a client type", "type hidden int;type I[T any] interface{M()id[T]};", "hidden",
			"type impl[R any] struct{};func(impl[R])M()(r R){return};func of[R any](func(R))(v impl[R]){return};func named[T any](i api.I[T])api.I[T]{return i};func f(){api.F(named(of(api.F)).M())}", "unknown"},
		{"method hides a field", "type h[T any] struct{V id[T]};type outer[T any] struct{h[T]};func(outer[T])V()int{return 1};func A[T any]()outer[T]{panic(0)};",
			"int", "func f(){api.F(1);_=api.A[int]().V()}", "none"},
		{"recursive interface", box + "type I interface{M()I};", "interface{I}", "func f(){api.F(api.Box[interface{api.I}]{}.V)}", "breaking"},
		{"context infers the argument", "type hidden int;func A[T any]()id[T]{return 0};", "hidden", apply, "breaking"},
		{"context infers a sealed argument", seal + "func A[T interface{~int;seal()}]()id[T]{return 0};", "hidden", apply, "breaking"},
		{"context through a method", "type hidden int;func A[T any]()interface{M()id[T]}{return nil};", "hidden",
			"func h[R any](func()interface{M()R},func(R)){};func f(){h(api.A,api.F)}", "unknown"},
		{"sealed argument", seal + "func X()hidden{return 0};func A[T any,U interface{~int;seal()}](U)id[T]{return 0};", "int", "func f(){api.F(api.A[int](api.X()))}", "unknown"},
		{"too many arguments to try", many, "int", "func f(){api.F(api.A[int](api.X()))}", "unknown"},
		{"no argument for the last parameter", "type Box[T," + unused + "_ any,U interface{M()}] struct{V id[T]};", "int",
			"type Token int;func(Token)M(){};func f(){api.F(api.Box[int," + strings.Repeat("int,", 31) + "Token]{}.V)}", "unknown"},
		{"alias names a sealed argument", seal + "func A[T any,U interface{~int;seal()}]()id[T]{return 0};type Public=hidden;", "int", "func f(){api.F(api.A[int,api.Public]())}", "breaking"},
		{"constraint is empty without the other argument", "func A[T any,U interface{~[]T;~[]int}]()id[U]{return 0};", "[]int", "func f(){api.F(api.A[int,[]int]())}", "breaking"},
		{"dependent argument", "type Box[T any,U ~[]T] struct{V id[T]};", "int", "func f(){api.F(api.Box[int,[]int]{}.V)}", "breaking"},
		{"constraint lists the type", "type Only interface{id[int]|string};", "int", "func g[T api.Only](func(T)){};func f(){g(api.F)}", "unknown"},
		{"constraint of a function", "func A[T id[int]|string](T){};", "int", "func h[T any](func(T),func(T)){};func f(){h(api.A,api.F)}", "unknown"},
		{"another interface argument", "func A()id[interface{M()string}]{return 0};", "interface{M()int}", call, "none"},
		{"type parameter adapts", "func A[T any](T)T{panic(0)};type Box[T any] struct{V T};", "int", "func h[T any](func(T)T,func(T)){};func f(){h(api.A,api.F);_=api.Box[int]{}}", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "type id[T any] int;"
			old := checkAPI(t, id+tc.api+"func F(id["+tc.arg+"]){}")
			current := checkAPI(t, id+tc.api+"func F(int){}")
			if err := checkConsumer(old, tc.client); err != nil {
				t.Fatal(err)
			}
			if err := checkConsumer(current, tc.client); (err != nil) != (tc.want != "none") {
				t.Fatalf("client after change: %v", err)
			}
			if events := Changes(old, current, Modules{}); classification(events) != tc.want ||
				(tc.want != "none" && (len(events) != 1 || events[0].Symbol != "F" || events[0].RuleID != "type.changed")) {
				t.Errorf("want %s, got %+v", tc.want, events)
			}
		})
	}
	// No caller can show these breaks. Nobody can write hidden, and Go infers it
	// only for a function that has no other type parameters.
	for _, tc := range []struct{ api, before, after string }{
		{"type Box[T any,U hidden] struct{V id[T]};", "func F(id[int]){}", "func F(int){}"},
		{"type wrap[T any] int;type Public[T ~string,U ~[]T]=wrap[U];type Box[T any] struct{V id[T]};", "func F(id[wrap[[]int]]){}", "func F(int){}"},
		{"func X()id[hidden]{return 0};", "type F[T ~int] struct{V id[T]}", "type F[T ~int] struct{V int}"},
		{"func X()id[hidden]{return 0};", "func F[T,U any](id[T]){}", "func F[T,U any](int){}"},
		{"func X()id[interface{M(int)}]{return 0};", "func F[T any](id[interface{M()T}]){}", "func F[T any](int){}"},
		{"func X()id[hidden]{return 0};type box[T any] struct{V T};", "func F[T any](T)box[id[T]]{panic(0)}", "func F[T any](T)box[int]{panic(0)}"},
	} {
		const id = "type id[T any] int;type hidden int;"
		if events := Changes(checkAPI(t, id+tc.api+tc.before), checkAPI(t, id+tc.api+tc.after), Modules{}); classification(events) == "breaking" {
			t.Errorf("%s%s: %+v", tc.api, tc.before, events)
		}
	}
}

// Compare F alone: changes to other declarations must not mask a missed
// break or count as evidence that F itself broke a caller.
func TestReplacedTypeAmongOtherChanges(t *testing.T) {
	const (
		id      = "type id[T any] int;"
		box     = id + "type hidden int;type Box[T any] struct{V id[T]};"
		embed   = id + "type hidden[T any] struct{V id[T]};func A[T any]()"
		partial = id + "func A[T,U any](U)id[T]{return 0};"
		fixed   = id + "func A[T any](int)id[T]{return 0};"
		field   = id + "type S[T any] struct{M func()id[T]};func A[T any]()S[T]{panic(0)};"
		method  = id + "type S[T any] struct{};func(S[T])M()id[T]{return 0};type I[T any] interface{M()id[T]};func A[T any]()"
		slice   = id + "type L[T any] []id[T];func A[T any]()"
		call    = "func f(){api.F(api.A[int]().M())}"
		index   = "func f(){api.F(api.A[int]()[0])}"
		apply   = "func h[T any,G interface{func()(T,int)|func()(int,T)|func()T|func()*T|func()[1]struct{V T}|func()[]struct{W T}}](func(T),G){};func f(){h(api.F,api.A[int])}"
	)
	for _, tc := range []struct {
		name, before, after, arg, client, want string
	}{
		{"field to method", field, method + "S[T]{panic(0)};", "int", call, "breaking"},
		{"method to field", method + "S[T]{panic(0)};", field, "int", call, "breaking"},
		{"interface to struct", method + "I[T]{panic(0)};", method + "S[T]{panic(0)};", "int", call, "breaking"},
		{"struct to interface", method + "S[T]{panic(0)};", method + "I[T]{panic(0)};", "int", call, "breaking"},
		{"slice gets a name", slice + "[]id[T]{return nil};", slice + "L[T]{return nil};", "int", index, "breaking"},
		{"slice loses its name", slice + "L[T]{return nil};", slice + "[]id[T]{return nil};", "int", index, "breaking"},
		{"another result changes", id + "func A[T any]()(id[T],id[string]){return 0,0};", id + "func A[T any]()(id[T],int){return 0,0};", "int",
			"func f(){x,_:=api.A[int]();api.F(x)}", "breaking"},
		{"dropped import", `import "time";` + box, box, "time.Time",
			`import "time";func f(){api.F(api.Box[time.Time]{}.V)}`, "breaking"},
		{"elements get another type", embed + "l[T]{panic(0)};type l[T any] []hidden[T];", embed + "l[T]{panic(0)};type l[T any] []other[T];type other[T any] struct{V id[T]};", "int",
			"func f(){api.F(api.A[int]()[0].V)}", "breaking"},
		// The search doesn't compare declarations that changed in other ways.
		{"shorter list", partial, fixed, "int", "func f(){api.F(api.A[int](1))}", "unknown"},
		{"longer list", fixed, partial, "int", "func f(){api.F(api.A[int](1))}", "unknown"},
		{"different suffix", id + "func A[T,U any](U)id[U]{return 0};", id + "func A[T any](string)id[T]{return 0};", "int",
			"func h[R,P any](func(R),func(P)R){};func f(){h(api.F,api.A[int])}", "unknown"},
		{"generic to ordinary", id + "func A[T any](T)id[T]{return 0};", id + "func A(int)id[int]{return 0};",
			"int", "func f(){api.F(api.A(1))}", "unknown"},
		{"channel to iterator", id + "func A[T any]()chan id[T]{return nil};", id + "func A[T any]()func(func(id[T])bool){return nil};", "int",
			"func f(){for v:=range api.A[int](){api.F(v)}}", "unknown"},
		{"channel of structs to iterator", id + "type s struct{V id[int]};func A()chan s{return nil};", id + "type s struct{V id[int]};func A()func(func(s)bool){return nil};", "int",
			"func f(){for v:=range api.A(){api.F(v.V)}}", "unknown"},
		{"moved result", id + "func A[T any]()(id[T],int){return 0,0};", id + "func A[T any]()(int,id[T]){return 0,0};", "int", apply, "unknown"},
		{"wrapped result", id + "func A[T any]()id[T]{return 0};", id + "func A[T any]()*id[T]{return nil};", "int", apply, "unknown"},
		{"moved field", embed + "[1]struct{V id[T]}{panic(0)};", embed + "[]struct{W id[T]}{panic(0)};", "int", apply, "unknown"},
		{"type parameter gets a type", id + "func A[T any]()T{panic(0)};", id + "func A[T ~int]()*id[T]{return nil};", "int",
			"func h[R any](func(R),func()*R){};func f(){h(api.F,api.A)}", "unknown"},
		{"result gets its type from the caller", id + "type P=string;func A[T any]()id[int]{return 0};", id + "type P=id[int];func A[T any]()T{panic(0)};", "int",
			"func f(){api.F(api.A[api.P]())}", "unknown"},
		{"constraint gets its type from another argument", id + "var X string;var Y id[int];func A[S interface{[]T},T,U any](T,U)S{panic(0)};",
			id + "var X id[int];var Y string;func A[S interface{[]U},T,U any](T,U)S{panic(0)};", "int", "func f(){api.F(api.A(api.Y,api.X)[0])}", "unknown"},
		// These need an id[int] only since the other declaration changed too.
		{"function took anything", id + "func A(any){};", id + "func A(id[int]){};", "int",
			"func arg[T any](func(T))(v T){return};func f(){api.A(arg(api.F))}", "unknown"},
		{"field ignored the type argument", id + "type Box[T any] struct{V id[string]};", id + "type Box[T any] struct{V id[T]};", "int",
			"func box[T any](T)(b api.Box[T]){return};func arg[T any](func(T))(v T){return};func f(){x:=box(arg(api.F)).V;x=box(api.Box[int]{}.V).V;_=x}", "unknown"},
		{"caller's type had the field", id + "func A[T any](v T)T{return v};", id + "type s struct{V id[int]};func A[T any](T)s{panic(0)};", "int",
			"type own[T any] struct{V T};func of[T any](func(T))(o own[T]){return};func f(){api.F(api.A(of(api.F)).V)}", "unknown"},
		{"changed source", box + "func X()hidden{return 0};", box + "func X()int{return 0};", "hidden", "func f(){api.F(1)}", "none"},
		{"replaced source", box + "func X()hidden{return 0};", box + "func Y()hidden{return 0};", "hidden", "func f(){api.F(1)}", "none"},
		{"new source", box, box + "func X()hidden{return 0};", "hidden", "func f(){api.F(1)}", "none"},
		{"new function", id, id + "func A()id[int]{return 0};", "int", "func f(){api.F(1)}", "none"},
		{"shadowed field", embed + "[1]struct{hidden[T];V int}{panic(0)};", embed + "[]struct{hidden[T];V int}{panic(0)};", "int",
			"func f(){api.F(1);var _ int=api.A[int]()[0].V}", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sig := "func F(id[" + tc.arg + "]){}"
			old, current := checkAPI(t, tc.before+sig), checkAPI(t, tc.after+"func F(int){}")
			if err := checkConsumer(old, tc.client); err != nil {
				t.Fatal(err)
			}
			if tc.want != "none" && tc.arg == "int" {
				if err := checkConsumer(checkAPI(t, tc.after+sig), tc.client); err != nil {
					t.Fatalf("the other change alone breaks the client: %v", err)
				}
			}
			if err := checkConsumer(current, tc.client); (err != nil) != (tc.want != "none") {
				t.Fatalf("client after change: %v", err)
			}
			events := ChangesSelected(old, current, only(old, "F"), only(current, "F"), Modules{})
			if classification(events) != tc.want || (tc.want != "none" &&
				(len(events) != 1 || events[0].Symbol != "F" || events[0].RuleID != "type.changed")) {
				t.Errorf("want %s, got %+v", tc.want, events)
			}
		})
	}
}

// The search gives up on a change that is too large to compare.
func TestReplacedTypeInLargeChange(t *testing.T) {
	check := func(elem, parameter string) *types.Package {
		var layers strings.Builder
		for i := range 300 {
			fmt.Fprintf(&layers, "type L%d []L%d;", i, i+1)
		}
		return checkAPI(t, "type id[T any] int;"+layers.String()+"type L300 []"+elem+";func F("+parameter+"){}")
	}
	old, current := check("int", "id[int]"), check("string", "int")
	if events := ChangesSelected(old, current, only(old, "F"), only(current, "F"), Modules{}); classification(events) != "unknown" {
		t.Errorf("want unknown, got %+v", events)
	}
}

// The replaced type can be an argument of another private type. Callers notice
// if they can get that whole type elsewhere, or if it shows them its argument.
func TestReplacedTypeInPrivateType(t *testing.T) {
	const (
		box   = "type box[T any] struct{v T};"
		show  = "type box[T any] struct{V T};"
		page  = "type cursor[T any] struct{token string};type box[T any] struct{Next cursor[T]};"
		pair  = "type pair[K,V any] struct{k K;v V};"
		use   = "func Use(id[int]){};"
		field = "func f(){api.Use(api.F().V)}"
		both  = "func f(){x:=api.F();x=api.G();_=x}"
		call  = "func f(){_=api.F()}"
		key   = "type key[T any] int;func(key[T])M(){};"
	)
	large := "struct{"
	for i := range 300 {
		large += fmt.Sprintf("LargeField%d int;", i)
	}
	large += "}"
	for _, tc := range []struct{ name, api, before, after, client, want string }{
		{"argument elsewhere", box + "func A()id[int]{return 0};", "box[id[int]]", "box[int]", call, "none"},
		{"whole type elsewhere", box + "func G()box[id[int]]{panic(0)};", "box[id[int]]", "box[int]", both, "breaking"},
		{"function makes the whole type", box + "func G[T any]()box[id[T]]{panic(0)};", "box[id[int]]", "box[int]", "func f(){x:=api.F();x=api.G[int]();_=x}", "breaking"},
		{"function wraps the argument", box + "func A()id[int]{return 0};func Wrap[T any](T)box[T]{panic(0)};", "box[id[int]]", "box[int]",
			"func f(){x:=api.F();x=api.Wrap(api.A());_=x}", "unknown"},
		{"function wraps anything", box + "func Wrap[T any](T)box[T]{panic(0)};", "box[id[int]]", "box[int]", call, "none"},
		{"function wraps anything into another type", box + "func Wrap[T any](T)box[T]{panic(0)};func Slice[S interface{[]T},T any](T)S{panic(0)};", "box[[]id[int]]", "box[[]int]", call, "none"},
		{"function wraps what callers can write", box + "func Wrap[T any](T)box[T]{panic(0)};", "box[iter.Seq[string]]", "box[iter.Seq[int]]",
			"import \"iter\";func f(){x:=api.F();x=api.Wrap[iter.Seq[string]](nil);_=x}", "breaking"},
		{"function ties two private types", box + "type other[T any] int;func Both[T any]()(box[T],other[T]){panic(0)};func G()other[id[int]]{return 0};", "box[id[int]]", "box[int]",
			"func h[R,Q any](func()(R,Q),func()R,func()Q){};func f(){h(api.Both,api.F,api.G)}", "unknown"},
		{"field shows the argument", show + use, "box[id[int]]", "box[int]", field, "breaking"},
		{"method shows the argument", box + "func(box[T])V()[]T{return nil};" + use, "box[id[int]]", "box[int]", "func f(){api.Use(api.F().V()[0])}", "breaking"},
		{"recursive type shows the argument", "type box[T any] struct{Next iter.Seq[*box[T]];V T};" + use, "box[id[int]]", "box[int]", "func f(){for b:=range api.F().Next{api.Use(b.V)}}", "breaking"},
		{"nobody else has the argument", show, "box[id[int]]", "box[int]", call, "none"},
		{"field shows another private type", page + "func Use(cursor[ID[int]]){};", "box[ID[int]]", "box[int]", "func f(){api.Use(api.F().Next)}", "breaking"},
		{"field hides an exported argument", page, "box[ID[int]]", "box[int]", "func f(){_=api.F().Next}", "none"},
		{"field shows an exported argument", show, "box[ID[int]]", "box[int]", "func f(){var _ api.ID[int]=api.F().V}", "breaking"},
		{"field shows another imported type", show, "box[iter.Seq[string]]", "box[iter.Seq[int]]", `func f(){for s:=range api.F().V{_=s+""}}`, "breaking"},
		{"unwrapped type shows the argument", box + "type rec[T any] struct{V T};func Unwrap[T any](box[T])T{panic(0)};" + use, "box[rec[id[int]]]", "box[rec[int]]",
			"func f(){api.Use(api.Unwrap(api.F()).V)}", "unknown"},
		{"function reads a private field", box + "func Read[T any](struct{v T})T{panic(0)};" + use, "box[id[int]]", "box[int]", "func f(){api.Use(api.Read(api.F()))}", "unknown"},
		{"function reads a private method", "type box[T any] struct{};func(box[T])next()T{panic(0)};func Read[T any](interface{next()T})T{panic(0)};" + use, "box[id[int]]", "box[int]",
			"func f(){api.Use(api.Read(api.F()))}", "unknown"},
		{"too large to compare", "type box[T,U any] struct{V T};" + use, "box[id[int]," + large + "]", "box[int," + large + "]", field, "unknown"},
		{"new name, whole type elsewhere", "type NAME[T any] int;func G()NAME[id[int]]{return 0};", "NAME[id[int]]", "NAME[int]", both, "breaking"},
		{"new name, same replacement elsewhere", "type NAME[T any] int;func G()CHANGED{return 0};", "NAME[id[int]]", "NAME[int]", both, "none"},
		{"new name of what a field shows", "type NAME[T any] int;type box[T any] struct{V NAME[T]};func Use(NAME[id[int]]){};", "box[id[int]]", "box[int]", field, "breaking"},
		{"imported type", "", "iter.Seq[id[int]]", "iter.Seq[int]", call, "none"},
		{"imported type, argument elsewhere", use, "iter.Seq[id[int]]", "iter.Seq[int]", "func f(){for v:=range api.F(){api.Use(v)}}", "breaking"},
		{"imported type shows a method", key, "iter.Seq[key[int]]", "iter.Seq[int]", "func f(){for v:=range api.F(){v.M()}}", "breaking"},
		{"field behind an imported type shows a method", show + key, "iter.Seq[box[key[int]]]", "iter.Seq[box[int]]", "func f(){for v:=range api.F(){v.V.M()}}", "breaking"},
		{"method constraint behind an imported type", box + key + "func Wrap[T any](T)iter.Seq[box[T]]{return nil};", "iter.Seq[box[key[int]]]", "iter.Seq[box[int]]",
			"func h[R interface{M()},B any](func(R)B,func()B){};func f(){h(api.Wrap,api.F)}", "unknown"},
		{"nothing behind an imported type", box + key, "iter.Seq[box[key[int]]]", "iter.Seq[box[int]]", call, "none"},
		{"same replacement elsewhere", pair + "func G()CHANGED{panic(0)};", "pair[id[int],id[string]]", "pair[int,id[string]]", both, "none"},
		{"another replacement elsewhere", pair + "func G()OTHER{panic(0)};", "pair[id[int],id[string]]", "pair[int,id[string]]", both, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(result, other, name string) *types.Package {
				api := strings.NewReplacer("CHANGED", result, "OTHER", other).Replace(tc.api + "func F()CHANGED{panic(0)}")
				return checkAPI(t, `import "iter";var _ iter.Seq[int];type id[T any] int;type ID[T any] int;`+strings.ReplaceAll(api, "NAME", name))
			}
			old, current := check(tc.before, tc.before, "first"), check(tc.after, "pair[id[int],int]", "second")
			if err := checkConsumer(old, tc.client); err != nil {
				t.Fatal(err)
			}
			if err := checkConsumer(current, tc.client); (err != nil) != (tc.want != "none") {
				t.Fatalf("client after change: %v", err)
			}
			if events := ChangesSelected(old, current, only(old, "F"), only(current, "F"), Modules{}); classification(events) != tc.want {
				t.Errorf("want %s, got %+v", tc.want, events)
			}
		})
	}
}

// Callers can't take a type of an internal package apart unless an alias lets
// them write it.
func TestReplacedTypeInInternalPackage(t *testing.T) {
	for alias, want := range map[string]string{"": "none", ";type Box[T any]=x.Box[T]": "unknown"} {
		check := func(parameter string) *types.Package {
			const x = "package x\ntype id[T any] int;type Box[T any] struct{v T};func New()Box[id[int]]{panic(0)};type Client struct{};"
			return checkSnapshot(t, `import "example.com/api/internal/x";var New=x.New;type Client=x.Client`+alias,
				map[string]string{"internal/x": x + "func(Client)Use(" + parameter + "){}"})
		}
		old, current := check("id[int]"), check("int")
		events := DependencyChanges(old.Imports()[0], current.Imports()[0], Expose([]*types.Package{old}, nil), Expose([]*types.Package{current}, nil),
			Modules{Importable: [][2]*types.Package{{old, current}}})
		if classification(events) != want {
			t.Errorf("%q: want %s, got %+v", alias, want, events)
		}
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
