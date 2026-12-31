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
// private instance that another declaration replaced with a basic type. A
// function that couldn't supply it before doesn't affect existing calls.
func (c comparison) canProduce(old *types.Named) Compatibility {
	mapped, ok := c.counterpart(old)
	if !ok {
		return Compatible
	}
	target, ok := types.Unalias(mapped).(*types.Named)
	if !ok {
		return Compatible
	}
	class := Compatible
	for _, fn := range c.newPublic().producers {
		after := supplies(c.new, fn.Signature(), target)
		if after == Compatible {
			continue
		}
		before := Compatible
		for _, previous := range c.public().producers {
			if before != Breaking && c.sameProducer(previous, fn) {
				if found := supplies(c.old, previous.Signature(), old); found != Compatible {
					before = found
				}
			}
		}
		switch {
		case before == Breaking && after == Breaking:
			return Breaking
		case before != Compatible:
			class = Unknown
		}
	}
	return class
}

// sameProducer reports whether two functions or methods correspond. An
// unexported receiver can have a new name.
func (c comparison) sameProducer(old, current *types.Func) bool {
	if old.Name() != current.Name() || !c.samePackage(old.Pkg(), current.Pkg()) {
		return false
	}
	if old.Signature().Recv() == nil || current.Signature().Recv() == nil {
		return old.Signature().Recv() == current.Signature().Recv()
	}
	a, b := receiverName(old), receiverName(current)
	return a != nil && b != nil && (a.Name() == b.Name() || (!a.Exported() && !b.Exported()))
}

// supplies checks whether clients of pkg can obtain target by calling a generic
// function. The result can be that instance or lead to it, as in *A[int]() or
// A[int]()[0].
func supplies(pkg *types.Package, sig *types.Signature, target *types.Named) Compatibility {
	class := Compatible
	params := slices.Collect(sig.TypeParams().TypeParams())
	e := newExposer()
	e.visit(sig.Results(), true)
	for _, component := range e.exposure[pkg.Path()][target.Obj().Name()].instances {
		// Both sides are the same version, so counterpart only substitutes.
		c := comparison{old: pkg, new: pkg}
		var ok bool
		if c.arguments, ok = c.match(component, target, params); !ok {
			continue
		}
		switch c.completeArguments(sig, params) {
		case Breaking:
			return Breaking
		case Unknown:
			class = Unknown
		}
	}
	return class
}

// match finds the type arguments that make pattern identical to concrete. It
// leaves out those that make no difference, such as T in interface{ C[T] } if
// C has no methods.
func (c comparison) match(pattern, concrete types.Type, params []*types.TypeParam) (map[*types.TypeParam]types.Type, bool) {
	inferred, found := map[*types.TypeParam][]types.Type{}, map[*types.TypeParam]types.Type{}
	c.bind(pattern, concrete, params, inferred)
	c.arguments = map[*types.TypeParam]types.Type{}
	for _, p := range params {
		c.arguments[p] = p
		if len(inferred[p]) > 0 {
			found[p], c.arguments[p] = inferred[p][0], inferred[p][0]
		}
	}
	instance, ok := c.counterpart(pattern)
	return found, ok && types.Identical(instance, concrete)
}

// completeArguments adds the type arguments that the instance a producer
// returns doesn't determine, such as U in A[T, U any]() id[T]. It returns
// Breaking if clients can supply them all, Compatible if no types satisfy the
// constraints and Unknown if it finds neither.
func (c comparison) completeArguments(sig *types.Signature, params []*types.TypeParam) Compatibility {
	// Once we choose an argument, another choice might have worked.
	unsatisfied := Compatible
	explicit := 0 // Clients have to write this many arguments.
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
		if inferred {
			continue
		}
		if len(open) == 0 {
			if !resolved || slices.ContainsFunc(params[:explicit], func(p *types.TypeParam) bool { return private(c.arguments[p]) }) {
				return Unknown
			}
			return Breaking
		}
		chosen := slices.IndexFunc(open, c.chooseArgument)
		if chosen < 0 {
			return Unknown
		}
		// Go can infer an argument from the parameters or, for one that the
		// instance determines, from the context of the call.
		if p := open[chosen]; !mentions(sig.Params(), func(t types.Type) bool { return t == p }) {
			explicit = max(explicit, p.Index()+1)
		}
		unsatisfied = Unknown
	}
}

// unsatisfiable reports whether no type satisfies constraint.
func (c comparison) unsatisfiable(constraint types.Type) bool {
	iface := constraint.Underlying().(*types.Interface)
	if set := c.typeSet(constraint); !set.all && !slices.ContainsFunc(set.terms, func(t term) bool {
		return types.Satisfies(t.typ, iface) || (t.tilde && canDeclare(t.typ, iface))
	}) {
		return true
	}
	// Only another empty type set, such as that of interface{ ~[]int; comparable },
	// is a subset of an empty one.
	empty := types.NewInterfaceType(nil, []types.Type{types.Typ[types.Int], types.Typ[types.String]})
	return types.Satisfies(constraint, empty)
}

// canDeclare reports whether Go allows the methods of iface on a type declared
// with the given underlying type.
func canDeclare(underlying types.Type, iface *types.Interface) bool {
	for m := range iface.Methods() {
		switch underlying := underlying.(type) {
		case *types.Pointer:
			return false
		case *types.Basic:
			if underlying.Kind() == types.UnsafePointer {
				return false
			}
		case *types.Struct:
			for field := range underlying.Fields() {
				if field.Id() == m.Id() {
					return false
				}
			}
		}
	}
	return true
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
		var matches []map[*types.TypeParam]types.Type
		for _, term := range terms {
			pattern, concrete := term.Type(), arg
			if term.Tilde() {
				concrete = arg.Underlying()
			}
			// Assume that a nested constraint matches, or a type that depends
			// on the type parameters of a method's receiver.
			if types.IsInterface(pattern) || mentions(pattern, func(t types.Type) bool {
				p, ok := t.(*types.TypeParam)
				return ok && !slices.Contains(params, p)
			}) {
				matches = append(matches, nil)
			} else if found, ok := c.match(pattern, concrete, params); ok {
				matches = append(matches, found)
			}
		}
		if len(matches) == 0 {
			return added, false
		}
		if len(matches) > 1 {
			continue
		}
		for p, found := range matches[0] {
			if c.arguments[p] == nil {
				c.arguments[p], added = found, true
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
		if constraint, ok := c.counterpart(p.Constraint()); ok {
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
		iface := constraint.Underlying().(*types.Interface)
		for _, t := range set.terms {
			if !private(t.typ) && (satisfied(t.typ) || (t.tilde && canDeclare(t.typ, iface) && satisfied(declare(t.typ)))) {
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
