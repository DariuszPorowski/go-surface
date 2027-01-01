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

// keptSources pairs surviving values, names callers can write as type
// arguments, and generic functions that can produce private instances.
type keptSources struct {
	values    [][2]types.Type
	names     [][2]types.Type
	functions [][2]*types.Signature
}

// keptUses finds the sources in uses, which are pairs of old and new types.
// Pairing uses rather than names keeps track of renamed private types.
func keptUses(old, current *types.Package, uses ...[2]types.Type) keptSources {
	var kept keptSources
	// Keep basic types where an expression actually supplies a value,
	// not just because a named type has that underlying type.
	basicValue := func(a, b types.Type) {
		if t, ok := types.Unalias(a).(*types.Basic); ok && !types.Identical(types.Default(t), types.Default(b)) {
			kept.values = append(kept.values, [2]types.Type{types.Default(t), types.Default(b)})
		}
	}
	var match func(a, b types.Type)
	match = matchUses(old, current, func(a, b types.Type) bool {
		switch x := a.(type) {
		case *types.Named:
			if x.TypeArgs().Len() > 0 || x.TypeParams().Len() == 0 {
				kept.values = append(kept.values, [2]types.Type{x, b})
			}
			if x.Obj().Pkg() != old && x.TypeArgs().Len() == 0 {
				return false // Another package can't refer to the private types.
			}
		case *types.Tuple, *types.TypeParam, *types.Basic:
		default:
			// Keep the whole value (such as []a) as well as its components:
			// another use of a might now supply a different type.
			kept.values = append(kept.values, [2]types.Type{a, b})
		}
		// A method can replace a field of function type, and a concrete type
		// an interface, without breaking calls such as A[int]().M().
		for _, name := range slices.Sorted(maps.Keys(exportedSelectors(a))) {
			before, _, _ := types.LookupFieldOrMethod(a, true, nil, name)
			after, _, _ := types.LookupFieldOrMethod(b, true, nil, name)
			if before != nil && after != nil {
				basicValue(before.Type(), after.Type())
				match(before.Type(), after.Type())
			}
		}
		sameKind := reflect.TypeOf(a) == reflect.TypeOf(b)
		before, after := rangeTypes(a), rangeTypes(b)
		for i := range min(len(before), len(after)) {
			basicValue(before[i], after[i])
			if !sameKind {
				match(before[i], after[i])
			}
		}
		if !sameKind {
			// Align the shapes without losing the original selectors.
			if p, ok := a.(*types.Pointer); ok {
				match(p.Elem(), b)
			} else if p, ok := b.(*types.Pointer); ok {
				match(a, p.Elem())
			} else if x, ok := a.(*types.Named); ok {
				match(x.Underlying(), b)
			} else if y, ok := b.(*types.Named); ok {
				match(a, y.Underlying())
			}
			return false
		}
		switch x := a.(type) {
		case *types.Named:
			match(x.Underlying(), b.Underlying())
			// Type arguments only correspond by position in the same type. The
			// selectors above cover what callers reach through another one.
			before, after := x.Obj(), b.(*types.Named).Obj()
			if before.Pkg() == nil || after.Pkg() == nil || before.Name() != after.Name() {
				return false
			}
			return before.Pkg().Path() == after.Pkg().Path() || (before.Pkg() == old && after.Pkg() == current)
		case *types.Signature:
			next := b.(*types.Signature)
			if x.TypeParams().Len() > 0 && x.Results().Len() > 0 {
				kept.functions = append(kept.functions, [2]*types.Signature{x, next})
			} else if x.TypeParams().Len() == 0 {
				for i := range min(x.Results().Len(), next.Results().Len()) {
					basicValue(x.Results().At(i).Type(), next.Results().At(i).Type())
				}
			}
		case *types.Pointer:
			basicValue(x.Elem(), b.(*types.Pointer).Elem())
		}
		return true
	})
	for _, use := range uses {
		basicValue(use[0], use[1])
		match(use[0], use[1])
	}
	return kept
}

// rangeTypes returns the types of the values that a range over t yields. The
// second one is also the type of an indexed element.
func rangeTypes(t types.Type) []types.Type {
	switch t := t.(type) {
	case *types.Array:
		return []types.Type{types.Typ[types.Int], t.Elem()}
	case *types.Slice:
		return []types.Type{types.Typ[types.Int], t.Elem()}
	case *types.Map:
		return []types.Type{t.Key(), t.Elem()}
	case *types.Chan:
		return []types.Type{t.Elem()}
	case *types.Signature:
		if t.Params().Len() != 1 || t.Results().Len() != 0 {
			return nil
		}
		yield, ok := t.Params().At(0).Type().Underlying().(*types.Signature)
		if !ok {
			return nil
		}
		var values []types.Type
		for value := range yield.Params().Variables() {
			values = append(values, value.Type())
		}
		return values
	}
	return nil
}

// exportedSelectors returns the names of the exported fields and methods that
// callers can select on an addressable value of type t.
func exportedSelectors(t types.Type) map[string]bool {
	names := exportedFieldNames(t)
	if !types.IsInterface(t) {
		t = types.NewPointer(t)
	}
	for method := range types.NewMethodSet(t).Methods() {
		if method.Obj().Exported() {
			names[method.Obj().Name()] = true
		}
	}
	return names
}

// exportedUses pairs the types of the exported declarations in both versions.
func exportedUses(old, current *types.Package) keptSources {
	var uses [][2]types.Type
	names := [][2]types.Type{} // nil would let mapType match private types by name.
	for _, name := range old.Scope().Names() {
		a, b := old.Scope().Lookup(name), current.Scope().Lookup(name)
		if a.Exported() && b != nil {
			uses = append(uses, [2]types.Type{a.Type(), b.Type()})
			_, oldType := a.(*types.TypeName)
			_, newType := b.(*types.TypeName)
			if oldType && newType && typeParameters(a.Type()).Len() == 0 && typeParameters(b.Type()).Len() == 0 {
				names = append(names, [2]types.Type{a.Type(), b.Type()})
			}
		}
	}
	kept := keptUses(old, current, uses...)
	kept.names = names
	return kept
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
