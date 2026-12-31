package compat

import (
	"go/types"
	"maps"
	"reflect"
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

	matchUses(old, current, previous, next, func(from, to string) {
		if access, ok := next[to]; ok && from != to {
			access.replacesHeld = selected[to].replacesHeld || (access.Held && previous[from].Held)
			selected[to] = access
		}
	})
	return selected
}

// matchUses calls pair with the name of each type that a surviving declaration
// uses and the name of the type now in its place. It compares each use, not the
// union of reachable names: Use may change its parameter even though Readers
// still returns the old type.
func matchUses(old, current *types.Package, previous, next map[string]Access, pair func(from, to string)) {
	seen := map[[2]types.Type]bool{}
	var match func(types.Type, types.Type)
	matchFields := func(a, b types.Type) {
		// A private embedding can change names or move without changing
		// the selector that callers use on the enclosing value.
		for name := range exportedFieldNames(a) {
			left, _, _ := types.LookupFieldOrMethod(a, true, nil, name)
			right, _, _ := types.LookupFieldOrMethod(b, true, nil, name)
			x, oldField := left.(*types.Var)
			y, newField := right.(*types.Var)
			if oldField && newField {
				match(x.Type(), y.Type())
			}
		}
	}
	matchMethods := func(a, b types.Type) {
		for method := range types.NewMethodSet(a).Methods() {
			if !method.Obj().Exported() {
				continue
			}
			other, _, _ := types.LookupFieldOrMethod(b, true, nil, method.Obj().Name())
			if fn, ok := other.(*types.Func); ok {
				match(method.Obj().Type(), fn.Type())
			}
		}
	}
	match = func(a, b types.Type) {
		a, b = types.Unalias(a), types.Unalias(b)
		key := [2]types.Type{a, b}
		if reflect.TypeOf(a) != reflect.TypeOf(b) || seen[key] {
			return
		}
		seen[key] = true
		switch x := a.(type) {
		case *types.Named:
			y := b.(*types.Named)
			for i := range min(x.TypeArgs().Len(), y.TypeArgs().Len()) {
				match(x.TypeArgs().At(i), y.TypeArgs().At(i))
			}
			if x.Obj().Pkg() != old || y.Obj().Pkg() != current {
				return
			}
			pair(x.Obj().Name(), y.Obj().Name())
			if _, ok := x.Underlying().(*types.Struct); ok {
				matchFields(x, y)
			} else {
				match(x.Underlying(), y.Underlying())
			}
			if !types.IsInterface(x) {
				matchMethods(types.NewPointer(x), y)
			}
		case *types.Interface:
			matchMethods(x, b)
		case *types.Signature:
			y := b.(*types.Signature)
			match(x.Params(), y.Params())
			match(x.Results(), y.Results())
		case *types.Tuple:
			y := b.(*types.Tuple)
			for i := range min(x.Len(), y.Len()) {
				match(x.At(i).Type(), y.At(i).Type())
			}
		case *types.Struct:
			matchFields(x, b)
			// An addressable result also exposes promoted pointer methods.
			matchMethods(types.NewPointer(x), b)
		case *types.Map:
			y := b.(*types.Map)
			match(x.Key(), y.Key())
			match(x.Elem(), y.Elem())
		case interface{ Elem() types.Type }:
			match(x.Elem(), b.(interface{ Elem() types.Type }).Elem())
		}
	}
	for name, prior := range previous {
		// Follow inaccessible embeddings through the enclosing selectors,
		// not as independent roots that bypass shadowing or ambiguity.
		if !prior.Held || !next[name].Held {
			continue
		}
		a, b := old.Scope().Lookup(name), current.Scope().Lookup(name)
		if a == nil || b == nil {
			continue
		}
		match(a.Type(), b.Type())
	}
}
