package compat

import (
	"go/token"
	"go/types"
	"maps"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/tools/go/types/typeutil"
)

// Callers can hold an id[int] even if they can't name id. When F(id[int])
// changes to F(int), they notice only if the new version still has an id[int]
// for them elsewhere. Two searches look for one, and err on opposite sides:
//
//   - possible follows the exported names that both versions have. Where it
//     can't tell, it assumes that callers succeed, so only its "no" is certain.
//   - certain fills in type arguments that callers can write, and compares what
//     the same code gives them in both versions. Only its "yes" is certain.
//
// If the first says yes and the second no, the change is unknown.

// The searches give up beyond these limits. A generic method can nest type
// arguments without end, as in func (R[A]) Next[T ~[]A]() R[T].
const (
	maxUses         = 1 << 18
	maxPairs        = 1 << 20 // Of parts of a type that changed.
	maxTypeText     = 1 << 12
	maxGenericCalls = 3 // In a chain such as F[int]().Next[[]int]().
)

// use is an expression that callers can write against both versions, such as
// A[int]().V, with the type that it has in each.
type use struct{ old, new types.Type }

func (u use) is(v use) bool {
	return types.Identical(u.old, v.old) && types.Identical(u.new, v.new)
}

// useSet finds a use without comparing it to all the others.
type useSet struct{ uses typeutil.Map }

// add reports whether u is new to the set.
func (s *useSet) add(u use) bool {
	known, _ := s.uses.At(u.old).([]use)
	if slices.ContainsFunc(known, u.is) {
		return false
	}
	s.uses.Set(u.old, append(known, u))
	return true
}

// reach holds the types that callers might take out of a use in each version.
type reach struct {
	before, after []types.Type
	// Go can infer these arguments from the context. If callers pass A to a
	// function that takes a func() id[int], they needn't write A[int].
	inferred []*types.TypeParam
}

type search struct {
	comparison
	roots      [][2]types.Object // Exported declarations that can refer to the compared package.
	imports    map[*types.Package]bool
	importable map[*types.Package]bool
	// Exported aliases let callers write some private types, such as wrap[int]
	// with type Public[T any] = wrap[T], and define others from them.
	written []types.Type
	defined map[*types.TypeName]bool
	privacy map[types.Type][]types.Type // The results of private.
	// The private names that generic code of the API mentions with a type
	// parameter, such as wrap in func Unwrap[T any](wrap[T]) T, or get in
	// interface{get() T}. Callers can use that code to get at the argument of a
	// wrap[id[int]], or at the result of a method get.
	opened map[string]bool
	// The generic structs in generic code of the API or its callers, and their
	// private fields. Go infers the T of an S[T any] struct{v T} from a
	// struct{v id[int]} that has no name.
	structs map[*types.TypeName]bool
	matched map[string]bool
	// loose is the same search, but acts as if everything was opened.
	loose          *search
	everything     bool
	privateMethods map[types.Type][]*types.Func
	reaches        []reach
	full           bool // There were too many uses to visit them all.
	answers        map[string][]answer
	// The uses that need no type arguments, for all calls of certain.
	plain *gathering
}

type answer struct {
	t   types.Type
	yes bool
}

func newSearch(c comparison) *search {
	c.clientTypes, c.renamed = true, renames(c)
	s := &search{comparison: c, imports: map[*types.Package]bool{}, importable: map[*types.Package]bool{}, defined: map[*types.TypeName]bool{}, privacy: map[types.Type][]types.Type{},
		opened: map[string]bool{}, structs: map[*types.TypeName]bool{}, matched: map[string]bool{}, privateMethods: map[types.Type][]*types.Func{}, answers: map[string][]answer{}}
	for _, pair := range c.modules.Importable {
		s.importable[pair[0]], s.importable[pair[1]] = true, true
	}
	for _, pair := range c.modules.Importable {
		for _, name := range pair[0].Scope().Names() {
			a, b := pair[0].Scope().Lookup(name), pair[1].Scope().Lookup(name)
			if !a.Exported() || b == nil {
				continue
			}
			u := use{symbolic(a), symbolic(b)}
			if alias, ok := a.(*types.TypeName); ok && alias.IsAlias() {
				params, others := declarationParameters(a.Type()), declarationParameters(b.Type())
				pattern := s.comparison
				pattern.arguments = map[*types.TypeParam]types.Type{}
				for i := range min(len(params), len(others)) {
					pattern.arguments[params[i]] = others[i]
				}
				if next, ok := pattern.counterpart(u.old); ok && len(params) == len(others) && types.Identical(next, u.new) {
					s.written = append(s.written, a.Type(), b.Type())
				}
				for _, t := range []types.Type{u.old, u.new} {
					if named, ok := t.(*types.Named); ok {
						s.defined[named.Obj()] = true
					}
				}
			}
			for side, t := range []types.Type{u.old, u.new} {
				s.open(side, t)
				if named, ok := t.(*types.Named); ok {
					for m := range named.Methods() {
						if m.Exported() && m.Signature().TypeParams().Len() > 0 {
							s.open(side, m.Signature())
						}
					}
				}
			}
			if s.refers(1, pair[1]) {
				s.roots = append(s.roots, [2]types.Object{a, b})
			}
		}
	}
	// Taking one type apart can reveal code that takes another one apart.
	for known := -1; known < len(s.opened); {
		known = len(s.opened)
		s.collect()
	}
	return s
}

// open returns the parts of t, the type of a use. It also notes the private
// names that t mentions with a type parameter.
func (s *search) open(side int, t types.Type) []types.Type {
	parts := s.parts(side, t)
	// A func Make[T any]() wrap[T] doesn't take anything apart. T has to appear
	// outside of wrap[T], or belong to a type that callers can write, as in
	// type L[T any] []wrap[T].
	shown := func(p *types.TypeParam) bool {
		sig, ok := t.(*types.Signature)
		return !ok || !slices.Contains(slices.Collect(sig.TypeParams().TypeParams()), p) || slices.Contains(parts, types.Type(p))
	}
	note := func(member types.Object) {
		if !member.Exported() && mentions(member.Type(), shown) {
			s.opened[key(member)] = true
		}
	}
	var generic func(types.Type)
	generic = func(t types.Type) {
		t = types.Unalias(t)
		if _, ok := t.(*types.TypeParam); ok {
			return
		}
		if named, ok := t.(*types.Named); ok && !s.apart(side, named) && mentions(named, shown) {
			s.opened[key(named.Obj())] = true
		}
		for _, part := range components(t) {
			generic(part)
		}
	}
	for _, part := range parts {
		generic(part)
		if named, ok := part.(*types.Named); ok && !s.structs[named.Obj()] && mentions(named, shown) {
			s.structs[named.Obj()] = true
			if x, ok := named.Underlying().(*types.Struct); ok {
				for f := range x.Fields() {
					generic(f.Type())
					s.matched[f.Id()] = s.matched[f.Id()] || (!f.Exported() && mentionsTypeParam(f.Type()))
				}
			}
		}
		if x, ok := part.(*types.Struct); ok {
			for f := range x.Fields() {
				note(f)
			}
		}
		if x, ok := part.Underlying().(*types.Interface); ok {
			for m := range x.Methods() {
				note(m)
			}
		}
	}
	return parts
}

// key identifies a private type, field or method.
func key(obj types.Object) string {
	switch obj.(type) {
	case *types.TypeName:
		return "type " + obj.Id()
	case *types.Func:
		return obj.Id() + "()"
	}
	return obj.Id()
}

// apart reports whether callers can get at the type arguments of t. They can't
// write wrap[T] in generic code of their own.
func (s *search) apart(side int, t *types.Named) bool {
	return s.everything || t.Obj().Pkg() != s.pkg(side) || s.opened[key(t.Obj())] || s.nameable(t)
}

// renames finds the private types that got another name. apidiff accepts that if
// they are still defined alike. If several types qualify, it is unknown.
func renames(c comparison) map[*types.TypeName]*types.TypeName {
	c = c.like()
	private := func(pkg, other *types.Package) []*types.TypeName {
		var found []*types.TypeName
		for _, name := range pkg.Scope().Names() {
			if t, ok := pkg.Scope().Lookup(name).(*types.TypeName); ok && !t.Exported() && !t.IsAlias() && other.Scope().Lookup(name) == nil {
				found = append(found, t)
			}
		}
		return found
	}
	found := map[*types.TypeName]*types.TypeName{}
	added := private(c.new, c.old)
	removed := private(c.old, c.new)
	if len(removed)*len(added) > maxPairs {
		return nil // Too many to compare, so it is unknown as well.
	}
	for _, t := range removed {
		var alike []*types.TypeName
		for _, u := range added {
			if len(declarationParameters(t.Type())) == len(declarationParameters(u.Type())) && c.same(t.Type().Underlying(), u.Type().Underlying()) {
				alike = append(alike, u)
			}
			if len(alike) > 1 {
				break
			}
		}
		if len(alike) == 1 {
			found[t] = alike[0]
		}
	}
	return found
}

// like returns a comparison that accepts what apidiff overlooks. It leaves the
// classification to noticed.
func (c comparison) like() comparison {
	c.missed, c.compared, c.search = new(Compatibility), true, nil
	return c
}

// symbolic returns the type of an object. A generic type gets its own type
// parameters as arguments.
func symbolic(obj types.Object) types.Type {
	decl := relationSide{object: obj, origin: obj.Type()}
	if isTypeName(obj) {
		decl.params = declarationParameters(obj.Type())
	}
	return types.Unalias(decl.symbolic())
}

func isTypeName(obj types.Object) bool {
	_, ok := obj.(*types.TypeName)
	return ok
}

// privateMember returns a field or method that keeps other packages from
// writing a struct or interface, if there is one.
func privateMember(t types.Type) types.Object {
	switch t := t.(type) {
	case *types.Struct:
		for f := range t.Fields() {
			if !f.Exported() {
				return f
			}
		}
	case *types.Interface:
		for m := range t.Methods() {
			if !m.Exported() {
				return m
			}
		}
	}
	return nil
}

func internal(pkg *types.Package) bool {
	return slices.Contains(strings.Split(pkg.Path(), "/"), "internal")
}

func (s *search) pkg(side int) *types.Package {
	return [2]*types.Package{s.old, s.new}[side]
}

// refers reports whether pkg is the compared package or depends on it.
func (s *search) refers(side int, pkg *types.Package) bool {
	known, ok := s.imports[pkg]
	if !ok {
		known = pkg == s.pkg(side) || slices.ContainsFunc(pkg.Imports(), func(pkg *types.Package) bool { return s.refers(side, pkg) })
		s.imports[pkg] = known
	}
	return known
}

// foreign reports whether t has nothing to do with the compared package.
func (s *search) foreign(side int, t *types.Named) bool {
	return t.TypeArgs().Len() == 0 && (t.Obj().Pkg() == nil || !s.refers(side, t.Obj().Pkg()))
}

// replaced classifies the replacement of the private instance old: of id[int] by
// the basic type that it is defined as, or of box[id[int]] by box[int]. The
// instance is open, as in id[T], if it belongs to a generic declaration. If that
// is a function, declared lists its type parameters. Go infers their arguments
// when callers pass it an id[int].
func (s *search) replaced(old *types.Named, by types.Type, declared *types.TypeParamList) Compatibility {
	open := *s
	open.arguments = map[*types.TypeParam]types.Type{}
	mentions(old, func(p *types.TypeParam) bool {
		open.arguments[p] = p
		return false
	})
	current, ok := open.counterpart(old)
	if !ok {
		current = nil
	}
	switch {
	case !s.possible(old, current, by):
		return Compatible
	case s.certain(old, by, declared):
		return Breaking
	default:
		return Unknown
	}
}

// noticed classifies the replacement of the private instance old, such as
// page[id[int]] by page[int]. Callers can't write page[T] to get at the argument,
// so they notice only what the fields, methods and operations of page show.
func (s *search) noticed(old, by *types.Named, declared *types.TypeParamList) Compatibility {
	type replacement struct {
		use
		read bool // Only generic code of the API sees it, in a private member.
	}
	like, full := s.like(), false
	replacements := func(by types.Type) []replacement {
		var found []replacement
		var private []use
		read := false
		w := newWalker(nil)
		w.visit = func(u use) []use {
			pairs := s.aligned(u, false)
			for _, v := range pairs {
				private = append(private, s.openedMembers(v)...)
				x, ok := v.old.(*types.Named)
				if !ok || x.TypeArgs().Len() == 0 || s.same(x, v.new) || !like.same(x, v.new) {
					continue
				}
				// Only a type with the same definition can be x under a new name.
				if y, ok := v.new.(*types.Named); !ok || x.Obj().Name() == y.Obj().Name() || like.same(x.Underlying(), y.Underlying()) {
					found = append(found, replacement{v, read})
				}
			}
			return pairs
		}
		w.walk(use{old, by})
		for read = true; len(private) > 0; {
			u := private[0]
			private = private[1:]
			w.walk(u)
		}
		full = full || w.full
		return found
	}
	// A new definition of page is a change of its own.
	var other []replacement
	if current, ok := s.counterpart(old); ok {
		other = replacements(current)
	}
	found := replacements(by)
	class := Compatible
	result := like
	result.missed = &class
	if full {
		result.miss(Unknown)
	}
	for _, v := range found {
		if slices.ContainsFunc(other, func(o replacement) bool { return o.is(v.use) }) {
			continue
		}
		change := Compatible
		like.missed = &change
		x := v.old.(*types.Named)
		y, named := v.new.(*types.Named)
		switch {
		case x.Obj().Pkg() != s.old:
			like.sameArguments(x, y)
		case !named && (x.Obj().Exported() || len(selectors(x)) > 0):
			like.miss(Breaking) // A basic type has no methods.
		case x != old:
			// Callers write the arguments of a function before they use what its
			// result shows.
			like.miss(s.replaced(x, v.new, nil))
		default:
			like.miss(s.replaced(x, v.new, declared))
		}
		if v.read && change == Breaking {
			change = Unknown // The generic code may require something else.
		}
		result.miss(change)
	}
	return class
}

// openedMembers pairs the private fields and methods of both sides of u that
// generic code of the API reads.
func (s *search) openedMembers(u use) []use {
	members := func(t types.Type) map[string]types.Type {
		found := map[string]types.Type{}
		for _, m := range s.openedMethods(t) {
			found[m.Name()] = methodSignature(m)
		}
		if x, ok := t.Underlying().(*types.Struct); ok {
			for f := range x.Fields() {
				if s.opened[f.Id()] {
					found[f.Name()] = f.Type()
				}
			}
		}
		return found
	}
	var pairs []use
	before, after := members(u.old), members(u.new)
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if t, ok := after[name]; ok {
			pairs = append(pairs, use{before[name], t})
		}
	}
	return pairs
}

// A walker visits uses, except those that an earlier walker has visited. It
// goes on with the exported fields and methods of the types that visit returns.
type walker struct {
	visit   func(use) []use
	seen    map[string][]use
	earlier map[string][]use
	facts   map[types.Type]facts
	count   int
	pairs   int
	full    bool
}

// facts are what the walker needs again and again. Types recur in many uses.
type facts struct {
	text    string
	members map[string]types.Type
}

func newWalker(earlier map[string][]use) walker {
	return walker{seen: map[string][]use{}, earlier: earlier, facts: map[types.Type]facts{}}
}

func (w *walker) know(t types.Type) facts {
	if _, ok := w.facts[t]; !ok {
		w.facts[t] = facts{types.TypeString(t, nil), selectors(t)}
	}
	return w.facts[t]
}

func (w *walker) walk(u use) {
	key := w.know(u.old).text + "\n" + w.know(u.new).text
	if w.count == maxUses || len(key) > maxTypeText {
		w.full = true
		return
	}
	if slices.ContainsFunc(w.seen[key], u.is) || slices.ContainsFunc(w.earlier[key], u.is) {
		return
	}
	w.count++
	w.seen[key] = append(w.seen[key], u)
	for _, v := range w.visit(u) {
		before, after := w.know(v.old).members, w.know(v.new).members
		for _, name := range slices.Sorted(maps.Keys(before)) {
			if t, ok := after[name]; ok {
				w.walk(use{before[name], t})
			}
		}
	}
}

// selectors returns the types of the exported fields and methods of t. To
// callers, a method looks like a field that holds a function.
func selectors(t types.Type) map[string]types.Type {
	t = target(t)
	names := exportedFieldNames(t)
	for method := range methodSet(t).Methods() {
		if method.Obj().Exported() {
			names[method.Obj().Name()] = true
		}
	}
	members := map[string]types.Type{}
	for name := range names {
		// A shadowed or ambiguous name selects something else, or nothing.
		member, _, _ := types.LookupFieldOrMethod(t, true, nil, name)
		switch member := member.(type) {
		case *types.Var:
			members[name] = types.Unalias(member.Type())
		case *types.Func:
			members[name] = methodSignature(member)
		}
	}
	return members
}

// methodSet returns the methods of t, including those of a pointer to it.
func methodSet(t types.Type) *types.MethodSet {
	if !types.IsInterface(t) {
		t = types.NewPointer(t)
	}
	return types.NewMethodSet(t)
}

// target returns the type that t points to, or t itself.
func target(t types.Type) types.Type {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		return types.Unalias(p.Elem())
	}
	return t
}

// definition returns what both types are defined as. A client type declared as
// "type D api.T" keeps the fields of T but not its methods, which can hide a
// promoted field.
func definition(u use, nameable func(*types.Named) bool) []use {
	x, left := u.old.(*types.Named)
	y, right := u.new.(*types.Named)
	if !left || !right || !nameable(x) || !nameable(y) {
		return nil
	}
	return []use{{x.Underlying(), y.Underlying()}}
}

// collect follows the exported names that both versions have. A type parameter
// stands for any argument that callers might supply.
func (s *search) collect() {
	s.reaches = nil
	nameable := func(t *types.Named) bool { return t.Obj().Exported() || s.defined[t.Obj()] }
	w := newWalker(nil)
	add := func(old, new types.Type, inferred []*types.TypeParam) reach {
		r := reach{s.open(0, old), s.open(1, new), inferred}
		s.reaches = append(s.reaches, r)
		return r
	}
	w.visit = func(u use) []use {
		var inferred []*types.TypeParam
		for _, t := range []types.Type{u.old, u.new} {
			if sig, ok := t.(*types.Signature); ok {
				inferred = slices.AppendSeq(inferred, sig.TypeParams().TypeParams())
			}
		}
		r := add(u.old, u.new, inferred)
		unchanged := slices.EqualFunc(r.before, r.after, s.same)
		if !unchanged {
			if w.pairs += len(r.before) * len(r.after); w.pairs > maxPairs {
				w.full = true
				return nil
			}
		}
		// Each part of an unchanged type corresponds to itself. Otherwise the
		// same code might take out any two parts: a loop can range over a
		// channel or over an iterator function.
		var next []use
		for i, a := range r.before {
			others := r.after
			if unchanged {
				others = others[i : i+1]
			}
			for _, b := range others {
				next = append(append(next, use{a, b}), definition(use{a, b}, nameable)...)
				if _, ok := a.(*types.TypeParam); ok {
					// Callers choose this type. Theirs can have the fields and
					// methods of b.
					next = append(next, use{b, b})
				}
			}
		}
		return next
	}
	for _, root := range s.roots {
		u := use{symbolic(root[0]), symbolic(root[1])}
		if isTypeName(root[0]) {
			// Go can infer the arguments of a type such as L[T any] []id[T] or
			// I[T any] interface{M() id[T]} from a value assignable to it.
			accepted := func(t types.Type) types.Type {
				if types.IsInterface(t) {
					return t.Underlying()
				}
				return t
			}
			add(accepted(u.old), accepted(u.new), append(declarationParameters(root[0].Type()), declarationParameters(root[1].Type())...))
		}
		w.walk(u)
	}
	s.full = w.full
}

// components returns the types that t is directly made of.
func components(t types.Type) []types.Type {
	var found []types.Type
	switch t := t.(type) {
	case *types.Named:
		found = slices.Collect(t.TypeArgs().Types())
	case *types.Struct:
		for f := range t.Fields() {
			found = append(found, f.Type())
		}
	case *types.Interface:
		// A promoted method can return the interface itself.
		for m := range t.ExplicitMethods() {
			found = append(found, m.Type())
		}
		found = slices.AppendSeq(found, t.EmbeddedTypes())
	case *types.Union:
		for term := range t.Terms() {
			found = append(found, term.Type())
		}
	case *types.TypeParam:
		found = append(found, t.Constraint())
	case *types.Signature:
		for v := range t.Params().Variables() {
			found = append(found, v.Type())
		}
		for v := range t.Results().Variables() {
			found = append(found, v.Type())
		}
		for p := range t.TypeParams().TypeParams() {
			found = append(found, p.Constraint())
		}
	case *types.Map:
		found = append(found, t.Key(), t.Elem())
	case interface{ Elem() types.Type }:
		found = append(found, t.Elem())
	}
	return found
}

// parts lists t and the types that callers might take out of it without
// selecting a field or method. They can use an operation such as t[0], or let
// Go infer a type argument. Generic code can also check t against a constraint.
func (s *search) parts(side int, t types.Type) []types.Type {
	var parts []types.Type
	var seen typeutil.Map
	var add func(types.Type)
	field := func(f *types.Var) {
		if f.Exported() || !f.Embedded() {
			add(f.Type())
			return
		}
		// Go can't infer an embedded type, just its arguments.
		if base, ok := target(f.Type()).(*types.Named); ok && s.apart(side, base) {
			for arg := range base.TypeArgs().Types() {
				add(arg)
			}
		}
	}
	add = func(t types.Type) {
		t = types.Unalias(t)
		named, ok := t.(*types.Named)
		if (ok && s.foreign(side, named)) || seen.Set(t, true) != nil {
			return
		}
		parts = append(parts, t)
		for _, m := range s.openedMethods(t) {
			add(methodSignature(m))
		}
		switch x := t.(type) {
		case *types.Named:
			if s.apart(side, x) {
				for arg := range x.TypeArgs().Types() {
					add(arg)
				}
			}
		case *types.Struct:
			for f := range x.Fields() {
				if f.Exported() || f.Embedded() || s.everything || s.opened[f.Id()] || s.matched[f.Id()] {
					field(f)
				}
			}
		case *types.Interface:
			// A promoted method can return the interface itself.
			for m := range x.ExplicitMethods() {
				if m.Exported() || s.everything || s.opened[key(m)] {
					add(m.Type())
				}
			}
			for elem := range x.EmbeddedTypes() {
				add(elem)
			}
		default:
			for _, part := range components(t) {
				add(part)
			}
		}
		if !ok {
			return
		}
		switch underlying := named.Underlying().(type) {
		case *types.Struct:
			// Adding a field is compatible by policy, so callers can't rely
			// on the list of fields that a named type has. Go infers the T of a
			// struct{x T} from any struct with this field, though.
			for f := range underlying.Fields() {
				if s.opened[f.Id()] {
					field(f)
				}
			}
		case *types.Interface:
			for elem := range underlying.EmbeddedTypes() {
				add(elem)
			}
		default:
			add(underlying)
		}
	}
	add(t)
	return parts
}

// openedMethods lists the private methods of t that generic code of the API
// uses.
func (s *search) openedMethods(t types.Type) []*types.Func {
	switch t.(type) {
	case *types.Named, *types.Struct:
	default:
		return nil
	}
	methods, ok := s.privateMethods[t]
	if !ok {
		for m := range methodSet(t).Methods() {
			if !m.Obj().Exported() {
				methods = append(methods, m.Obj().(*types.Func))
			}
		}
		s.privateMethods[t] = methods
	}
	return slices.DeleteFunc(slices.Clone(methods), func(m *types.Func) bool { return !s.opened[key(m)] })
}

// fits reports whether type arguments might turn p into t, both types of the
// same version. It lists what each type parameter would have to be.
func (s *search) fits(side int, p, t types.Type) (map[*types.TypeParam][]types.Type, bool) {
	bound := map[*types.TypeParam][]types.Type{}
	// Callers who can supply t itself as an argument already have it.
	if _, ok := p.(*types.TypeParam); ok || !overlap(p, t, bound) {
		return nil, false
	}
	for param, args := range bound {
		if side == 1 && param.Obj().Pkg() == s.old {
			continue // It belongs to the generic declaration that changed.
		}
		for _, arg := range args {
			if !s.accepts(param, arg) || (!mentionsTypeParam(args[0]) && !mentionsTypeParam(arg) && !types.Identical(args[0], arg)) {
				return nil, false
			}
		}
	}
	return bound, true
}

// overlap reports whether type arguments might make two types of the same
// version identical.
func overlap(a, b types.Type, bound map[*types.TypeParam][]types.Type) bool {
	a, b = types.Unalias(a), types.Unalias(b)
	p, left := a.(*types.TypeParam)
	q, right := b.(*types.TypeParam)
	if left && p != q {
		bound[p] = append(bound[p], b)
	}
	if right && p != q {
		bound[q] = append(bound[q], a)
	}
	if left || right {
		return true
	}
	if !alike(a, b) {
		return false
	}
	if x, ok := a.(*types.Interface); ok && x.NumEmbeddeds()+b.(*types.Interface).NumEmbeddeds() > 0 {
		// An embedded interface can supply any of the methods.
		return mentionsTypeParam(a) || mentionsTypeParam(b) || types.Identical(a, b)
	}
	others := components(b)
	for i, t := range components(a) {
		if !overlap(t, others[i], bound) {
			return false
		}
	}
	return true
}

// alike reports whether two types can only differ in their components.
func alike(a, b types.Type) bool {
	if reflect.TypeOf(a) != reflect.TypeOf(b) {
		return false
	}
	switch x := a.(type) {
	case *types.Basic:
		return types.Identical(a, b)
	case *types.Named:
		return x.Origin() == b.(*types.Named).Origin()
	case *types.Array:
		return x.Len() == b.(*types.Array).Len()
	case *types.Chan:
		return x.Dir() == b.(*types.Chan).Dir()
	case *types.Signature:
		y := b.(*types.Signature)
		return x.Variadic() == y.Variadic() && x.Params().Len() == y.Params().Len() && x.Results().Len() == y.Results().Len() &&
			x.TypeParams().Len() == y.TypeParams().Len()
	case *types.Struct:
		y := b.(*types.Struct)
		for i := range min(x.NumFields(), y.NumFields()) {
			if f, g := x.Field(i), y.Field(i); f.Id() != g.Id() || f.Embedded() != g.Embedded() || x.Tag(i) != y.Tag(i) {
				return false
			}
		}
		return x.NumFields() == y.NumFields()
	case *types.Interface:
		y := b.(*types.Interface)
		for i := range min(x.NumMethods(), y.NumMethods()) {
			if x.Method(i).Id() != y.Method(i).Id() {
				return false
			}
		}
		return x.NumMethods() == y.NumMethods()
	}
	return true
}

// accepts reports whether the constraint of p might permit arg.
func (s *search) accepts(p *types.TypeParam, arg types.Type) bool {
	constraint := p.Constraint().Underlying().(*types.Interface)
	if !mentionsTypeParam(constraint) && !mentionsTypeParam(arg) {
		return types.Satisfies(arg, constraint)
	}
	if q, ok := arg.(*types.TypeParam); ok {
		if mentionsTypeParam(constraint) || mentionsTypeParam(q.Constraint()) {
			return true
		}
		comparable := types.Comparable(p) || types.Comparable(q)
		set := s.intersect(s.typeSet(constraint), s.typeSet(q.Constraint()))
		return set.all || slices.ContainsFunc(set.terms, func(t term) bool { return !comparable || types.Comparable(t.typ) })
	}
	return permits(constraint, arg, map[*types.TypeParam][]types.Type{})
}

// permits reports whether type arguments might make arg satisfy the elements of
// constraint, and adds them to bound. It checks the elements one by one. An
// interface{~[]T; ~[]int} is empty only until T is known.
func permits(constraint *types.Interface, arg types.Type, bound map[*types.TypeParam][]types.Type) bool {
	permit := func(elem types.Type, tilde bool) bool {
		if iface, ok := elem.Underlying().(*types.Interface); ok {
			return permits(iface, arg, bound)
		}
		if tilde {
			return overlap(elem.Underlying(), arg.Underlying(), bound)
		}
		return overlap(elem, arg, bound)
	}
	for elem := range constraint.EmbeddedTypes() {
		union, ok := types.Unalias(elem).(*types.Union)
		if !ok {
			union = types.NewUnion([]*types.Term{types.NewTerm(false, elem)})
		}
		if !slices.ContainsFunc(slices.Collect(union.Terms()), func(t *types.Term) bool { return permit(t.Type(), t.Tilde()) }) {
			return false
		}
	}
	return true
}

// possible reports whether any use might give callers new, the counterpart of
// old in the new version. The use needn't have given them old before: if a
// Set(any) now takes an id[int], it still accepts the result of F() id[int], but
// not that of F() int. If new is nil, old has no clear counterpart.
func (s *search) possible(old *types.Named, new, by types.Type) bool {
	_, basic := by.(*types.Basic)
	return s.full || slices.ContainsFunc(s.reaches, func(r reach) bool {
		if new != nil && slices.ContainsFunc(r.after, func(t types.Type) bool {
			return s.obtainable(1, t, new, r.inferred) && !s.adapts(t, new, by, r.inferred)
		}) {
			return true
		}
		// A use that gave them box[id[int]] might now give them a box[string],
		// while F replaces it by box[int].
		return slices.ContainsFunc(r.after, func(t types.Type) bool {
			named, ok := t.(*types.Named)
			if !ok || named.Obj().Pkg() != s.new {
				return false
			}
			variant := (new == nil || !basic) && named.Obj().Name() == old.Obj().Name() && !overlap(named, by, map[*types.TypeParam][]types.Type{})
			return variant || (!types.Identical(named, by) && s.another(r, old, named))
		}) && slices.ContainsFunc(r.before, func(t types.Type) bool { return s.obtainable(0, t, old, r.inferred) })
	})
}

// adapts reports whether callers don't notice if Go infers the arguments of part
// from by instead of new. If F() box[id[int]] now returns a box[int], a
// Wrap[T any](T) box[T] that they pass to the same helper fits both, unless
// something else ties T to id[int].
func (s *search) adapts(part, new, by types.Type, inferred []*types.TypeParam) bool {
	before, _ := s.fits(1, part, new)
	after, ok := s.fits(1, part, by)
	if !ok {
		return false
	}
	for p, args := range before {
		if len(after[p]) == 0 {
			return false
		}
		if a, b := args[0], after[p][0]; !types.Identical(a, b) && (!slices.Contains(inferred, p) || s.tied(a, b)) {
			return false
		}
	}
	return true
}

// tied reports whether callers notice a by where Go inferred old. They do if
// they can write old, or call a method that by doesn't have, or if the new
// version uses a private type elsewhere that by replaces.
func (s *search) tied(old, by types.Type) bool {
	old, by = types.Unalias(old), types.Unalias(by)
	if types.Identical(old, by) {
		return false
	}
	private := s.private(old)
	_, basic := by.(*types.Basic)
	if len(private) == 0 || (basic && len(selectors(old)) > 0) || (types.Identical(private[0], old) && s.mentioned(old)) {
		return true
	}
	if !alike(old, by) {
		return false
	}
	parts, others := components(old), components(by)
	for i := range min(len(parts), len(others)) {
		if s.tied(parts[i], others[i]) {
			return true
		}
	}
	return false
}

// mentioned reports whether the new version uses t, a type that callers can't
// write, even where they can't get at it.
func (s *search) mentioned(t types.Type) bool {
	if s.loose == nil {
		loose := *s
		loose.everything, loose.opened, loose.answers = true, maps.Clone(s.opened), map[string][]answer{}
		loose.collect()
		s.loose = &loose
	}
	return s.loose.full || s.loose.available(1, t)
}

// another reports whether new, a part of r, might be old under another name.
func (s *search) another(r reach, old, new *types.Named) bool {
	return new.TypeArgs().Len() == old.TypeArgs().Len() && s.like().same(old.Origin().Underlying(), new.Origin().Underlying()) &&
		!slices.ContainsFunc(r.before, func(t types.Type) bool {
			named, ok := t.(*types.Named)
			return ok && named.Obj().Name() == new.Obj().Name()
		})
}

// obtainable reports whether callers might supply the type arguments that turn
// part into t. They needn't supply those that Go can infer from the context.
func (s *search) obtainable(side int, part, t types.Type, inferred []*types.TypeParam) bool {
	bound, ok := s.fits(side, part, t)
	if !ok {
		return false
	}
	for p, args := range bound {
		if slices.Contains(inferred, p) || !mentions(part, func(q *types.TypeParam) bool { return p == q }) {
			continue
		}
		for _, private := range s.private(args[0]) {
			if !s.available(side, private) {
				return false
			}
		}
	}
	return true
}

// available reports whether any use might give callers t, a type that they
// can't write, in one of the versions.
func (s *search) available(side int, t types.Type) bool {
	owner := privateMember(t)
	if named, ok := t.(*types.Named); ok {
		owner = named.Obj()
	}
	if owner.Pkg() != s.pkg(side) {
		return true // Callers might get it from the other package.
	}
	key := []string{"old ", "new "}[side] + types.TypeString(t, nil)
	for _, a := range s.answers[key] {
		if types.Identical(a.t, t) {
			return a.yes
		}
	}
	yes := slices.ContainsFunc(s.reaches, func(r reach) bool {
		return slices.ContainsFunc([][]types.Type{r.before, r.after}[side], func(part types.Type) bool { return s.obtainable(side, part, t, nil) })
	})
	s.answers[key] = append(s.answers[key], answer{t, yes})
	return yes
}

// nameable reports whether callers can write the name of t.
func (s *search) nameable(t *types.Named) bool {
	name, pkg := t.Obj(), t.Obj().Pkg()
	return pkg == nil || (name.Exported() && pkg.Scope().Lookup(name.Name()) == name && (s.importable[pkg] || !internal(pkg)))
}

// private lists the types within t that callers can't write.
func (s *search) private(t types.Type) []types.Type {
	t = types.Unalias(t)
	if _, ok := t.(*types.TypeParam); ok {
		return nil
	}
	if found, ok := s.privacy[t]; ok {
		return found
	}
	writable, inner := privateMember(t) == nil, components(t)
	switch x := t.(type) {
	case *types.Named:
		writable = s.nameable(x)
	case *types.Interface:
		if x.IsMethodSet() {
			// An interface{hidden} is the same type as one that lists the methods
			// of hidden.
			inner = nil
			for m := range x.Methods() {
				inner = append(inner, m.Type())
			}
		}
	}
	found := []types.Type{t}
	if writable {
		found = nil
		for _, part := range inner {
			found = append(found, s.private(part)...)
		}
	}
	if len(found) > 0 && slices.ContainsFunc(s.written, func(alias types.Type) bool { return s.writes(alias, t) }) {
		found = nil
	}
	s.privacy[t] = found
	return found
}

// writes reports whether callers can write t by the name of an alias. If t is
// open, as in wrap[T], it is enough that they might.
func (s *search) writes(alias, t types.Type) bool {
	bound := map[*types.TypeParam][]types.Type{}
	if !overlap(types.Unalias(alias), t, bound) {
		return false
	}
	params, open := declarationParameters(alias), mentionsTypeParam(t)
	// The E of a Public[S ~[]E, E any] = wrap[S] follows from S.
	for range params {
		for _, p := range params {
			if given := bound[p]; len(given) > 0 && !open {
				permits(p.Constraint().Underlying().(*types.Interface), given[0], bound)
			}
		}
	}
	args := make([]types.Type, len(params))
	for i, p := range params {
		// If the alias ignores p, any argument will do.
		set := s.typeSet(p.Constraint())
		switch given := bound[p]; {
		case len(given) > 0:
			args[i] = given[0]
		case set.all:
			args[i] = p.Constraint() // An interface satisfies itself.
		case len(set.terms) > 0:
			args[i] = set.terms[0].typ
		default:
			return false
		}
		if len(s.private(args[i])) > 0 {
			return false
		}
	}
	if open {
		return true
	}
	if len(params) > 0 {
		instance, err := types.Instantiate(nil, alias, args, true)
		if err != nil {
			return false
		}
		alias = instance
	}
	return types.Identical(types.Unalias(alias), t)
}

// gathering walks uses whose types are complete. It lists the private instances
// that they give callers, and the generic declarations that they lead to.
type gathering struct {
	walker
	given   []use
	generic []generic
}

// generic is a generic function or type with its type parameters.
type generic struct {
	use
	params, others []*types.TypeParam
}

func (s *search) gather(earlier map[string][]use) *gathering {
	g := &gathering{walker: newWalker(earlier)}
	g.visit = func(u use) []use {
		x, left := u.old.(*types.Signature)
		y, right := u.new.(*types.Signature)
		if left && right && x.TypeParams().Len()+y.TypeParams().Len() > 0 {
			g.generic = append(g.generic, generic{u, slices.Collect(x.TypeParams().TypeParams()), slices.Collect(y.TypeParams().TypeParams())})
			return nil
		}
		var next []use
		for _, v := range s.aligned(u, false) {
			if named, ok := v.old.(*types.Named); ok && named.Obj().Pkg() == s.old && named.TypeArgs().Len() > 0 {
				g.given = append(g.given, v)
			}
			next = append(append(next, v), definition(v, func(t *types.Named) bool { return len(s.private(t)) == 0 })...)
		}
		return next
	}
	return g
}

// certain reports whether callers can get an instance that old stands for from
// the same use in both versions.
func (s *search) certain(old *types.Named, by types.Type, declared *types.TypeParamList) bool {
	if s.plain == nil {
		s.plain = s.gather(nil)
		for _, root := range s.roots {
			u := use{types.Unalias(root[0].Type()), types.Unalias(root[1].Type())}
			if !isTypeName(root[0]) && !isTypeName(root[1]) {
				s.plain.walk(u)
			}
			if !isTypeName(root[0]) || !isTypeName(root[1]) || isConstraint(u.old) {
				continue
			}
			if params, others := declarationParameters(root[0].Type()), declarationParameters(root[1].Type()); len(params)+len(others) > 0 {
				s.plain.generic = append(s.plain.generic, generic{use{root[0].Type(), root[1].Type()}, params, others})
			} else {
				s.plain.walk(u)
			}
		}
	}
	matches := func(u use) bool { return s.matches(old, declared, u) }
	if slices.ContainsFunc(s.plain.given, matches) {
		return true
	}
	hints, found := s.hints(old), false
	g := s.gather(s.plain.seen)
	g.generic = s.plain.generic
	for range maxGenericCalls {
		decls := g.generic
		g.generic = nil
		for _, decl := range decls {
			if s.infers(decl, old, by, matches) {
				return true
			}
			s.choose(decl.params, decl.others, hints, func(args, next []types.Type) bool {
				a, before := types.Instantiate(nil, decl.old, args, true)
				b, after := types.Instantiate(nil, decl.new, next, true)
				if before == nil && after == nil {
					g.given = nil
					g.walk(use{types.Unalias(a), types.Unalias(b)})
					found = slices.ContainsFunc(g.given, matches)
				}
				return !found
			})
			if found {
				return true
			}
		}
	}
	return false
}

// infers reports whether Go infers all the type arguments of a function from
// old alone. Callers pass both to the same helper, as in h(A, x) with
// func h[R any](func() R, R), and needn't write a private argument. That breaks
// unless the function also fits the replacement.
func (s *search) infers(decl generic, old *types.Named, by types.Type, matches func(use) bool) bool {
	if _, ok := decl.old.(*types.Signature); !ok || len(decl.params) != len(decl.others) {
		return false
	}
	return slices.ContainsFunc(s.aligned(decl.use, true), func(v use) bool {
		bound, _ := s.fits(0, v.old, old)
		if overlap(v.new, by, map[*types.TypeParam][]types.Type{}) {
			return false
		}
		args, next := make([]types.Type, len(decl.params)), make([]types.Type, len(decl.params))
		for i, p := range decl.params {
			if len(bound[p]) == 0 || mentionsTypeParam(bound[p][0]) {
				return false
			}
			var ok bool
			args[i] = bound[p][0]
			if next[i], ok = s.counterpart(args[i]); !ok {
				return false
			}
		}
		a, before := types.Instantiate(nil, decl.old, args, true)
		b, after := types.Instantiate(nil, decl.new, next, true)
		return before == nil && after == nil && slices.ContainsFunc(s.aligned(use{a, b}, true), matches)
	})
}

func isConstraint(t types.Type) bool {
	iface, ok := t.Underlying().(*types.Interface)
	return ok && !iface.IsMethodSet()
}

// matches reports whether u gives callers an instance that old stands for.
func (s *search) matches(old *types.Named, declared *types.TypeParamList, u use) bool {
	bound, ok := s.fits(0, old, u.old)
	next, known := s.counterpart(u.old)
	if !ok || !known || !types.Identical(next, u.new) {
		return false
	}
	same := comparison{old: s.old, new: s.old, arguments: map[*types.TypeParam]types.Type{}}
	for p, args := range bound {
		// Callers have to write the arguments of a generic type, and those of
		// a function with more parameters. These can also restrict each other.
		inferred := len(bound) == declared.Len() && p.Index() < declared.Len() && declared.At(p.Index()) == p
		next, ok := s.counterpart(args[0])
		if (!inferred && (!ok || len(s.private(args[0]))+len(s.private(next)) > 0)) || mentionsTypeParam(p.Constraint()) {
			return false
		}
		same.arguments[p] = args[0]
	}
	exact, ok := same.counterpart(old)
	return ok && types.Identical(exact, u.old)
}

// aligned pairs the types that the same code takes out of both sides of u
// without selecting a field or method. If exact, the types have to match, as
// when callers pass a whole function.
func (s *search) aligned(u use, exact bool) []use {
	similar := operable
	if exact {
		similar = alike
	}
	var pairs []use
	var seen useSet
	var add func(a, b types.Type)
	add = func(a, b types.Type) {
		u := use{types.Unalias(a), types.Unalias(b)}
		x, left := u.old.(*types.Named)
		y, right := u.new.(*types.Named)
		if (left && s.foreign(0, x)) || !seen.add(u) {
			return
		}
		pairs = append(pairs, u)
		if left || right {
			// An operation such as u[0] ignores the name of the type.
			if a, b := u.old.Underlying(), u.new.Underlying(); !exact && !hasMembers(a) && !hasMembers(b) {
				add(a, b)
			}
			// Generic code can take a Box[T], if it can also write what Box
			// requires of T.
			if !left || !right || !s.nameable(x) || x.Obj().Name() != y.Obj().Name() || !s.samePackage(x.Obj().Pkg(), y.Obj().Pkg()) ||
				slices.ContainsFunc(declarationParameters(x.Origin()), func(p *types.TypeParam) bool { return len(s.private(p.Constraint())) > 0 }) {
				return
			}
		} else if hasMembers(u.old) || !similar(u.old, u.new) {
			return
		}
		parts, others := components(u.old), components(u.new)
		for i := range min(len(parts), len(others)) {
			add(parts[i], others[i])
		}
	}
	add(u.old, u.new)
	return pairs
}

func hasMembers(t types.Type) bool {
	_, ok := t.(*types.Struct)
	return ok || types.IsInterface(t)
}

// operable reports whether the same operations apply to both types.
func operable(a, b types.Type) bool {
	switch x := a.(type) {
	case *types.Signature:
		return alike(a, b)
	case *types.Chan:
		y, ok := b.(*types.Chan)
		return ok && (x.Dir() == y.Dir() || x.Dir() == types.SendRecv || y.Dir() == types.SendRecv)
	case *types.Slice, *types.Array:
		switch b.(type) {
		case *types.Slice, *types.Array:
			return true
		}
		return false
	}
	return reflect.TypeOf(a) == reflect.TypeOf(b)
}

// hints lists the arguments that could make a use supply t, by the position of
// the type parameter. Methods of different instances have different type
// parameters, but they share a position.
func (s *search) hints(t types.Type) map[token.Pos][]types.Type {
	hints := map[token.Pos][]types.Type{}
	for _, r := range s.reaches {
		for _, part := range r.before {
			bound, _ := s.fits(0, part, t)
			for p, args := range bound {
				pos := p.Obj().Pos()
				if !mentionsTypeParam(args[0]) && !slices.ContainsFunc(hints[pos], func(have types.Type) bool { return types.Identical(have, args[0]) }) {
					hints[pos] = append(hints[pos], args[0])
				}
			}
		}
	}
	return hints
}

// choose calls yield with arguments that callers can write for corresponding
// parameters of the two versions, until it returns false. Without a hint, it
// tries the types that the constraint lists, int, string and exported types.
func (s *search) choose(params, others []*types.TypeParam, hints map[token.Pos][]types.Type, yield func(args, next []types.Type) bool) {
	if len(params) != len(others) {
		return
	}
	bound := map[*types.TypeParam]types.Type{}
	for _, p := range params {
		if given := hints[p.Obj().Pos()]; len(given) > 0 {
			bound[p] = given[0]
		}
	}
	choices := make([][]use, len(params))
	for i, p := range params {
		add := func(t types.Type) {
			next, ok := s.counterpart(t)
			if ok && len(choices[i]) < maxArgumentCandidates && len(s.private(t))+len(s.private(next)) == 0 && s.accepts(p, t) && s.accepts(others[i], next) &&
				!slices.ContainsFunc(choices[i], func(have use) bool { return types.Identical(have.old, t) }) {
				choices[i] = append(choices[i], use{t, next})
			}
		}
		for _, t := range hints[p.Obj().Pos()] {
			add(t)
		}
		if len(choices[i]) > 0 {
			continue
		}
		for _, term := range s.typeSet(p.Constraint()).terms {
			if t, ok := (comparison{old: s.old, new: s.old, arguments: bound}).counterpart(term.typ); ok {
				add(t)
			}
		}
		add(types.Typ[types.Int])
		add(types.Typ[types.String])
		for _, root := range s.roots {
			if isTypeName(root[0]) && len(declarationParameters(root[0].Type())) == 0 && !isConstraint(root[0].Type()) {
				add(types.Unalias(root[0].Type()))
			}
		}
	}
	if slices.ContainsFunc(choices, func(c []use) bool { return len(c) == 0 }) {
		return // Without this, pick would go through all the other arguments in vain.
	}
	tries := maxWitnessCombinations
	args, next := make([]types.Type, len(params)), make([]types.Type, len(params))
	var pick func(int) bool
	pick = func(i int) bool {
		if i == len(params) {
			tries--
			return yield(slices.Clone(args), slices.Clone(next)) && tries > 0
		}
		for _, choice := range choices[i] {
			args[i], next[i] = choice.old, choice.new
			if !pick(i + 1) {
				return false
			}
		}
		return true
	}
	pick(0)
}
