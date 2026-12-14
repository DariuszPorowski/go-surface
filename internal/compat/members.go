package compat

import "go/types"

// apidiff matches imported types by package and name, so it can miss a
// change from Box[int] to Box[string]. If ignoring the arguments makes the
// types match, the arguments explain the difference.
func (c comparison) changedImportedArgs(a, b types.Type) bool {
	if c.same(a, b) {
		return false
	}
	c.ignoreImportedArgs = true
	return c.same(a, b)
}

func (c comparison) useChanges(old, current types.Object, wholeTypeChanged bool) []Event {
	var events []Event
	changed := func(member string, a, b types.Object) {
		before, after := typeText(a, c.old), typeText(b, c.new)
		events = append(events, Event{RuleID: "type.changed", Compatibility: Breaking, Symbol: old.Name(), Member: member,
			OldObject: a, NewObject: b, Old: before, New: after, Reason: "changed from " + *before + " to " + *after})
	}
	defined := func(obj types.Object) *types.Named {
		if name, ok := obj.(*types.TypeName); ok {
			t, _ := name.Type().(*types.Named)
			return t
		}
		return nil
	}
	a, b := defined(old), defined(current)
	if a == nil || b == nil {
		if c.changedImportedArgs(old.Type(), current.Type()) {
			changed("", old, current)
		}
		return events
	}
	if a.TypeParams().Len() != b.TypeParams().Len() {
		return nil
	}
	switch a.Underlying().(type) {
	case *types.Struct:
		if _, ok := b.Underlying().(*types.Struct); !ok {
			return nil
		}
		for name := range exportedFieldNames(a) {
			previous, _, _ := types.LookupFieldOrMethod(a, true, nil, name)
			field, ok := previous.(*types.Var)
			if !ok {
				continue
			}
			next, _, _ := types.LookupFieldOrMethod(b, true, nil, name)
			if _, ok := next.(*types.Var); !ok {
				// A promoted method can hide a field or make its name ambiguous
				// even if the embedded struct hasn't changed.
				events = append(events, Event{RuleID: "field.removed", Compatibility: Breaking, Symbol: old.Name(),
					Member: name, OldObject: field, NewObject: current, Old: typeText(field, c.old), Reason: "removed"})
			} else if c.changedImportedArgs(field.Type(), next.Type()) {
				changed(name, field, next)
			}
		}
	case *types.Interface:
		// The method sets below include embedded interfaces.
	default:
		if c.changedImportedArgs(a.Underlying(), b.Underlying()) {
			before := types.TypeString(a.Underlying(), types.RelativeTo(c.old))
			after := types.TypeString(b.Underlying(), types.RelativeTo(c.new))
			events = append(events, Event{RuleID: "type.changed", Compatibility: Breaking, Symbol: old.Name(),
				OldObject: old, NewObject: current, Old: &before, New: &after, Reason: "changed from " + before + " to " + after})
		}
	}

	// apidiff can skip methods when the receiver's constraints change.
	// Check T before *T: moving a method to a pointer receiver removes it
	// from T's method set but leaves it in *T's.
	recheck := wholeTypeChanged && a.TypeParams().Len() > 0
	seen := map[string]bool{}
	for _, receiver := range []types.Type{a, types.NewPointer(a)} {
		for method := range types.NewMethodSet(receiver).Methods() {
			m := method.Obj()
			if !m.Exported() || seen[m.Name()] {
				continue
			}
			seen[m.Name()] = true
			next, _, _ := types.LookupFieldOrMethod(b, receiver != a, nil, m.Name())
			if _, ok := next.(*types.Func); ok {
				if (recheck && !c.same(m.Type(), next.Type())) || (!recheck && c.changedImportedArgs(m.Type(), next.Type())) {
					changed(m.Name(), m, next)
				}
			} else if recheck {
				rule := "method.value.removed"
				if receiver != a {
					rule = "method.pointer.removed"
				}
				events = append(events, Event{RuleID: rule, Compatibility: Breaking, Symbol: old.Name(), Member: m.Name(),
					OldObject: m, NewObject: current, Old: typeText(m, c.old), Reason: "removed"})
			}
		}
	}
	return events
}

// Collect field names and let Go resolve shadowing and ambiguity across
// embedding levels, including conflicts between fields and methods.
func exportedFieldNames(t types.Type) map[string]bool {
	names := map[string]bool{}
	seen := map[*types.Struct]bool{}
	var visit func(types.Type)
	visit = func(t types.Type) {
		if p, ok := types.Unalias(t).(*types.Pointer); ok {
			t = p.Elem()
		}
		s, ok := t.Underlying().(*types.Struct)
		if !ok || seen[s] {
			return
		}
		seen[s] = true
		for f := range s.Fields() {
			if f.Exported() {
				names[f.Name()] = true
			}
			if f.Embedded() {
				visit(f.Type())
			}
		}
	}
	visit(t)
	return names
}
