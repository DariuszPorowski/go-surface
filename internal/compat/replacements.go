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

	// Compare each surviving use, not the union of reachable names: Use may
	// change its parameter even though Readers still returns the old type.
	match := matchUses(old, current, func(a, b types.Type) bool {
		x, okOld := a.(*types.Named)
		y, okNew := b.(*types.Named)
		if !okOld || !okNew || x.Obj().Pkg() != old || y.Obj().Pkg() != current {
			return true
		}
		if from, to := x.Obj().Name(), y.Obj().Name(); from != to {
			if access, ok := next[to]; ok {
				access.replacesHeld = selected[to].replacesHeld || (access.Held && previous[from].Held)
				selected[to] = access
			}
		}
		return true
	})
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
	return selected
}

// producers pairs the generic functions, methods and exported generic types
// that both versions have. They can supply private instances that aren't
// written out in the API.
func producers(old, current *types.Package) [][2]relationSide {
	var pairs [][2]relationSide
	match := matchUses(old, current, func(a, b types.Type) bool {
		x, okOld := a.(*types.Signature)
		y, okNew := b.(*types.Signature)
		if okOld && okNew && x.TypeParams().Len() > 0 && x.TypeParams().Len() == y.TypeParams().Len() {
			pairs = append(pairs, [2]relationSide{
				{origin: x, params: slices.Collect(x.TypeParams().TypeParams())},
				{origin: y, params: slices.Collect(y.TypeParams().TypeParams())},
			})
		}
		return true
	})
	for _, name := range old.Scope().Names() {
		a, b := old.Scope().Lookup(name), current.Scope().Lookup(name)
		if !a.Exported() || b == nil {
			continue
		}
		x, y := declarationParameters(a.Type()), declarationParameters(b.Type())
		if len(x) > 0 && len(x) == len(y) {
			pairs = append(pairs, [2]relationSide{{a, a.Type(), x}, {b, b.Type(), y}})
		}
		match(a.Type(), b.Type())
	}
	return pairs
}

// matchUses returns a function that walks the old and new types of a use. It
// calls visit once for each pair that callers reach alike. If visit returns
// true and both are of the same kind, it goes on to their components.
func matchUses(old, current *types.Package, visit func(a, b types.Type) bool) func(a, b types.Type) {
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
		pair := [2]types.Type{a, b}
		if seen[pair] {
			return
		}
		seen[pair] = true
		if !visit(a, b) || reflect.TypeOf(a) != reflect.TypeOf(b) {
			return
		}
		switch x := a.(type) {
		case *types.Named:
			y := b.(*types.Named)
			for i := range min(x.TypeArgs().Len(), y.TypeArgs().Len()) {
				match(x.TypeArgs().At(i), y.TypeArgs().At(i))
			}
			if x.Obj().Pkg() != old || y.Obj().Pkg() != current {
				return
			}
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
	return match
}
