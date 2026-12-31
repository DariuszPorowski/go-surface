package compat

import (
	"go/token"
	"go/types"
	"slices"
)

// replacedInstance classifies the replacement of an instance of a generic type
// with a basic type: Breaking if clients can still obtain the instance,
// Compatible if they can't and Unknown if we can't tell.
func (c comparison) replacedInstance(old *types.Named) Compatibility {
	c.likeApidiff, c.likeUndecided = false, false
	if old.Obj().Exported() || c.exposedInstance(old) != nil {
		return Breaking
	}
	return c.canProduce(old)
}

// canProduce checks whether a call such as A[int]() can still supply the
// private instance that another declaration replaced with a basic type. The
// result can be that instance or lead to it, as in *A[int]() or A[int]()[0].
func (c comparison) canProduce(old *types.Named) Compatibility {
	target, ok := c.counterpart(old)
	if !ok {
		return Compatible
	}
	class := Compatible
	for _, sig := range c.newPublic().producers {
		params := slices.Collect(sig.TypeParams().TypeParams())
		e := newExposer()
		e.visit(sig.Results(), true)
		for _, component := range e.exposure[c.new.Path()][old.Obj().Name()].instances {
			inferred := map[*types.TypeParam][]types.Type{}
			c.bind(component, target, params, inferred)
			// From here on, everything belongs to the new version.
			call := comparison{old: c.new, new: c.new, arguments: map[*types.TypeParam]types.Type{}}
			for p, found := range inferred {
				call.arguments[p] = found[0]
			}
			if instance, ok := call.counterpart(component); !ok || !types.Identical(instance, target) {
				continue
			}
			switch call.completeArguments(params) {
			case Breaking:
				return Breaking
			case Unknown:
				class = Unknown
			}
		}
	}
	return class
}

// completeArguments adds the type arguments that the instance a producer returns
// doesn't determine, such as U in A[T, U any]() id[T]. It returns Breaking if
// clients can supply them all, Compatible if no types satisfy the constraints
// and Unknown if it finds neither.
func (c comparison) completeArguments(params []*types.TypeParam) Compatibility {
	// Once we choose an argument, another choice might have worked.
	unsatisfied := Compatible
	for {
		var open []*types.TypeParam
		resolved, inferred := true, false
		for _, p := range params {
			constraint, ok := c.counterpart(p.Constraint())
			resolved = resolved && ok
			arg := c.arguments[p]
			switch {
			case arg == nil:
				if ok && c.unsatisfiable(constraint) {
					return unsatisfied
				}
				open = append(open, p)
			case ok:
				if !types.Satisfies(arg, constraint.Underlying().(*types.Interface)) {
					return unsatisfied
				}
			default:
				added, possible := c.inferFrom(p.Constraint(), arg, params)
				if !possible {
					return unsatisfied
				}
				inferred = inferred || added
			}
		}
		switch {
		case inferred:
			continue
		case len(open) == 0 && resolved:
			return Breaking
		case !slices.ContainsFunc(open, c.chooseArgument):
			return Unknown
		}
		unsatisfied = Unknown
	}
}

// unsatisfiable reports whether no type satisfies constraint.
func (c comparison) unsatisfiable(constraint types.Type) bool {
	if set := c.typeSet(constraint); !set.all && len(set.terms) == 0 {
		return true
	}
	// Only another empty type set, such as that of interface{ ~[]int; comparable },
	// is a subset of an empty one.
	empty := types.NewInterfaceType(nil, []types.Type{types.Typ[types.Int], types.Typ[types.String]})
	return types.Satisfies(constraint, empty)
}

// inferFrom adds the type arguments that a known one determines through its
// constraint, such as E in [S ~[]E, E any]. possible is false if arg can't
// satisfy the constraint.
func (c comparison) inferFrom(constraint, arg types.Type, params []*types.TypeParam) (added, possible bool) {
	for element := range constraint.Underlying().(*types.Interface).EmbeddedTypes() {
		terms := []*types.Term{types.NewTerm(false, element)}
		if union, ok := element.(*types.Union); ok {
			terms = slices.Collect(union.Terms())
		}
		var matches []map[*types.TypeParam][]types.Type
		for _, term := range terms {
			pattern, concrete := term.Type(), arg
			if term.Tilde() {
				concrete = arg.Underlying()
			}
			inferred := map[*types.TypeParam][]types.Type{}
			if !types.IsInterface(pattern) { // Assume that a nested constraint matches.
				c.bind(pattern, concrete, params, inferred)
				unbound := mentions(pattern, func(t types.Type) bool {
					p, ok := t.(*types.TypeParam)
					return ok && slices.Contains(params, p) && len(inferred[p]) == 0
				})
				if unbound || (!mentionsTypeParam(pattern) && !types.Identical(pattern, concrete)) {
					continue
				}
			}
			matches = append(matches, inferred)
		}
		if len(matches) == 0 {
			return added, false
		}
		if len(matches) > 1 {
			continue
		}
		for p, found := range matches[0] {
			if c.arguments[p] == nil {
				c.arguments[p], added = found[0], true
			}
		}
	}
	return added, true
}

// chooseArgument adds a type argument for p that clients can write: a type
// that the constraint lists, or one that they declare with its methods.
func (c comparison) chooseArgument(p *types.TypeParam) bool {
	satisfied := func(arg types.Type) bool {
		c.arguments[p] = arg
		constraint, ok := c.counterpart(p.Constraint())
		return ok && types.Satisfies(arg, constraint.Underlying().(*types.Interface))
	}
	client := types.NewPackage("client", "client")
	declare := func(underlying types.Type) *types.Named {
		t := types.NewNamed(types.NewTypeName(token.NoPos, client, "T", nil), underlying, nil)
		// The constraint can mention p itself, as in interface{ Less(T) bool }.
		c.arguments[p] = t
		_, pointer := underlying.(*types.Pointer) // Can't have methods.
		if constraint, ok := c.counterpart(p.Constraint()); ok && !pointer {
			for m := range constraint.Underlying().(*types.Interface).Methods() {
				if sig := m.Signature(); m.Exported() && !private(sig) {
					receiver := types.NewVar(token.NoPos, client, "", t)
					t.AddMethod(types.NewFunc(token.NoPos, client, m.Name(),
						types.NewSignatureType(receiver, nil, nil, sig.Params(), sig.Results(), sig.Variadic())))
				}
			}
		}
		return t
	}
	declare(types.Typ[types.Int])
	if constraint, ok := c.counterpart(p.Constraint()); ok {
		set := c.typeSet(constraint)
		if set.all {
			set.terms = []term{{types.Typ[types.Int], true}}
		}
		for _, t := range set.terms {
			if !private(t.typ) && (satisfied(t.typ) || (t.tilde && satisfied(declare(t.typ)))) {
				return true
			}
		}
	}
	delete(c.arguments, p)
	return false
}

// private reports whether t is written with a name that clients can't use.
func private(t types.Type) bool {
	return mentions(t, func(t types.Type) bool {
		switch t := t.(type) {
		case *types.Named:
			return t.Obj().Pkg() != nil && !t.Obj().Exported()
		case *types.Struct:
			for field := range t.Fields() {
				if !field.Exported() {
					return true
				}
			}
		case *types.Interface:
			return unexportedMethod(t) != nil
		}
		return false
	})
}
