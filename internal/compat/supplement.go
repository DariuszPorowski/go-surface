package compat

import (
	"go/ast"
	"go/token"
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
	return c.typeSet(constraint).exact() != nil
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
	if c.hints != nil && !c.likeApidiff {
		// A term can be on either side of a subset check.
		if x, ok := a.(*types.Named); ok && x.Obj().Pkg() == c.old {
			return c.sameTermName(x, b)
		}
		if y, ok := b.(*types.Named); ok && y.Obj().Pkg() == c.old {
			return c.sameTermName(y, a)
		}
	}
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
		if c.matches != nil {
			return c.matchInterface(x, y)
		}
		if x.NumMethods() != y.NumMethods() || x.NumEmbeddeds() != y.NumEmbeddeds() {
			return false
		}
		for i := range x.NumMethods() {
			if !c.sameName(x.Method(i), y.Method(i)) || !c.same(x.Method(i).Type(), y.Method(i).Type()) {
				return false
			}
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

// apidiff leaves the compared packages' private methods unqualified. A private
// method from an embedded foreign interface keeps its package path.
func (c comparison) methodID(m *types.Func) string {
	if m.Pkg() == c.old || m.Pkg() == c.new {
		return m.Name()
	}
	return m.Id()
}

func (c comparison) matchInterface(old, current *types.Interface) bool {
	// The first use of a private type establishes its match, even if a later
	// method disagrees. go/types orders private methods by their full IDs.
	order := func(a, b *types.Func) int { return strings.Compare(c.methodID(a), c.methodID(b)) }
	before, after := slices.SortedFunc(old.Methods(), order), slices.SortedFunc(current.Methods(), order)
	for i, m := range before {
		if i >= len(after) || order(m, after[i]) != 0 || !c.same(m.Type(), after[i].Type()) {
			return false
		}
	}
	if len(before) != len(after) {
		return false
	}
	a, b := c.matchTerms(old), c.matchTerms(current)
	return c.termsSubset(a, b) && c.termsSubset(b, a)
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
	if match == nil && !c.likeApidiff && c.matched != nil {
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
		if c.hints != nil {
			// apidiff compares the definitions right away.
			if !c.matchDefinitions(pair[0], pair[1]) {
				*c.matches = slices.DeleteFunc(*c.matches, func(match [2]types.Type) bool { return match[0] == pair[0] })
				return false
			}
		}
	case !named || old.Obj().Name() != current.Obj().Name():
		return false
	}
	if named {
		return c.sameList(old.TypeArgs(), current.TypeArgs())
	}
	// Unlike apidiff, check whether a caller can still supply an
	// incompatible value where the instance was replaced by a basic type.
	return c.likeApidiff || old.TypeArgs().Len() == 0 ||
		(!old.Obj().Exported() && c.exposedInstance(old) == nil && !c.canProduce(old, b))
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
	// apidiff compares imported paths literally. Only the outer comparison
	// knows that two different paths can refer to the same module package.
	c.modules = Modules{}
	c.likeApidiff = true
	c.hints = &termHints{known: map[*types.Named]types.Type{}}
	defined := func(object types.Object) bool {
		name, ok := object.(*types.TypeName)
		return ok && !name.IsAlias()
	}
	// The first match of a type counts, and apidiff starts with defined types.
	var uses [][2]types.Type
	for _, first := range []bool{true, false} {
		for _, name := range c.old.Scope().Names() {
			a, b := c.old.Scope().Lookup(name), c.new.Scope().Lookup(name)
			if !a.Exported() || b == nil || defined(a) != first {
				continue
			}
			_, function := a.(*types.Func)
			_, variable := b.(*types.Var)
			if reflect.TypeOf(a) == reflect.TypeOf(b) || (function && variable) {
				uses = append(uses, [2]types.Type{a.Type(), b.Type()})
			}
		}
	}
	for {
		c.matches = new([][2]types.Type)
		c.hints.old = map[*types.Named]bool{}
		c.hints.new = map[string]*types.Named{}
		for _, use := range uses {
			c.matchUse(use[0], use[1])
		}
		if !c.learnTerms() {
			return *c.matches
		}
	}
}

// A term such as ~[]a may precede the declaration that shows a was renamed.
// Prefer that evidence to a same-name type which also appears in a new term.
type termHints struct {
	known map[*types.Named]types.Type
	old   map[*types.Named]bool // true if first seen before its match
	new   map[string]*types.Named
}

// A type may occur in both sets even when the terms have different shapes.
// Record names while building the sets, before a subset check can stop early.
func (c comparison) noteTerm(t types.Type) {
	if c.hints == nil {
		return
	}
	record := func(n *types.Named) {
		if n.Obj().Exported() {
			return
		}
		origin := n.Origin()
		switch n.Obj().Pkg() {
		case c.old:
			if _, seen := c.hints.old[origin]; !seen && c.hints.known[origin] == nil {
				c.hints.old[origin] = findMatch(*c.matches, origin) == nil
			}
		case c.new:
			c.hints.new[n.Obj().Name()] = origin
		}
	}
	refs := references{named: record}
	refs.visit(t)
	if n, ok := types.Unalias(t).(*types.Named); ok {
		refs.visit(n.Underlying())
	}
}

func (c comparison) sameTermName(old *types.Named, current types.Type) bool {
	origin := old.Origin()
	var target types.Type
	if old.Obj().Exported() {
		obj, ok := c.new.Scope().Lookup(old.Obj().Name()).(*types.TypeName)
		if !ok || (obj.IsAlias() && typeParameters(obj.Type()).Len() > 0) {
			return false
		}
		target = types.Unalias(obj.Type())
	} else {
		target = c.hints.known[origin]
		if target == nil {
			target = findMatch(*c.matches, origin)
		}
	}
	// A defined type can correspond to a basic type or to another local
	// definition, not to an arbitrary type that took over the exported name.
	if _, basic := target.(*types.Basic); basic {
		return types.Identical(target, current)
	}
	next, ok := target.(*types.Named)
	if !ok || next.Obj().Pkg() != c.new {
		return false
	}
	if old.TypeArgs().Len() == 0 {
		return types.Identical(next, current)
	}
	named, ok := current.(*types.Named)
	return ok && next.Origin() == named.Origin() && c.sameList(old.TypeArgs(), named.TypeArgs())
}

// As in apidiff, reserve all hinted names not reached by another use before
// checking their definitions. Repeat the walk only when a new hint is fixed.
func (c comparison) learnTerms() bool {
	start := len(*c.matches)
	for old, target := range c.hints.known {
		if findMatch(*c.matches, old) == nil {
			*c.matches = append(*c.matches, [2]types.Type{old, target})
		}
	}
	pending := (*c.matches)[start:]
	slices.SortFunc(pending, func(a, b [2]types.Type) int {
		return strings.Compare(a[0].(*types.Named).Obj().Name(), b[0].(*types.Named).Obj().Name())
	})
	for _, pair := range pending {
		c.matchDefinitions(pair[0], pair[1])
	}
	repeat := false
	for old, early := range c.hints.old {
		if target := findMatch(*c.matches, old); target != nil {
			c.hints.known[old] = target
			repeat = repeat || early
		}
	}
	if !repeat {
		for old := range c.hints.old {
			if target := c.hints.new[old.Obj().Name()]; target != nil && c.hints.known[old] == nil {
				c.hints.known[old] = target
				repeat = true
			}
		}
	}
	return repeat
}

func (c comparison) matchTerms(t *types.Interface) termSet {
	if t.IsMethodSet() {
		return termSet{all: true}
	}
	return c.byName().collectTerms(t, c.noteTerm)
}

// matchUse records the matches in the old and new type of a declaration, field
// or method.
func (c comparison) matchUse(a, b types.Type) {
	parameters := func(t types.Type) *types.TypeParamList {
		switch t := t.(type) {
		case *types.Signature:
			return t.TypeParams()
		case *types.Alias:
			// An instance still carries its alias's parameters, but only the
			// declaration compares them. A use compares the substituted type.
			if t.TypeArgs().Len() == 0 {
				return t.TypeParams()
			}
		}
		return nil
	}
	if old, current := parameters(a), parameters(b); old.Len() == current.Len() {
		_, inferable := a.(*types.Signature)
		c.matchConstraints(old, current, inferable)
		// A constraint change stops the constraint list, not the signature.
		c.same(a, b)
	}
}

// matchConstraints stops where apidiff stops: at a rejected constraint or a
// widening that loses inference of another function or method type argument.
func (c comparison) matchConstraints(old, current *types.TypeParamList, inferable bool) bool {
	if old.Len() != current.Len() {
		return false
	}
	c.declared = [2]*types.TypeParamList{old, current}
	for i := range old.Len() {
		a, b := old.At(i).Constraint(), current.At(i).Constraint()
		if c.same(a, b) {
			// Inference still examines the terms of a corresponding named
			// constraint, but a change to its definition doesn't stop the list.
			if _, named := types.Unalias(a).(*types.Named); named && inferable {
				c.matchTerms(interfaceOf(a))
				c.matchTerms(interfaceOf(b))
			}
			continue
		}
		// After attempting correspondence in method ID order, apidiff checks
		// whether the new constraint merely dropped requirements.
		before, after := interfaceOf(a), interfaceOf(b)
		removed := map[string]*types.Func{}
		for m := range before.Methods() {
			removed[c.methodID(m)] = m
		}
		for m := range after.Methods() {
			id := c.methodID(m)
			if prior := removed[id]; prior == nil || !c.same(prior.Type(), m.Type()) {
				return false
			}
			delete(removed, id)
		}
		from, to := c.matchTerms(before), c.matchTerms(after)
		if !c.termsSubset(from, to) {
			return false
		}
		if !inferable {
			continue
		}
		other := func(p *types.TypeParam) bool { return p != old.At(i) && c.declares(p) }
		if core := from.core(); core != nil && to.core() == nil && mentions(core, other) {
			return false
		}
		for _, m := range removed {
			if mentions(m.Type(), other) {
				return false
			}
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
	if !c.matchConstraints(x.TypeParams(), y.TypeParams(), false) {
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
	if iface, ok := x.Underlying().(*types.Interface); ok {
		// A named constraint's terms can also mention private types.
		c.matchTerms(iface)
		c.matchTerms(interfaceOf(y))
	}
	return true
}

// byName makes same match types of the compared package by name again.
func (c comparison) byName() comparison {
	c.likeApidiff, c.matches, c.hints = false, nil, nil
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

// canProduce checks whether the same expression that supplied old can now
// supply a type the replacement doesn't accept, as in F(A(X())).
func (c comparison) canProduce(old *types.Named, replacement types.Type) bool {
	incompatible := func(values [][2]types.Type) bool {
		return slices.ContainsFunc(values, func(pair [2]types.Type) bool {
			_, open := pair[1].(*types.TypeParam)
			return !open && types.Identical(pair[0], old) && !types.AssignableTo(pair[1], replacement)
		})
	}
	kept := c.kept()
	if incompatible(kept.values) {
		return true
	}
	for _, function := range kept.functions {
		// Discover candidates in the old results alone. The new result
		// might just be T, which has no concrete shape until substitution.
		sig := function[0]
		exposed := newExposer()
		exposed.visit(sig.Results(), true)
		params := slices.Collect(sig.TypeParams().TypeParams())
		for _, component := range exposed.exposure[c.old.Path()][old.Obj().Name()].instances {
			inferred := map[*types.TypeParam][]types.Type{}
			c.bind(component, old, params, inferred)
			c.inferDependentArgs(params, inferred)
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
			if err != nil {
				continue
			}
			before := instance.(*types.Signature)
			for after := range c.producerResults(function, before, args) {
				if incompatible(keptUses(c.old, c.new, [2]types.Type{before.Results(), after}).values) {
					return true
				}
			}
		}
	}
	return false
}

// Try the same call on both sides. A call that only works after the change
// can't show that a caller used to supply the old instance.
func (c comparison) producerResults(function [2]*types.Signature, before *types.Signature, oldArgs []types.Type) func(func(*types.Tuple) bool) {
	return func(yield func(*types.Tuple) bool) {
		old, current := function[0], function[1]
		if current.Results().Len() == 0 {
			return
		}
		kept := c.kept()
		matches := slices.Concat(c.matched(), kept.values)
		explicit := make([][][2]types.Type, min(len(oldArgs), current.TypeParams().Len()))
		for i := range explicit {
			explicit[i] = c.producerChoices(oldArgs[i], kept.names, kept.names, types.Identical)
			if len(explicit[i]) == 0 {
				// A helper can infer a private argument from F and A together.
				// Keep it symbolic: id[T] can't be int, but T could be.
				explicit[i] = [][2]types.Type{{oldArgs[i], current.TypeParams().At(i)}}
			}
		}
		choices := make([][][2]types.Type, before.Params().Len())
		for i := range choices {
			input := before.Params().At(i).Type()
			choices[i] = c.producerChoices(input, matches, kept.values, types.AssignableTo)
			if len(choices[i]) == 0 && i < current.Params().Len() {
				pattern := current.Params().At(i).Type()
				if mentionsTypeParam(pattern) && c.byName().same(old.Params().At(i).Type(), pattern) {
					choices[i] = [][2]types.Type{{input, pattern}}
				}
			}
		}
		try := func(inputs [][][2]types.Type, spread bool) bool {
			n := len(inputs)
			options := slices.Concat(inputs, explicit)
			a, b := make([]types.Type, len(options)), make([]types.Type, len(options))
			// A caller can spell a prefix of the type arguments and
			// leave the rest to inference, as in A[int](X()).
			for end := n; end <= len(options); end++ {
				for index := range choiceIndices(options[:end]) {
					// Vary earlier inputs too if the last list alone could
					// exhaust the combination limit.
					offset := 0
					for i := len(index) - 1; i >= 0; i-- {
						offset += index[i]
						pair := options[i][offset%len(options[i])]
						a[i], b[i] = pair[0], pair[1]
					}
					if sig := producerCall(old, a[:n], a[n:end], spread); sig == nil || !types.Identical(sig, before) {
						continue
					}
					if sig := producerCall(current, b[:n], b[n:end], spread); sig != nil && !yield(sig.Results()) {
						return false
					}
				}
			}
			return true
		}
		if before.Variadic() {
			// A slice expansion needs two variadic signatures. Otherwise
			// supply enough elements for the new fixed parameters.
			last := len(choices) - 1
			if current.Variadic() && !try(choices, true) {
				return
			}
			elem := before.Params().At(last).Type().(*types.Slice).Elem()
			tail := c.producerChoices(elem, matches, kept.values, types.AssignableTo)
			choices = choices[:last]
			required := current.Params().Len()
			if current.Variadic() {
				required--
			}
			for len(choices) < required {
				choices = append(choices, tail)
			}
			if current.Variadic() {
				if !try(choices, false) {
					return
				}
				choices = append(choices, tail)
			}
		}
		try(choices, false)
	}
}

// An explicit type argument needs an identical name or alias. A value
// argument need only be assignable: a named slice can supply []T, for
// example. Keep its actual type so go/types sees its methods too.
func (c comparison) producerChoices(input types.Type, matches, uses [][2]types.Type, accepts func(types.Type, types.Type) bool) [][2]types.Type {
	concrete := func(t types.Type) bool {
		switch u := types.Unalias(t).(type) {
		case *types.Signature:
			if u.TypeParams().Len() > 0 {
				return false
			}
		case *types.Named:
			if u.TypeParams().Len() != u.TypeArgs().Len() {
				return false
			}
		}
		if iface := interfaceOf(t); iface != nil && !iface.IsMethodSet() {
			return false
		}
		return !mentionsTypeParam(t)
	}
	var choices [][2]types.Type
	if mapped, ok := c.mapType(input, matches); ok && concrete(mapped) {
		choices = append(choices, [2]types.Type{input, mapped})
	}
	for _, pair := range uses {
		if len(choices) == maxWitnessCombinations {
			break
		}
		if !concrete(pair[0]) || !accepts(pair[0], input) || !concrete(pair[1]) {
			continue
		}
		if !slices.ContainsFunc(choices, func(have [2]types.Type) bool {
			return types.Identical(pair[0], have[0]) && types.Identical(pair[1], have[1])
		}) {
			choices = append(choices, pair)
		}
	}
	return choices
}

// Check the call in a fresh scope without modifying either snapshot. Unlike
// types.Instantiate, CheckExpr also infers missing arguments and checks that
// each input is assignable to its parameter after substitution.
func producerCall(sig *types.Signature, inputs, explicit []types.Type, spread bool) *types.Signature {
	pkg := types.NewPackage("caller", "caller")
	fn := ast.NewIdent("f")
	pkg.Scope().Insert(types.NewFunc(token.NoPos, pkg, fn.Name, sig))
	call := &ast.CallExpr{Fun: fn}
	if len(explicit) > 0 {
		indices := make([]ast.Expr, len(explicit))
		for i, typ := range explicit {
			name := "T" + strconv.Itoa(i)
			pkg.Scope().Insert(types.NewTypeName(token.NoPos, pkg, name, typ))
			indices[i] = ast.NewIdent(name)
		}
		call.Fun = &ast.IndexListExpr{X: fn, Indices: indices}
	}
	for i, typ := range inputs {
		name := "x" + strconv.Itoa(i)
		pkg.Scope().Insert(types.NewVar(token.NoPos, pkg, name, typ))
		call.Args = append(call.Args, ast.NewIdent(name))
	}
	if spread {
		call.Ellipsis = 1
	}
	info := types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	if types.CheckExpr(token.NewFileSet(), pkg, token.NoPos, call, &info) != nil {
		return nil
	}
	return info.TypeOf(call.Fun).(*types.Signature)
}

// A parameter can be inferred only through another argument's constraint,
// for example E in A[S ~[]E, E any](S) E.
func (c comparison) inferDependentArgs(params []*types.TypeParam, inferred map[*types.TypeParam][]types.Type) {
	for _, param := range params {
		if len(inferred[param]) == 0 {
			if t := c.byName().typeSet(param.Constraint()).exact(); t != nil && !mentionsTypeParam(t) {
				inferred[param] = []types.Type{t}
			}
		}
	}
	for len(inferred) < len(params) {
		known := len(inferred)
		for _, param := range params {
			if len(inferred[param]) == 0 || !mentionsTypeParam(param.Constraint()) {
				continue
			}
			core := c.byName().typeSet(param.Constraint()).core()
			for _, arg := range inferred[param] {
				if core != nil {
					c.bind(core, arg.Underlying(), params, inferred)
				}
				for method := range interfaceOf(param.Constraint()).Methods() {
					member, _, _ := types.LookupFieldOrMethod(arg, false, method.Pkg(), method.Name())
					if fn, ok := member.(*types.Func); ok {
						c.bind(method.Type(), fn.Type(), params, inferred)
					}
				}
			}
		}
		if len(inferred) == known {
			return
		}
	}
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
	// While matching, comparable can restrict a term such as ~[1]E to
	// some instances. Such a constraint has no core type for inference.
	comparable bool
}

func (s termSet) exact() types.Type {
	if !s.all && len(s.terms) == 1 && !s.terms[0].tilde {
		return s.terms[0].typ
	}
	return nil
}

// Inference can use a constraint's underlying type only when all terms share it.
func (s termSet) core() types.Type {
	if s.all || s.comparable || len(s.terms) == 0 {
		return nil
	}
	core := s.terms[0].typ.Underlying()
	for _, t := range s.terms[1:] {
		if !types.Identical(core, t.typ.Underlying()) {
			return nil
		}
	}
	return core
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
	return c.collectTerms(t, nil)
}

// When recording terms for apidiff, method requirements are checked separately.
// The ordinary constraint check filters out unsatisfied terms.
func (c comparison) collectTerms(t types.Type, record func(types.Type)) termSet {
	t = types.Unalias(t)
	if union, ok := t.(*types.Union); ok {
		result := termSet{}
		for term0 := range union.Terms() {
			// A term that is itself a constraint, such as Integer in
			// Integer | Float, contributes its whole type set.
			if _, nested := term0.Type().Underlying().(*types.Interface); nested && !term0.Tilde() {
				inner := c.collectTerms(term0.Type(), record)
				if inner.all {
					return inner
				}
				result.terms = append(result.terms, inner.terms...)
				continue
			}
			if record != nil {
				record(term0.Type())
			}
			result.terms = append(result.terms, term{term0.Type(), term0.Tilde()})
		}
		return result
	}
	if iface, ok := t.Underlying().(*types.Interface); ok {
		result := termSet{all: true}
		requiresComparable := false
		for etyp := range iface.EmbeddedTypes() {
			embedded := c.collectTerms(etyp, record)
			requiresComparable = requiresComparable || embedded.comparable
			result = c.intersect(result, embedded)
		}
		if record != nil {
			if result.all {
				result.comparable = iface.IsComparable()
			} else if requiresComparable {
				result.terms = slices.DeleteFunc(result.terms, func(t term) bool {
					return !c.comparableWith(t.typ, map[int]bool{}, strictlyComparable)
				})
				result.comparable = result.needsComparableFilter()
			}
			return result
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
	if record != nil {
		record(t)
	}
	return termSet{terms: []term{{typ: t}}}
}

func strictlyComparable(t types.Type) bool {
	return types.Implements(t, interfaceOf(types.Universe.Lookup("comparable").Type()))
}

func (s termSet) needsComparableFilter() bool {
	return s.all || slices.ContainsFunc(s.terms, func(t term) bool { return !strictlyComparable(t.typ) })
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
	return c.termsSubset(a, b)
}

func (c comparison) termsSubset(a, b termSet) bool {
	// Comparing terms can consult existing matches but never establish one.
	c.likeApidiff = false
	if c.hints == nil {
		c.matches = nil
	}
	if b.comparable && !a.comparable && a.needsComparableFilter() {
		return false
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
