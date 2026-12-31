package compat

import (
	"go/types"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// supplement adds classifications that golang.org/x/exp/apidiff does not
// report, or not precisely: type-parameter arity and constraint changes of
// exported generic functions, aliases and types, and of generic methods;
// permitted-type-set changes of exported constraint interfaces; methods added
// to interfaces that only other packages seal; members that apidiff misses
// (see missedChanges); and lost implementations, including those of pointers,
// generic types, generic interfaces and aliases (see relation), for the types
// whose values clients can hold. Clients cannot name an unexported type, so
// they cannot instantiate or constrain with it.
// When a generic declaration's report is explained entirely by its type
// parameters, the upstream whole-declaration change is replaced by the precise
// parameter events, or by none when the constraints permit the same types.
func (c comparison) supplement(reported []Event, selected map[string]bool) []Event {
	access := c.selectedOld
	names := slices.Sorted(maps.Keys(selected))
	replaced, removed := map[[2]string]bool{}, map[[2]string]bool{} // by symbol and member
	typeChanged, comparabilityLost := map[string]bool{}, map[string]bool{}
	for _, event := range reported {
		if event.Member == "" {
			switch event.RuleID {
			case "type.changed":
				typeChanged[event.Symbol] = true
			case "type.comparability.lost":
				comparabilityLost[event.Symbol] = true
			}
		}
	}
	unsealed := map[string][]string{}
	checkedEmbeddings := map[string]bool{}
	reached := reachedByApidiff(c.old)
	// promoted holds the methods whose changes missedChanges reports for the
	// types that promote them: the new ones if they were added, or the old ones.
	promoted := map[types.Object]bool{}
	// If a module has a new path, or the constraints of a generic type reject
	// more types, apidiff also reports every use of those types.
	var repeated []string
	if c.modules.Old != c.modules.New {
		repeated = append(repeated, c.modules.New)
	}
	narrowed := func(event Event) bool { return event.RuleID == "type.parameter.constraint.narrowed" }
	var missed, added []Event
	for _, name := range names {
		oldObject, newObject := c.old.Scope().Lookup(name), c.new.Scope().Lookup(name)
		if oldObject == nil || newObject == nil {
			continue
		}
		if access[name].Held || len(access[name].embeddings) > 0 {
			// apidiff skips a generic type if its constraints reject more types.
			skipped := !reached[name] || (typeChanged[name] && typeParameters(oldObject.Type()).Len() > 0)
			changes, checked := c.missedChanges(oldObject, newObject, !skipped, access[name])
			checkedEmbeddings[name] = checked
			for _, event := range changes {
				before, _ := event.OldObject.(*types.Func)
				after, _ := event.NewObject.(*types.Func)
				switch {
				case event.Reason == "added" && after != nil:
					promoted[after.Origin()] = !c.addedWhereDeclared(after)
				case event.TypeParameter != nil || event.RuleID == "type.parameter.arity.changed":
					replaced[[2]string{name, event.Member}] = c.same(event.OldObject.Type(), event.NewObject.Type())
				case before != nil:
					promoted[before.Origin()] = true
					removed[[2]string{name, event.Member}] = event.Reason == "removed"
				}
				missed = append(missed, event)
			}
		}
		if events, _ := c.parameters(Event{}, typeParameters(oldObject.Type()), typeParameters(newObject.Type())); slices.ContainsFunc(events, narrowed) {
			repeated = append(repeated, name+"[")
		}
		if !oldObject.Exported() && !access[name].Held {
			continue
		}
		switch oldObject := oldObject.(type) {
		case *types.Func:
			if newObject, ok := newObject.(*types.Func); ok {
				oldParams, newParams := oldObject.Signature().TypeParams(), newObject.Signature().TypeParams()
				events, _ := c.parameters(Event{Symbol: name, OldObject: oldObject, NewObject: newObject}, oldParams, newParams)
				if oldParams.Len()+newParams.Len() > 0 && c.same(oldObject.Signature(), newObject.Signature()) {
					replaced[[2]string{name}] = true
				}
				added = append(added, events...)
			}
		case *types.TypeName:
			newObject, ok := newObject.(*types.TypeName)
			if !ok {
				continue
			}
			if owners, methods := c.foreignSealedAdditions(oldObject, newObject); len(methods) > 0 {
				unsealed[name] = owners
				for _, method := range methods {
					if !method.Exported() {
						added = append(added, Event{RuleID: "interface.method.added", Compatibility: Breaking, Symbol: name,
							Member: method.Name(), Reason: foreignSealedReason(owners), OldObject: oldObject, NewObject: method,
							New: typeText(method, c.new)})
					}
				}
			}
			if !oldObject.Exported() {
				continue
			}
			oldParams, newParams := typeParameters(oldObject.Type()), typeParameters(newObject.Type())
			events, arity := c.parameters(Event{Symbol: name, OldObject: oldObject, NewObject: newObject}, oldParams, newParams)
			if oldParams.Len()+newParams.Len() > 0 && (arity || c.sameDefinition(oldObject.Type(), newObject.Type())) {
				replaced[[2]string{name}] = true
			}
			added = append(added, events...)
			if !arity && oldParams.Len() > 0 && !comparabilityLost[name] && (!typeChanged[name] || replaced[[2]string{name}]) {
				added = append(added, c.comparabilityChange(oldObject, newObject, nil)...)
			}
			added = append(added, c.constraintChange(name, oldObject, newObject)...)
		}
	}
	implementers := slices.DeleteFunc(names, func(name string) bool { return !access[name].Held })
	added = append(added, c.implementations(implementers)...)
	added = append(added, c.genericImplementations(implementers, reported)...)
	superseded := func(event Event) bool {
		if access[event.Symbol].embeddingOnly() {
			if c.selectedNew[event.Symbol].replacesHeld && (event.RuleID == "interface.method.added" || event.RuleID == "interface.sealed") {
				return false
			}
			// apidiff can match renamed private fields that we couldn't pair.
			// Keep its findings unless we checked all the enclosing structs.
			return checkedEmbeddings[event.Symbol]
		}
		switch event.RuleID {
		case "type.comparability.lost":
			return !access[event.Symbol].Held
		case "type.changed":
			return replaced[[2]string{event.Symbol, event.Member}] || (c.unchanged(event) && (promoted[event.OldObject] ||
				slices.ContainsFunc(repeated, func(name string) bool { return strings.Contains(event.Reason, name) })))
		case "method.value.removed", "method.pointer.removed":
			if removed[[2]string{event.Symbol, event.Member}] {
				return true
			}
			// Clients can only satisfy a constraint, and this one now accepts
			// more types. missedChanges reports the types that embed it.
			return !access[event.Symbol].Held && types.IsInterface(c.old.Scope().Lookup(event.Symbol).Type())
		}
		method, ok := event.NewObject.(*types.Func)
		return ok && event.Reason == "added" && promoted[method.Origin()]
	}
	var events []Event
	retained := slices.DeleteFunc(slices.Clone(reported), superseded)
	for _, event := range append(retained, missed...) {
		// A new interface requirement takes precedence over the same
		// method becoming available on a struct that embeds the interface.
		if event.RuleID == "method.added" && slices.ContainsFunc(retained, func(other Event) bool {
			return other.RuleID == "interface.method.added" && other.Symbol == event.Symbol && other.Member == event.Member
		}) {
			continue
		}
		if before, after, ok := strings.Cut(strings.TrimPrefix(event.Reason, "changed from "), " to "); ok && before == after {
			event.Reason += ", which now names a different type"
		}
		if owners, ok := unsealed[event.Symbol]; ok && event.Compatibility == Compatible &&
			(event.RuleID == "method.added" || event.RuleID == "member.added") {
			event.RuleID, event.Compatibility, event.Reason = "interface.method.added", Breaking, foreignSealedReason(owners)
		}
		events = append(events, event)
	}
	return append(events, added...)
}

// unchanged reports whether the objects of event have the same type, or the
// same definition if they are types.
func (c comparison) unchanged(event Event) bool {
	if event.OldObject == nil || event.NewObject == nil {
		return false
	}
	defined := func(object types.Object) bool {
		name, ok := object.(*types.TypeName)
		return ok && !name.IsAlias()
	}
	old, new := event.OldObject.Type(), event.NewObject.Type()
	if defined(event.OldObject) && defined(event.NewObject) {
		old, new = old.Underlying(), new.Underlying()
	}
	return c.same(old, new)
}

// foreignSealedAdditions returns the packages that own the old interface's
// unexported methods and the methods the new interface adds, when no
// unexported method belongs to the compared package. Upstream accepts methods
// added to an interface with an unexported method, because only the declaring
// package can implement it. Here the owners and client types that embed their
// types can implement it, and they lack the added methods.
func (c comparison) foreignSealedAdditions(oldObject, newObject *types.TypeName) ([]string, []*types.Func) {
	if oldObject.IsAlias() || newObject.IsAlias() {
		return nil, nil
	}
	oldInterface, okOld := oldObject.Type().Underlying().(*types.Interface)
	newInterface, okNew := newObject.Type().Underlying().(*types.Interface)
	if !okOld || !okNew {
		return nil, nil
	}
	var owners []string
	for method := range oldInterface.Methods() {
		if method.Exported() {
			continue
		}
		if method.Pkg() == nil || method.Pkg().Path() == c.old.Path() {
			return nil, nil
		}
		owners = append(owners, method.Pkg().Path())
	}
	if len(owners) == 0 {
		return nil, nil
	}
	var methods []*types.Func
	for method := range newInterface.Methods() {
		if !slices.ContainsFunc(slices.Collect(oldInterface.Methods()), func(existing *types.Func) bool { return c.sameName(existing, method) }) {
			methods = append(methods, method)
		}
	}
	slices.Sort(owners)
	return slices.Compact(owners), methods
}

func foreignSealedReason(owners []string) string {
	return "Types of " + strings.Join(owners, ", ") + " can implement the interface and lack the added method."
}

func typeParameters(t types.Type) *types.TypeParamList {
	switch t := t.(type) {
	case *types.Named:
		return t.TypeParams()
	case *types.Alias:
		return t.TypeParams()
	default:
		return nil
	}
}

// parameters compares the type-parameter lists of the declaration or method
// that base identifies positionally. A narrowed constraint rejects some
// previously valid type arguments; a widened one accepts more of them, but can
// change how a function infers type arguments.
func (c comparison) parameters(base Event, old, new *types.TypeParamList) ([]Event, bool) {
	if old.Len() == 0 && new.Len() == 0 {
		return nil, false
	}
	if old.Len() != new.Len() {
		event := base
		event.RuleID, event.Compatibility, event.Reason = "type.parameter.arity.changed", Breaking, "The number of type parameters changed."
		event.Old, event.New = pointer(strconv.Itoa(old.Len())), pointer(strconv.Itoa(new.Len()))
		return []Event{event}, true
	}
	c.declared = [2]*types.TypeParamList{old, new}
	var events []Event
	for i := 0; i < old.Len(); i++ {
		a, b := old.At(i).Constraint(), new.At(i).Constraint()
		forward, backward := c.constraintSubset(a, b), c.constraintSubset(b, a)
		if forward && backward {
			continue
		}
		event := base
		event.RuleID, event.Compatibility = "type.parameter.constraint.narrowed", Breaking
		event.Reason = "The permitted type arguments changed."
		if forward {
			event.RuleID, event.Compatibility = "type.parameter.constraint.widened", Compatible
			if function, ok := base.OldObject.(*types.Func); ok {
				if class, reason := c.widenedInference(function.Signature(), old, i); class != Compatible {
					event.Compatibility, event.Reason = class, reason
				}
			}
		}
		event.TypeParameter = pointer(i)
		event.OldConstraint = pointer(types.TypeString(a, types.RelativeTo(c.old)))
		event.NewConstraint = pointer(types.TypeString(b, types.RelativeTo(c.new)))
		event.Old, event.New = typeText(base.OldObject, c.old), typeText(base.NewObject, c.new)
		events = append(events, event)
	}
	return events, false
}

// widenedInference classifies widening the old constraint of a function's
// type parameter i. Go infers a type argument from a constraint whose type
// set is a single type, as in F[T int], and one type argument from another's
// constraint, as in F[S ~[]E, E any]. Widening such a constraint can stop the
// inference. A call such as F() then no longer compiles: type parameter i
// cannot be inferred from the arguments, and the later ones do not force
// callers to list every type argument.
func (c comparison) widenedInference(signature *types.Signature, params *types.TypeParamList, i int) (Compatibility, string) {
	if mentionsTypeParam(params.At(i).Constraint()) {
		return Unknown, "The widened constraint may prevent callers from inferring other type arguments."
	}
	if !c.exactType(params.At(i).Constraint()) {
		return Compatible, ""
	}
	inferable := func(j int) bool {
		param := params.At(j)
		if mentions(signature.Params(), func(p *types.TypeParam) bool { return p == param }) {
			return true
		}
		for k := range params.Len() {
			if k != j && mentions(params.At(k).Constraint(), func(p *types.TypeParam) bool { return p == param }) {
				return true
			}
		}
		return false
	}
	unknown := "Callers may have let Go infer this type argument from the old constraint."
	if inferable(i) {
		return Unknown, unknown
	}
	for j := i + 1; j < params.Len(); j++ {
		if !inferable(j) && !c.exactType(params.At(j).Constraint()) {
			return Unknown, unknown
		}
	}
	return Breaking, "Calls that let Go infer this type argument from the old constraint no longer compile."
}

// exactType reports whether a constraint permits exactly one type, not a
// ~type, so that Go can infer the type argument from the constraint alone.
func (c comparison) exactType(constraint types.Type) bool {
	set := c.typeSet(constraint)
	return !set.all && len(set.terms) == 1 && !set.terms[0].tilde
}

// sameDefinition reports whether two generic declarations are identical apart
// from their type-parameter constraints.
func (c comparison) sameDefinition(old, new types.Type) bool {
	if oldAlias, ok := old.(*types.Alias); ok {
		newAlias, ok := new.(*types.Alias)
		return ok && c.same(oldAlias.Rhs(), newAlias.Rhs())
	}
	oldNamed, okOld := old.(*types.Named)
	newNamed, okNew := new.(*types.Named)
	return okOld && okNew && c.same(oldNamed.Underlying(), newNamed.Underlying())
}

// constraintChange classifies an exported constraint interface whose
// permitted type set changed. Narrowing rejects type arguments; widening can
// invalidate operations in consumer generic code; both are breaking.
func (c comparison) constraintChange(name string, oldObject, newObject *types.TypeName) []Event {
	oldInterface, okOld := types.Unalias(oldObject.Type()).Underlying().(*types.Interface)
	newInterface, okNew := types.Unalias(newObject.Type()).Underlying().(*types.Interface)
	if !okOld || !okNew || (oldInterface.IsMethodSet() && newInterface.IsMethodSet()) {
		return nil
	}
	oldInNew, newInOld := c.constraintSubset(oldInterface, newInterface), c.constraintSubset(newInterface, oldInterface)
	if oldInNew && newInOld {
		return nil
	}
	event := Event{Symbol: name, Compatibility: Breaking, OldObject: oldObject, NewObject: newObject,
		Reason: "The exported constraint's permitted operations or type arguments changed."}
	if oldObject.IsAlias() {
		event.RuleID = "type.changed"
		event.Old = pointer(types.TypeString(oldInterface, types.RelativeTo(c.old)))
		event.New = pointer(types.TypeString(newInterface, types.RelativeTo(c.new)))
		return []Event{event}
	}
	event.RuleID = "type.constraint.changed"
	if oldInNew {
		event.RuleID = "type.constraint.widened"
	} else if newInOld {
		event.RuleID = "type.constraint.narrowed"
	}
	event.OldConstraint = pointer(types.TypeString(oldInterface, types.RelativeTo(c.old)))
	event.NewConstraint = pointer(types.TypeString(newInterface, types.RelativeTo(c.new)))
	return []Event{event}
}

// implementations reports types whose value or pointer implemented an
// interface before but not after. apidiff ignores pointers and reports at most
// one interface per type.
func (c comparison) implementations(names []string) []Event {
	var events []Event
	for _, interfaceName := range names {
		oldInterface, newInterface := c.methodInterface(c.old, interfaceName), c.methodInterface(c.new, interfaceName)
		if oldInterface == nil || newInterface == nil {
			continue
		}
		for _, typeName := range names {
			oldType, newType := c.concreteType(c.old, typeName), c.concreteType(c.new, typeName)
			if typeName == interfaceName || oldType == nil || newType == nil {
				continue
			}
			var before, after types.Type = oldType, newType
			if !types.Implements(before, oldInterface) || types.Implements(after, newInterface) {
				before, after = types.NewPointer(oldType), types.NewPointer(newType)
				if !types.Implements(before, oldInterface) || types.Implements(after, newInterface) {
					continue
				}
			}
			events = append(events, Event{RuleID: "interface.implementation.lost", Compatibility: Breaking,
				Symbol: typeName, Member: interfaceName, Reason: "no longer implements " + interfaceName,
				OldObject: c.old.Scope().Lookup(typeName), NewObject: c.new.Scope().Lookup(typeName),
				Old: pointer(types.TypeString(before, types.RelativeTo(c.old))),
				New: pointer(types.TypeString(after, types.RelativeTo(c.new)))})
		}
	}
	return events
}

func (c comparison) methodInterface(pkg *types.Package, name string) *types.Interface {
	object, ok := pkg.Scope().Lookup(name).(*types.TypeName)
	if !ok {
		return nil
	}
	if parameters := typeParameters(object.Type()); parameters != nil && parameters.Len() > 0 {
		return nil
	}
	iface, ok := object.Type().Underlying().(*types.Interface)
	if !ok || !iface.IsMethodSet() {
		return nil
	}
	return iface
}

func (c comparison) concreteType(pkg *types.Package, name string) *types.Named {
	object, ok := pkg.Scope().Lookup(name).(*types.TypeName)
	if !ok || object.IsAlias() {
		return nil
	}
	named, ok := object.Type().(*types.Named)
	if !ok || named.TypeParams().Len() > 0 {
		return nil
	}
	if _, isInterface := named.Underlying().(*types.Interface); isInterface {
		return nil
	}
	return named
}

// same reports structural correspondence between an old and a new type: named
// types of the compared packages match by name, type parameters by position.
func (c comparison) same(a, b types.Type) bool {
	a, b = types.Unalias(a), types.Unalias(b)
	switch x := a.(type) {
	case *types.Basic:
		y, ok := b.(*types.Basic)
		return ok && x.Kind() == y.Kind()
	case *types.TypeParam:
		y, ok := b.(*types.TypeParam)
		return ok && x.Index() == y.Index() && c.declares(x) == c.declares(y)
	case *types.Named:
		if c.matches != nil && x.Obj().Pkg() == c.old {
			return c.sameMatch(x, b)
		}
		y, ok := b.(*types.Named)
		if !ok || x.Obj().Name() != y.Obj().Name() || !c.samePackage(x.Obj().Pkg(), y.Obj().Pkg()) {
			return false
		}
		return c.likeApidiff || c.sameList(x.TypeArgs(), y.TypeArgs())
	case *types.Pointer:
		y, ok := b.(*types.Pointer)
		return ok && c.same(x.Elem(), y.Elem())
	case *types.Slice:
		y, ok := b.(*types.Slice)
		return ok && c.same(x.Elem(), y.Elem())
	case *types.Array:
		y, ok := b.(*types.Array)
		return ok && c.same(x.Elem(), y.Elem()) && x.Len() == y.Len()
	case *types.Map:
		y, ok := b.(*types.Map)
		return ok && c.same(x.Key(), y.Key()) && c.same(x.Elem(), y.Elem())
	case *types.Chan:
		y, ok := b.(*types.Chan)
		return ok && c.same(x.Elem(), y.Elem()) && x.Dir() == y.Dir()
	case *types.Signature:
		y, ok := b.(*types.Signature)
		if ok && c.matches != nil && x.TypeParams().Len() != y.TypeParams().Len() {
			return false // apidiff doesn't look further.
		}
		if ok && x.TypeParams().Len()+y.TypeParams().Len() > 0 {
			c.declared = [2]*types.TypeParamList{x.TypeParams(), y.TypeParams()}
		}
		if !ok {
			return false
		}
		// Like apidiff, compare the results even if the parameters differ.
		params, results := c.sameTuple(x.Params(), y.Params()), c.sameTuple(x.Results(), y.Results())
		return x.Variadic() == y.Variadic() && params && results
	case *types.Tuple:
		y, ok := b.(*types.Tuple)
		return ok && c.sameTuple(x, y)
	case *types.Struct:
		y, ok := b.(*types.Struct)
		if !ok {
			return false
		}
		for i := range min(x.NumFields(), y.NumFields()) {
			f, g := x.Field(i), y.Field(i)
			if f.Embedded() != g.Embedded() || x.Tag(i) != y.Tag(i) || !c.same(f.Type(), g.Type()) {
				return false
			}
			if !c.sameName(f, g) && (c.matches == nil || !renamedEmbedding(f, g)) {
				return false
			}
		}
		return x.NumFields() == y.NumFields()
	case *types.Interface:
		y, ok := b.(*types.Interface)
		if !ok {
			return false
		}
		for pair := c.comparing; pair != nil; pair = pair.outer {
			if pair.old == x && pair.new == y {
				return true
			}
		}
		c.comparing = &interfacePair{x, y, c.comparing}
		for i := range min(x.NumMethods(), y.NumMethods()) {
			if !c.sameName(x.Method(i), y.Method(i)) || !c.same(x.Method(i).Type(), y.Method(i).Type()) {
				return false
			}
		}
		if x.NumMethods() != y.NumMethods() {
			return false
		}
		if c.matches != nil {
			// Like apidiff, ignore how the interfaces are written.
			return (x.IsMethodSet() && y.IsMethodSet()) || (c.byName().constraintSubset(x, y) && c.byName().constraintSubset(y, x))
		}
		if x.NumEmbeddeds() != y.NumEmbeddeds() {
			return false
		}
		for i := 0; i < x.NumEmbeddeds(); i++ {
			if !c.same(x.EmbeddedType(i), y.EmbeddedType(i)) {
				return false
			}
		}
		return true
	case *types.Union:
		y, ok := b.(*types.Union)
		if !ok || x.Len() != y.Len() {
			return false
		}
		for i := 0; i < x.Len(); i++ {
			if x.Term(i).Tilde() != y.Term(i).Tilde() || !c.same(x.Term(i).Type(), y.Term(i).Type()) {
				return false
			}
		}
		return true
	default:
		return types.Identical(a, b)
	}
}

// sameMatch is same for a type of the compared package while overlooked runs.
// With likeApidiff, it matches old with b if apidiff would, and records that.
// Without it, old must have the same match everywhere in the declaration, also
// in type arguments of other packages' types, which apidiff ignores. If the
// declaration has no match for old, the rest of the API decides, then its name.
func (c comparison) sameMatch(old *types.Named, b types.Type) bool {
	pair, ok := c.pairing(old, b)
	if !ok {
		return false
	}
	find := func(matches [][2]types.Type) types.Type {
		if match := findMatch(matches, old); match != nil {
			return match
		}
		return findMatch(matches, pair[0])
	}
	match := find(*c.matches)
	if match == nil && !c.likeApidiff {
		match = find(c.matched())
	}
	current, named := b.(*types.Named)
	switch {
	case match != nil:
		if !types.Identical(match, pair[1]) {
			return false
		}
	case c.likeApidiff:
		*c.matches = append(*c.matches, pair)
		if c.compared != nil {
			// apidiff compares the definitions right away.
			if !c.matchDefinitions(pair[0], pair[1]) {
				*c.matches = slices.DeleteFunc(*c.matches, func(match [2]types.Type) bool { return match[0] == pair[0] })
				return false
			}
			*c.compared = append(*c.compared, pair)
		}
	case !named || old.Obj().Name() != current.Obj().Name():
		return false
	}
	if named {
		return c.sameList(old.TypeArgs(), current.TypeArgs())
	}
	// Unlike apidiff, reject the basic type if callers can still get old.
	return c.likeApidiff || old.TypeArgs().Len() == 0 ||
		(!old.Obj().Exported() && c.exposedInstance(old) == nil && !c.canProduce(old))
}

// pairing returns the types that apidiff records if it matches old, a type of
// the compared package, with b. Instances match by their generic types.
func (c comparison) pairing(old *types.Named, b types.Type) (pair [2]types.Type, ok bool) {
	pair = [2]types.Type{old, b}
	switch b := b.(type) {
	case *types.Named:
		if b.Obj().Pkg() != c.new || old.TypeParams().Len() != b.TypeParams().Len() {
			return pair, false
		}
		pair = [2]types.Type{old.Origin(), b.Origin()}
	case *types.Basic:
		if old.TypeArgs().Len() > 0 {
			return pair, true
		}
	default:
		return pair, false
	}
	if !old.Obj().Exported() {
		return pair, true
	}
	// An exported name has to refer to the new type.
	object, ok := c.new.Scope().Lookup(old.Obj().Name()).(*types.TypeName)
	if !ok {
		return pair, false
	}
	target := types.Unalias(object.Type())
	if named, ok := target.(*types.Named); ok {
		target = named.Origin()
	}
	return pair, types.Identical(target, pair[1])
}

// matchedTypes returns the matches that apidiff finds in the exported API. It
// compares the definitions of these types and reports uses that contradict
// their match. Matches it might not get to are left out: accepting one could
// hide a change that nothing reports.
func (c comparison) matchedTypes() [][2]types.Type {
	c.likeApidiff, c.matches, c.compared = true, new([][2]types.Type), new([][2]types.Type)
	defined := func(object types.Object) bool {
		name, ok := object.(*types.TypeName)
		return ok && !name.IsAlias()
	}
	// The first match of a type counts, and apidiff starts with defined types.
	for _, first := range []bool{true, false} {
		for _, name := range c.old.Scope().Names() {
			a, b := c.old.Scope().Lookup(name), c.new.Scope().Lookup(name)
			if !a.Exported() || b == nil || defined(a) != first {
				continue
			}
			_, function := a.(*types.Func)
			_, variable := b.(*types.Var)
			if reflect.TypeOf(a) == reflect.TypeOf(b) || (function && variable) {
				c.matchUse(a.Type(), b.Type())
			}
		}
	}
	return *c.compared
}

// matchUse records the matches in the old and new type of a declaration, field
// or method.
func (c comparison) matchUse(a, b types.Type) {
	parameters := func(t types.Type) *types.TypeParamList {
		switch t := t.(type) {
		case *types.Signature:
			return t.TypeParams()
		case *types.Alias:
			return t.TypeParams()
		}
		return nil
	}
	if old, current := parameters(a), parameters(b); old.Len() == current.Len() {
		c.matchConstraints(old, current)
		c.same(a, b)
	}
}

// matchConstraints records the matches in the methods of constraints, up to the
// first one that rejects more types, and reports whether there was none.
// apidiff compares terms such as ~[]T by the matches it has, so they don't add
// any.
func (c comparison) matchConstraints(old, current *types.TypeParamList) bool {
	if old.Len() != current.Len() {
		return false
	}
	c.declared = [2]*types.TypeParamList{old, current}
	for i := range old.Len() {
		a, b := types.Unalias(old.At(i).Constraint()), types.Unalias(current.At(i).Constraint())
		_, okOld := a.(*types.Named)
		_, okNew := b.(*types.Named)
		if okOld && okNew {
			if c.same(a, b) {
				continue
			}
		}
		before := slices.Collect(a.Underlying().(*types.Interface).Methods())
		for after := range b.Underlying().(*types.Interface).Methods() {
			k := slices.IndexFunc(before, func(m *types.Func) bool { return c.sameName(m, after) })
			if k < 0 || !c.same(before[k].Type(), after.Type()) {
				return false
			}
		}
		terms := !a.Underlying().(*types.Interface).IsMethodSet() || !b.Underlying().(*types.Interface).IsMethodSet()
		if terms && !c.byName().constraintSubset(a, b) {
			return false
		}
	}
	return true
}

// matchDefinitions records the matches in the definitions of a matched type.
// The result is false if apidiff rejects the match because of a constraint.
func (c comparison) matchDefinitions(a, b types.Type) bool {
	x, okOld := a.(*types.Named)
	y, okNew := b.(*types.Named)
	if !okOld || !okNew {
		return true
	}
	c.declared, c.comparing = [2]*types.TypeParamList{}, nil
	if !c.matchConstraints(x.TypeParams(), y.TypeParams()) {
		return false
	}
	if reflect.TypeOf(x.Underlying()) != reflect.TypeOf(y.Underlying()) {
		return true
	}
	// The first match counts, so follow apidiff's order: direct fields come
	// before promoted ones, and methods of values before those of pointers.
	receivers := [][2]types.Type{{x, y}, {types.NewPointer(x), types.NewPointer(y)}}
	switch underlying := x.Underlying().(type) {
	case *types.Struct:
		direct := func(t *types.Struct) map[string]types.Type {
			fields := map[string]types.Type{}
			for field := range t.Fields() {
				if field.Exported() {
					fields[field.Name()] = field.Type()
				}
			}
			return fields
		}
		before, after := direct(underlying), direct(y.Underlying().(*types.Struct))
		for _, name := range slices.Sorted(maps.Keys(before)) {
			if after[name] != nil {
				c.matchUse(before[name], after[name])
			}
		}
		for _, name := range slices.Sorted(maps.Keys(exportedFieldNames(x))) {
			before, _, _ := types.LookupFieldOrMethod(x, true, nil, name)
			after, _, _ := types.LookupFieldOrMethod(y, true, nil, name)
			field, okOld := before.(*types.Var)
			next, okNew := after.(*types.Var)
			if okOld && okNew {
				c.matchUse(field.Type(), next.Type())
			}
		}
	case *types.Interface:
		receivers = receivers[:1]
	default:
		c.same(x.Underlying(), y.Underlying())
	}
	for _, receiver := range receivers {
		after := types.NewMethodSet(receiver[1])
		for method := range types.NewMethodSet(receiver[0]).Methods() {
			if next := after.Lookup(nil, method.Obj().Name()); next != nil && method.Obj().Exported() {
				c.matchUse(method.Obj().Type(), next.Obj().Type())
			}
		}
	}
	return true
}

// byName makes same match types of the compared package by name again.
func (c comparison) byName() comparison {
	c.likeApidiff, c.matches, c.compared = false, nil, nil
	return c
}

func findMatch(matches [][2]types.Type, old types.Type) types.Type {
	for _, match := range matches {
		if types.Identical(match[0], old) {
			return match[1]
		}
	}
	return nil
}

// exposedInstance finds the same private instance in the new API, if any.
func (c comparison) exposedInstance(old *types.Named) *types.Named {
	c = c.byName()
	find := func(access Access) *types.Named {
		for _, named := range access.instances {
			if c.same(old, named) {
				return named
			}
		}
		return nil
	}
	name := old.Obj().Name()
	if named := find(c.selectedNew[name]); named != nil {
		return named
	}
	return find(c.newPublic().exposure[c.new.Path()][name])
}

// canProduce checks whether a use such as A[int]() supplied the private
// instance that another declaration replaced with a basic type, and has not
// changed to a basic type itself. The result can be that instance or lead to
// it, as in *A[int]() or A[int]()[0]. The old API alone determines the type
// arguments, so it doesn't matter if the new one renames a type among them.
func (c comparison) canProduce(old *types.Named) bool {
	supplies := func(instances []*types.Named) bool {
		return slices.ContainsFunc(instances, func(t *types.Named) bool { return types.Identical(t, old) })
	}
	kept := c.kept()
	if supplies(kept.instances) {
		return true
	}
	for _, function := range kept.functions {
		sig, results := function[0], function[1].Results()
		params := slices.Collect(sig.TypeParams().TypeParams())
		for _, component := range keptUses(c.old, c.new, [2]types.Type{sig.Results(), results}).instances {
			inferred := map[*types.TypeParam][]types.Type{}
			c.bind(component, old, params, inferred)
			args := make([]types.Type, 0, len(params))
			for _, p := range params {
				if len(inferred[p]) != 1 {
					break
				}
				args = append(args, inferred[p][0])
			}
			if len(args) != len(params) {
				continue
			}
			instance, err := types.Instantiate(nil, sig, args, true)
			if err == nil && supplies(keptUses(c.old, c.new, [2]types.Type{instance.(*types.Signature).Results(), results}).instances) {
				return true
			}
		}
	}
	return false
}

// declares reports whether the compared function or method itself, not its
// receiver, declares the type parameter p.
func (c comparison) declares(p *types.TypeParam) bool {
	return slices.ContainsFunc(c.declared[:], func(list *types.TypeParamList) bool {
		return p.Index() < list.Len() && list.At(p.Index()) == p
	})
}

// sameName reports whether two fields or methods have the same identity name.
// An unexported name also belongs to its declaring package: identically
// spelled private methods or fields from different packages never match.
func (c comparison) sameName(a, b types.Object) bool {
	return a.Name() == b.Name() && (a.Exported() || c.samePackage(a.Pkg(), b.Pkg()))
}

func (c comparison) samePackage(a, b *types.Package) bool {
	if a == nil || b == nil {
		return a == b
	}
	return c.modules.samePackage(a.Path(), b.Path()) || (a == c.old && b == c.new) || (a == c.new && b == c.old)
}

func (c comparison) sameList(a, b *types.TypeList) bool {
	if a.Len() != b.Len() {
		return false
	}
	for i := 0; i < a.Len(); i++ {
		if !c.same(a.At(i), b.At(i)) {
			return false
		}
	}
	return true
}

func (c comparison) sameTuple(a, b *types.Tuple) bool {
	for i := range min(a.Len(), b.Len()) {
		if !c.same(a.At(i).Type(), b.At(i).Type()) {
			return false
		}
	}
	return a.Len() == b.Len()
}

// renamedEmbedding reports whether two fields embed private types, whose names
// callers can't select.
func renamedEmbedding(a, b *types.Var) bool {
	_, okOld := a.Type().(*types.Named)
	_, okNew := b.Type().(*types.Named)
	return okOld && okNew && a.Embedded() && b.Embedded() && !a.Exported() && !b.Exported()
}

type term struct {
	typ   types.Type
	tilde bool
}

// termSet is a type set: all types, or the union of its terms.
type termSet struct {
	all   bool
	terms []term
}

func (c comparison) termSubset(a, b term) bool {
	if a.tilde && !b.tilde {
		return false
	}
	if b.tilde {
		return c.same(a.typ.Underlying(), b.typ.Underlying())
	}
	return c.same(a.typ, b.typ)
}

func (c comparison) intersect(a, b termSet) termSet {
	if a.all {
		return b
	}
	if b.all {
		return a
	}
	out := termSet{}
	for _, x := range a.terms {
		for _, y := range b.terms {
			if c.termSubset(x, y) {
				out.terms = append(out.terms, x)
			} else if c.termSubset(y, x) {
				out.terms = append(out.terms, y)
			}
		}
	}
	return out
}

func (c comparison) typeSet(t types.Type) termSet {
	t = types.Unalias(t)
	if union, ok := t.(*types.Union); ok {
		result := termSet{}
		for term0 := range union.Terms() {
			// A term that is itself a constraint, such as Integer in
			// Integer | Float, contributes its whole type set.
			if _, nested := term0.Type().Underlying().(*types.Interface); nested && !term0.Tilde() {
				inner := c.typeSet(term0.Type())
				if inner.all {
					return inner
				}
				result.terms = append(result.terms, inner.terms...)
				continue
			}
			result.terms = append(result.terms, term{term0.Type(), term0.Tilde()})
		}
		return result
	}
	if iface, ok := t.Underlying().(*types.Interface); ok {
		result := termSet{all: true}
		for etyp := range iface.EmbeddedTypes() {
			result = c.intersect(result, c.typeSet(etyp))
		}
		if !result.all {
			filtered := result.terms[:0]
			for _, element := range result.terms {
				if (element.tilde && (!iface.IsComparable() || types.Comparable(element.typ))) ||
					(!element.tilde && types.Satisfies(element.typ, iface)) {
					filtered = append(filtered, element)
				}
			}
			result.terms = filtered
		}
		return result
	}
	return termSet{terms: []term{{typ: t}}}
}

// constraintSubset reports whether every type argument permitted by old is
// also permitted by new.
func (c comparison) constraintSubset(old, new types.Type) bool {
	a, b := c.typeSet(old), c.typeSet(new)
	if !a.all && len(a.terms) == 0 {
		return true
	}
	newInterface, newIsInterface := new.Underlying().(*types.Interface)
	oldInterface, oldIsInterface := old.Underlying().(*types.Interface)
	if newIsInterface {
		if !oldIsInterface {
			return types.Satisfies(old, newInterface)
		}
		if newInterface.IsComparable() && !oldInterface.IsComparable() {
			return false
		}
		for wanted := range newInterface.Methods() {
			found := false
			for existing := range oldInterface.Methods() {
				if c.sameName(existing, wanted) && c.same(existing.Type(), wanted.Type()) {
					found = true
					break
				}
			}
			if !found && !c.sealedAddition(oldInterface, wanted) {
				return false
			}
		}
	}
	if b.all {
		return true
	}
	if a.all {
		return false
	}
	for _, x := range a.terms {
		found := false
		for _, y := range b.terms {
			if c.termSubset(x, y) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// sealedAddition checks whether a private method that seals the constraint
// also guarantees the added method. Clients can shadow an exported method
// without losing the seal, even when every package type has both.
func (c comparison) sealedAddition(old *types.Interface, added *types.Func) bool {
	if added.Exported() || added.Pkg() != c.new {
		return false
	}
	return slices.ContainsFunc(slices.Collect(old.Methods()), func(sealing *types.Func) bool {
		if sealing.Exported() || sealing.Pkg() != c.old {
			return false
		}
		// An unnamed type has no named counterpart to check.
		if slices.ContainsFunc(c.public().unnamed, func(t types.Type) bool {
			member, _, _ := types.LookupFieldOrMethod(t, true, sealing.Pkg(), sealing.Name())
			found, ok := member.(*types.Func)
			return ok && possibleSignature(found.Signature(), sealing.Signature())
		}) {
			return false
		}
		preserves := func(before, after types.Type, embeddable bool) bool {
			for _, addressable := range []bool{false, true} {
				member, sealPath, _ := types.LookupFieldOrMethod(before, addressable, sealing.Pkg(), sealing.Name())
				seal, _ := member.(*types.Func)
				var next types.Object
				var path []int
				if after != nil {
					next, path, _ = types.LookupFieldOrMethod(after, addressable, added.Pkg(), added.Name())
				}
				// A competing field or method can make just the new selector
				// ambiguous if the seal is absent or at a different depth.
				if embeddable && path != nil && (seal == nil || len(path) != len(sealPath)) {
					return false
				}
				if seal != nil && possibleSignature(seal.Signature(), sealing.Signature()) {
					if method, ok := next.(*types.Func); !ok || !types.Identical(method.Type(), added.Type()) {
						return false
					}
					// Supplying the new method is insufficient if the old
					// seal vanished, changed signature or moved to another depth.
					retained, retainedPath, _ := types.LookupFieldOrMethod(after, addressable, c.new, sealing.Name())
					if method, ok := retained.(*types.Func); !ok || len(retainedPath) != len(sealPath) || !c.same(seal.Type(), method.Type()) {
						return false
					}
				}
			}
			return true
		}
		for name, access := range c.public().exposure[c.old.Path()] {
			before, ok := c.old.Scope().Lookup(name).(*types.TypeName)
			if !access.Held || !ok {
				continue
			}
			var after types.Type
			if next, ok := c.new.Scope().Lookup(name).(*types.TypeName); ok {
				after = next.Type()
			}
			if !preserves(before.Type(), after, before.Exported()) {
				return false
			}
			// A client declaration "type D api.T" inherits the methods of
			// embedded fields, but not those declared directly on T.
			if base, ok := before.Type().Underlying().(*types.Struct); ok && before.Exported() && after != nil {
				if !preserves(base, after.Underlying(), true) {
					return false
				}
			}
		}
		return true
	})
}

// Instantiation can change parameter and result types on either side, but
// cannot change their counts or turn a slice parameter into a variadic one.
func possibleSignature(a, b *types.Signature) bool {
	return a.Params().Len() == b.Params().Len() && a.Results().Len() == b.Results().Len() && a.Variadic() == b.Variadic() &&
		(types.Identical(a, b) || mentionsTypeParam(a) || mentionsTypeParam(b))
}
