package compat

import (
	"go/types"
	"slices"
)

// Limits on the concrete instantiations tried when a relation depends on type
// arguments. They bound the work per type/interface pair; exhausting them
// without a decision yields an explicit unknown event, never a clean result.
const (
	maxArgumentCandidates  = 6
	maxWitnessCombinations = 64
)

// relationSide is one declaration of a type/interface implementation
// relationship: a generic or non-generic named type or alias, with the type
// parameters it is instantiated over.
type relationSide struct {
	object types.Object
	origin types.Type
	params []*types.TypeParam
}

// symbolic instantiates the declaration with its own type parameters. A
// relation that holds for the symbolic instance holds for every instantiation.
func (r relationSide) symbolic() types.Type {
	args := make([]types.Type, len(r.params))
	for i, param := range r.params {
		args[i] = param
	}
	return r.instantiate(args, false)
}

func symbolicType(t types.Type) types.Type {
	return (relationSide{origin: t, params: declarationParameters(t)}).symbolic()
}

func (r relationSide) instantiate(args []types.Type, validate bool) types.Type {
	if len(r.params) == 0 {
		return r.origin
	}
	instance, err := types.Instantiate(nil, r.origin, args, validate)
	if err != nil {
		return nil
	}
	return instance
}

func declarationParameters(t types.Type) []*types.TypeParam {
	list := typeParameters(t)
	if list == nil {
		return nil
	}
	params := make([]*types.TypeParam, list.Len())
	for i := range params {
		params[i] = list.At(i)
	}
	return params
}

// relationConcrete describes a concrete named type or alias whose value or
// pointer can implement an interface: a named type, generic or not, a generic
// alias, or an alias of an instantiation or of a pointer to one.
func (c comparison) relationConcrete(pkg *types.Package, name string) *relationSide {
	object, ok := pkg.Scope().Lookup(name).(*types.TypeName)
	if !ok {
		return nil
	}
	side := relationSide{object: object, origin: object.Type(), params: declarationParameters(object.Type())}
	target := types.Unalias(side.symbolic())
	if pointer, ok := target.(*types.Pointer); ok {
		target = pointer.Elem()
	}
	named, ok := types.Unalias(target).(*types.Named)
	if !ok {
		return nil
	}
	if _, isInterface := named.Underlying().(*types.Interface); isInterface {
		return nil
	}
	return &side
}

// relationInterface describes a method-set interface, generic or not.
func (c comparison) relationInterface(pkg *types.Package, name string) *relationSide {
	object, ok := pkg.Scope().Lookup(name).(*types.TypeName)
	if !ok {
		return nil
	}
	side := relationSide{object: object, origin: object.Type(), params: declarationParameters(object.Type())}
	iface, ok := side.symbolic().Underlying().(*types.Interface)
	if !ok || !iface.IsMethodSet() {
		return nil
	}
	return &side
}

func interfaceOf(t types.Type) *types.Interface {
	if t == nil {
		return nil
	}
	iface, _ := t.Underlying().(*types.Interface)
	return iface
}

// implementsKinds reports whether a concrete type's value and pointer
// implement iface. For a pointer type the value form is the only form.
func implementsKinds(concrete types.Type, iface *types.Interface) (value, pointer bool, base types.Type) {
	base = types.Unalias(concrete)
	value = types.Implements(base, iface)
	if _, isPointer := base.(*types.Pointer); isPointer {
		return value, false, base
	}
	return value, types.Implements(types.NewPointer(base), iface), base
}

// genericImplementations reports implementation relationships that involve a
// generic type, a generic interface or an alias (see relation). Pairs of
// non-generic named types and interfaces are left to pointerImplementations
// and upstream, and a pair upstream already reported is not repeated.
func (c comparison) genericImplementations(names []string, reported []Event) []Event {
	known := map[[2]string]bool{}
	for _, event := range reported {
		if event.RuleID == "interface.implementation.lost" {
			known[[2]string{event.Symbol, event.Member}] = true
		}
	}
	var events []Event
	for _, interfaceName := range names {
		oldInterface, newInterface := c.relationInterface(c.old, interfaceName), c.relationInterface(c.new, interfaceName)
		if oldInterface == nil || newInterface == nil {
			continue
		}
		for _, typeName := range names {
			if typeName == interfaceName || known[[2]string{typeName, interfaceName}] {
				continue
			}
			if c.methodInterface(c.old, interfaceName) != nil && c.methodInterface(c.new, interfaceName) != nil &&
				c.concreteType(c.old, typeName) != nil && c.concreteType(c.new, typeName) != nil {
				continue
			}
			oldConcrete, newConcrete := c.relationConcrete(c.old, typeName), c.relationConcrete(c.new, typeName)
			if oldConcrete == nil || newConcrete == nil {
				continue
			}
			if event, ok := c.relation(typeName, interfaceName, *oldConcrete, *newConcrete, *oldInterface, *newInterface); ok {
				events = append(events, event)
			}
		}
	}
	return events
}

// relation decides whether some instantiation of a concrete declaration
// implemented an interface before but not after:
//
//   - If an old interface method has no identically named (and, for unexported
//     names, identically owned) counterpart in the old method set, no
//     instantiation ever implemented it.
//   - If the methods that decide the relation are structurally unchanged, every
//     instantiation keeps its old answer.
//   - If those methods mention no type parameter, the symbolic instance decides
//     the relation for every instantiation.
//   - Otherwise a concrete witness is searched among type arguments inferred
//     from the method signatures and a small fixed candidate set. A witness
//     that implemented before and not after is a demonstrated loss. When none
//     is found, the relation holds if the signatures allowed no other type
//     arguments or the new symbolic instance still implements; anything else
//     is reported as unknown.
func (c comparison) relation(typeName, interfaceName string, oldConcrete, newConcrete, oldInterface, newInterface relationSide) (Event, bool) {
	if len(oldConcrete.params) != len(newConcrete.params) || len(oldInterface.params) != len(newInterface.params) {
		return Event{}, false // Arity changes are reported by the parameter supplement.
	}
	oldSymbolic, newSymbolic := oldConcrete.symbolic(), newConcrete.symbolic()
	oldIface, newIface := interfaceOf(oldInterface.symbolic()), interfaceOf(newInterface.symbolic())
	if oldSymbolic == nil || newSymbolic == nil || oldIface == nil || newIface == nil {
		return Event{}, false
	}
	_, _, oldBase := implementsKinds(oldSymbolic, oldIface)
	oldMethods := methodSetOf(oldBase)
	for method := range oldIface.Methods() {
		if oldMethods.Lookup(method.Pkg(), method.Name()) == nil {
			return Event{}, false
		}
	}
	_, _, newBase := implementsKinds(newSymbolic, newIface)
	relevant, unchanged := c.relevantSignatures(oldBase, newBase, oldIface, newIface)
	if unchanged {
		return Event{}, false
	}
	base := Event{RuleID: "interface.implementation.lost", Compatibility: Breaking, Symbol: typeName, Member: interfaceName,
		OldObject: oldConcrete.object, NewObject: newConcrete.object}
	if !slices.ContainsFunc(relevant, mentionsTypeParam) {
		if event, lost := c.lostAt(base, oldSymbolic, newSymbolic, oldIface, newIface); lost {
			return event, true
		}
		return Event{}, false
	}
	witnesses, exhaustive := c.witnesses(oldConcrete, oldInterface, oldIface, oldBase)
	for oldArgs, newArgs := range witnesses {
		concreteCount := len(oldConcrete.params)
		oldInstance, newInstance := oldConcrete.instantiate(oldArgs[:concreteCount], true), newConcrete.instantiate(newArgs[:concreteCount], true)
		oldTarget := interfaceOf(oldInterface.instantiate(oldArgs[concreteCount:], true))
		newTarget := interfaceOf(newInterface.instantiate(newArgs[concreteCount:], true))
		if oldInstance == nil || newInstance == nil || oldTarget == nil || newTarget == nil {
			continue
		}
		if event, lost := c.lostAt(base, oldInstance, newInstance, oldTarget, newTarget); lost {
			return event, true
		}
	}
	if exhaustive {
		return Event{}, false
	}
	// The new symbolic instance implementing the interface proves it for every
	// instantiation. A pointer-only implementation suffices when no old
	// instantiation could have implemented it by value.
	newValue, newPointer, _ := implementsKinds(newSymbolic, newIface)
	oldValueMethods := types.NewMethodSet(oldBase)
	valuePossible := true
	for method := range oldIface.Methods() {
		valuePossible = valuePossible && oldValueMethods.Lookup(method.Pkg(), method.Name()) != nil
	}
	if newValue || (newPointer && !valuePossible) {
		return Event{}, false
	}
	base.RuleID, base.Compatibility = "interface.implementation.unqualified", Unknown
	base.Reason = "could not determine whether every instantiation still implements " + interfaceName
	return base, true
}

// lostAt reports a lost value or pointer implementation for one pair of
// corresponding old and new instances.
func (c comparison) lostAt(base Event, oldConcrete, newConcrete types.Type, oldIface, newIface *types.Interface) (Event, bool) {
	oldValue, oldPointer, oldBase := implementsKinds(oldConcrete, oldIface)
	newValue, newPointer, newBase := implementsKinds(newConcrete, newIface)
	var before, after types.Type
	switch {
	case oldValue && !newValue:
		before, after = oldBase, newBase
	case oldPointer && !newPointer:
		before, after = types.NewPointer(oldBase), types.NewPointer(newBase)
	default:
		return Event{}, false
	}
	base.Old = pointer(types.TypeString(before, types.RelativeTo(c.old)))
	base.New = pointer(types.TypeString(after, types.RelativeTo(c.new)))
	base.Reason = *base.Old + " no longer implements " + base.Member
	return base, true
}

func methodSetOf(base types.Type) *types.MethodSet {
	if _, isPointer := base.(*types.Pointer); isPointer {
		return types.NewMethodSet(base)
	}
	return types.NewMethodSet(types.NewPointer(base))
}

// instanceLoss checks the operations clients can use even when they can't
// name the instance. A parameter or constraint can expose a sealed interface
// without giving clients a name for that interface either.
func (c comparison) instanceLoss(old *types.Named, replacement types.Type) Compatibility {
	ptr, nextPtr := types.NewPointer(old), types.NewPointer(replacement)
	class := Compatible
	for m := range types.NewMethodSet(ptr).Methods() {
		fn := m.Obj().(*types.Func)
		if !fn.Exported() {
			continue
		}
		if _, basic := replacement.(*types.Basic); basic {
			return Breaking
		}
		// Even when neither the parameters nor the results mention T, a
		// caller can supply []T to a method with a constraint like U ~[]T.
		if fn.Signature().TypeParams().Len() == 0 {
			continue
		}
		member, _, _ := types.LookupFieldOrMethod(replacement, true, nil, fn.Name())
		current, ok := member.(*types.Func)
		if !ok {
			return Breaking
		}
		changes, _ := c.parameters(Event{OldObject: fn, NewObject: current}, fn.Signature().TypeParams(), current.Signature().TypeParams())
		for _, change := range changes {
			if change.Compatibility == Breaking {
				return Breaking
			}
			if change.Compatibility == Unknown {
				class = Unknown
			}
		}
	}
	for _, pair := range c.uses().interfaces {
		for _, form := range [][2]types.Type{{old, replacement}, {ptr, nextPtr}} {
			switch c.implementationChange(form[0], form[1], pair) {
			case Breaking:
				return Breaking
			case Unknown:
				class = Unknown
			}
		}
	}
	return class
}

// Check the same interface use and type arguments on both sides. In
// particular, implementing Sealed[string] doesn't preserve Sealed[int].
func (c comparison) implementationChange(old, replacement types.Type, use interfaceUse) Compatibility {
	before, after := use.before, use.after
	var args map[*types.TypeParam]types.Type
	params := appendParameters(nil, before)
	shared := len(params) > 0 && mentionsTypeParam(old)
	if before.NumMethods() != 0 {
		// A method can also fix a parameter of the producer: seal(int)
		// requires T=int in the result of func F[T any]() id[T].
		params = appendParameters(params, old)
	}
	if len(params) > 0 {
		for i := 0; i < len(params); i++ {
			params = appendParameters(params, params[i].Constraint())
		}
		view := c.within(c.public())
		args = map[*types.TypeParam]types.Type{}
		view.arguments = args
		if _, possible := view.inferFrom(before, old, params); !possible {
			return Compatible
		}
		if class := view.completeArguments(params); class != Breaking {
			return class
		}
		instance, ok := view.counterpart(before)
		if !ok {
			return Unknown
		}
		before = interfaceOf(instance)
		if old, ok = view.counterpart(old); !ok {
			return Unknown
		}
	}
	accepts := func(t types.Type, iface *types.Interface) bool {
		if iface.IsMethodSet() {
			return types.Implements(t, iface)
		}
		return types.Satisfies(t, iface)
	}
	if !accepts(old, before) {
		// A single choice for both sides can't rule out a relation such as
		// T = []P between the producer's and the interface's parameters.
		if shared {
			return Unknown
		}
		return Compatible
	}
	if len(args) > 0 && mentionsTypeParam(replacement) {
		var ok bool
		if replacement, ok = c.applyArguments(replacement, args); !ok {
			return Unknown
		}
	}
	mapped, ok := c.applyArguments(after, args)
	if !ok {
		return Unknown
	}
	after = interfaceOf(mapped)
	if accepts(replacement, after) {
		return Compatible
	}
	// Don't attribute a constraint change alone to the selected result.
	// Both *id[int] and *int satisfy comparable, and neither fits ~string.
	if accepts(replacement, before) {
		if original, ok := c.counterpart(old); !ok || !accepts(original, after) {
			return Compatible
		}
	}
	if use.signature != nil {
		return c.within(c.public()).constraintCall(use, old, args)
	}
	return Breaking
}

// A private result may meet the constraint on T without being usable in
// Use[T Sealed, Q any](T): the caller can't write T to supply Q.
func (c comparison) constraintCall(use interfaceUse, old types.Type, args map[*types.TypeParam]types.Type) Compatibility {
	c.arguments = args
	if c.arguments == nil {
		c.arguments = map[*types.TypeParam]types.Type{}
	}
	c.arguments[use.parameter] = old
	params := use.signature.TypeParams()
	used := func(p *types.TypeParam) bool {
		return mentions(use.signature, func(t types.Type) bool { return t == p })
	}
	if !used(use.parameter) {
		// In Use[S ~[]E, E Sealed](S), the caller can pass a slice of
		// the result and let Go infer E from S.
		found := false
		for p := range params.TypeParams() {
			if !used(p) || !mentions(p.Constraint(), func(t types.Type) bool { return t == use.parameter }) {
				continue
			}
			constraint, ok := c.counterpart(p.Constraint())
			if !ok {
				return Unknown
			}
			set := c.typeSet(constraint)
			if len(set.terms) != 1 || !types.Satisfies(set.terms[0].typ, interfaceOf(constraint)) {
				return Unknown
			}
			c.arguments[p] = set.terms[0].typ
			found = true
		}
		if !found {
			return Unknown // The constraint depends on another indirect argument.
		}
	}
	if class := c.completeArguments(slices.Collect(params.TypeParams())); class != Breaking {
		return class
	}
	arguments, prefix := c.callArguments(params)
	if !acceptsPrefix(use.signature, arguments, prefix) {
		return Compatible
	}
	return Breaking
}

// relevantSignatures returns the signatures that decide the relation and
// reports whether they, and the value or pointer receiver of every concrete
// method involved, are structurally unchanged.
func (c comparison) relevantSignatures(oldBase, newBase types.Type, oldIface, newIface *types.Interface) ([]types.Type, bool) {
	var relevant []types.Type
	unchanged := oldIface.NumMethods() == newIface.NumMethods()
	oldAll, newAll := methodSetOf(oldBase), methodSetOf(newBase)
	oldValue, newValue := types.NewMethodSet(oldBase), types.NewMethodSet(newBase)
	for _, sides := range []struct {
		iface   *types.Interface
		methods *types.MethodSet
	}{{oldIface, oldAll}, {newIface, newAll}} {
		for method := range sides.iface.Methods() {
			relevant = append(relevant, method.Type())
			if found := sides.methods.Lookup(method.Pkg(), method.Name()); found != nil {
				relevant = append(relevant, found.Type())
			}
		}
	}
	for i := 0; unchanged && i < oldIface.NumMethods(); i++ {
		oldMethod, newMethod := oldIface.Method(i), newIface.Method(i)
		if !c.sameName(oldMethod, newMethod) || !c.same(oldMethod.Type(), newMethod.Type()) {
			unchanged = false
			break
		}
		oldFound, newFound := oldAll.Lookup(oldMethod.Pkg(), oldMethod.Name()), newAll.Lookup(newMethod.Pkg(), newMethod.Name())
		if (oldFound == nil) != (newFound == nil) ||
			(oldValue.Lookup(oldMethod.Pkg(), oldMethod.Name()) == nil) != (newValue.Lookup(newMethod.Pkg(), newMethod.Name()) == nil) ||
			(oldFound != nil && !c.same(oldFound.Type(), newFound.Type())) {
			unchanged = false
		}
	}
	return relevant, unchanged
}

// mentionsTypeParam reports whether t refers to any type parameter.
func mentionsTypeParam(t types.Type) bool {
	return mentions(t, func(t types.Type) bool { _, ok := t.(*types.TypeParam); return ok })
}

func appendParameters(params []*types.TypeParam, t types.Type) []*types.TypeParam {
	mentions(t, func(t types.Type) bool {
		if p, ok := t.(*types.TypeParam); ok && !slices.Contains(params, p) {
			params = append(params, p)
		}
		return false
	})
	return params
}

// mentions reports whether match accepts t or a type that t is written with.
func mentions(t types.Type, match func(types.Type) bool) bool {
	return mentionsExcept(t, func(types.Type) bool { return false }, match)
}

// mentionsExcept is like mentions but skips whole subtrees, including their roots.
func mentionsExcept(t types.Type, skip, match func(types.Type) bool) bool {
	if skip(t) {
		return false
	}
	if match(t) {
		return true
	}
	switch t := t.(type) {
	case *types.Alias:
		return mentionsExcept(types.Unalias(t), skip, match)
	case *types.Named:
		for arg := range t.TypeArgs().Types() {
			if mentionsExcept(arg, skip, match) {
				return true
			}
		}
		return false
	case *types.Pointer:
		return mentionsExcept(t.Elem(), skip, match)
	case *types.Slice:
		return mentionsExcept(t.Elem(), skip, match)
	case *types.Array:
		return mentionsExcept(t.Elem(), skip, match)
	case *types.Chan:
		return mentionsExcept(t.Elem(), skip, match)
	case *types.Map:
		return mentionsExcept(t.Key(), skip, match) || mentionsExcept(t.Elem(), skip, match)
	case *types.Signature:
		return mentionsExcept(t.Params(), skip, match) || mentionsExcept(t.Results(), skip, match)
	case *types.Tuple:
		for variable := range t.Variables() {
			if mentionsExcept(variable.Type(), skip, match) {
				return true
			}
		}
		return false
	case *types.Struct:
		for field := range t.Fields() {
			if mentionsExcept(field.Type(), skip, match) {
				return true
			}
		}
		return false
	case *types.Interface:
		// A method of an embedded interface can mention t itself.
		for method := range t.ExplicitMethods() {
			if mentionsExcept(method.Type(), skip, match) {
				return true
			}
		}
		for embedded := range t.EmbeddedTypes() {
			if mentionsExcept(embedded, skip, match) {
				return true
			}
		}
		return false
	case *types.Union:
		for term := range t.Terms() {
			if mentionsExcept(term.Type(), skip, match) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// witnesses yields corresponding old and new type-argument lists (concrete
// parameters first, then interface parameters) in a deterministic order,
// bounded by maxWitnessCombinations. The list is exhaustive if the method
// signatures determine every argument: no other instance implemented iface.
func (c comparison) witnesses(concrete, iface relationSide, oldIface *types.Interface, oldBase types.Type) (args func(yield func([]types.Type, []types.Type) bool), exhaustive bool) {
	params := append(slices.Clone(concrete.params), iface.params...)
	inferred := map[*types.TypeParam][]types.Type{}
	methods := methodSetOf(oldBase)
	for method := range oldIface.Methods() {
		if found := methods.Lookup(method.Pkg(), method.Name()); found != nil {
			c.bind(found.Type(), method.Type(), params, inferred)
			c.bind(method.Type(), found.Type(), params, inferred)
		}
	}
	undetermined := slices.ContainsFunc(params, func(param *types.TypeParam) bool {
		return len(inferred[param]) == 0 || slices.ContainsFunc(inferred[param], func(t types.Type) bool {
			_, ok := c.counterpart(t)
			return !ok
		})
	})
	return c.combinations(params, inferred), !undetermined
}

func (c comparison) combinations(params []*types.TypeParam, inferred map[*types.TypeParam][]types.Type) func(yield func([]types.Type, []types.Type) bool) {
	candidates := make([][][2]types.Type, len(params))
	for i, param := range params {
		candidates[i] = c.argumentCandidates(param, inferred[param])
		if len(candidates[i]) == 0 {
			return func(func([]types.Type, []types.Type) bool) {}
		}
	}
	return func(yield func([]types.Type, []types.Type) bool) {
		index := make([]int, len(params))
		for range maxWitnessCombinations {
			oldArgs, newArgs := make([]types.Type, len(params)), make([]types.Type, len(params))
			for i := range params {
				oldArgs[i], newArgs[i] = candidates[i][index[i]][0], candidates[i][index[i]][1]
			}
			if !yield(oldArgs, newArgs) {
				return
			}
			position := len(index) - 1
			for ; position >= 0; position-- {
				index[position]++
				if index[position] < len(candidates[position]) {
					break
				}
				index[position] = 0
			}
			if position < 0 {
				return
			}
		}
	}
}

// bind infers type arguments for the relation's type parameters by matching a
// pattern type against a type that mentions none of them.
func (c comparison) bind(pattern, concrete types.Type, params []*types.TypeParam, inferred map[*types.TypeParam][]types.Type) {
	pattern, concrete = types.Unalias(pattern), types.Unalias(concrete)
	if param, ok := pattern.(*types.TypeParam); ok {
		// A parameter of another declaration can be part of an argument,
		// as when Open[S](box[S]) receives a box[id[T]] from A[T].
		if slices.Contains(params, param) && !mentions(concrete, func(t types.Type) bool {
			p, ok := t.(*types.TypeParam)
			return ok && slices.Contains(params, p)
		}) {
			if !slices.ContainsFunc(inferred[param], func(t types.Type) bool { return types.Identical(t, concrete) }) {
				inferred[param] = append(inferred[param], concrete)
			}
		}
		return
	}
	switch p := pattern.(type) {
	case *types.Pointer:
		if q, ok := concrete.(*types.Pointer); ok {
			c.bind(p.Elem(), q.Elem(), params, inferred)
		}
	case *types.Slice:
		if q, ok := concrete.(*types.Slice); ok {
			c.bind(p.Elem(), q.Elem(), params, inferred)
		}
	case *types.Array:
		if q, ok := concrete.(*types.Array); ok && p.Len() == q.Len() {
			c.bind(p.Elem(), q.Elem(), params, inferred)
		}
	case *types.Chan:
		if q, ok := concrete.(*types.Chan); ok && p.Dir() == q.Dir() {
			c.bind(p.Elem(), q.Elem(), params, inferred)
		}
	case *types.Map:
		if q, ok := concrete.(*types.Map); ok {
			c.bind(p.Key(), q.Key(), params, inferred)
			c.bind(p.Elem(), q.Elem(), params, inferred)
		}
	case *types.Struct:
		if q, ok := concrete.(*types.Struct); ok && p.NumFields() == q.NumFields() {
			for i := range p.NumFields() {
				x, y := p.Field(i), q.Field(i)
				if !c.sameName(x, y) || x.Embedded() != y.Embedded() || p.Tag(i) != q.Tag(i) {
					return
				}
				c.bind(x.Type(), y.Type(), params, inferred)
			}
		}
	case *types.Interface:
		if q, ok := concrete.(*types.Interface); ok && p.NumMethods() == q.NumMethods() {
			// Interface identity depends on methods, not embedding order.
			// A promoted method may return the same anonymous interface.
			for pair := c.comparing; pair != nil; pair = pair.outer {
				if pair.old == p && pair.new == q {
					return
				}
			}
			c.comparing = &interfacePair{p, q, c.comparing}
			for m := range p.Methods() {
				if other, _, _ := types.LookupFieldOrMethod(q, false, m.Pkg(), m.Name()); other != nil {
					c.bind(m.Type(), other.Type(), params, inferred)
				}
			}
		}
	case *types.Signature:
		if q, ok := concrete.(*types.Signature); ok && p.Variadic() == q.Variadic() &&
			p.Params().Len() == q.Params().Len() && p.Results().Len() == q.Results().Len() {
			for i := range p.Params().Len() {
				c.bind(p.Params().At(i).Type(), q.Params().At(i).Type(), params, inferred)
			}
			for i := range p.Results().Len() {
				c.bind(p.Results().At(i).Type(), q.Results().At(i).Type(), params, inferred)
			}
		}
	case *types.Named:
		if q, ok := concrete.(*types.Named); ok && p.Origin().Obj() == q.Origin().Obj() && p.TypeArgs().Len() == q.TypeArgs().Len() {
			for i := range p.TypeArgs().Len() {
				c.bind(p.TypeArgs().At(i), q.TypeArgs().At(i), params, inferred)
			}
		}
	}
}

// argumentCandidates lists corresponding old and new types to try for a type
// parameter: types inferred from the relation's signatures, then predeclared
// int and string, then the package's own non-generic named types. Types
// without a new-snapshot counterpart are skipped.
func (c comparison) argumentCandidates(param *types.TypeParam, inferred []types.Type) [][2]types.Type {
	var candidates [][2]types.Type
	add := func(t types.Type) {
		if len(candidates) >= maxArgumentCandidates || slices.ContainsFunc(candidates, func(have [2]types.Type) bool { return types.Identical(have[0], t) }) {
			return
		}
		if counterpart, ok := c.counterpart(t); ok {
			candidates = append(candidates, [2]types.Type{t, counterpart})
		}
	}
	for _, t := range inferred {
		add(t)
	}
	if set := c.typeSet(param.Constraint()); !set.all {
		for _, element := range set.terms {
			add(element.typ)
		}
	}
	add(types.Typ[types.Int])
	add(types.Typ[types.String])
	for _, name := range c.old.Scope().Names() {
		if object, ok := c.old.Scope().Lookup(name).(*types.TypeName); ok && !object.IsAlias() {
			if named, ok := object.Type().(*types.Named); ok && named.TypeParams().Len() == 0 {
				add(named)
			}
		}
	}
	return candidates
}

// counterpart maps an old-snapshot type to the corresponding new-snapshot
// type. Named types of the compared package correspond by name, those of other
// packages by import path; predeclared and universe types are shared. It also
// makes the replacements in arguments and abstract, even within a constraint.
func (c comparison) counterpart(t types.Type) (types.Type, bool) {
	if c.abstract != nil {
		if replacement := c.abstract(t); replacement != nil {
			return replacement, true
		}
	}
	switch t := t.(type) {
	case *types.Basic:
		return t, true
	case *types.TypeParam:
		arg, ok := c.arguments[t]
		return arg, ok
	case *types.Alias:
		return c.counterpart(types.Unalias(t))
	case *types.Named:
		object := t.Obj()
		if object.Pkg() == nil {
			return t, true
		}
		pkg := c.newPackage(object.Pkg())
		if pkg == nil {
			return nil, false
		}
		mapped, ok := pkg.Scope().Lookup(object.Name()).(*types.TypeName)
		if !ok {
			return nil, false
		}
		if t.TypeArgs().Len() == 0 {
			if named, ok := mapped.Type().(*types.Named); ok && named.TypeParams().Len() == 0 {
				return named, true
			}
			return nil, false
		}
		if typeParameters(mapped.Type()).Len() != t.TypeArgs().Len() {
			return nil, false
		}
		args := make([]types.Type, t.TypeArgs().Len())
		for i := range args {
			arg, ok := c.counterpart(t.TypeArgs().At(i))
			if !ok {
				return nil, false
			}
			args[i] = arg
		}
		// A constraint such as Ordered[T] can apply to T itself.
		instance, err := types.Instantiate(nil, mapped.Type(), args, c.arguments == nil)
		return instance, err == nil
	case *types.Pointer:
		elem, ok := c.counterpart(t.Elem())
		return types.NewPointer(elem), ok
	case *types.Slice:
		elem, ok := c.counterpart(t.Elem())
		return types.NewSlice(elem), ok
	case *types.Array:
		elem, ok := c.counterpart(t.Elem())
		return types.NewArray(elem, t.Len()), ok
	case *types.Chan:
		elem, ok := c.counterpart(t.Elem())
		return types.NewChan(t.Dir(), elem), ok
	case *types.Map:
		key, okKey := c.counterpart(t.Key())
		elem, okElem := c.counterpart(t.Elem())
		return types.NewMap(key, elem), okKey && okElem
	case *types.Struct:
		fields := make([]*types.Var, t.NumFields())
		tags := make([]string, len(fields))
		for i := range fields {
			f := t.Field(i)
			typ, ok := c.counterpart(f.Type())
			pkg, mapped := c.memberPackage(f)
			if !ok || !mapped {
				return nil, false
			}
			fields[i] = types.NewField(f.Pos(), pkg, f.Name(), typ, f.Embedded())
			tags[i] = t.Tag(i)
		}
		return types.NewStruct(fields, tags), true
	case *types.Signature:
		return c.counterpartSignature(t)
	case *types.Interface:
		if !t.IsMethodSet() && c.arguments == nil {
			return nil, false
		}
		// Rebuild explicit methods only. A promoted method can refer back
		// to this literal through the named interface that it embeds.
		var methods []*types.Func
		for m := range t.ExplicitMethods() {
			sig, ok := c.counterpartSignature(m.Signature())
			pkg, mapped := c.memberPackage(m)
			if !ok || !mapped {
				return nil, false
			}
			methods = append(methods, types.NewFunc(m.Pos(), pkg, m.Name(), sig))
		}
		var embedded []types.Type
		for elem := range t.EmbeddedTypes() {
			mapped, ok := c.counterpart(elem)
			if !ok || (types.IsInterface(elem) && !types.IsInterface(mapped)) {
				return nil, false
			}
			embedded = append(embedded, mapped)
		}
		return types.NewInterfaceType(methods, embedded).Complete(), true
	case *types.Union:
		terms := make([]*types.Term, t.Len())
		for i := range terms {
			typ, ok := c.counterpart(t.Term(i).Type())
			if !ok {
				return nil, false
			}
			terms[i] = types.NewTerm(t.Term(i).Tilde(), typ)
		}
		return types.NewUnion(terms), true
	default:
		return nil, false
	}
}

// Only unexported members need a package for type identity.
func (c comparison) memberPackage(member types.Object) (*types.Package, bool) {
	if member.Exported() || member.Pkg() == nil {
		return nil, true
	}
	pkg := c.newPackage(member.Pkg())
	return pkg, pkg != nil
}

func (c comparison) counterpartSignature(sig *types.Signature) (*types.Signature, bool) {
	if sig.TypeParams().Len() != 0 {
		return nil, false
	}
	tuple := func(list *types.Tuple) (*types.Tuple, bool) {
		vars := make([]*types.Var, list.Len())
		for i := range vars {
			v := list.At(i)
			typ, ok := c.counterpart(v.Type())
			if !ok {
				return nil, false
			}
			vars[i] = types.NewVar(v.Pos(), nil, v.Name(), typ)
		}
		return types.NewTuple(vars...), true
	}
	params, okParams := tuple(sig.Params())
	results, okResults := tuple(sig.Results())
	if !okParams || !okResults {
		return nil, false
	}
	return types.NewSignatureType(nil, nil, nil, params, results, sig.Variadic()), true
}

// newPackage finds the new-snapshot package corresponding to an old one: the
// compared package itself, or the import with the same path.
func (c comparison) newPackage(old *types.Package) *types.Package {
	if old == c.old || c.modules.samePackage(old.Path(), c.new.Path()) {
		return c.new
	}
	seen := map[*types.Package]bool{}
	var find func(*types.Package) *types.Package
	find = func(pkg *types.Package) *types.Package {
		if seen[pkg] {
			return nil
		}
		seen[pkg] = true
		if c.modules.samePackage(old.Path(), pkg.Path()) {
			return pkg
		}
		for _, imported := range pkg.Imports() {
			if found := find(imported); found != nil {
				return found
			}
		}
		return nil
	}
	return find(c.new)
}
