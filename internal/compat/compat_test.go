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
	// pass F the result of A[int]()[0], which stays private unless it is int.
	old = checkAPI(t, "type id[T any] int;func A[T any]()[1]id[T]{panic(0)};func F(id[int]){}")
	for result, want := range map[string]string{"[]id[T]": "breaking", "[]int": "none"} {
		current := checkAPI(t, "type id[T any] int;func A[T any]()"+result+"{panic(0)};func F(int){}")
		if events := ChangesSelected(old, current, only(old, "F"), only(current, "F"), Modules{}); classification(events) != want {
			t.Errorf("A returns %s: want %s, got %+v", result, want, events)
		}
	}
	// F isn't selected here. apidiff blames G for the change to F.
	old = checkAPI(t, "type id[T any] int;func F(id[int]){};func G()id[int]{return 0}")
	current := checkAPI(t, "type id[T any] int;func F(int){};func G()id[int]{return 0}")
	if events := ChangesSelected(old, current, only(old, "G"), only(current, "G"), Modules{}); len(events) != 0 {
		t.Errorf("G didn't change: %+v", events)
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
		"imported type with more type arguments": {
			old: `import "example.com/api/box";func F()box.B[int]{panic(0)}`, oldSupport: map[string]string{"box": "type B[T any] struct{}"},
			new: `import "example.com/api/box";func F()box.B[int,int]{panic(0)}`, newSupport: map[string]string{"box": "type B[T,U any] struct{}"},
			want: []string{"breaking type.changed F: changed from func() example.com/api/box.B[int] to func() example.com/api/box.B[int, int]"},
		},
		"private instance replaced by another kind of type": {
			old:  "type box[T any] struct{v T};func F()box[int]{panic(0)}",
			new:  "type box[T any] struct{v T};func F()int{panic(0)}",
			want: []string{"breaking type.changed box: changed from struct{v int} to int"},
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
		"private instance moves to another result": {
			old:  "type id[T any] int;func A[T any]()(id[T],int){return 0,0};func F(id[int]){}",
			new:  "type id[T any] int;func A[T any]()(int,id[T]){return 0,0};func F(int){}",
			want: []string{"breaking type.changed A: changed from func[T any]() (id[T], int) to func[T any]() (int, id[T])", "unknown type.changed F: changed from func(id[int]) to func(int); could not determine whether callers can still obtain the old type"},
		},
		"new field is not the old generic field": {
			old:  "type id[T any] int;type Box[T any] struct{V id[T]};func F(id[int]){}",
			new:  "type id[T any] int;type Box[T any] struct{V int;W id[T]};func F(int){}",
			want: []string{"compatible field.added Box.W: added"},
		},
		"unavailable instance does not hide another break": {
			old:  "type id[T any] int;func A[T ~int]()id[T]{return 0};func F(id[string],id[int]){}",
			new:  "type id[T any] int;func A[T ~int]()id[T]{return 0};func F(int,int){}",
			want: []string{"breaking type.changed F: changed from func(id[string], id[int]) to func(int, int)"},
		},
		"unchanged user of a replaced private instance": {
			old:  "type id[T any] int;func F(id[int]){};func G()id[int]{return 0};type L []id[int];type S struct{V id[int]}",
			new:  "type id[T any] int;func F(int){};func G()id[int]{return 0};type L []id[int];type S struct{V id[int]}",
			want: []string{"breaking type.changed F: changed from func(id[int]) to func(int)"},
		},
		"unchanged user that keeps the instance to itself": {
			old: "type id[T any] int;type wrap[T any] int;func F(id[int]){};func G()wrap[id[int]]{return 0}",
			new: "type id[T any] int;type wrap[T any] int;func F(int){};func G()wrap[id[int]]{return 0}",
		},
		"unchanged user of a private type that was swapped": {
			old:  "type a struct{X int};type b struct{X int};func F()a{panic(0)};func G()a{panic(0)}",
			new:  "type a struct{X int};type b struct{X int};func F()b{panic(0)};func G()a{panic(0)}",
			want: []string{"breaking type.changed G: changed from func() a to func() a, which now names a different type"},
		},
		"unchanged user of a swapped type around a replaced one": {
			old:  "type id[T any] int;type a[T any] struct{X int};type b[T any] struct{X int};func F(id[int])a[id[int]]{panic(0)};func G()a[id[int]]{panic(0)}",
			new:  "type id[T any] int;type a[T any] struct{X int};type b[T any] struct{X int};func F(int)b[id[int]]{panic(0)};func G()a[id[int]]{panic(0)}",
			want: []string{"breaking type.changed F: changed from func(id[int]) a[id[int]] to func(int) b[id[int]]", "breaking type.changed G: changed from func() a[id[int]] to func() a[id[int]], which now names a different type"},
		},
		"unchanged user with an unrelated private type": {
			old:  "type id[T any] int;type c struct{X int};func F(id[int]){};func G()(id[int],c){panic(0)}",
			new:  "type id[T any] int;type c struct{X int};func F(int){};func G()(id[int],c){panic(0)}",
			want: []string{"breaking type.changed F: changed from func(id[int]) to func(int)"},
		},
		"unchanged user of both": {
			old:  "type id[T any] int;type a struct{X int};type b struct{X int};func F(id[int])a{panic(0)};func G()(id[int],a){panic(0)}",
			new:  "type id[T any] int;type a struct{X int};type b struct{X int};func F(int)b{panic(0)};func G()(id[int],a){panic(0)}",
			want: []string{"breaking type.changed F: changed from func(id[int]) a to func(int) b", "breaking type.changed G: changed from func() (id[int], a) to func() (id[int], a), which now names a different type"},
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
	for _, tc := range []struct{ name, source, client, want string }{
		{"recursive", "type R[A any] struct{};func(R[A])Next[T any]()R[T]{panic(0)};func(R[A])Get[T any]()id[T]{return 0}",
			"api.R[bool]{}.Next[string]().Get[int]()", "breaking"},
		{"receiver", "type R[T any] struct{};func(R[T])Get[U any]()id[T]{return 0}",
			"api.R[int]{}.Get[string]()", "breaking"},
		{"dependent method", "type R[T any] struct{};func(R[T])Get[U ~[]T]()id[T]{return 0}",
			"api.R[int]{}.Get[[]int]()", "breaking"},
		{"restricted receiver", "type R[T ~string] struct{};func(R[T])Get[U any]()id[T]{return 0}", "1", "none"},
		{"second path", "type R struct{};type r[T any] struct{};func(R)A[T ~string]()r[T]{panic(0)};func(R)B[T any]()r[T]{panic(0)};func(r[T])Get[U any]()id[T]{return 0}",
			"api.R{}.B[int]().Get[bool]()", "breaking"},
		{"shared method", "type R struct{};type r[T any] struct{};type q[T any] struct{};func(R)A[T ~string]()r[T]{panic(0)};func(R)B[T any]()r[T]{panic(0)};func(r[T])Next[U any]()q[T]{panic(0)};func(q[T])Get[U any]()id[T]{return 0}",
			"api.R{}.B[int]().Next[bool]().Get[bool]()", "breaking"},
		{"method reads a private field", "type R struct{};func(R)Read[T any](struct{v T})T{panic(0)};type S struct{v id[int]};func New()S{panic(0)}",
			"api.R{}.Read(api.New())", "unknown"},
		// Each Next nests the argument once more, without end.
		{"growing argument", "type R[A any] struct{};func(R[A])Next[T ~[]A]()R[T]{panic(0)};func(R[A])Get[T any]()id[T]{return 0}",
			"api.R[int]{}.Next[[]int]().Get[int]()", "breaking"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "type id[T any] int;" + tc.source + ";func F"
			before := checkVersion(t, "go1.27", src+"(id[int]){}", nil)
			after := checkVersion(t, "go1.27", src+"(int){}", nil)
			client := "func f(){api.F(" + tc.client + ")}"
			if err := checkConsumer(before, client); err != nil {
				t.Fatal(err)
			}
			if err := checkConsumer(after, client); (err != nil) != (tc.want != "none") {
				t.Fatalf("client after change: %v", err)
			}
			if events := Changes(before, after, Modules{}); classification(events) != tc.want ||
				(tc.want != "none" && (len(events) != 1 || events[0].Symbol != "F")) {
				t.Errorf("want %s, got %+v", tc.want, events)
			}
		})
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

func TestUncomparedPrivateReplacement(t *testing.T) {
	const pre = `import "iter";type id[T any] int;func All()iter.Seq[holder]{return nil};`
	for _, tc := range []struct{ name, decl string }{
		{"underlying", "type holder []%s"},
		{"field", "type holder struct{V %s}"},
		{"method", "type holder struct{};func(holder)M(%s){}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, test := range []struct{ other, replacement, want string }{
				{"", "int", "none"},
				{"", "string", "breaking"},
				{"func A[T any,U interface{M()}]()id[T]{return 0};", "int", "unknown"},
				{"func A[T any]()id[T]{return 0};", "int", "breaking"},
			} {
				old := checkAPI(t, pre+test.other+fmt.Sprintf(tc.decl, "id[int]"))
				current := checkAPI(t, pre+test.other+fmt.Sprintf(tc.decl, test.replacement))
				if events := Changes(old, current, Modules{}); classification(events) != test.want {
					t.Errorf("%s: want %s, got %+v", test.other, test.want, events)
				}
			}
		})
	}
}

// Another package can let callers take a type apart, even if it doesn't know
// the package that replaced a part of it.
func TestReplacedTypeInForeignStruct(t *testing.T) {
	for _, tc := range []struct{ name, dep, api, client, want string }{
		{"alias of a private type", "type hidden[T any] struct{V T};type Public[T any]=hidden[T]", "func A[T any]()dep.Public[id[T]]{panic(0)};",
			"func f(){api.F(api.A[int]().V)}", "breaking"},
		{"function for a private field", "type open[T any]=struct{x T};type Closed[T any] open[T];func Unwrap[T any](open[T])T{panic(0)}", "type S dep.Closed[id[int]];var V S;",
			`import "example.com/api/dep";func f(){api.F(dep.Unwrap(api.V))}`, "unknown"},
		{"function for another package's private field", "func Unwrap[T any](struct{v T})T{panic(0)}", "type box[T any] struct{v T};func A()box[id[int]]{panic(0)};var V=dep.Unwrap[int];",
			"func f(){api.F(1)}", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(declaration string) *types.Package {
				return checkSnapshot(t, `import "example.com/api/dep";type id[T any] int;`+tc.api+declaration, map[string]string{"dep": tc.dep})
			}
			old, current := check("func F(id[int]){}"), check("func F(int){}")
			if err := checkConsumer(old, tc.client); err != nil {
				t.Fatal(err)
			}
			if err := checkConsumer(current, tc.client); (err != nil) != (tc.want != "none") {
				t.Fatalf("client after change: %v", err)
			}
			modules := Modules{Importable: [][2]*types.Package{{old, current}, {old.Imports()[0], current.Imports()[0]}}}
			if events := Changes(old, current, modules); classification(events) != tc.want {
				t.Errorf("want %s, got %+v", tc.want, events)
			}
		})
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
