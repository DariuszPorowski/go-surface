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

func only(pkg *types.Package, name string) Exposure {
	return Expose([]*types.Package{pkg}, func(object types.Object) bool { return object.Name() == name })
}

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
		"private instance becomes an alias": {
			old:  "type id[T any] int;func A[T,U any]()id[T]{return 0};func F(id[int]){}",
			new:  "type next[T any] int;type id[T any]=next[T];func A[T,U any]()id[T]{return 0};func F(int){}",
			want: []string{"breaking type.changed F: changed from func(id[int]) to func(int)"},
		},
		"private argument before an explicit one": {
			old: "type id[T any] int;type hidden int;func A[T,U any]()id[T]{return 0};func F(id[hidden]){}",
			new: "type id[T any] int;type hidden int;func A[T,U any]()id[T]{return 0};func F(int){}",
		},
		"private argument before one that a parameter ignores": {
			old:  "type id[T any] int;type hidden int;type C[U any] interface{};func A[T,U any](interface{C[U]})id[T]{return 0};func F(id[hidden]){}",
			new:  "type id[T any] int;type hidden int;type C[U any] interface{};func A[T,U any](interface{C[U]})id[T]{return 0};func F(int){}",
			want: []string{"unknown type.changed F: changed from func(id[hidden]) to func(int); could not determine whether callers can still obtain the old type"},
		},
		"private argument of an instance in a field": {
			old:  "type id[T any] int;type hidden int;type node[T any] struct{V id[T]};func A[T any]()node[T]{panic(0)};func F(id[hidden]){}",
			new:  "type id[T any] int;type hidden int;type node[T any] struct{V id[T]};func A[T any]()node[T]{panic(0)};func F(int){}",
			want: []string{"unknown type.changed F: changed from func(id[hidden]) to func(int); could not determine whether callers can still obtain the old type"},
		},
		"private argument that a constraint determines only for us": {
			old:  "type id[T any] int;type hidden int;func A[S interface{~[]E|~map[string]E},E any]()id[S]{return 0};func F(id[[]hidden]){}",
			new:  "type id[T any] int;type hidden int;func A[S interface{~[]E|~map[string]E},E any]()id[S]{return 0};func F(int){}",
			want: []string{"unknown type.changed F: changed from func(id[[]hidden]) to func(int); could not determine whether callers can still obtain the old type"},
		},
		"extra argument from an internal package": {
			old:        `import "example.com/api/internal/x";type id[T any] int;func A[T any,U interface{x.X}]()id[T]{return 0};func F(id[int]){}`,
			new:        `import "example.com/api/internal/x";type id[T any] int;func A[T any,U interface{x.X}]()id[T]{return 0};func F(int){}`,
			oldSupport: map[string]string{"internal/x": "package x;type X int"}, newSupport: map[string]string{"internal/x": "package x;type X int"},
			want: []string{"breaking type.changed F: changed from func(id[int]) to func(int)"},
		},
		"unobtainable instance beside an imported one": {
			old: `import "example.com/api/box";type k[T any] int;func F(k[int],box.B[int]){}`, oldSupport: map[string]string{"box": "type B[T any] struct{V T}"},
			new: `import "example.com/api/box";type k[T any] int;func F(int,box.B[string]){}`, newSupport: map[string]string{"box": "type B[T any] struct{V T}"},
			want: []string{"breaking type.changed F: changed from func(k[int], example.com/api/box.B[int]) to func(int, example.com/api/box.B[string])"},
		},
		"private value that nothing supplies": {
			old:  "type id[T any] int;type hidden int;type node[T any] struct{V id[T]};func Take(hidden){};func A[T,U any](T,U)node[T]{panic(0)};func F(id[hidden]){}",
			new:  "type id[T any] int;type hidden int;type node[T any] struct{V id[T]};func Take(hidden){};func A[T,U any](T,U)node[T]{panic(0)};func F(int){}",
			want: []string{"unknown type.changed F: changed from func(id[hidden]) to func(int); could not determine whether callers can still obtain the old type"},
		},
		"inferred argument that adapts to the change": {
			old: "type id[T any] int;type box[T any] int;func A[T any]()box[T]{return 0};func F(box[id[int]]){}",
			new: "type id[T any] int;type box[T any] int;func A[T any]()box[T]{return 0};func F(box[int]){}",
		},
		"accessor of a pair after a swap": {
			old:  "type id[T any] int;type pair[K,V any] struct{k K;v V};func Swap[K,V any](pair[K,V])pair[V,K]{panic(0)};func Second[K,V any](pair[K,V])V{panic(0)};func A[T any]()pair[id[T],string]{panic(0)};func F(id[int]){}",
			new:  "type id[T any] int;type pair[K,V any] struct{k K;v V};func Swap[K,V any](pair[K,V])pair[V,K]{panic(0)};func Second[K,V any](pair[K,V])V{panic(0)};func A[T any]()pair[id[T],string]{panic(0)};func F(int){}",
			want: []string{"unknown type.changed F: changed from func(id[int]) to func(int); could not determine whether callers can still obtain the old type"},
		},
		"accessor that doesn't accept the argument": {
			old: "type id[T any] int;type box[T any] struct{v T};func Open[T ~string](box[T])T{panic(0)};func A[T any]()id[T]{return 0};func F(box[id[int]]){}",
			new: "type id[T any] int;type box[T any] struct{v T};func Open[T ~string](box[T])T{panic(0)};func A[T any]()id[T]{return 0};func F(box[int]){}",
		},
		"unreachable argument of a repeated type": {
			old: "import \"iter\";type id[T any] int;type pair[K,V any] struct{k K;V V};func A[T any]()id[T]{return 0};func F()iter.Seq[pair[id[int],id[int]]]{return nil}",
			new: "import \"iter\";type id[T any] int;type pair[K,V any] struct{k K;V V};func A[T any]()id[T]{return 0};func F()iter.Seq[pair[int,id[int]]]{return nil}",
		},
		"reachable argument of a repeated type": {
			old:  "import \"iter\";type id[T any] int;type pair[K,V any] struct{k K;V V};func A[T any]()id[T]{return 0};func F()iter.Seq[pair[id[int],id[int]]]{return nil}",
			new:  "import \"iter\";type id[T any] int;type pair[K,V any] struct{k K;V V};func A[T any]()id[T]{return 0};func F()iter.Seq[pair[id[int],int]]{return nil}",
			want: []string{"breaking type.changed F: changed from func() iter.Seq[pair[id[int], id[int]]] to func() iter.Seq[pair[id[int], int]]"},
		},
		"one unobtainable type with two replacements": {
			old: "import \"iter\";type id[T any] int;type pair[K,V any] struct{k K;v V};func F()iter.Seq[pair[id[int],id[string]]]{return nil};func G()iter.Seq[pair[id[int],id[string]]]{return nil}",
			new: "import \"iter\";type id[T any] int;type pair[K,V any] struct{k K;v V};func F()iter.Seq[pair[int,id[string]]]{return nil};func G()iter.Seq[pair[id[int],int]]{return nil}",
			want: []string{"breaking type.changed F: changed from func() iter.Seq[pair[id[int], id[string]]] to func() iter.Seq[pair[int, id[string]]]",
				"breaking type.changed G: changed from func() iter.Seq[pair[id[int], id[string]]] to func() iter.Seq[pair[id[int], int]]"},
		},
		"one unobtainable type with the same replacement": {
			old: "import \"iter\";type id[T any] int;type pair[K,V any] struct{k K;v V};func F()iter.Seq[pair[id[int],id[string]]]{return nil};func G()iter.Seq[pair[id[int],id[string]]]{return nil}",
			new: "import \"iter\";type id[T any] int;type pair[K,V any] struct{k K;v V};func F()iter.Seq[pair[int,id[string]]]{return nil};func G()iter.Seq[pair[int,id[string]]]{return nil}",
		},
		"private method that no generic interface has": {
			old: "type id[T any] int;type Sealed[T any] interface{seal(T)};func(id[T])seal(){};func F()id[int]{return 0}",
			new: "type id[T any] int;type Sealed[T any] interface{seal(T)};func(id[T])seal(){};func F()int{return 0}",
		},
		"private method that no interface has": {
			old: "type id[T any] int;type Sealed interface{seal()};func(id[T])seal(T){};func F()id[int]{return 0}",
			new: "type id[T any] int;type Sealed interface{seal()};func(id[T])seal(T){};func F()int{return 0}",
		},
		"unreachable argument beside a nested one": {
			old: "import \"iter\";type id[T any] int;type cell[T any] struct{v T};type pair[K,V any] struct{k K;C cell[V]};func A[T any]()id[T]{return 0};func B[T any]()cell[id[T]]{panic(0)};func F()iter.Seq[pair[id[int],id[int]]]{return nil}",
			new: "import \"iter\";type id[T any] int;type cell[T any] struct{v T};type pair[K,V any] struct{k K;C cell[V]};func A[T any]()id[T]{return 0};func B[T any]()cell[id[T]]{panic(0)};func F()iter.Seq[pair[int,id[int]]]{return nil}",
		},
		"private value from a function with an empty constraint": {
			old:  "type id[T any] int;type hidden int;func Get[U interface{~int;~string}]()hidden{return 0};type node[T any] struct{V id[T]};func A[T any](T)node[T]{panic(0)};func F(id[hidden]){}",
			new:  "type id[T any] int;type hidden int;func Get[U interface{~int;~string}]()hidden{return 0};type node[T any] struct{V id[T]};func A[T any](T)node[T]{panic(0)};func F(int){}",
			want: []string{"breaking type.changed F: changed from func(id[hidden]) to func(int)"},
		},
		"private value from a type with an empty constraint": {
			old:  "type id[T any] int;type hidden int;type Get[U interface{~int;~string}] struct{H hidden};type node[T any] struct{V id[T]};func A[T any](T)node[T]{panic(0)};func F(id[hidden]){}",
			new:  "type id[T any] int;type hidden int;type Get[U interface{~int;~string}] struct{H hidden};type node[T any] struct{V id[T]};func A[T any](T)node[T]{panic(0)};func F(int){}",
			want: []string{"breaking type.changed F: changed from func(id[hidden]) to func(int)"},
		},
		"aliases whose constraints lead to larger types": {
			old:  "type id[T any] int;type hidden int;type wrap[T any] int;type Public=wrap[hidden];type Rows[T any,X ~[][]T]=[]T;type Wraps[T any,X ~[]wrap[[]T]]=wrap[T];func A[T,U any]()id[T]{return 0};func F(id[[]wrap[hidden]]){}",
			new:  "type id[T any] int;type hidden int;type wrap[T any] int;type Public=wrap[hidden];type Rows[T any,X ~[][]T]=[]T;type Wraps[T any,X ~[]wrap[[]T]]=wrap[T];func A[T,U any]()id[T]{return 0};func F(int){}",
			want: []string{"breaking type.changed F: changed from func(id[[]wrap[hidden]]) to func(int)"},
		},
		"aliases whose constraints lead back to them": {
			old:  "type id[T any] int;type Number[T any]=int;type Rows[T any,X ~[][]T]=[]T;func A[T,U any]()id[T]{return 0};func F(id[int]){}",
			new:  "type id[T any] int;type Number[T any]=int;type Rows[T any,X ~[][]T]=[]T;func A[T,U any]()id[T]{return 0};func F(int){}",
			want: []string{"breaking type.changed F: changed from func(id[int]) to func(int)"},
		},
		"accessor that needs a comparable argument": {
			old:  "type id[T any] int;type box[T any] struct{v T};func Open[T comparable](box[T])T{panic(0)};func A[T,U any]()box[[]id[T]]{panic(0)};func F(id[int]){}",
			new:  "type id[T any] int;type box[T any] struct{v T};func Open[T comparable](box[T])T{panic(0)};func A[T,U any]()box[[]id[T]]{panic(0)};func F(int){}",
			want: []string{"unknown type.changed F: changed from func(id[int]) to func(int); could not determine whether callers can still obtain the old type"},
		},
		"accessor with an argument that Go can't infer": {
			old: "type id[T any] int;type cell[T any] struct{v T};type box[T any] struct{C cell[T]};func Open[T,U any](box[T])T{panic(0)};func A[T any]()id[T]{return 0};func F(cell[id[int]]){}",
			new: "type id[T any] int;type cell[T any] struct{v T};type box[T any] struct{C cell[T]};func Open[T,U any](box[T])T{panic(0)};func A[T any]()id[T]{return 0};func F(cell[int]){}",
		},
		"holder of a private argument that nothing supplies": {
			old:  "type id[T any] int;type hidden int;type box[T any] struct{v T};type Holder[T any] struct{B box[T]};func A[U,T any](U)id[T]{return 0};func F(box[id[hidden]]){}",
			new:  "type id[T any] int;type hidden int;type box[T any] struct{v T};type Holder[T any] struct{B box[T]};func A[U,T any](U)id[T]{return 0};func F(box[int]){}",
			want: []string{"unknown type.changed F: changed from func(box[id[hidden]]) to func(box[int]); could not determine whether callers can still obtain the old type"},
		},
		"holder of a private instance that nothing supplies": {
			old:  "type id[T any] int;type cell[T any] int;type box[T any] struct{v T};type Holder[T any] struct{B box[T]};func A[U,T any](U)id[T]{return 0};func F(box[id[cell[int]]]){}",
			new:  "type id[T any] int;type cell[T any] int;type box[T any] struct{v T};type Holder[T any] struct{B box[T]};func A[U,T any](U)id[T]{return 0};func F(box[int]){}",
			want: []string{"unknown type.changed F: changed from func(box[id[cell[int]]]) to func(box[int]); could not determine whether callers can still obtain the old type"},
		},
		"holder of a wrapper that nothing else supplies": {
			old:  "type id[T any] int;type pair[K,V any] struct{k K;v V};type box[T any] struct{P pair[T,string]};type Holder[T any] struct{P pair[T,string]};func A[T any]()id[T]{return 0};func F(box[box[id[int]]]){}",
			new:  "type id[T any] int;type pair[K,V any] struct{k K;v V};type box[T any] struct{P pair[T,string]};type Holder[T any] struct{P pair[T,string]};func A[T any]()id[T]{return 0};func F(box[box[int]]){}",
			want: []string{"unknown type.changed F: changed from func(box[box[id[int]]]) to func(box[box[int]]); could not determine whether callers can still obtain the old type"},
		},
		"holder of a private argument": {
			old:  "type id[T any] int;type hidden int;var H hidden;type box[T any] struct{v T};type Holder[T any] struct{B box[T]};func A[T any](T)id[T]{return 0};func F(box[id[hidden]]){}",
			new:  "type id[T any] int;type hidden int;var H hidden;type box[T any] struct{v T};type Holder[T any] struct{B box[T]};func A[T any](T)id[T]{return 0};func F(box[int]){}",
			want: []string{"breaking type.changed F: changed from func(box[id[hidden]]) to func(box[int])"},
		},
		"result behind an accessor that Go can't infer": {
			old: "type id[T any] int;type box[T any] struct{v T};func Open[T,U any](box[T])T{panic(0)};func A[T,U any]()box[id[T]]{panic(0)};func F(id[int]){}",
			new: "type id[T any] int;type box[T any] struct{v T};func Open[T,U any](box[T])T{panic(0)};func A[T,U any]()box[id[T]]{panic(0)};func F(int){}",
		},
		"result behind an accessor": {
			old:  "type id[T any] int;type box[T any] struct{v T};func Open[U,T any](box[T])T{panic(0)};func A[T,U any]()box[id[T]]{panic(0)};func F(id[int]){}",
			new:  "type id[T any] int;type box[T any] struct{v T};func Open[U,T any](box[T])T{panic(0)};func A[T,U any]()box[id[T]]{panic(0)};func F(int){}",
			want: []string{"breaking type.changed F: changed from func(id[int]) to func(int)"},
		},
		"accessor with an argument that Go infers from another": {
			old:  "type id[T any] int;type box[T any] struct{v T};func Open[S ~[]E,E any](box[S])S{panic(0)};func A[T any]()[]id[T]{return nil};func F(box[[]id[int]]){}",
			new:  "type id[T any] int;type box[T any] struct{v T};func Open[S ~[]E,E any](box[S])S{panic(0)};func A[T any]()[]id[T]{return nil};func F(box[[]int]){}",
			want: []string{"breaking type.changed F: changed from func(box[[]id[int]]) to func(box[[]int])"},
		},
		"instance within the result of a constructor": {
			old:  "type id[T any] int;type pair[K,V any] struct{k K;v V};type box[T any] struct{P pair[T,string]};func Make[T any](T)box[T]{panic(0)};func A[T any]()pair[id[T],string]{panic(0)};func F()id[int]{return 0}",
			new:  "type id[T any] int;type pair[K,V any] struct{k K;v V};type box[T any] struct{P pair[T,string]};func Make[T any](T)box[T]{panic(0)};func A[T any]()pair[id[T],string]{panic(0)};func F()int{return 0}",
			want: []string{"breaking type.changed F: changed from func() id[int] to func() int"},
		},
		"accessor of a wrapper that might not fit": {
			old:  "type id[T any] int;type box[T any] struct{v T};func Open[T ~string](box[T])T{panic(0)};func A[T any]()box[id[T]]{panic(0)};func F(id[int]){}",
			new:  "type id[T any] int;type box[T any] struct{v T};func Open[T ~string](box[T])T{panic(0)};func A[T any]()box[id[T]]{panic(0)};func F(int){}",
			want: []string{"unknown type.changed F: changed from func(id[int]) to func(int); could not determine whether callers can still obtain the old type"},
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

// Clients can only use a dependency's declarations if they can import it or the
// selected API passes them on.
func TestProducersOfDependencies(t *testing.T) {
	const (
		source   = "package x;type id[T any] int;type X int;type T struct{};func(T)M(%s){};"
		function = "func A[P,Q any]()id[P]{return 0};"
		box      = "type Box[P any] struct{V id[P]};func New[P any]()Box[P]{panic(0)};"
		opaque   = "type box[P any] struct{v P};func(T)Make()box[id[int]]{panic(0)};"
		open     = "func Open[P any](box[P])P{panic(0)};"
	)
	for _, tc := range []struct{ root, directory, api, x, want string }{
		{"example.com/api", "x", "", function, "breaking"},
		{"example.com/api", "internal/x", "", function, "none"},
		{"example.com/api", "internal/x", "func New[P any]()x.Box[P]{return x.New[P]()}", box, "unknown"},
		{"example.com/api", "internal/x", "type Box[P any]=x.Box[P]", box, "unknown"},
		{"example.com/api", "internal/x", "", opaque + open, "none"},
		{"example.com/api", "internal/x", "", opaque + "type Box[P any]=box[P]", "none"},
		{"example.com/api", "x", "", opaque + open, "breaking"},
		// Clients that can import one internal package can import its siblings.
		{"example.com/api/internal/front", "internal/x", "", function, "breaking"},
		{"example.com/api/internal/front", "sub/internal/x", "", function, "none"},
	} {
		side := func(parameter string) (*types.Package, Exposure) {
			api := checkSnapshot(t, `import "example.com/api/`+tc.directory+`";func Get()x.T{return x.T{}};`+tc.api, map[string]string{tc.directory: fmt.Sprintf(source, parameter) + tc.x})
			return api.Imports()[0], Expose([]*types.Package{api}, nil)
		}
		old, oldExposure := side("id[int]")
		new, newExposure := side("int")
		if got := classification(DependencyChanges(old, new, []string{tc.root}, oldExposure, newExposure, Modules{})); got != tc.want {
			t.Errorf("%s from %s with %q: got %s, want %s", tc.directory, tc.root, tc.api, got, tc.want)
		}
	}
}

func TestDependencyInterfaceUses(t *testing.T) {
	const x = `package x;type id[T any] int;func(id[T])seal(){};type Sealed interface{seal()};type X struct{};func(X)Next()%s{return 0}`
	for _, tc := range []struct{ use, want string }{
		{"", "none"},
		{"func Use(x.Sealed){}", "breaking"},
		{"func Use[T x.Sealed](T){}", "breaking"},
	} {
		side := func(result string) (*types.Package, Exposure) {
			api := checkSnapshot(t, `import "example.com/api/internal/x";func Get()x.X{return x.X{}};`+tc.use,
				map[string]string{"internal/x": fmt.Sprintf(x, result)})
			return api.Imports()[0], Expose([]*types.Package{api}, nil)
		}
		old, before := side("id[int]")
		new, after := side("int")
		events := DependencyChanges(old, new, []string{"example.com/api"}, before, after, Modules{})
		changed := slices.ContainsFunc(events, func(e Event) bool {
			return e.RuleID == "type.changed" && e.Symbol == "X" && e.Member == "Next" && e.Compatibility == Breaking
		})
		if classification(events) != tc.want || changed != (tc.want == "breaking") {
			t.Errorf("%q: got %+v, want %s", tc.use, events, tc.want)
		}
	}
}

func TestGenericMethodPaths(t *testing.T) {
	if !slices.Contains(build.Default.ReleaseTags, "go1.27") {
		t.Skip("methods can have type parameters since Go 1.27")
	}
	const depth = maxExpansions + 1
	wrapped := strings.Repeat("B[", depth) + "late[U]" + strings.Repeat("]", depth)
	producer := `type id[T any] int;type late[T any] struct{ID id[T]};type B[T any] struct{V T};type S struct{};func(S)A[U any]()` + wrapped + `{panic(0)};`
	const method = `import "iter";type box[T any] int;func(box[T])M[U ~[]T](){};`
	for _, tc := range []struct{ old, new, client string }{
		{producer + `func F(id[int]){}`, producer + `func F(int){}`,
			`func f(){api.F(api.S{}.A[int]()` + strings.Repeat(".V", depth) + `.ID)}`},
		{method + `func F()iter.Seq[box[int]]{return nil}`, method + `func F()iter.Seq[box[string]]{return nil}`,
			`func f(){for x:=range api.F(){x.M[[]int]()}}`},
	} {
		old, new := checkVersion(t, "go1.27", tc.old, nil), checkVersion(t, "go1.27", tc.new, nil)
		if err := checkClient("go1.27", old, tc.client); err != nil {
			t.Fatal(err)
		}
		if checkClient("go1.27", new, tc.client) == nil {
			t.Fatal("new client still compiles")
		}
		if got := ChangesSelected(old, new, only(old, "F"), only(new, "F"), Modules{}); classification(got) != "breaking" {
			t.Errorf("missed generic method use: %+v", got)
		}
	}
	old := checkVersion(t, "go1.27", producer, nil)
	new := checkVersion(t, "go1.27", strings.Replace(producer, "ID id[T]", "ID string", 1), nil)
	if events := Changes(old, new, Modules{}); !slices.ContainsFunc(events, func(e Event) bool {
		return e.Symbol == "late" && e.Member == "ID" && e.Compatibility == Breaking
	}) {
		t.Errorf("missed a field below the method expansion limit: %+v", events)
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
		{"type id[T any] int;type T struct{};func(T)M[P,Q any]()id[P]{return 0};func F(id[int]){}", "type id[T any] int;type T struct{};func(T)M[P,Q any]()id[P]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		{"type id[T any] int;type T struct{};func F(id[int]){}", "type id[T any] int;type T struct{};func(T)M[P,Q any]()id[P]{return 0};func F(int){}", "compatible method.added T.M: added"},
		{"type id[T any] int;type t struct{};func New()t{return t{}};func(t)M[P,Q any]()id[P]{return 0};func F(id[int]){}", "type id[T any] int;type u struct{};func New()u{return u{}};func(u)M[P,Q any]()id[P]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		// Only the type that One returns had M before.
		{"type id[T any] int;type a struct{};type b struct{};func One()a{return a{}};func Two()b{return b{}};func(a)M[P,Q any]()id[P]{return 0};func F(id[int]){}",
			"type id[T any] int;type a struct{};type b struct{};func One()a{return a{}};func Two()b{return b{}};func(a)M[P,Q any]()int{return 0};func(b)M[P,Q any]()id[P]{return 0};func F(int){}",
			"compatible method.added b.M: added"},
		{"type id[T any] int;type a struct{};func One()a{return a{}};func(a)M[P,Q any]()id[P]{return 0};func F(id[int]){}",
			"type id[T any] int;type c struct{};type b struct{};func One()c{return c{}};func Two()b{return b{}};func(c)M[P,Q any]()int{return 0};func(b)M[P,Q any]()id[P]{return 0};func F(int){}",
			"compatible declaration.added Two: added"},
		// The same selector finds the method, whatever its receiver is called now.
		{"type id[T any] int;type T struct{};func(T)M[P,Q any]()id[P]{return 0};func F(id[int]){}", "type id[T any] int;type U struct{};type T=U;func(U)M[P,Q any]()id[P]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)\ncompatible declaration.added U: added"},
		{"type id[T any] int;type a struct{};type T struct{a};func(a)M[P,Q any]()id[P]{return 0};func F(id[int]){}", "type id[T any] int;type b struct{};type T struct{b};func(b)M[P,Q any]()id[P]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		{"type id[T any] int;type a struct{};var V struct{a};func(a)M[P,Q any]()id[P]{return 0};func F(id[int]){}", "type id[T any] int;type b struct{};var V struct{b};func(b)M[P,Q any]()id[P]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		{"type id[T any] int;type T struct{};func(T)M[P,Q any]()id[P]{return 0};func F(id[int]){}", "type id[T any] int;type T struct{b};type b struct{};func(b)M[P,Q any]()id[P]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		{"type id[T any] int;type G[R any] struct{};func(G[R])M[P any]()id[R]{return 0};func F(id[int]){}", "type id[T any] int;type G[R any] struct{};func(G[R])M[P any]()id[R]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		// Each method of a builder replaces one of many type parameters.
		{"type id[T any] int;type B[T0,T1,T2,T3,T4,T5,T6,T7,T8 any] struct{};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With0[U any]()B[U,T1,T2,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With1[U any]()B[T0,U,T2,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With2[U any]()B[T0,T1,U,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With3[U any]()B[T0,T1,T2,U,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With4[U any]()B[T0,T1,T2,T3,U,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With5[U any]()B[T0,T1,T2,T3,T4,U,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With6[U any]()B[T0,T1,T2,T3,T4,T5,U,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With7[U any]()B[T0,T1,T2,T3,T4,T5,T6,U,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With8[U any]()B[T0,T1,T2,T3,T4,T5,T6,T7,U]{panic(0)};func A[P,Q any]()id[P]{return 0};func F(id[int]){}", "type id[T any] int;type B[T0,T1,T2,T3,T4,T5,T6,T7,T8 any] struct{};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With0[U any]()B[U,T1,T2,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With1[U any]()B[T0,U,T2,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With2[U any]()B[T0,T1,U,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With3[U any]()B[T0,T1,T2,U,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With4[U any]()B[T0,T1,T2,T3,U,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With5[U any]()B[T0,T1,T2,T3,T4,U,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With6[U any]()B[T0,T1,T2,T3,T4,T5,U,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With7[U any]()B[T0,T1,T2,T3,T4,T5,T6,U,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With8[U any]()B[T0,T1,T2,T3,T4,T5,T6,T7,U]{panic(0)};func A[P,Q any]()id[P]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		// The limit for one builder doesn't hide a type that it leads to.
		{"type inner struct{V int};type late[T any] struct{I inner};type B[T0,T1,T2,T3,T4,T5,T6,T7,T8 any] struct{};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With0[U any]()B[U,T1,T2,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With1[U any]()B[T0,U,T2,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With2[U any]()B[T0,T1,U,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With3[U any]()B[T0,T1,T2,U,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With4[U any]()B[T0,T1,T2,T3,U,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With5[U any]()B[T0,T1,T2,T3,T4,U,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With6[U any]()B[T0,T1,T2,T3,T4,T5,U,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With7[U any]()B[T0,T1,T2,T3,T4,T5,T6,U,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With8[U any]()B[T0,T1,T2,T3,T4,T5,T6,T7,U]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])Zero[U any]()late[U]{panic(0)}", "type inner struct{V string};type late[T any] struct{I inner};type B[T0,T1,T2,T3,T4,T5,T6,T7,T8 any] struct{};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With0[U any]()B[U,T1,T2,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With1[U any]()B[T0,U,T2,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With2[U any]()B[T0,T1,U,T3,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With3[U any]()B[T0,T1,T2,U,T4,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With4[U any]()B[T0,T1,T2,T3,U,T5,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With5[U any]()B[T0,T1,T2,T3,T4,U,T6,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With6[U any]()B[T0,T1,T2,T3,T4,T5,U,T7,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With7[U any]()B[T0,T1,T2,T3,T4,T5,T6,U,T8]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])With8[U any]()B[T0,T1,T2,T3,T4,T5,T6,T7,U]{panic(0)};func(B[T0,T1,T2,T3,T4,T5,T6,T7,T8])Zero[U any]()late[U]{panic(0)}",
			"breaking type.changed inner.V: changed from int to string"},
		// A caller's own parameter can satisfy the method or receiver constraint.
		{"type id[T any] int;type G[T any] struct{};func(G[T])M[U interface{~int;~string}]()id[T]{panic(0)};func F(id[int]){}", "type id[T any] int;type G[T any] struct{};func(G[T])M[U interface{~int;~string}]()id[T]{panic(0)};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		{"type id[T any] int;type G[R interface{~int;~string}] struct{};func(G[R])M[P any]()id[P]{panic(0)};func F(id[int]){}", "type id[T any] int;type G[R interface{~int;~string}] struct{};func(G[R])M[P any]()id[P]{panic(0)};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		{"type id[T any] int;type G[T any] struct{};func(G[T])M[U ~string]()id[T]{panic(0)};func F(id[int]){}", "type id[T any] int;type G[T any] struct{};func(G[T])M[U ~string]()id[T]{panic(0)};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		{"type id[T any] int;type G[R ~string] struct{};func(G[R])M[P any]()id[P]{panic(0)};func F(id[int]){}", "type id[T any] int;type G[R ~string] struct{};func(G[R])M[P any]()id[P]{panic(0)};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		{"type id[T any] int;type G[R any] struct{};func(G[R])M[P ~[]R]()id[R]{panic(0)};func F(id[int]){}", "type id[T any] int;type G[R any] struct{};func(G[R])M[P ~[]R]()id[R]{panic(0)};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		// Both results print as box[T], but only B[int]().X supplies id[int].
		{"type id[T any] int;type box[T any] struct{X id[T]};type S struct{};func(S)A[T ~string]()box[T]{panic(0)};func(S)B[T any]()box[T]{panic(0)};func F(id[int]){}",
			"type id[T any] int;type box[T any] struct{X id[T]};type S struct{};func(S)A[T ~string]()box[T]{panic(0)};func(S)B[T any]()box[T]{panic(0)};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
		// Map leads from List[T] to List[U], whose Map leads to another List[U].
		{"type id[T any] int;type List[T any] struct{Items []T};func(List[T])Map[U any](func(T)U)List[U]{panic(0)};func A[P,Q any]()id[P]{return 0};func F(id[int]){}", "type id[T any] int;type List[T any] struct{Items []T};func(List[T])Map[U any](func(T)U)List[U]{panic(0)};func A[P,Q any]()id[P]{return 0};func F(int){}",
			"breaking type.changed F: changed from func(id[int]) to func(int)"},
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
