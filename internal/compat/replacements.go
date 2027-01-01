package compat

import (
	"go/types"
	"maps"
	"reflect"
	"slices"
)

// pairedExposure tracks types that replace a value in an existing API use.
// A dependency's newly exposed names are relevant only for such replacements.
// For a direct package, keep additions too, but distinguish an interface
// requirement from a method merely promoted by an anonymous struct.
func pairedExposure(old, current *types.Package, previous, next map[string]Access, dependency bool) map[string]Access {
	selected := next
	if dependency {
		selected = map[string]Access{}
	}
	if len(previous) == 0 {
		return selected
	}
	checkReplacements := false
	for name, access := range next {
		prior, known := previous[name]
		if dependency && known && (prior.Held || !access.Held) {
			selected[name] = access
		}
		if (dependency && !known) || (access.Held && prior.embeddingOnly()) {
			checkReplacements = true
		}
	}
	if !checkReplacements {
		return selected
	}
	if !dependency {
		selected = maps.Clone(next)
	}

	for object, uses := range matchUses(old, current, previous, next, nil).named {
		for _, use := range uses {
			y, ok := use.new.(*types.Named)
			if !ok || y.Obj().Pkg() != current {
				continue
			}
			from, to := object.Name(), y.Obj().Name()
			if access, ok := next[to]; ok && from != to {
				access.replacesHeld = selected[to].replacesHeld || (access.Held && previous[from].Held)
				selected[to] = access
			}
		}
	}
	return selected
}

type pairedUses struct {
	named       map[*types.TypeName][]instancePair
	methods     [][2]*types.Func
	interfaces  []interfaceUse
	parameters  map[*types.TypeParam][]*types.TypeParam
	specialized map[*types.Signature][]*types.Signature
}

type interfaceUse struct {
	before, after *types.Interface
	// A constraint is useful only if the caller can instantiate its function.
	signature *types.Signature
	parameter *types.TypeParam
}

type instancePair struct {
	old       *types.Named
	new       types.Type
	uncertain bool
}

// pairedUses records the types of the same client expressions on both sides.
// A new field of a generic result cannot have supplied an old call, even if
// another field previously had exactly that type.
func (c comparison) pairedUses() *pairedUses {
	before, after := c.public(), c.newPublic()
	previous, next := before.exposure[c.old.Path()], after.exposure[c.new.Path()]
	if c.unimportable {
		// Clients can't name other declarations of an internal dependency.
		previous, next = c.selectedOld, c.selectedNew
	}
	left, right := c.within(before), c.within(after)
	pairs := matchUses(c.old, c.new, previous, next, func(x, y *types.Named, i int) link {
		if c.sameName(x.Obj(), y.Obj()) && c.samePackage(x.Obj().Pkg(), y.Obj().Pkg()) && left.spellable(x) && right.spellable(y) {
			return linked
		}
		return c.commonLink(left.links(x, i), right.links(y, i))
	})
	if c.unimportable {
		// A type parameter of the selected package can require an interface
		// without exposing values of that interface.
		for name, access := range previous {
			if _, ok := next[name]; ok && !access.Held && !access.embeddingOnly() {
				a, b := c.old.Scope().Lookup(name), c.new.Scope().Lookup(name)
				if a != nil && b != nil {
					pairs.matchInterface(a.Type(), b.Type())
				}
			}
		}
	}
	return pairs
}

func (c comparison) commonLink(old, current declarationLinks) link {
	strongest := unlinked
	for a, left := range old {
		for b, right := range current {
			if a.Name() != b.Name() || !c.samePackage(a.Pkg(), b.Pkg()) || reflect.TypeOf(a) != reflect.TypeOf(b) {
				continue
			}
			strength := min(left, right)
			if fn, ok := a.(*types.Func); ok {
				x, y := fn.Signature().Recv(), b.(*types.Func).Signature().Recv()
				if (x == nil) != (y == nil) {
					continue
				}
				if (x != nil && !c.same(x.Type(), y.Type())) || !c.same(a.Type(), b.Type()) {
					strength = possible
				}
			}
			strongest = max(strongest, strength)
		}
	}
	return strongest
}

func (p *pairedUses) matchInterface(a, b types.Type) {
	if x, y := interfaceOf(a), interfaceOf(b); x != nil && !x.Empty() && y != nil {
		p.interfaces = append(p.interfaces, interfaceUse{before: x, after: y})
	}
}

func (p *pairedUses) matchParameters(a, b *types.TypeParamList) {
	for i := range min(a.Len(), b.Len()) {
		x, y := a.At(i), b.At(i)
		// A promoted method can survive on more than one receiver.
		if slices.Contains(p.parameters[x], y) {
			continue
		}
		p.parameters[x] = append(p.parameters[x], y)
	}
}

func (p *pairedUses) matchSignature(x, y *types.Signature) {
	p.matchParameters(x.TypeParams(), y.TypeParams())
	p.matchParameters(x.RecvTypeParams(), y.RecvTypeParams())
	if x.TypeParams().Len() == 0 {
		return
	}
	if y.TypeParams().Len() == 0 {
		if p.specialized == nil {
			p.specialized = map[*types.Signature][]*types.Signature{}
		}
		p.specialized[x] = append(p.specialized[x], y)
		return
	}
	// A caller can supply E indirectly through S in Use[S ~[]E, E C](S),
	// but a constraint on an unused parameter doesn't expose a value.
	used := appendParameters(nil, x)
	for i := 0; i < len(used); i++ {
		used = appendParameters(used, used[i].Constraint())
	}
	for i := range min(x.TypeParams().Len(), y.TypeParams().Len()) {
		arg := x.TypeParams().At(i)
		before := interfaceOf(arg.Constraint())
		if !before.Empty() && slices.Contains(used, arg) {
			after := interfaceOf(y.TypeParams().At(i).Constraint())
			p.interfaces = append(p.interfaces, interfaceUse{before, after, x, arg})
		}
	}
}

// applyArguments substitutes the old client's choices in the corresponding
// new use. This also handles a renamed private type or a changed result pattern.
func (c comparison) applyArguments(t types.Type, old map[*types.TypeParam]types.Type) (types.Type, bool) {
	if !mentionsTypeParam(t) {
		return t, true
	}
	next := c.within(c.newPublic())
	next.arguments = map[*types.TypeParam]types.Type{}
	for p, arg := range old {
		// The generic caller's own parameter belongs to neither snapshot.
		mapped := arg
		if _, caller := arg.(*types.TypeParam); !caller {
			var ok bool
			if mapped, ok = c.counterpart(arg); !ok {
				continue
			}
		}
		for _, q := range c.uses().parameters[p] {
			if prior := next.arguments[q]; prior != nil && !types.Identical(prior, mapped) {
				return nil, false
			}
			next.arguments[q] = mapped
		}
	}
	return next.counterpart(t)
}

// matchUses pairs each named type of old with the type now in its place.
// Exposure follows all arguments; clients can only follow the ones that
// argument accepts, starting from exported declarations.
func matchUses(old, current *types.Package, previous, next map[string]Access, argument func(*types.Named, *types.Named, int) link) *pairedUses {
	pairs := &pairedUses{named: map[*types.TypeName][]instancePair{}, parameters: map[*types.TypeParam][]*types.TypeParam{}}
	clients := argument != nil
	strength := linked
	seen := map[[2]types.Type]link{}
	var methods expansion
	var match func(types.Type, types.Type)
	matchFields := func(a, b types.Type) {
		// A private embedding can change names or move without changing
		// the selector that callers use on the enclosing value.
		for name := range exportedFieldNames(a) {
			left, _, _ := types.LookupFieldOrMethod(a, true, nil, name)
			right, _, _ := types.LookupFieldOrMethod(b, true, nil, name)
			_, oldField := left.(*types.Var)
			_, newField := right.(*types.Var)
			// x.M() can still work when a function field becomes a method.
			if oldField && right != nil && (newField || clients) {
				match(left.Type(), right.Type())
			}
		}
	}
	matchMethods := func(a, b types.Type, repeated bool) {
		for selection := range types.NewMethodSet(a).Methods() {
			fn := selection.Obj().(*types.Func)
			if !fn.Exported() || repeated && fn.Signature().TypeParams().Len() > 0 {
				continue
			}
			other, _, _ := types.LookupFieldOrMethod(b, true, nil, fn.Name())
			if other == nil {
				continue
			}
			if to, ok := other.(*types.Func); ok {
				if repeated && to.Signature().TypeParams().Len() > 0 {
					continue
				}
				pairs.methods = append(pairs.methods, [2]*types.Func{fn, to})
				methods.enter(to)
			} else if !clients {
				continue
			}
			methods.enter(fn)
			match(fn.Type(), other.Type())
		}
	}
	match = func(a, b types.Type) {
		a, b = types.Unalias(a), types.Unalias(b)
		key := [2]types.Type{a, b}
		if seen[key] >= strength || !clients && reflect.TypeOf(a) != reflect.TypeOf(b) {
			return
		}
		seen[key] = strength
		repeated := false
		x, _ := a.(*types.Named)
		y, _ := b.(*types.Named)
		if x != nil {
			if x.Obj().Pkg() == old {
				pairs.named[x.Obj()] = append(pairs.named[x.Obj()], instancePair{x, b, strength == possible})
			}
			if y != nil {
				for i := range min(x.TypeArgs().Len(), y.TypeArgs().Len()) {
					if _, param := types.Unalias(x.TypeArgs().At(i)).(*types.TypeParam); param {
						continue
					}
					prior := strength
					if clients {
						strength = min(prior, argument(x, y, i))
					}
					match(x.TypeArgs().At(i), y.TypeArgs().At(i))
					strength = prior
				}
				if !clients && (x.Obj().Pkg() != old || y.Obj().Pkg() != current) {
					return
				}
				repeated = methods.repeats("", x, y)
			} else {
				repeated = methods.repeats("old", x)
			}
		} else if y != nil {
			repeated = methods.repeats("new", y)
		}
		// Selectors, indexing and calls survive changes between named and
		// unnamed containers. Resolve the selector on the value, not on its
		// underlying type, which would discard its methods.
		switch a.(type) {
		case *types.Named, *types.Struct, *types.Interface:
			if types.IsInterface(a) {
				pairs.matchInterface(a, b)
				matchMethods(a, b, repeated)
			} else {
				matchMethods(types.NewPointer(a), b, repeated)
			}
		}
		// An index or the second value of a range can still yield the
		// same element after the kind of container changes.
		if elem := indexedElement(a); elem != nil {
			if next := indexedElement(b); next != nil {
				match(elem, next)
			}
		}
		switch x := a.Underlying().(type) {
		case *types.Struct:
			matchFields(a, b)
		case *types.Signature:
			if y, ok := b.Underlying().(*types.Signature); ok {
				if clients {
					pairs.matchSignature(x, y)
				}
				match(x.Params(), y.Params())
				match(x.Results(), y.Results())
			}
		case *types.Tuple:
			if y, ok := b.(*types.Tuple); ok {
				for i := range min(x.Len(), y.Len()) {
					match(x.At(i).Type(), y.At(i).Type())
				}
			}
		case *types.Map:
			if y, ok := b.Underlying().(*types.Map); ok {
				match(x.Key(), y.Key())
			}
		case *types.Pointer:
			if y, ok := b.Underlying().(*types.Pointer); ok {
				match(x.Elem(), y.Elem())
			} else if clients {
				matchFields(a, b)
				matchMethods(a, b, repeated)
			}
		case *types.Chan:
			if y, ok := b.Underlying().(*types.Chan); ok {
				match(x.Elem(), y.Elem())
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(previous)) {
		prior := previous[name]
		// Follow inaccessible embeddings through the enclosing selectors,
		// not as independent roots that bypass shadowing or ambiguity.
		if !prior.Held || !next[name].Held {
			continue
		}
		a, b := old.Scope().Lookup(name), current.Scope().Lookup(name)
		if a == nil || b == nil || clients && !a.Exported() {
			continue
		}
		match(a.Type(), b.Type())
		// A method on the declaration uses its receiver's parameters. On
		// Store[T] it uses Store's own T, as in the producer search.
		_, oldType := a.(*types.TypeName)
		_, newType := b.(*types.TypeName)
		if clients && oldType && newType && typeParameters(a.Type()).Len() > 0 && typeParameters(b.Type()).Len() > 0 {
			pairs.matchParameters(typeParameters(a.Type()), typeParameters(b.Type()))
			match(symbolicType(a.Type()), symbolicType(b.Type()))
		}
	}
	return pairs
}

func indexedElement(t types.Type) types.Type {
	switch t := t.Underlying().(type) {
	case *types.Map:
		return t.Elem()
	case *types.Array:
		return t.Elem()
	case *types.Pointer:
		if array, ok := t.Elem().Underlying().(*types.Array); ok {
			return array.Elem()
		}
	case *types.Slice:
		return t.Elem()
	}
	return nil
}
