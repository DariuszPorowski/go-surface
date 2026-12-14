package compat

import (
	"go/types"
	"slices"
)

// comparableWhen records which type arguments must be comparable to use t
// as a map key. A slice, map or function field rules out every argument.
// Pointers and channels are comparable regardless of their element type.
func comparableWhen(t types.Type, required map[int]bool) bool {
	if param, ok := types.Unalias(t).(*types.TypeParam); ok {
		required[param.Index()] = true
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for field := range u.Fields() {
			if !comparableWhen(field.Type(), required) {
				return false
			}
		}
		return true
	case *types.Array:
		return comparableWhen(u.Elem(), required)
	default:
		return types.Comparable(t)
	}
}

// Key[T any] can be a valid map key for int but not for []int. Try concrete
// arguments only if the new definition could rule out a previously valid key.
func (c comparison) comparabilityChange(old, current *types.TypeName) []Event {
	if old.IsAlias() || current.IsAlias() || types.Comparable(current.Type()) {
		return nil
	}
	before, after := map[int]bool{}, map[int]bool{}
	if !comparableWhen(old.Type(), before) {
		return nil
	}
	params := declarationParameters(old.Type())
	for i := range before {
		set := c.typeSet(params[i].Constraint())
		if !set.all && !slices.ContainsFunc(set.terms, func(t term) bool { return types.Comparable(t.typ) || mentionsTypeParam(t.typ) }) {
			return nil
		}
	}
	choices := map[*types.TypeParam][]types.Type{}
	if comparableWhen(current.Type(), after) {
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
	for oldArgs, newArgs := range c.combinations(params, choices) {
		a, err := types.Instantiate(nil, old.Type(), oldArgs, true)
		if err != nil || !types.Comparable(a) {
			continue
		}
		b, err := types.Instantiate(nil, current.Type(), newArgs, true)
		if err == nil && !types.Comparable(b) {
			event.RuleID, event.Compatibility = "type.comparability.lost", Breaking
			event.Reason = types.TypeString(a, types.RelativeTo(c.old)) + " is no longer comparable"
			return []Event{event}
		}
	}
	event.RuleID, event.Compatibility = "type.comparability.unqualified", Unknown
	event.Reason = "could not determine whether all previously comparable instantiations remain comparable"
	return []Event{event}
}
