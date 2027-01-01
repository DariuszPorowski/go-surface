package compat

import (
	"go/types"
	"reflect"
	"slices"
)

// overlooked classifies a change from a to b that apidiff doesn't notice. It
// matches types of other packages by package and name, so Box[int] is
// Box[string], and an instance of a generic type, such as ID[User], with the
// basic type it is defined as. The result is Compatible if a and b don't differ
// or the change can't affect clients. Other changes are Compatible, too, if
// apidiff has compared a and b and reports them.
func (c comparison) overlooked(a, b types.Type, compared bool) Compatibility {
	if c.same(a, b) {
		return Compatible
	}
	lenient := c
	lenient.likeApidiff = true
	if !lenient.same(a, b) {
		if compared {
			return Compatible
		}
		return Breaking
	}
	// One instance that clients can't obtain doesn't hide another change.
	for _, class := range []Compatibility{Compatible, Unknown} {
		if c.ignored = append(c.ignored, class); c.same(a, b) {
			return class
		}
	}
	return Breaking
}

// missedChanges reports what apidiff misses in the declaration old, or reports
// for another type, as of x/exp b60be12c2001. For example, it misses methods
// that an interface loses with an embedded one. If compared is false, apidiff
// has not compared the fields and methods of old at all. The second result
// says whether every enclosing unnamed struct had a matching new struct.
func (c comparison) missedChanges(old, current types.Object, compared bool, access Access) ([]Event, bool) {
	var events []Event
	matched := 0
	embeddings := c.selectedNew[old.Name()].embeddings
	if len(access.embeddings) > 0 && len(embeddings) == 0 {
		// The declaration may have moved out of the selected file.
		embeddings = c.newPublic().exposure[c.new.Path()][old.Name()].embeddings
	}
	for _, before := range access.embeddings {
		for _, after := range embeddings {
			if before.index != after.index || !c.same(before.outer, after.outer) {
				continue
			}
			i := before.index
			if !access.Held && types.Comparable(before.outer) && !types.Comparable(after.outer) &&
				!types.Comparable(after.outer.Field(i).Type()) {
				events = append(events, Event{RuleID: "type.comparability.lost", Compatibility: Breaking,
					Symbol: old.Name(), OldObject: old, NewObject: current, Old: typeText(old, c.old), New: typeText(current, c.new),
					Reason: "the struct embedding " + old.Name() + " is no longer comparable"})
			}
			events = append(events, c.memberChanges(old, current, before.outer, after.outer, false, i)...)
			matched++
			break
		}
	}
	if access.Held {
		events = append(events, c.declarationChanges(old, current, compared, access)...)
	}
	return events, matched == len(access.embeddings)
}

func (c comparison) declarationChanges(old, current types.Object, compared bool, access Access) []Event {
	var events []Event
	defined := func(obj types.Object) *types.Named {
		if name, ok := obj.(*types.TypeName); ok {
			t, _ := name.Type().(*types.Named)
			return t
		}
		return nil
	}
	a, b := defined(old), defined(current)
	if a == nil || b == nil {
		if class := c.overlooked(old.Type(), current.Type(), true); class != Compatible {
			events = append(events, c.changedType(old.Name(), "", old, current, class))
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
	if reflect.TypeOf(a.Underlying()) != reflect.TypeOf(b.Underlying()) {
		whole("type.changed", "changed from "+definition(a, c.old)+" to "+definition(b, c.new))
		return events
	}
	if a.TypeParams().Len() == 0 {
		if types.Comparable(a) && !types.Comparable(b) {
			whole("type.comparability.lost", "old is comparable, new is not")
		}
	} else if !old.Exported() {
		events = append(events, c.comparabilityChange(a.Obj(), b.Obj(), access.instances)...)
	}
	switch underlying := a.Underlying().(type) {
	case *types.Struct:
		// Fields and methods are compared below.
	case *types.Interface:
		sealing := unexportedMethod(b.Underlying().(*types.Interface))
		if !compared && sealing != nil && unexportedMethod(underlying) == nil {
			events = append(events, Event{RuleID: "interface.sealed", Compatibility: Breaking, Symbol: old.Name(), Member: sealing.Name(),
				OldObject: old, NewObject: sealing, New: typeText(sealing, c.new), Reason: "added unexported method"})
		}
	default:
		if class := c.overlooked(a.Underlying(), b.Underlying(), compared); class != Compatible {
			before, after := definition(a, c.old), definition(b, c.new)
			event := Event{RuleID: "type.changed", Compatibility: class, Symbol: old.Name(),
				OldObject: old, NewObject: current, Old: &before, New: &after, Reason: changedReason(before, after, class)}
			switch from := underlying.(type) {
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
	return append(events, c.memberChanges(old, current, a, b, compared, -1)...)
}

func (c comparison) changedType(symbol, member string, a, b types.Object, class Compatibility) Event {
	before, after := typeText(a, c.old), typeText(b, c.new)
	return Event{RuleID: "type.changed", Compatibility: class, Symbol: symbol, Member: member,
		OldObject: a, NewObject: b, Old: before, New: after, Reason: changedReason(*before, *after, class)}
}

func changedReason(before, after string, class Compatibility) string {
	reason := "changed from " + before + " to " + after
	if class == Unknown {
		reason += "; could not determine whether callers can still obtain the old type"
	}
	return reason
}

// For an unnamed struct, attribute only selectors that go through the
// embedded field at index. A named type owns its entire method set.
func (c comparison) memberChanges(old, current types.Object, a, b types.Type, compared bool, index int) []Event {
	var events []Event
	inScope := func(path []int) bool { return index < 0 || len(path) > 1 && path[0] == index }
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
	if _, ok := a.Underlying().(*types.Struct); ok {
		for name := range exportedFieldNames(a) {
			previous, path, _ := types.LookupFieldOrMethod(a, true, nil, name)
			field, ok := previous.(*types.Var)
			if !ok || !inScope(path) {
				continue
			}
			next, _, _ := types.LookupFieldOrMethod(b, true, nil, name)
			if _, ok := next.(*types.Var); !ok {
				removed("field.removed", field)
				continue
			}
			if class := c.overlooked(field.Type(), next.Type(), compared); class != Compatible {
				events = append(events, c.changedType(old.Name(), name, field, next, class))
			}
		}
		if !compared {
			for name := range exportedFieldNames(b) {
				next, path, _ := types.LookupFieldOrMethod(b, true, nil, name)
				field, ok := next.(*types.Var)
				if !ok || !inScope(path) {
					continue
				}
				previous, _, _ := types.LookupFieldOrMethod(a, true, nil, name)
				if _, existed := previous.(*types.Var); !existed {
					events = append(events, Event{RuleID: "field.added", Compatibility: Compatible, Symbol: old.Name(), Member: name,
						OldObject: old, NewObject: field, New: typeText(field, c.new), Reason: "added"})
				}
			}
		}
	}

	// Check T before *T: moving a method to a pointer receiver removes it
	// from T's method set but leaves it in *T's.
	seen := map[string]bool{}
	for _, receiver := range []types.Type{a, types.NewPointer(a)} {
		for method := range types.NewMethodSet(receiver).Methods() {
			m := method.Obj().(*types.Func)
			if !m.Exported() || seen[m.Name()] || !inScope(method.Index()) {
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
			if class := c.overlooked(m.Type(), current.Type(), compared && c.changedWhereDeclared(m)); class != Compatible {
				events = append(events, c.changedType(old.Name(), m.Name(), m, current, class))
			}
			parameters, _ := c.parameters(Event{Symbol: old.Name(), Member: m.Name(), OldObject: m, NewObject: current},
				m.Signature().TypeParams(), current.Signature().TypeParams())
			events = append(events, parameters...)
		}
	}
	return append(events, c.addedMethods(old, a, b, compared, inScope)...)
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
	// A checked unnamed embedding can shadow this method. In that case
	// the declaring type's finding is suppressed; report it on the type
	// whose clients can still select the method.
	if declaring == nil || declaring.Pkg() != c.old || c.selectedOld[declaring.Name()].embeddingOnly() {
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
func (c comparison) addedMethods(old types.Object, a, b types.Type, compared bool, inScope func([]int) bool) []Event {
	rule, class := "method.added", Compatible
	if iface, ok := a.Underlying().(*types.Interface); ok {
		// foreignSealedAdditions handles interfaces sealed only by other packages.
		if unexportedMethod(iface) == nil {
			rule, class = "interface.method.added", Breaking
		}
	}
	var events []Event
	seen := map[string]bool{}
	for _, receiver := range []types.Type{b, types.NewPointer(b)} {
		for method := range types.NewMethodSet(receiver).Methods() {
			m := method.Obj().(*types.Func)
			if !m.Exported() || seen[m.Name()] || !inScope(method.Index()) || hasMethod(a, receiver != b, m.Name()) {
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
	if declaring == nil || declaring.Pkg() != c.new || c.selectedOld[declaring.Name()].embeddingOnly() {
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

// usesMethods reports whether clients can use a method of an old type: an
// exported one, or all of an exported interface.
func (c comparison) usesMethods(t types.Type) bool {
	methods := types.NewMethodSet(types.NewPointer(t))
	for method := range methods.Methods() {
		if method.Obj().Exported() {
			return true
		}
	}
	return methods.Len() > 0 && slices.ContainsFunc(c.old.Scope().Names(), func(name string) bool {
		object, ok := c.old.Scope().Lookup(name).(*types.TypeName)
		if !ok || !object.Exported() {
			return false
		}
		iface, ok := object.Type().Underlying().(*types.Interface)
		if !ok || iface.NumMethods() == 0 {
			return false
		}
		params := declarationParameters(object.Type())
		if len(params) == 0 {
			return types.Implements(types.NewPointer(t), iface)
		}
		// Some type argument might do.
		for method := range iface.Methods() {
			own := methods.Lookup(method.Pkg(), method.Name())
			if own == nil {
				return false
			}
			if _, ok := c.within(c.public()).match(method.Type(), own.Type(), params); !ok {
				return false
			}
		}
		return true
	})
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

// exportedFieldNames collects candidate field names across embedding levels.
// Callers must use types.LookupFieldOrMethod to resolve shadowing and ambiguity.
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
