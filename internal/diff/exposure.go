package diff

import (
	"go/token"
	"go/types"
	"reflect"

	"github.com/dariuszporowski/go-surface/internal/compat"
	"golang.org/x/tools/go/packages"
)

// PublicExposure returns what the exported API of roots exposes.
func PublicExposure(roots map[string]*packages.Package) compat.Exposure {
	return publicExposure(roots, nil)
}

func publicExposure(roots map[string]*packages.Package, include func(types.Object) bool) compat.Exposure {
	typed := make([]*types.Package, 0, len(roots))
	for _, pkg := range roots {
		typed = append(typed, pkg.Types)
	}
	return compat.Expose(typed, include)
}

// dependencyExposure keeps the instances callers already used and the private
// types that replace them. A new method or a newly exposed receiver alone
// cannot turn a dependency-only change into a public one.
func dependencyExposure(old, current *types.Package, before, after compat.Exposure) compat.Exposure {
	previous, next := before[old.Path()], after[current.Path()]
	selected := compat.Exposure{current.Path(): {}}
	if len(previous) == 0 {
		return selected
	}
	checkReplacements := false
	for name, access := range next {
		if prior, known := previous[name]; known && (prior.Held || !access.Held) {
			selected[current.Path()][name] = access
		} else if !token.IsExported(name) {
			checkReplacements = true
		}
	}
	if !checkReplacements {
		return selected
	}

	// Compare each surviving use, not the union of reachable names: Use may
	// change its parameter even though Readers still returns the old type.
	seen := map[[2]types.Type]bool{}
	var match func(types.Type, types.Type)
	matchFields := func(a, b types.Type) {
		// A private embedding can change names or move without changing
		// the selector that callers use on the enclosing value.
		for name := range compat.ExportedFieldNames(a) {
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
		if reflect.TypeOf(a) != reflect.TypeOf(b) || seen[pair] {
			return
		}
		seen[pair] = true
		switch x := a.(type) {
		case *types.Named:
			y := b.(*types.Named)
			for i := range min(x.TypeArgs().Len(), y.TypeArgs().Len()) {
				match(x.TypeArgs().At(i), y.TypeArgs().At(i))
			}
			if x.Obj().Pkg() != old || y.Obj().Pkg() != current {
				return
			}
			if !x.Obj().Exported() && !y.Obj().Exported() && x.Obj().Name() != y.Obj().Name() {
				if access, ok := next[y.Obj().Name()]; ok {
					access.ReplacesHeld = selected[current.Path()][y.Obj().Name()].ReplacesHeld ||
						(access.Held && previous[x.Obj().Name()].Held)
					selected[current.Path()][y.Obj().Name()] = access
				}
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
