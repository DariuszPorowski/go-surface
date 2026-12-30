package compat

import (
	"go/types"
	"reflect"
	"slices"
)

// overlooked reports whether a and b differ only in ways that apidiff doesn't
// notice. It matches types of other packages by package and name, so Box[int]
// is Box[string], and an instance of a generic type, such as ID[User], with the
// basic type it is defined as.
func (c comparison) overlooked(a, b types.Type) bool {
	if c.same(a, b) {
		return false
	}
	c.likeApidiff = true
	return c.same(a, b)
}

// missedChanges reports what apidiff misses in the declaration old, or reports
// for another type, as of x/exp b60be12c2001. For example, it misses methods
// that an interface loses with an embedded one. If compared is false, apidiff
// has not compared the fields and methods of old at all.
func (c comparison) missedChanges(old, current types.Object, compared bool, access Access) []Event {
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
		if c.overlooked(old.Type(), current.Type()) {
			changed("", old, current)
		}
		return events
	}
	if a.TypeParams().Len() != b.TypeParams().Len() {
		return nil
	}
	whole := func(rule, reason string) {
		events = append(events, Event{RuleID: rule, Compatibility: Breaking, Symbol: old.Name(), OldObject: old, NewObject: current,
			Old: typeText(old, c.old), New: typeText(current, c.new), Reason: reason})
	}
	definition := func(t *types.Named, pkg *types.Package) string {
		return types.TypeString(t.Underlying(), types.RelativeTo(pkg))
	}
	// apidiff keeps only one message for a type, so a lost implementation can
	// replace the ones about its definition.
	if access.Held && reflect.TypeOf(a.Underlying()) != reflect.TypeOf(b.Underlying()) {
		whole("type.changed", "changed from "+definition(a, c.old)+" to "+definition(b, c.new))
		return events
	}
	if a.TypeParams().Len() == 0 {
		if access.Held && types.Comparable(a) && !types.Comparable(b) {
			whole("type.comparability.lost", "old is comparable, new is not")
		}
	} else if !old.Exported() && access.Held {
		events = append(events, c.comparabilityChange(a.Obj(), b.Obj(), access.instances)...)
	}
	removed := func(rule string, member types.Object) {
		event := Event{RuleID: rule, Compatibility: Breaking, Symbol: old.Name(), Member: member.Name(),
			OldObject: member, NewObject: current, Old: typeText(member, c.old), Reason: "removed"}
		// The name can still exist: a method hides a promoted field or makes it
		// ambiguous, and one with a pointer receiver replaces a value method.
		if next, _, _ := types.LookupFieldOrMethod(b, true, nil, member.Name()); next != nil {
			event.NewObject, event.New = next, typeText(next, c.new)
		}
		events = append(events, event)
	}
	_, isStruct := a.Underlying().(*types.Struct)
	iface, isInterface := a.Underlying().(*types.Interface)
	switch {
	case isStruct || !access.Held:
		// An inaccessible embedded pointer exposes only promoted members.
		// Check both field sets even when just one side is a struct.
		for name := range exportedFieldNames(a) {
			previous, _, _ := types.LookupFieldOrMethod(a, true, nil, name)
			field, ok := previous.(*types.Var)
			if !ok {
				continue
			}
			next, _, _ := types.LookupFieldOrMethod(b, true, nil, name)
			if _, ok := next.(*types.Var); !ok {
				removed("field.removed", field)
			} else if c.overlooked(field.Type(), next.Type()) || (!compared && !c.same(field.Type(), next.Type())) {
				changed(name, field, next)
			}
		}
		if !compared {
			for name := range exportedFieldNames(b) {
				next, _, _ := types.LookupFieldOrMethod(b, true, nil, name)
				field, ok := next.(*types.Var)
				if !ok {
					continue
				}
				previous, _, _ := types.LookupFieldOrMethod(a, true, nil, name)
				if _, existed := previous.(*types.Var); !existed {
					events = append(events, Event{RuleID: "field.added", Compatibility: Compatible, Symbol: old.Name(), Member: name,
						OldObject: old, NewObject: field, New: typeText(field, c.new), Reason: "added"})
				}
			}
		}
	case isInterface:
		// The method sets below include embedded interfaces.
		sealing := unexportedMethod(b.Underlying().(*types.Interface))
		if !compared && sealing != nil && unexportedMethod(iface) == nil {
			events = append(events, Event{RuleID: "interface.sealed", Compatibility: Breaking, Symbol: old.Name(), Member: sealing.Name(),
				OldObject: old, NewObject: sealing, New: typeText(sealing, c.new), Reason: "added unexported method"})
		}
	default:
		if c.overlooked(a.Underlying(), b.Underlying()) || (!compared && !c.same(a.Underlying(), b.Underlying())) {
			before, after := definition(a, c.old), definition(b, c.new)
			event := Event{RuleID: "type.changed", Compatibility: Breaking, Symbol: old.Name(),
				OldObject: old, NewObject: current, Old: &before, New: &after, Reason: "changed from " + before + " to " + after}
			switch from := a.Underlying().(type) {
			case *types.Basic:
				if numericWidening(from.Kind(), b.Underlying().(*types.Basic).Kind()) {
					event.RuleID, event.Compatibility = "numeric.underlying.widened", Compatible
				}
			case *types.Chan:
				to := b.Underlying().(*types.Chan)
				if c.same(from.Elem(), to.Elem()) {
					event.RuleID = "channel.direction.changed"
					if to.Dir() == types.SendRecv {
						event.RuleID, event.Compatibility = "channel.direction.widened", Compatible
					}
				}
			}
			events = append(events, event)
		}
	}

	// Check T before *T: moving a method to a pointer receiver removes it
	// from T's method set but leaves it in *T's.
	seen := map[string]bool{}
	for _, receiver := range access.receivers(a) {
		for method := range types.NewMethodSet(receiver).Methods() {
			m := method.Obj().(*types.Func)
			if !m.Exported() || seen[m.Name()] {
				continue
			}
			seen[m.Name()] = true
			next, _, _ := types.LookupFieldOrMethod(b, receiver != a, nil, m.Name())
			current, ok := next.(*types.Func)
			if !ok {
				rule := "method.value.removed"
				if receiver != a {
					rule = "method.pointer.removed"
				}
				removed(rule, m)
				continue
			}
			if c.overlooked(m.Type(), current.Type()) || (!c.same(m.Type(), current.Type()) && (!compared || !c.changedWhereDeclared(m))) {
				changed(m.Name(), m, current)
			}
			parameters, _ := c.parameters(Event{Symbol: old.Name(), Member: m.Name(), OldObject: m, NewObject: current},
				m.Signature().TypeParams(), current.Signature().TypeParams())
			events = append(events, parameters...)
		}
	}
	return append(events, c.addedMethods(old, a, b, compared, access)...)
}

func (access Access) receivers(t *types.Named) []types.Type {
	if !access.Held && access.embeddedPointer {
		return []types.Type{types.NewPointer(t)}
	}
	return []types.Type{t, types.NewPointer(t)}
}

// Match apidiff's portable numeric ranges, independent of the host word size.
func numericWidening(from, to types.BasicKind) bool {
	for _, family := range [][]types.BasicKind{
		{types.Int8, types.Int16, types.Int32, types.Int, types.Int64},
		{types.Uint8, types.Uint16, types.Uint32, types.Uint, types.Uint64},
		{types.Float32, types.Float64},
		{types.Complex64, types.Complex128},
	} {
		if i := slices.Index(family, from); i >= 0 {
			return slices.Contains(family[i+1:], to)
		}
	}
	return false
}

// changedWhereDeclared reports whether a type of the compared package declares
// the old method m and changed it. apidiff reports a changed method for the
// type that declares it, even if another type now promotes a different method.
func (c comparison) changedWhereDeclared(m *types.Func) bool {
	declaring := receiverName(m)
	if declaring == nil || declaring.Pkg() != c.old {
		return false
	}
	before, _ := memberOf(declaring, m.Name())
	after, ok := memberOf(c.new.Scope().Lookup(declaring.Name()), m.Name())
	return !ok || !c.same(before.Type(), after.Type())
}

// addedMethods reports the methods that type b has in addition to a's. apidiff
// reports a promoted one for the type that declares it. If compared is true,
// it is left to apidiff unless that type didn't change or belongs to another
// package.
func (c comparison) addedMethods(old types.Object, a, b *types.Named, compared bool, access Access) []Event {
	rule, class := "method.added", Compatible
	if iface, ok := a.Underlying().(*types.Interface); ok {
		// foreignSealedAdditions handles interfaces sealed only by other packages.
		if unexportedMethod(iface) == nil {
			rule, class = "interface.method.added", Breaking
		}
	}
	var events []Event
	seen := map[string]bool{}
	for _, receiver := range access.receivers(b) {
		for method := range types.NewMethodSet(receiver).Methods() {
			m := method.Obj().(*types.Func)
			if !m.Exported() || seen[m.Name()] || hasMethod(a, receiver != b, m.Name()) {
				continue
			}
			seen[m.Name()] = true
			if compared && c.addedWhereDeclared(m) {
				continue
			}
			events = append(events, Event{RuleID: rule, Compatibility: class, Symbol: old.Name(), Member: m.Name(),
				OldObject: old, NewObject: m, New: typeText(m, c.new), Reason: "added"})
		}
	}
	return events
}

// addedWhereDeclared reports whether a type of the compared package declares
// the new method m and did not have it before.
func (c comparison) addedWhereDeclared(m *types.Func) bool {
	declaring := receiverName(m)
	if declaring == nil || declaring.Pkg() != c.new {
		return false
	}
	before := c.old.Scope().Lookup(declaring.Name())
	return before != nil && !hasMethod(before.Type(), pointerReceiver(m), m.Name())
}

func hasMethod(t types.Type, addressable bool, name string) bool {
	member, _, _ := types.LookupFieldOrMethod(t, addressable, nil, name)
	_, ok := member.(*types.Func)
	return ok
}

func unexportedMethod(t *types.Interface) *types.Func {
	for method := range t.Methods() {
		if !method.Exported() {
			return method
		}
	}
	return nil
}

// receiverName returns the type that declares m, or nil for an interface literal.
func receiverName(m *types.Func) *types.TypeName {
	t := types.Unalias(m.Signature().Recv().Type())
	if pointer, ok := t.(*types.Pointer); ok {
		t = types.Unalias(pointer.Elem())
	}
	if named, ok := t.(*types.Named); ok {
		return named.Obj()
	}
	return nil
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
