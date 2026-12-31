package compat

import (
	"go/types"
	"slices"
)

// comparableWhen records which type arguments must be comparable to use t
// as a map key. A slice, map or function field rules out every argument.
// Pointers and channels are comparable regardless of their element type.
func (c comparison) comparableWhen(t types.Type, required map[int]bool) bool {
	return c.comparableWith(t, required, types.Comparable)
}

// A map key may contain interface fields; a strictly comparable constraint
// term may not. Apply the same test to every component, even inside an array.
func (c comparison) comparableWith(t types.Type, required map[int]bool, test func(types.Type) bool) bool {
	if param, ok := types.Unalias(t).(*types.TypeParam); ok {
		// Inside a constraint term, a parameter could be comparable. Its
		// enclosing slice, map or function never is. Don't follow recursive
		// constraints or count a term's parameters as declaration arguments.
		if required == nil {
			return true
		}
		required[param.Index()] = true
		set := c.typeSet(param.Constraint())
		return set.all || slices.ContainsFunc(set.terms, func(t term) bool {
			return c.comparableWith(t.typ, nil, test)
		})
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for field := range u.Fields() {
			if !c.comparableWith(field.Type(), required, test) {
				return false
			}
		}
		return true
	case *types.Array:
		return c.comparableWith(u.Elem(), required, test)
	default:
		return test(t)
	}
}

// Key[T any] can be a valid map key for int but not for []int. Try concrete
// arguments only if the new definition could rule out a previously valid key.
func (c comparison) comparabilityChange(old, current *types.TypeName, instances []*types.Named) []Event {
	if old.IsAlias() || current.IsAlias() || types.Comparable(current.Type()) {
		return nil
	}
	before, after := map[int]bool{}, map[int]bool{}
	if !c.comparableWhen(old.Type(), before) {
		return nil
	}
	params := declarationParameters(old.Type())
	choices := map[*types.TypeParam][]types.Type{}
	if c.comparableWhen(current.Type(), after) {
		for i := range after {
			if !before[i] && !types.Comparable(params[i]) {
				choices[params[i]] = []types.Type{types.NewSlice(types.Typ[types.Byte])}
			}
		}
		if len(choices) == 0 {
			return nil
		}
	}
	event := Event{Symbol: old.Name(), OldObject: old, NewObject: current,
		Old: typeText(old, c.old), New: typeText(current, c.new)}
	lost := func(t types.Type) []Event {
		event.RuleID, event.Compatibility = "type.comparability.lost", Breaking
		event.Reason = types.TypeString(t, types.RelativeTo(c.old)) + " is no longer comparable"
		return []Event{event}
	}
	event.RuleID, event.Compatibility = "type.comparability.unqualified", Unknown
	event.Reason = "could not determine whether all previously comparable instantiations remain comparable"
	if !old.Exported() && !slices.ContainsFunc(instances, forwardsParameters) {
		// Only the selected API can supply instances of a private type.
		// A generic producer can leave some of their arguments open.
		var uncertain []Event
		for _, a := range instances {
			if !c.comparableWhen(a, map[int]bool{}) {
				continue
			}
			b, ok := c.counterpart(a)
			if !ok {
				// Open type arguments may only be available in the new API.
				named := c.exposedInstance(a)
				if named == nil {
					uncertain = []Event{event}
					continue
				}
				b = named
			}
			if types.Comparable(b) {
				continue
			}
			if types.Comparable(a) {
				return lost(a)
			}
			uncertain = []Event{event}
		}
		return uncertain
	}
	for oldArgs, newArgs := range c.combinations(params, choices) {
		a, err := types.Instantiate(nil, old.Type(), oldArgs, true)
		if err != nil || !types.Comparable(a) {
			continue
		}
		b, err := types.Instantiate(nil, current.Type(), newArgs, true)
		if err == nil && !types.Comparable(b) {
			return lost(a)
		}
	}
	return []Event{event}
}

// An exported alias such as type G[T any] = g[T] lets clients choose all
// the same arguments as if g itself were exported.
func forwardsParameters(instance *types.Named) bool {
	for i := range instance.TypeArgs().Len() {
		p, ok := types.Unalias(instance.TypeArgs().At(i)).(*types.TypeParam)
		if !ok || p.Index() != i || !types.Identical(p.Constraint(), instance.TypeParams().At(i).Constraint()) {
			return false
		}
	}
	return true
}
