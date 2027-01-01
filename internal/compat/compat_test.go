package compat

import (
	"fmt"
	"go/build"
	"go/types"
	"slices"
	"strings"
	"testing"

	"golang.org/x/exp/apidiff"
)

func TestLifecycleAndSelectedRoots(t *testing.T) {
	empty := checkAPI(t, "")
	for _, pair := range []struct {
		old, new *types.Package
		rule     string
	}{{nil, empty, "package.added"}, {empty, nil, "package.removed"}} {
		events := Changes(pair.old, pair.new, Modules{})
		if len(events) != 1 || events[0].RuleID != pair.rule || events[0].Symbol != "" {
			t.Fatalf("lifecycle duplicated or missing: %+v", events)
		}
	}
	old := checkAPI(t, "type hidden struct{X int};func New()hidden{return hidden{}};const Other=1")
	new := checkAPI(t, "type hidden struct{};func New()hidden{return hidden{}};const Other=2")
	only := func(pkg *types.Package, name string) Exposure {
		return Expose([]*types.Package{pkg}, func(object types.Object) bool { return object.Name() == name })
	}
	events := ChangesSelected(old, new, only(old, "hidden"), only(new, "hidden"), Modules{})
	if classification(events) != "breaking" {
		t.Fatalf("forced reachable type lost: %+v", events)
	}
	for _, event := range events {
		if event.Symbol == "Other" {
			t.Fatal("unselected sibling leaked")
		}
	}
	if events := ChangesSelected(old, old, nil, nil, Modules{}); len(events) != 0 {
		t.Fatal(events)
	}
	moved := checkAPI(t, "const Other=1;func New()hidden{return hidden{}};type hidden struct{X int}")
	if events := ChangesSelected(old, moved, only(old, "New"), nil, Modules{}); len(events) != 0 {
		t.Fatal("declaration movement became removal", events)
	}
	old = checkAPI(t, "type i interface{M()};var V struct{i}")
	moved = checkAPI(t, "type i interface{};var V struct{i}")
	for _, pair := range [][2]Exposure{{only(old, "V"), nil}, {nil, only(moved, "V")}} {
		events := ChangesSelected(old, moved, pair[0], pair[1], Modules{})
		if len(events) != 1 || events[0].RuleID != "method.value.removed" || events[0].Member != "M" {
			t.Errorf("moving V hid the removal of V.M: %+v", events)
		}
	}
	// A isn't selected, so its own change isn't reported. Callers can still
	// pass F what they get from A in the same way, unless it is now an int.
	const ids = `import "example.com/api/box";type a int;type b int;type id[T any] int;type other[T any] int;type B[T any] struct{V id[T]};type R[T any] int;func(R[T])M()id[T]{return 0};var _ box.Box[int];`
	support := map[string]string{"box": "type Box[T any] struct{V T};func(Box[T])M()T{panic(0)};type Pair[A,B any] struct{V B};type Swap[A,B any] struct{V B}"}
	for _, tc := range []struct{ old, new, want string }{
		{"[1]id[T]", "[]id[T]", "breaking"}, {"[1]id[T]", "[]other[T]", "breaking"}, {"[1]id[T]", "[]int", "none"},
		{"*B[T]", "struct{V other[T]}", "breaking"}, {"*B[T]", "struct{V int}", "none"},
		{"B[T]", "box.Box[other[T]]", "breaking"}, {"B[T]", "box.Box[int]", "none"},
		{"R[T]", "box.Box[other[T]]", "breaking"}, {"R[T]", "box.Box[int]", "none"},
		{"box.Pair[T,id[T]]", "box.Box[other[T]]", "breaking"}, {"box.Pair[T,id[T]]", "box.Box[int]", "none"},
		{"box.Pair[id[T],id[T]]", "box.Swap[other[T],int]", "none"},
		{"map[id[T]]bool", "chan other[T]", "breaking"}, {"map[id[T]]bool", "chan int", "none"},
		{"interface{M()id[T]}", "R[T]", "breaking"}, {"R[T]", "struct{M func()other[T]}", "breaking"},
	} {
		old := checkSnapshot(t, ids+"func X()a{return 0};func A[T any](T)"+tc.old+"{panic(0)};func F(id[a]){}", support)
		current := checkSnapshot(t, ids+"func X()b{return 0};func A[T any](T)"+tc.new+"{panic(0)};func F(int){}", support)
		if events := ChangesSelected(old, current, only(old, "F"), only(current, "F"), Modules{}); classification(events) != tc.want {
			t.Errorf("A returns %s instead of %s: want %s, got %+v", tc.new, tc.old, tc.want, events)
		}
	}
	// Only a declaration outside the selection shows that a was renamed to b.
	const uses = `import "iter";type a int;type b int;type h int;type k int;`
	for _, declaration := range []string{"func G[T interface{M(%s)}](T){}", "type G[T interface{m(%s)}] struct{}", "type G[T interface{M(%s)}]=[]T", "var V interface{m(%s)}", "type raw=interface{m(%s)};type N raw;var V raw", "var V struct{%s}"} {
		old := checkAPI(t, uses+"func F(h,iter.Seq[a]){};"+fmt.Sprintf(declaration, "a"))
		for argument, want := range map[string]string{"b": "none", "a": "breaking"} {
			current := checkAPI(t, uses+"func F(k,iter.Seq[b]){};"+fmt.Sprintf(declaration, argument))
			if events := ChangesSelected(old, current, only(old, "F"), only(current, "F"), Modules{}); classification(events) != want {
				t.Errorf("%s with %s: want %s, got %+v", declaration, argument, want, events)
			}
		}
	}
}

func checkSelectedF(t *testing.T, old, current *types.Package, modules Modules, client, want string) {
	t.Helper()
	if err := checkConsumer(old, client); err != nil {
		t.Fatalf("old client invalid: %v", err)
	}
	if err := checkConsumer(current, client); (err != nil) != (want == "breaking") {
		t.Fatalf("want %s, client error: %v", want, err)
	}
	onlyF := func(pkg *types.Package) Exposure {
		return Expose([]*types.Package{pkg}, func(o types.Object) bool { return o.Name() == "F" })
	}
	events := ChangesSelected(old, current, onlyF(old), onlyF(current), modules)
	if classification(events) != want || (want == "breaking" &&
		(len(events) != 1 || events[0].Symbol != "F" || events[0].RuleID != "type.changed")) {
		t.Errorf("want %s for F alone, got %+v", want, events)
	}
}

const sequenceClient = `import "iter";func use[H any,T ~int](func(H,iter.Seq[T])){};func f(){use(api.F)}`

func TestSelectedImportedArgument(t *testing.T) {
	support := map[string]string{"q": "type I[T any] interface{z(T)};type L[T any] interface{~[]T}"}
	for _, tc := range []struct{ old, new, definition, want string }{
		// apidiff compares a with b despite another change.
		{"func G(int)a{panic(0)}", "func G(string)b{panic(0)}", "int", "none"},
		{"func G(interface{any},a){}", "func G(interface{},b){}", "int", "none"},
		{"func G[S ~int,E interface{M(a)}](S){}", "func G[S any,E interface{M(b)}](S){}", "int", "none"},
		{"type G[S ~[]E,E interface{M(a)}] struct{}", "type G[S any,E interface{M(b)}] struct{}", "int", "none"},
		{"func G[S ~[]E,E interface{M(a)}](S)a{panic(0)}", "func G[S any,E interface{M(b)}](S)b{panic(0)}", "int", "none"},
		{"func G[S interface{~[1]E;comparable},E interface{M(a)}](S){}", "func G[S any,E interface{M(b)}](S){}", "int", "none"},
		{"func G[S interface{~struct{X any;V E};comparable},E interface{M(a)}](S){}", "func G[S ~int,E interface{M(b)}](S){}", "int", "none"},
		{"type l[T any]=[]T;var V l[a]", "type l[T,U any]=[]T;var V l[b,int]", "int", "none"},
		{"type x int;type G[S ~[]x] struct{V a};var X x", "type y int;type G[S ~[]y] struct{V b};var X y", "int", "none"},
		{"type x struct{V a};type G interface{~[]x}", "type x struct{V b};type G interface{~map[string]x}", "int", "none"},
		{`import "example.com/api/q";type x struct{V a};func G[T q.L[x]](T){}`, `import "example.com/api/q";type x struct{V b};func G[T q.L[x]](T){}`, "int", "none"},
		// It doesn't here, so nothing else reports that the definition changed.
		{"func G[T any]()a{panic(0)}", "func G[T,U any]()b{panic(0)}", "string", "breaking"},
		{"type G[T any] struct{V a}", "type G[T,U any] struct{V b}", "string", "breaking"},
		{"type G[T any]=map[string]a", "type G[T,U any]=map[string]b", "string", "breaking"},
		{"type G=interface{a}", "type G=interface{b}", "string", "breaking"},
		{"type N int;func G[S ~[]N,E interface{M(a)}](S){}", "type N=struct{};func G[S ~[]N,E interface{M(b)}](S){}", "string", "breaking"},
		{"type x interface{M(a)};type G interface{~struct{V interface{x}}}", "type x interface{M(b)};type G interface{~struct{V interface{x}}}", "string", "breaking"},
		{"type G[T ~int] struct{};func H()G[a]{panic(0)}", "type G[T ~string] struct{};func H()G[b]{panic(0)}", "string", "breaking"},
		{"func G[S ~[1]E,E interface{M(a)}](S){}", "func G[S interface{~[1]E;comparable},E interface{M(b)}](S){}", "string", "breaking"},
		{"type l[T interface{M(a)}]=int;type u int;func(u)M(a){};var V l[u]", "type l[T interface{M(b)}]=int;type u int;func(u)M(b){};var V l[u]", "string", "breaking"},
		// Losing the inference of E from S stops comparison before E's constraint.
		{"func G[S ~[]E,E interface{M(a)}](S){}", "func G[S any,E interface{M(b)}](S){}", "string", "breaking"},
		{"func G[S interface{Get()E},E interface{M(a)}](S){}", "func G[S any,E interface{M(b)}](S){}", "string", "breaking"},
		// It matches a with c first and only reports the unselected declaration.
		{"type e struct{A a};type G struct{e;Z a}", "type e struct{A b};type G struct{e;Z c}", "string", "breaking"},
		{"type G int;func(G)Z(a){};func(*G)A(a){}", "type G int;func(G)Z(c){};func(*G)A(b){}", "string", "breaking"},
		{"type G[S ~[]a] struct{V a};var H a", "type G[S ~[]b] struct{V c};var H b", "string", "breaking"},
		{`import "example.com/api/q";var V interface{q.I[a];m(a)}`, `import "example.com/api/q";var V interface{q.I[c];m(b)}`, "string", "breaking"},
		{`import "example.com/api/q";func G[T interface{q.I[a];m(a)}](T){}`, `import "example.com/api/q";func G[T interface{q.I[c];m(b)}](T){}`, "string", "breaking"},
	} {
		t.Run(tc.old+" to "+tc.new, func(t *testing.T) {
			old := checkSnapshot(t, `import "iter";`+tc.old+`;type a int;type h int;func F(h,iter.Seq[a]){}`, support)
			current := checkSnapshot(t, `import "iter";`+tc.new+`;type b `+tc.definition+`;type c int;type k int;func F(k,iter.Seq[b]){}`, support)
			checkSelectedF(t, old, current, Modules{}, sequenceClient, tc.want)
		})
	}
}

func TestSelectedArgumentAcrossModuleMove(t *testing.T) {
	old := checkSnapshot(t, `import("iter";"example.com/api/q")
		type a int;type h int
		func F(h,iter.Seq[a]){}
		func G(q.X,a){}`, map[string]string{"q": "type X int"})
	current := checkSnapshot(t, `import("iter";"example.com/api/v2/q")
		type b string;type k int
		func F(k,iter.Seq[b]){}
		func G(q.X,b){}`, map[string]string{"v2/q": "package q;type X int"})
	modules := Modules{Old: "example.com/api", New: "example.com/api/v2",
		Moved: map[string]string{"example.com/api/v2/q": "example.com/api/q"}}
	checkSelectedF(t, old, current, modules, sequenceClient, "breaking")
}

func TestSelectedInferredProducerResult(t *testing.T) {
	const oldAPI = "type a int;type id[T any] int;"
	const currentAPI = "type b int;type id[T any] int;func F(int){};"
	const direct = "func X()a{return 0};func A[T any](T)id[T]{return 0};func F(id[a]){}"
	const call = "func f(){api.F(api.A(api.X()))}"
	for _, tc := range []struct{ name, old, current, client, want string }{
		{"renamed input", direct, "func X()b{return 0};func A[T any](v T)T{return v}", call, "breaking"},
		{"input became int", direct, "func X()int{return 0};func A[T any](v T)T{return v}", call, "none"},
		{"nested result", "func X()a{return 0};func A[T any](T)[]id[T]{return nil};func F(id[a]){}",
			"func X()b{return 0};func A[T any](T)[]T{return nil}", "func f(){api.F(api.A(api.X())[0])}", "breaking"},
		{"explicit string", "func A[T any]()id[T]{return 0};func F(id[string]){}",
			"func A[T any]()T{panic(0)}", "func f(){api.F(api.A[string]())}", "breaking"},
		{"competing uses", "func B(a){};func X()[]a{return nil};func A[T any]([]T)id[T]{return 0};func F(id[a]){}",
			"func B(int){};func X()[]b{return nil};func A[T any]([]T)T{panic(0)}", call, "breaking"},
		{"dependent result", "func X()[]a{return nil};func A[T any](T)id[T]{return 0};func F(id[[]a]){}",
			"func X()[]b{return nil};func A[S ~[]E,E any](s S)E{return s[0]}", call, "breaking"},
		{"dependent old argument", "func X()[]a{return nil};func A[S ~[]E,E any](S)id[S]{return 0};func F(id[[]a]){}",
			"func X()[]b{return nil};func A[S ~[]E,E any](s S)E{return s[0]}", call, "breaking"},
		{"method determines result", direct,
			"func X()b{return 0};func(b)Get()b{return 0};func A[T interface{Get()E},E any](t T)E{return t.Get()}", call, "breaking"},
		{"constraint fixes result", direct, `func X()b{return 0};func A[T any,E string](T)E{return ""}`, call, "breaking"},
		{"new parameters still infer int", "func X()[]int{return nil};func A[T any](T)id[T]{return 0};func F(id[[]int]){}",
			"func X()[]int{return nil};func A[T any](s []T)T{return s[0]}", call, "none"},
		{"other input has wrong key", direct + ";func Y()a{return 0}",
			"func X()map[int]int{return nil};func Y()map[bool]string{return nil};func A[T any](m map[int]T)T{return m[0]}", call, "none"},
		{"assignable input keeps methods", "type list []int;func X()list{return nil};func A[T any]([]T)id[T]{return 0};func F(id[int]){}",
			"type list []int;func(list)Get()string{return \"\"};func X()list{return nil};func A[S interface{Get()T},T any](s S)T{return s.Get()}", call, "breaking"},
		{"basic input behind field", "var X struct{V int};func A[T any](T)id[T]{return 0};func F(id[int]){}",
			"var X struct{V b};func A[T any](v T)T{return v}", "func f(){api.F(api.A(api.X.V))}", "breaking"},
		{"slice expansion", "func X()[]int{return nil};func A[T any](...T)id[T]{return 0};func F(id[int]){}",
			"func X()[]b{return nil};func A[T any](v ...T)T{return v[0]}", "func f(){api.F(api.A(api.X()...))}", "breaking"},
		{"empty variadic", "func A[T any](...T)id[T]{return 0};func F(id[int]){}",
			"func A[T any](...string)id[T]{return 0}", "func f(){api.F(api.A[int]())}", "breaking"},
		{"explicit argument still matters", "func A[T any](int)id[T]{return 0};func F(id[any]){}",
			"func A[T any](v T)T{return v}", "func f(){api.F(api.A[any](1))}", "breaking"},
		{"explicit alias", "type First=a;type Second=a;func A[T any]()id[T]{return 0};func F(id[a]){}",
			"type First=int;type Second=b;func A[T any]()T{panic(0)}", "func f(){api.F(api.A[api.Second]())}", "breaking"},
		{"helper infers private argument", "func A[T any]()id[T]{return 0};func F(id[a]){}",
			"func A[T any]()id[T]{return 0}", "func g[R any](func(R),func()R){};func f(){g(api.F,api.A)}", "breaking"},
		{"helper now infers int", "func A[T any]()id[T]{return 0};func F(id[a]){}",
			"type a int;func A[T any]()T{panic(0)}", "func g[R any](func(R),func()R){};func f(){g(api.F,api.A)}", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkSelectedF(t, checkAPI(t, oldAPI+tc.old), checkAPI(t, currentAPI+tc.current), Modules{}, tc.client, tc.want)
		})
	}
	t.Run("input behind imported type", func(t *testing.T) {
		const dep = `import "example.com/api/q";`
		support := map[string]string{"q": "type Box[T any] struct{V T}"}
		old := checkSnapshot(t, dep+oldAPI+"var X q.Box[a];func A[T any](T)id[T]{return 0};func F(id[a]){}", support)
		current := checkSnapshot(t, dep+currentAPI+"var X q.Box[b];func A[T any](v T)T{return v}", support)
		checkSelectedF(t, old, current, Modules{}, "func f(){api.F(api.A(api.X.V))}", "breaking")
	})
	for _, tc := range []struct{ input, pattern, want string }{
		{"[]int", "[]T", "none"},
		{"[]string", "[]T", "breaking"},
		{"map[string]int", "map[string]T", "none"},
		{"chan int", "<-chan T", "none"},
	} {
		t.Run("named "+tc.input, func(t *testing.T) {
			old := checkAPI(t, "type a "+tc.input+";type id[T any] int;func X()a{panic(0)};func A[T any](T)id[T]{return 0};func F(id[a]){}")
			current := checkAPI(t, "type b "+tc.input+";func X()b{panic(0)};func A[T any]("+tc.pattern+")T{panic(0)};func F(int){}")
			checkSelectedF(t, old, current, Modules{}, call, tc.want)
		})
	}
}

func TestMethodMemberIdentity(t *testing.T) {
	old, new := checkAPI(t, "type T int;func(T)M(int){}"), checkAPI(t, "type T int;func(T)M(string){}")
	events := Changes(old, new, Modules{})
	for _, event := range events {
		if event.Symbol != "T" || event.Member != "M" {
			t.Fatalf("method lacks owning identity: %+v", event)
		}
	}
	// Only a side that has the member reports its type.
	text := func(s *string) string {
		if s == nil {
			return "<nil>"
		}
		return *s
	}
	for _, tc := range []struct{ old, new, rule, wantOld, wantNew string }{
		{"type S struct{}", "type S struct{Y int}", "field.added", "<nil>", "int"},
		{"type S struct{X int}", "type S struct{}", "field.removed", "int", "<nil>"},
	} {
		for _, event := range Changes(checkAPI(t, tc.old), checkAPI(t, tc.new), Modules{}) {
			if event.RuleID == tc.rule && (text(event.Old) != tc.wantOld || text(event.New) != tc.wantNew) {
				t.Errorf("%s details: old=%s new=%s", tc.rule, text(event.Old), text(event.New))
			}
		}
	}
	// Instantiated generic receivers resolve to the owning type without
	// duplicating the finding or replacing the generic declaration's reason.
	for _, tc := range []struct{ old, new, reason string }{
		{"import \"net/http\";type g[A any] struct{};func(*g[A])M(){};func New()*g[*http.Request]{return nil}",
			"import \"net/http\";type g[A any] struct{};func New()*g[*http.Request]{return nil}", "removed"},
		{"type g[A any] struct{};func(*g[A])M(){};func New()*g[func()]{return nil}",
			"type g[A any] struct{};func New()*g[func()]{return nil}", "removed"},
		{"type G[A any] struct{};func(*G[A])M(A){};func New()*G[*int]{return nil}",
			"type G[A any] struct{};func(*G[A])M(A,bool){};func New()*G[*int]{return nil}", "changed from func(A) to func(A, bool)"},
	} {
		if got := Changes(checkAPI(t, tc.old), checkAPI(t, tc.new), Modules{}); len(got) != 1 || got[0].Member != "M" || got[0].Reason != tc.reason {
			t.Fatalf("%q -> %q: got %+v", tc.old, tc.new, got)
		}
	}
}

func summarize(events []Event) string {
	lines := make([]string, len(events))
	for i, event := range events {
		subject := event.Symbol
		if event.Member != "" {
			subject += "." + event.Member
		}
		lines[i] = fmt.Sprintf("%s %s %s: %s", event.Compatibility, event.RuleID, subject, event.Reason)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// Every change is reported, once, for the type that a reader has to look at.
func TestFindingSubjects(t *testing.T) {
	for name, tc := range map[string]struct {
		old, new               string
		oldSupport, newSupport map[string]string
		want                   []string
	}{
		"type change keeps lost implementations": {
			old:  "type A interface{M()};type B interface{M();N()};type T struct{};func(T)M(){};func(T)N(){}",
			new:  "type A interface{M()};type B interface{M();N()};type T int",
			want: []string{"breaking interface.implementation.lost T.A: no longer implements A", "breaking interface.implementation.lost T.B: no longer implements B", "breaking type.changed T: changed from struct{} to int"},
		},
		"method added to an embedded type": {
			old:  "type base int;type A struct{base};type B struct{*base}",
			new:  "type base int;func(base)M(){};type A struct{base};type B struct{*base}",
			want: []string{"compatible method.added base.M: added"},
		},
		"members added behind an imported generic": {
			old:  `import "iter";type entry struct{};func(*entry)M(){};var All iter.Seq[entry]`,
			new:  `import "iter";type entry struct{Name string};func(entry)M(){};var All iter.Seq[entry]`,
			want: []string{"compatible field.added entry.Name: added", "compatible method.added entry.M: added"},
		},
		"embedded pointer keeps its method": {
			old: `import "iter";type entry struct{};func(entry)M(){};var All iter.Seq[struct{*entry}]`,
			new: `import "iter";type entry struct{};func(*entry)M(){};var All iter.Seq[struct{*entry}]`,
		},
		"embedded pointer changes underlying kind": {
			old: "type hidden struct{};var V struct{*hidden}",
			new: "type hidden int;var V struct{*hidden}",
		},
		"embedded pointer changes underlying basic type": {
			old: `import "iter";type hidden int;var All iter.Seq[struct{*hidden}]`,
			new: `import "iter";type hidden string;var All iter.Seq[struct{*hidden}]`,
		},
		"embedded pointer gains a field": {
			old:  `import "iter";type hidden int;var All iter.Seq[struct{*hidden}]`,
			new:  `import "iter";type hidden struct{ID int};var All iter.Seq[struct{*hidden}]`,
			want: []string{"compatible field.added hidden.ID: added"},
		},
		"embedded pointer also returned directly": {
			old:  "type hidden struct{};var V struct{*hidden};func New()*hidden{return nil}",
			new:  "type hidden int;var V struct{*hidden};func New()*hidden{return nil}",
			want: []string{"breaking type.changed hidden: changed from struct{} to int"},
		},
		"new ambiguity is a loss, not an addition": {
			old:  "type a int;type b int;func(a)M(){};var V struct{a;b}",
			new:  "type a int;type b int;func(a)M(){};func(b)M(){};var V struct{a;b}",
			want: []string{"breaking method.value.removed a.M: removed"},
		},
		"method changed despite a shadowing field elsewhere": {
			old:  "type hidden int;func(*hidden)M(){};type T struct{hidden};var V struct{hidden;M int}",
			new:  "type hidden int;func(*hidden)M(int){};type T struct{hidden};var V struct{hidden;M int}",
			want: []string{"breaking type.changed T.M: changed from func() to func(int)"},
		},
		"method added despite a shadowing field elsewhere": {
			old:  "type hidden int;type T struct{hidden};var V struct{hidden;M int}",
			new:  "type hidden int;func(hidden)M(){};type T struct{hidden};var V struct{hidden;M int}",
			want: []string{"compatible method.added T.M: added"},
		},
		"method shadowed everywhere": {
			old: "type hidden int;func(hidden)M(){};var V struct{hidden;M int}",
			new: "type hidden int;func(hidden)M(int){};var V struct{hidden;M int}",
		},
		"only one of two enclosing structs loses comparability": {
			old:  "type hidden struct{x int};var A struct{hidden;Data []int};var B struct{hidden}",
			new:  "type hidden struct{x []int};var A struct{hidden;Data []int};var B struct{hidden}",
			want: []string{"breaking type.comparability.lost hidden: the struct embedding hidden is no longer comparable"},
		},
		"method changed on an embedded generic type": {
			old:  "type G[T any] int;func(G[T])M(T){};type A struct{G[int]}",
			new:  "type G[T any] int;func(G[T])M([]T){};type A struct{G[int]}",
			want: []string{"breaking type.changed G.M: changed from func(T) to func([]T)"},
		},
		"method added to an embedded interface": {
			old:  "type R interface{Read()};type S struct{R};type RC interface{R;Close()}",
			new:  "type R interface{Read();Peek()};type S struct{R};type RC interface{R;Close()}",
			want: []string{"breaking interface.method.added R.Peek: added"},
		},
		"use of a type whose constraint narrowed": {
			old:  "type S[T any] struct{};var V S[int]",
			new:  "type S[T comparable] struct{};var V S[int]",
			want: []string{"breaking type.parameter.constraint.narrowed S: The permitted type arguments changed."},
		},
		"respelling an interface only reports the changed sequence": {
			old:  `import "iter";func F(interface{any}){};func G(interface{any},iter.Seq[int]){}`,
			new:  `import "iter";func F(interface{}){};func G(interface{},iter.Seq[string]){}`,
			want: []string{"breaking type.changed G: changed from func(interface{any}, iter.Seq[int]) to func(interface{}, iter.Seq[string])"},
		},
		"new interface embedded": {
			old:  "type I interface{M()}",
			new:  "type C interface{Close()};type I interface{C;M()}",
			want: []string{"breaking interface.method.added I.Close: added", "compatible declaration.added C: added"},
		},
		"method added in another package": {
			old: `import "example.com/api/box";type T struct{box.B}`, oldSupport: map[string]string{"box": "type B int"},
			new: `import "example.com/api/box";type T struct{box.B}`, newSupport: map[string]string{"box": "type B int;func(B)M(){}"},
			want: []string{"compatible method.added T.M: added"},
		},
		"method added to a renamed unexported type": {
			old:  "type t struct{};func F()t{return t{}}",
			new:  "type u struct{};func(u)M(){};func F()u{return u{}}",
			want: []string{"compatible method.added u.M: added"},
		},
		"promoted method hidden from values": {
			old:  "type A struct{};func(*A)M(){};type T struct{*A}",
			new:  "type A struct{};func(*A)M(){};type T struct{*A};func(*T)M(){}",
			want: []string{"breaking method.value.removed T.M: removed"},
		},
		"another method promoted": {
			old:  "type A struct{};func(A)M(int){};type B struct{A};type C struct{};type T struct{B;C}",
			new:  "type A struct{};func(A)M(int){};type B struct{A};type C struct{};func(C)M(){};type T struct{B;C}",
			want: []string{"breaking type.changed T.M: changed from func(int) to func()", "compatible method.added C.M: added"},
		},
		"use of an unexported type whose constraint narrowed": {
			old: "type s[T any] struct{};var V s[int]",
			new: "type s[T comparable] struct{};var V s[int]",
		},
		"field added to a type behind an alias": {
			old:  "type T struct{}",
			new:  "type t struct{F int};type T=t",
			want: []string{"compatible field.added T.F: added"},
		},
		"alias of another type": {
			old:  "type A int;type B int;type T=A;func F(T){}",
			new:  "type A int;type B int;type T=B;func F(T){}",
			want: []string{"breaking type.changed F: changed from func(T) to func(T), which now names a different type", "breaking type.changed T: changed from A to B"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			events := Changes(checkSnapshot(t, tc.old, tc.oldSupport), checkSnapshot(t, tc.new, tc.newSupport), Modules{})
			if got, want := summarize(events), strings.Join(tc.want, "\n"); got != want {
				t.Fatalf("got:\n%s\nwant:\n%s", got, want)
			}
			for _, event := range events {
				if event.RuleID == "method.added" && (event.New == nil || *event.New != "func()") {
					t.Fatalf("missing type of the added method: %+v", event)
				}
			}
		})
	}
}

func TestGenericMethods(t *testing.T) {
	if !slices.Contains(build.Default.ReleaseTags, "go1.27") {
		t.Skip("methods can have type parameters since Go 1.27")
	}
	const narrow, wide = "type T struct{};func(T)M[P int|string](P){}", "type T struct{};func(T)M[P int|string|bool](P){}"
	for _, tc := range []struct{ old, new, want string }{
		{narrow, wide, "compatible type.parameter.constraint.widened T.M: The permitted type arguments changed."},
		{wide, narrow, "breaking type.parameter.constraint.narrowed T.M: The permitted type arguments changed."},
		{"type T struct{};func(T)M[P any](){}", "type T struct{};func(T)M[P,Q any](){}", "breaking type.parameter.arity.changed T.M: The number of type parameters changed."},
		// Both the receiver and the method have a type parameter with index 0.
		{"type G[R any] struct{};func(G[R])M[P comparable](R,P){}", "type G[R any] struct{};func(G[R])M[P any](P,R){}",
			"breaking type.changed G.M: changed from func[P comparable](R, P) to func[P any](P, R)\ncompatible type.parameter.constraint.widened G.M: The permitted type arguments changed."},
		{"type G[R any] struct{};func(G[R])M[P any,Q ~[]R](Q){}", "type G[R any] struct{};func(G[R])M[P any,Q ~[]P](Q){}",
			"breaking type.parameter.constraint.narrowed G.M: The permitted type arguments changed."},
	} {
		old, new := checkVersion(t, "go1.27", tc.old, nil), checkVersion(t, "go1.27", tc.new, nil)
		if got := summarize(Changes(old, new, Modules{})); got != tc.want {
			t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
		}
	}
}

// TestUpstreamMessageVocabulary pins every message form golang.org/x/exp/apidiff
// emits to a typed rule and owning symbol/member. A failure after an upstream
// upgrade means its report wording changed and the translation needs review.
func TestUpstreamMessageVocabulary(t *testing.T) {
	for _, tc := range []struct{ old, new, rule, symbol, member string }{
		{"const X=1", "", "declaration.removed", "X", ""},
		{"", "const X=1", "declaration.added", "X", ""},
		{"type T int;func(*T)M(){}", "type T int", "method.pointer.removed", "T", "M"},
		{"type T int;func(T)M(){}", "type T int", "method.value.removed", "T", "M"},
		{"type T[A,B any] struct{};func(T[A,B])M(){}", "type T[A,B any] struct{}", "method.value.removed", "T", "M"},
		{"type E int;func(E)M(){};type T struct{E}", "type E int;func(E)M(){};type T struct{}", "method.value.removed", "T", "M"},
		{"type E int;func(*E)M(){};type T struct{E}", "type E int;func(*E)M(){};type T struct{}", "method.pointer.removed", "T", "M"},
		{"type I interface{M();N()}", "type I interface{M()}", "method.value.removed", "I", "N"},
		{"type I interface{M()}", "type I interface{M();N()}", "interface.method.added", "I", "N"},
		{"type T int", "type T int;func(*T)M(){}", "method.added", "T", "M"},
		{"type S struct{X int}", "type S struct{}", "field.removed", "S", "X"},
		{"type S struct{}", "type S struct{Y int}", "field.added", "S", "Y"},
		{"type I interface{M()}", "type I interface{M();seal()}", "interface.sealed", "I", "seal"},
		{"type I interface{M()};type T int;func(T)M(){}", "type I interface{M()};type T int;func(*T)M(){}", "interface.implementation.lost", "T", "I"},
		{"func F(){}", "var F=func(){}", "declaration.function-to-variable", "F", ""},
		{"var X=1", "const X=1", "declaration.kind.changed", "X", ""},
		{"const X=1", "const X=2", "constant.value.changed", "X", ""},
		{"type T struct{x int}", "type T struct{x []int}", "type.comparability.lost", "T", ""},
		{"type C chan int", "type C <-chan int", "channel.direction.changed", "C", ""},
		{"type C <-chan int", "type C chan int", "channel.direction.widened", "C", ""},
		{"type N int8", "type N int16", "numeric.underlying.widened", "N", ""},
		{"var V int", "var V string", "type.changed", "V", ""},
		{"type C chan int", "type C chan string", "type.changed", "C", ""},
		{"type S struct{X int}", "type S struct{X string}", "type.changed", "S", "X"},
	} {
		events := Changes(checkAPI(t, tc.old), checkAPI(t, tc.new), Modules{})
		found := false
		for _, event := range events {
			if event.RuleID == "apidiff.unclassified" {
				t.Errorf("%q -> %q: untranslated upstream message %+v", tc.old, tc.new, event)
			}
			found = found || (event.RuleID == tc.rule && event.Symbol == tc.symbol && event.Member == tc.member)
		}
		if !found {
			t.Errorf("%q -> %q: want %s %s.%s, got %+v", tc.old, tc.new, tc.rule, tc.symbol, tc.member, events)
		}
	}
	c := comparison{old: checkAPI(t, "const X=1"), new: checkAPI(t, "const X=1")}
	for _, tc := range []struct {
		change   apidiff.Change
		class    Compatibility
		rule     string
		resolved bool
	}{
		{apidiff.Change{Message: "X: an unforeseen incompatibility", Compatible: false}, Breaking, "apidiff.unclassified", true},
		{apidiff.Change{Message: "X: an unforeseen addition", Compatible: true}, Compatible, "apidiff.unclassified", true},
		{apidiff.Change{Message: "example.com/dep.S.F: removed", Compatible: false}, Breaking, "declaration.removed", false},
	} {
		event, resolved := c.translate(tc.change)
		if event.RuleID != tc.rule || event.Compatibility != tc.class || resolved != tc.resolved || event.Reason == "" {
			t.Errorf("%q: translated to %+v resolved=%v", tc.change.Message, event, resolved)
		}
	}
}

func FuzzAPIInvariants(f *testing.F) {
	for _, seed := range []uint8{0, 1, 2, 3, 4} {
		f.Add(seed, uint16(1))
	}
	f.Fuzz(func(t *testing.T, selector uint8, n uint16) {
		var old, new, consumer string
		var support map[string]string
		breaking := false
		switch selector % 5 {
		case 0:
			breaking = true
			old = fmt.Sprintf("const X=%d", n)
			new = fmt.Sprintf("const X=%d", int(n)+1)
			consumer = fmt.Sprintf("var _ [%d]byte=[api.X]byte{}", n)
		case 1:
			old = fmt.Sprintf("type T struct{Next *T};const X=%d", n)
			new = fmt.Sprintf("const X=%d;type T struct{Next *T}", n)
			consumer = "var _=api.T{}"
		case 2:
			old = "func F[A ~int|~string](v A)A{return v}"
			new = "func F[B ~string|~int](v B)B{return v}"
			consumer = "var _ int=api.F(1)"
		case 3:
			breaking = true
			old = fmt.Sprintf("type T[A interface{M()}] struct{};func(*T[A])Value()[%d]int{panic(0)}", n)
			new = fmt.Sprintf("type T[A any] struct{};func(*T[A])Value()[%d]int{panic(0)}", int(n)+1)
			consumer = fmt.Sprintf("type X int;func(X)M(){};var _ [%d]int=new(api.T[X]).Value()", n)
		case 4:
			support = map[string]string{"box": "type Box[T any] struct{Value T}"}
			breaking = n%2 == 0
			old = fmt.Sprintf(`import "example.com/api/box";var V box.Box[%sint]`, strings.Repeat("*", int(n%8)))
			new = old
			if breaking {
				new = strings.Replace(old, "int]", "string]", 1)
			}
			consumer = fmt.Sprintf("var _ %sint=api.V.Value", strings.Repeat("*", int(n%8)))
		}
		a, b := checkSnapshot(t, old, support), checkSnapshot(t, new, support)
		if err := checkConsumer(a, consumer); err != nil {
			t.Fatal(err)
		}
		events := Changes(a, b, Modules{})
		if breaking {
			if classification(events) != "breaking" || checkConsumer(b, consumer) == nil {
				t.Fatalf("false clean: %+v", events)
			}
		} else if len(events) != 0 || checkConsumer(b, consumer) != nil {
			t.Fatalf("equivalent valid API changed: %+v", events)
		}
		if events := Changes(a, a, Modules{}); len(events) != 0 {
			t.Fatal("identity changed", events)
		}
	})
}

func BenchmarkCompatibility(b *testing.B) {
	for _, size := range []int{10, 1000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			var source strings.Builder
			for i := range size {
				fmt.Fprintf(&source, "type T%d struct{Field int;Next *T%d};", i, i)
			}
			old, new := checkAPI(b, source.String()), checkAPI(b, source.String())
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if len(Changes(old, new, Modules{})) != 0 {
					b.Fatal("identity mismatch")
				}
			}
		})
	}
}
