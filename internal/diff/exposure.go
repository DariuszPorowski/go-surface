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
		if prior, known := previous[name]; known {
			if prior.Held || !access.Held {
				selected[current.Path()][name] = access
			}
		} else if !token.IsExported(name) {
			checkReplacements = true
		}
	}
	if !checkReplacements {
		return selected
	}

	// Compare each surviving use, not the union of reachable names: Use may
	// change its parameter even though Readers still returns the old type.
	var match func(types.Type, types.Type)
	match = func(a, b types.Type) {
		a, b = types.Unalias(a), types.Unalias(b)
		if reflect.TypeOf(a) != reflect.TypeOf(b) {
			return
		}
		switch x := a.(type) {
		case *types.Named:
			y := b.(*types.Named)
			if x.Obj().Pkg() == old && y.Obj().Pkg() == current && !x.Obj().Exported() && !y.Obj().Exported() && x.Obj().Name() != y.Obj().Name() {
				if access, ok := next[y.Obj().Name()]; ok {
					selected[current.Path()][y.Obj().Name()] = access
				}
			}
			for i := range min(x.TypeArgs().Len(), y.TypeArgs().Len()) {
				match(x.TypeArgs().At(i), y.TypeArgs().At(i))
			}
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
			for field := range x.Fields() {
				if !field.Exported() && !field.Embedded() {
					continue
				}
				if other, _, _ := types.LookupFieldOrMethod(b, true, current, field.Name()); other != nil {
					match(field.Type(), other.Type())
				}
			}
		case *types.Map:
			y := b.(*types.Map)
			match(x.Key(), y.Key())
			match(x.Elem(), y.Elem())
		case interface{ Elem() types.Type }:
			match(x.Elem(), b.(interface{ Elem() types.Type }).Elem())
		}
	}
	for name := range previous {
		if _, ok := next[name]; !ok {
			continue
		}
		a, b := old.Scope().Lookup(name), current.Scope().Lookup(name)
		if a == nil || b == nil {
			continue
		}
		match(a.Type().Underlying(), b.Type().Underlying())
		receiver := a.Type()
		if !types.IsInterface(receiver) {
			receiver = types.NewPointer(receiver)
		}
		for method := range types.NewMethodSet(receiver).Methods() {
			if method.Obj().Exported() {
				if other, _, _ := types.LookupFieldOrMethod(b.Type(), true, nil, method.Obj().Name()); other != nil {
					match(method.Obj().Type(), other.Type())
				}
			}
		}
	}
	return selected
}
