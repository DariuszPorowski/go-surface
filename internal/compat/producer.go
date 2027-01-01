package compat

import (
	"fmt"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
)

// producer is a generic function, method or type.
type producer struct {
	types.Object
	params []*types.TypeParam
	// The parameters and results of a function, or a value of a type.
	variables *types.Tuple
	// The instances of generic types that clients can reach through the
	// variables, once found is set.
	instances []reachedInstance
	found     bool
}

type reachedInstance struct {
	*types.Named
	certain bool
}

// newProducer returns nil if object isn't generic.
func newProducer(object types.Object) *producer {
	p := &producer{Object: object}
	switch object := object.(type) {
	case *types.Func:
		sig := object.Signature()
		p.params = slices.Collect(sig.TypeParams().TypeParams())
		p.variables = types.NewTuple(slices.AppendSeq(slices.Collect(sig.Params().Variables()), sig.Results().Variables())...)
	case *types.TypeName:
		p.params = declarationParameters(object.Type())
		if t := (relationSide{origin: object.Type(), params: p.params}).symbolic(); t != nil {
			p.variables = types.NewTuple(types.NewVar(token.NoPos, nil, "", t))
		}
	}
	if len(p.params) == 0 {
		return nil
	}
	return p
}

// receiver returns the type that declares a method, or nil.
func (p *producer) receiver() *types.TypeName {
	if fn, ok := p.Object.(*types.Func); ok && fn.Signature().Recv() != nil {
		return receiverName(fn)
	}
	return nil
}

// receiverParams returns the type parameters of the receiver, unless the method
// belongs to an instance.
func (p *producer) receiverParams() []*types.TypeParam {
	if fn, ok := p.Object.(*types.Func); ok && fn == fn.Origin() {
		return slices.Collect(fn.Signature().RecvTypeParams().TypeParams())
	}
	return nil
}

// clientFacts caches the answers of supplied, link, open, available and
// replacedInstance.
type clientFacts struct {
	supplied      []types.Type
	suppliedKnown bool
	parts         []genericPart
	partsKnown    bool
	connections   map[linkKey][]connection
	links         map[openKey]link
	available     []replacedType
	open          map[openKey]link
	aliases       map[*types.Package][]*types.TypeName
	replaced      []replacedType
	ignored       []replacedType
}

type replacedType struct {
	old         *types.Named
	replacement types.Type
	class       Compatibility
}

// replacedInstance classifies the replacement of an instance of a generic type
// with a basic type or another instance: Breaking if clients can still obtain
// the old one, Compatible if they can't and Unknown if we can't tell.
func (c comparison) replacedInstance(old *types.Named, replacement types.Type) Compatibility {
	c.likeApidiff, c.ignored = false, nil
	if old.Obj().Exported() || c.exposedInstance(old) != nil {
		return Breaking
	}
	if mentionsTypeParam(old) || mentionsTypeParam(replacement) {
		return c.canProduce(old, replacement)
	}
	facts := &c.newPublic().clients
	for _, known := range facts.replaced {
		if types.Identical(known.old, old) && types.Identical(known.replacement, replacement) {
			return known.class
		}
	}
	class := c.canProduce(old, replacement)
	facts.replaced = append(facts.replaced, replacedType{old, replacement, class})
	return class
}

// canProduce checks whether a call such as A[int]() can still supply the
// private instance that another declaration replaced. A function that couldn't
// supply it before doesn't affect existing calls.
func (c comparison) canProduce(old *types.Named, replacement types.Type) (class Compatibility) {
	defer func() {
		// The type checker doesn't expect every type that we construct, such as
		// one with an unnamed interface that refers to itself.
		if recover() != nil {
			class = Unknown
		}
	}()
	name, ok := c.new.Scope().Lookup(old.Obj().Name()).(*types.TypeName)
	if !ok {
		return Compatible
	}
	generic, ok := types.Unalias(name.Type()).(*types.Named)
	if !ok {
		return Compatible
	}
	// Without a target, any instance could be the one. A type parameter has no
	// counterpart, and neither does a type argument with a new name.
	var previous, target *types.Named
	if !mentionsTypeParam(old) {
		previous = old
	}
	if mapped, ok := c.counterpart(old); ok {
		target, _ = types.Unalias(mapped).(*types.Named)
	}
	class = Compatible
	for _, current := range c.newPublic().producers {
		// The selected API can wrap a function that clients can't import.
		direct := !c.unimportable || c.selects(current.receiver())
		if !direct && !c.selectsGeneric() {
			continue
		}
		after := c.within(c.newPublic()).supplies(current, generic.Obj(), target, replacement)
		if after == Compatible {
			continue
		}
		before := Compatible
		for _, producer := range c.public().producers {
			same, certain := c.sameProducer(producer, current)
			if !same {
				continue
			}
			switch c.within(c.public()).supplies(producer, old.Obj(), previous, nil) {
			case Breaking:
				if certain && direct {
					before = Breaking
					break
				}
				fallthrough
			case Unknown:
				if before == Compatible {
					before = Unknown
				}
			}
		}
		if before == Breaking && after == Breaking {
			return Breaking
		}
		if before != Compatible {
			class = Unknown
		}
	}
	return class
}

// sameProducer reports whether a use of the old declaration now uses the other
// one. That's uncertain for an old method if we don't know which one took its
// place.
func (c comparison) sameProducer(old, current *producer) (same, certain bool) {
	if old.Name() != current.Name() {
		return false, true
	}
	if old.receiver() == nil || current.receiver() == nil {
		_, function := old.Object.(*types.Func)
		_, stillFunction := current.Object.(*types.Func)
		return old.receiver() == current.receiver() && function == stillFunction && c.samePackage(old.Pkg(), current.Pkg()), true
	}
	equal := func(a *types.Func, b types.Object) bool {
		other := b.(*types.Func)
		return a.Origin() == other.Origin() && types.Identical(a.Signature().Recv().Type(), other.Signature().Recv().Type())
	}
	found := false
	for _, pair := range c.sameSelector() {
		if equal(pair[0], old.Object) {
			if equal(pair[1], current.Object) {
				return true, true
			}
			found = true
		}
	}
	return !found, false
}

// selects reports whether the selected API exposes the type called name.
func (c comparison) selects(name *types.TypeName) bool {
	if name == nil {
		return false
	}
	_, ok := c.selectedNew[name.Name()]
	return ok
}

// selectsGeneric reports whether the selected API exposed an exported generic
// type, which it could also return for other type arguments.
func (c comparison) selectsGeneric() bool {
	for name, access := range c.selectedOld {
		object, ok := c.old.Scope().Lookup(name).(*types.TypeName)
		if ok && access.Held && object.Exported() && typeParameters(object.Type()).Len() > 0 {
			return true
		}
	}
	return false
}

// within returns a comparison of one version with itself. There, counterpart
// only makes the replacements in arguments and abstract.
func (c comparison) within(version *exposer) comparison {
	pkg := c.old
	if version == c.newPublic() {
		pkg = c.new
	}
	public := func() *exposer { return version }
	return comparison{old: pkg, new: pkg, public: public, newPublic: public, unimportable: c.unimportable, roots: c.roots}
}

// supplies checks whether clients can obtain target, an instance of generic,
// from p. A result can be that instance or lead to it, as in *A[int]() or
// A[int]()[0]. A parameter will do, too: func zero[P any](func(P)) (p P) turns
// it into a value. A nil target stands for an unknown instance. A use that also
// works with the replacement, if any, doesn't count.
func (c comparison) supplies(p *producer, generic *types.TypeName, target *types.Named, replacement types.Type) Compatibility {
	if !p.found {
		var instances []reachedInstance
		for _, level := range []link{held, possible} {
			c.reach(p.variables, level == held, c.transparent(level), func(t types.Type) bool {
				if named, ok := t.(*types.Named); ok && named.TypeArgs().Len() > 0 &&
					!slices.ContainsFunc(instances, func(known reachedInstance) bool { return known.Named == named }) {
					instances = append(instances, reachedInstance{named, level == held})
				}
				// exposedInstance covers what doesn't depend on type parameters.
				return mentionsTypeParam(t)
			})
		}
		p.instances, p.found = instances, true
	}
	class := Compatible
	for _, instance := range p.instances {
		if instance.Obj() != generic {
			continue
		}
		if target == nil {
			return Unknown
		}
		own := append(p.receiverParams(), p.params...)
		// A method that leads to the instance can have type parameters, too.
		all := slices.Clone(own)
		mentions(instance.Named, func(t types.Type) bool {
			if p, ok := t.(*types.TypeParam); ok && !slices.Contains(all, p) {
				all = append(all, p)
			}
			return false
		})
		var ok bool
		if c.arguments, ok = c.match(instance.Named, target, all); !ok {
			continue
		}
		found := c.completeArguments(own)
		if _, function := p.Object.(*types.Func); found == Breaking && function && len(all) == len(own) {
			if c.inferable(p.params, slices.Collect(p.variables.Variables())) == Compatible {
				continue
			}
		}
		if found == Breaking && len(all) == len(own) {
			found = c.usable(p, target, replacement)
		}
		if found == Breaking && instance.certain && len(all) == len(own) {
			return Breaking
		}
		if found != Compatible {
			class = Unknown
		}
	}
	return class
}

// ignoresInstance reports whether same ignores the change from x to y, two
// instances of a private generic type. Clients could notice it by obtaining x
// itself, a type that they reach from x, such as a cursor[int] in a page[int],
// or a type argument that they reach from x.
func (c comparison) ignoresInstance(x, y *types.Named) bool {
	strict := c
	strict.ignored = nil
	var changed []int
	for i := range min(x.TypeArgs().Len(), y.TypeArgs().Len()) {
		if !strict.same(x.TypeArgs().At(i), y.TypeArgs().At(i)) {
			changed = append(changed, i)
		}
	}
	if len(changed) == 0 {
		return x.TypeArgs().Len() == y.TypeArgs().Len()
	}
	ignored := slices.Contains(c.ignored, c.replacedInstance(x, y))
	view := c.within(c.public())
	m := view.mark(x, changed...)
	view.reach(types.NewTuple(types.NewVar(token.NoPos, nil, "", m.instance)), false, m.transparent(view, possible), func(t types.Type) bool {
		if m.marks(t) {
			return false // open tells whether they can get here.
		}
		part, ok := t.(*types.Named)
		if ignored && ok && t != m.instance && part.Obj().Pkg() == c.old && !part.Obj().Exported() && part.TypeArgs().Len() > 0 && mentions(part, m.marks) {
			before, known := view.fill(part, m, x)
			after, paired := c.fill(part, m, y)
			old, ok := before.(*types.Named)
			if known && paired && ok {
				ignored = slices.Contains(c.ignored, c.replacedInstance(old, after))
			} else {
				ignored = slices.Contains(c.ignored, Unknown)
			}
		}
		return ignored
	})
	for _, i := range changed {
		arg := x.TypeArgs().At(i)
		class := Breaking
		switch view.open(x, i) {
		case unlinked:
			class = Compatible
		case possible:
			class = Unknown
		case held:
			// They can only compare x with one that they get on their own.
			current, ok := c.counterpart(arg)
			if !ok || !view.independent(arg) || !c.within(c.newPublic()).independent(current) {
				class = Unknown
			}
		}
		ignored = ignored && (class == Compatible || slices.Contains(c.ignored, class) || c.same(arg, y.TypeArgs().At(i)))
	}
	return ignored
}

// consistent reports whether every other use of old that same ignored has the
// same replacement. Clients can combine values from two uses.
func (c comparison) consistent(old *types.Named, replacement types.Type) bool {
	if mentionsTypeParam(old) {
		return true
	}
	facts := &c.newPublic().clients
	for _, known := range facts.ignored {
		if types.Identical(known.old, old) {
			return types.Identical(known.replacement, replacement)
		}
	}
	facts.ignored = append(facts.ignored, replacedType{old: old, replacement: replacement})
	return true
}

// link says how an exported declaration connects a type argument of a private
// generic type with something that clients can use.
type link int

const (
	unlinked link = iota
	// The connection might not fit the type argument, as with
	// func Open[T ~string](box[T]) T.
	possible
	// Clients that have T can get a box[T], as with
	// type Holder[T any] struct{ B box[T] }.
	held
	// They can also get T from a box[T], as with func Open[T any](box[T]) T or
	// type Box[T any] = box[T].
	linked
)

type linkKey struct {
	generic *types.TypeName
	index   int
}

// connection is a use of a generic type that links its type argument arg, which
// depends on the type parameters of part.
type connection struct {
	arg   types.Type
	part  genericPart
	level link
}

// transparent returns a function that reports whether clients can get to a type
// argument of t without selecting it, given at least that link. A function such
// as func use[R any](Box[R]) can infer it.
func (c comparison) transparent(level link) func(*types.Named, int) bool {
	return func(t *types.Named, i int) bool { return c.spellable(t) || c.link(t, i) >= level }
}

// spellable reports whether clients can write t with other type arguments.
func (c comparison) spellable(t *types.Named) bool {
	if c.unwritable(t) {
		return false
	}
	for p := range t.TypeParams().TypeParams() {
		if c.private(p.Constraint()) {
			return false
		}
	}
	return true
}

type openKey struct {
	instance *types.Named
	index    int
}

// marked is an instance with a distinct type in place of some type arguments.
// Another argument, or a field, can have the same type as one of them.
type marked struct {
	instance *types.Named
	original *types.Named
	// The type at each index, or nil.
	markers []types.Type
}

// mark replaces the type arguments of t at the indexes.
func (c comparison) mark(t *types.Named, indexes ...int) marked {
	args := slices.Collect(t.TypeArgs().Types())
	m := marked{original: t, markers: make([]types.Type, len(args))}
	for _, i := range indexes {
		// Clients can write the marker only if they can write the argument.
		var pkg *types.Package
		if c.private(args[i]) {
			pkg = c.new
		}
		m.markers[i] = types.NewNamed(types.NewTypeName(token.NoPos, pkg, fmt.Sprint("marker", i), nil), types.NewStruct(nil, nil), nil)
		args[i] = m.markers[i]
	}
	instance, _ := types.Instantiate(nil, t.Origin(), args, false)
	m.instance = instance.(*types.Named)
	return m
}

func (m marked) marks(t types.Type) bool {
	return slices.ContainsFunc(m.markers, func(marker types.Type) bool { return marker != nil && marker == t })
}

// transparent is like comparison.transparent for types that contain markers.
func (m marked) transparent(c comparison, level link) func(*types.Named, int) bool {
	transparent := c.transparent(level)
	return func(t *types.Named, i int) bool {
		filled, ok := c.fill(t, m, m.original)
		original, named := filled.(*types.Named)
		return ok && named && transparent(original, i)
	}
}

// fill replaces the markers in t with the type arguments of instance.
func (c comparison) fill(t types.Type, m marked, instance *types.Named) (types.Type, bool) {
	c.arguments = map[*types.TypeParam]types.Type{}
	c.abstract = func(t types.Type) types.Type {
		if i := slices.Index(m.markers, t); i >= 0 {
			return instance.TypeArgs().At(i)
		}
		if p, ok := t.(*types.TypeParam); ok {
			return p
		}
		return nil
	}
	return c.counterpart(t)
}

// open returns the strongest link by which clients can get from t to its type
// argument at index.
func (c comparison) open(t *types.Named, index int) link {
	facts := &c.public().clients
	key := openKey{t, index}
	if known, ok := facts.open[key]; ok {
		return known
	}
	strongest := unlinked
	m := c.mark(t, index)
	for _, level := range []link{possible, held, linked} {
		c.reach(types.NewTuple(types.NewVar(token.NoPos, nil, "", m.instance)), level != possible, m.transparent(c, level), func(part types.Type) bool {
			if m.marks(part) {
				strongest = level
			}
			return strongest != level
		})
	}
	if facts.open == nil {
		facts.open = map[openKey]link{}
	}
	facts.open[key] = strongest
	return strongest
}

// independent reports whether clients can obtain all private types that t is
// written with, without another function that takes them.
func (c comparison) independent(t types.Type) bool {
	c.alone = true
	return !mentionsExcept(t, c.spelled, func(t types.Type) bool {
		named, ok := t.(*types.Named)
		if !ok || named.TypeArgs().Len() == 0 || !c.unwritable(t) {
			return c.unwritable(t) && !c.obtainable(t)
		}
		return !slices.ContainsFunc(c.public().producers, func(p *producer) bool {
			return c.supplies(p, named.Obj(), named, nil) == Breaking
		}) && !c.obtainable(t)
	})
}

// link returns the strongest link of the type argument of t at index.
func (c comparison) link(t *types.Named, index int) link {
	facts := &c.public().clients
	key := openKey{t, index}
	if known, ok := facts.links[key]; ok {
		return known
	}
	arg := t.TypeArgs().At(index)
	strongest := unlinked
	for _, use := range c.connections(t.Obj(), index) {
		if use.level <= strongest {
			continue
		}
		level := use.level
		if mentionsTypeParam(arg) {
			// Any type argument has to do.
			c.arguments = map[*types.TypeParam]types.Type{}
			p, ok := types.Unalias(use.arg).(*types.TypeParam)
			if ok && types.Identical(p.Constraint().Underlying(), types.Universe.Lookup("any").Type().Underlying()) {
				c.arguments[p] = arg
			} else {
				level = possible
			}
		} else if found, ok := c.match(use.arg, arg, use.part.params); ok {
			c.arguments = found
		} else {
			continue
		}
		class := c.completeArguments(use.part.params)
		if class == Breaking && use.part.function {
			class = c.inferable(use.part.params, use.part.variables)
		}
		switch class {
		case Compatible:
			continue
		case Unknown:
			level = possible
		}
		strongest = max(strongest, level)
	}
	if facts.links == nil {
		facts.links = map[openKey]link{}
	}
	facts.links[key] = strongest
	return strongest
}

// connections lists the uses that link the type argument of generic at index.
func (c comparison) connections(generic *types.TypeName, index int) []connection {
	facts := &c.public().clients
	key := linkKey{generic, index}
	if known, ok := facts.connections[key]; ok {
		return known
	}
	var found []connection
	for _, part := range c.genericParts() {
		mentions(part.t, func(t types.Type) bool {
			named, ok := t.(*types.Named)
			if !ok || named.Obj() != generic || index >= named.TypeArgs().Len() {
				return false
			}
			arg, level := named.TypeArgs().At(index), unlinked
			for _, p := range part.params {
				if mentionsOutside(arg, p, c.unwritable) {
					level = max(level, part.link(p, generic, index, c.unwritable))
				}
			}
			if level != unlinked && !slices.ContainsFunc(found, func(use connection) bool {
				return use.level >= level && types.Identical(use.arg, arg)
			}) {
				found = append(found, connection{arg, part, level})
			}
			return false
		})
	}
	if facts.connections == nil {
		facts.connections = map[linkKey][]connection{}
	}
	facts.connections[key] = found
	return found
}

// genericPart is a type that clients can reach from a generic declaration with
// these type parameters.
type genericPart struct {
	t      types.Type
	params []*types.TypeParam
	// The parameters and results of a function, or a value of a type.
	variables []*types.Var
	function  bool
	// certain is unset if clients need a method that they might not be able to
	// call, and direct is set for one of the variables itself.
	certain, direct bool
}

// link returns how the part connects p with the type argument of generic at
// index. In a function, it takes another use of p to make the connection.
func (part genericPart) link(p *types.TypeParam, generic *types.TypeName, index int, unwritable func(types.Type) bool) link {
	elsewhere := func(skip func(types.Type) bool) bool {
		return slices.ContainsFunc(part.variables, func(v *types.Var) bool { return mentionsOutside(v.Type(), p, skip) })
	}
	if !part.function || elsewhere(unwritable) {
		switch {
		case !part.certain:
			return possible
		case part.direct:
			return linked
		}
		return held
	}
	// One within another private type might do, or one at another index, as in
	// func Swap[K, V any](pair[K, V]) pair[V, K].
	if part.direct && elsewhere(func(t types.Type) bool {
		named, ok := t.(*types.Named)
		if !ok || named.Obj() != generic {
			return false
		}
		for i, arg := range slices.Collect(named.TypeArgs().Types()) {
			if i != index && mentions(arg, func(t types.Type) bool { return t == p }) {
				return false
			}
		}
		return true
	}) {
		return possible
	}
	return unlinked
}

// inferable reports whether Go can infer the type arguments that clients can't
// write, and the later ones, from the variables of a function: Breaking if so,
// Compatible if not and Unknown if we can't tell.
func (c comparison) inferable(params []*types.TypeParam, variables []*types.Var) Compatibility {
	hidden := slices.IndexFunc(params, func(p *types.TypeParam) bool { return c.arguments[p] != nil && c.private(c.arguments[p]) })
	if hidden < 0 {
		return Breaking
	}
	known := maps.Clone(c.arguments)
	for i, p := range params {
		if i >= hidden && !slices.ContainsFunc(variables, func(v *types.Var) bool {
			return mentions(v.Type(), func(t types.Type) bool { return t == p })
		}) {
			delete(known, p)
		}
	}
	c.arguments = known
	for added := true; added; {
		added = false
		for _, p := range params {
			if arg := known[p]; arg != nil {
				more, _ := c.inferFrom(p.Constraint(), arg, params)
				added = added || more
			}
		}
	}
	class := Breaking
	for _, p := range params {
		if known[p] != nil {
			continue
		}
		class = Unknown
		// Go can take it from a constraint with a single type, too.
		if len(constraintTerms(p.Constraint())) == 0 && !slices.ContainsFunc(params, func(other *types.TypeParam) bool {
			return other != p && mentions(other.Constraint().Underlying(), func(t types.Type) bool { return t == p })
		}) {
			return Compatible
		}
	}
	return class
}

// genericParts lists what clients can reach from each generic declaration.
func (c comparison) genericParts() []genericPart {
	facts := &c.public().clients
	if facts.partsKnown {
		return facts.parts
	}
	var parts []genericPart
	follow := func(part genericPart) {
		for _, part.certain = range []bool{true, false} {
			skipped := c.reach(types.NewTuple(part.variables...), part.certain, func(t *types.Named, _ int) bool { return c.spellable(t) }, func(t types.Type) bool {
				if !mentionsTypeParam(t) {
					return false
				}
				part.t = t
				part.direct = slices.ContainsFunc(part.variables, func(v *types.Var) bool { return types.Unalias(v.Type()) == t })
				parts = append(parts, part)
				return true
			})
			if !skipped {
				return
			}
		}
	}
	for _, name := range c.new.Scope().Names() {
		if object, ok := c.new.Scope().Lookup(name).(*types.TypeName); ok && object.Exported() {
			if declared := newProducer(object); declared != nil {
				follow(genericPart{params: declared.params, variables: slices.Collect(declared.variables.Variables())})
			}
		}
	}
	// Each instance of a generic type has methods of its own.
	seen := map[string]bool{}
	for t := range c.public().visited {
		sig, ok := t.(*types.Signature)
		if !ok || sig.TypeParams().Len() == 0 || seen[types.TypeString(sig, nil)] {
			continue
		}
		seen[types.TypeString(sig, nil)] = true
		variables := slices.AppendSeq(slices.Collect(sig.Params().Variables()), sig.Results().Variables())
		follow(genericPart{params: slices.Collect(sig.TypeParams().TypeParams()), variables: variables, function: true})
	}
	facts.parts, facts.partsKnown = parts, true
	return parts
}

// mentionsOutside reports whether t mentions p other than within a type that
// skip accepts.
func mentionsOutside(t types.Type, p *types.TypeParam, skip func(types.Type) bool) bool {
	return mentionsExcept(t, skip, func(t types.Type) bool { return t == p })
}

// reach calls visit with each type that clients can get to from the variables
// by selecting, indexing, calling and so on, and with the type arguments that
// transparent accepts. If that is nil, it skips types that clients would have to
// supply, such as those of parameters. It goes on from a type if visit returns
// true. If certain is set, it skips generic methods unless it finds type
// arguments for them, and returns true if it can't tell for one.
func (c comparison) reach(variables *types.Tuple, certain bool, transparent func(*types.Named, int) bool, visit func(types.Type) bool) (skipped bool) {
	seen := map[types.Type]bool{}
	var methods expansion
	var next func(types.Type)
	each := func(list *types.Tuple) {
		for v := range list.Variables() {
			next(v.Type())
		}
	}
	next = func(t types.Type) {
		t = types.Unalias(t)
		if _, ok := t.(*types.TypeParam); ok {
			visit(t)
			return
		}
		if seen[t] {
			return
		}
		seen[t] = true
		named, _ := t.(*types.Named)
		if !visit(t) || (named != nil && methods.repeats("", named)) {
			return
		}
		if named != nil && transparent != nil {
			for i := range named.TypeArgs().Len() {
				if transparent(named, i) {
					next(named.TypeArgs().At(i))
				}
			}
		}
		addressable := t
		if named != nil && !types.IsInterface(t) {
			addressable = types.NewPointer(t)
		}
		switch u := t.Underlying().(type) {
		case *types.Struct:
			for name := range exportedFieldNames(t) {
				field, _, _ := types.LookupFieldOrMethod(t, true, nil, name)
				if field, ok := field.(*types.Var); ok {
					next(field.Type())
				}
			}
			addressable = types.NewPointer(t)
		case *types.Signature:
			each(u.Results())
			for v := range u.Params().Variables() {
				if transparent != nil {
					next(v.Type())
				} else if callback, ok := v.Type().Underlying().(*types.Signature); ok {
					each(callback.Params())
				}
			}
		case *types.Map:
			next(u.Key())
			next(u.Elem())
		case interface{ Elem() types.Type }:
			next(u.Elem())
		}
		for method := range types.NewMethodSet(addressable).Methods() {
			if sig := method.Obj().Type().(*types.Signature); method.Obj().Exported() {
				class := c.instantiable(sig)
				if class == Breaking || (class == Unknown && !certain) {
					methods.enter(sig)
					next(sig)
				}
				skipped = skipped || (class == Unknown && certain)
			}
		}
	}
	each(variables)
	return skipped
}

// instantiable reports whether clients can find type arguments for a method:
// Breaking if so, Compatible if not and Unknown if we can't tell.
func (c comparison) instantiable(method *types.Signature) Compatibility {
	params := slices.Collect(method.TypeParams().TypeParams())
	c.arguments = map[*types.TypeParam]types.Type{}
	for _, p := range params {
		// It can depend on a type parameter of the receiver.
		mentions(p.Constraint().Underlying(), func(t types.Type) bool {
			if other, ok := t.(*types.TypeParam); ok && !slices.Contains(params, other) {
				c.arguments[other] = other
			}
			return false
		})
	}
	return c.completeArguments(params)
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
// Breaking if it finds them all, Compatible if no types satisfy the constraints
// and Unknown otherwise.
func (c comparison) completeArguments(params []*types.TypeParam) Compatibility {
	// Once we choose an argument, another choice might have worked.
	unsatisfied := Compatible
	for {
		var open *types.TypeParam
		var choice types.Type
		complete, inferred := true, false
		for _, p := range params {
			arg := c.arguments[p]
			if arg == nil {
				complete = false
				arg, possible := c.chooseArgument(p)
				if !possible {
					return unsatisfied
				}
				if open == nil && arg != nil {
					open, choice = p, arg
				}
				continue
			}
			if constraint, ok := c.counterpart(p.Constraint()); ok {
				if !types.Satisfies(arg, constraint.Underlying().(*types.Interface)) {
					return unsatisfied
				}
				continue
			}
			complete = false
			added, possible := c.inferFrom(p.Constraint(), arg, params)
			if !possible {
				return unsatisfied
			}
			inferred = inferred || added
		}
		switch {
		case complete:
			return Breaking
		case inferred:
			continue
		case open == nil:
			return Unknown
		}
		c.arguments[open], unsatisfied = choice, Unknown
	}
}

// inferFrom adds the type arguments that a known one determines through its
// constraint, such as E in [S ~[]E, E any]. possible is false if arg can't
// satisfy the constraint.
func (c comparison) inferFrom(constraint, arg types.Type, params []*types.TypeParam) (added, possible bool) {
	for element := range constraint.Underlying().(*types.Interface).EmbeddedTypes() {
		if types.IsInterface(element) {
			more, possible := c.inferFrom(element, arg, params)
			if !possible {
				return added, false
			}
			added = added || more
			continue
		}
		terms := []*types.Term{types.NewTerm(false, element)}
		if union, ok := types.Unalias(element).(*types.Union); ok {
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

// chooseArgument looks for a type argument for p that clients can write. A type
// that satisfies the constraint is one of its terms, or has the underlying type
// and methods of one that we declare here. possible is false if none does.
func (c comparison) chooseArgument(p *types.TypeParam) (arg types.Type, possible bool) {
	defer delete(c.arguments, p)
	resolve := func(arg types.Type) *types.Interface {
		c.arguments[p] = arg
		constraint, ok := c.counterpart(p.Constraint())
		if !ok {
			return nil
		}
		return constraint.Underlying().(*types.Interface)
	}
	satisfied := func(arg types.Type) bool {
		constraint := resolve(arg)
		return constraint != nil && types.Satisfies(arg, constraint)
	}
	// declare returns a type of pkg with the methods of the constraint that pkg
	// can declare. The constraint can mention p itself, as in Less(T) bool.
	declare := func(pkg *types.Package, underlying types.Type) types.Type {
		t := types.NewNamed(types.NewTypeName(token.NoPos, pkg, "T", nil), underlying, nil)
		if constraint := resolve(t); constraint != nil && canDeclare(underlying, constraint) {
			for m := range constraint.Methods() {
				if sig := m.Signature(); m.Exported() || m.Pkg() == pkg {
					receiver := types.NewVar(token.NoPos, pkg, "", t)
					t.AddMethod(types.NewFunc(token.NoPos, pkg, m.Name(),
						types.NewSignatureType(receiver, nil, nil, sig.Params(), sig.Results(), sig.Variadic())))
				}
			}
		}
		return t
	}
	client := types.NewPackage("client", "client")
	constraint := resolve(declare(client, types.Typ[types.Int]))
	if constraint == nil {
		return nil, true
	}
	possible = mentions(p.Constraint(), func(t types.Type) bool { return t == p })
	// Only the package of an unexported method can declare it.
	owner, writable := client, true
	for m := range constraint.Methods() {
		if !m.Exported() {
			possible = possible || (owner != client && owner != m.Pkg())
			owner = m.Pkg()
		}
		writable = writable && m.Exported() && !c.private(m.Type())
	}
	terms := append([]*types.Term{types.NewTerm(true, types.Typ[types.Int])}, constraintTerms(constraint)...)
	if itself, ok := c.counterpart(p.Constraint()); ok && constraint.IsMethodSet() {
		terms = append(terms, types.NewTerm(false, itself))
	}
	for _, term := range terms {
		t := term.Type()
		if satisfied(t) {
			possible = true
			if !c.private(t) {
				return t, true
			}
		}
		if !term.Tilde() {
			continue
		}
		if declared := declare(owner, t); satisfied(declared) {
			possible = true
			if writable && !c.private(t) {
				return declared, true
			}
		}
	}
	return nil, possible
}

// constraintTerms lists the terms of all unions in a constraint.
func constraintTerms(t types.Type) []*types.Term {
	var terms []*types.Term
	switch t := t.Underlying().(type) {
	case *types.Interface:
		for element := range t.EmbeddedTypes() {
			if union, ok := types.Unalias(element).(*types.Union); ok {
				for term := range union.Terms() {
					if types.IsInterface(term.Type()) {
						terms = append(terms, constraintTerms(term.Type())...)
					} else {
						terms = append(terms, term)
					}
				}
			} else if types.IsInterface(element) {
				terms = append(terms, constraintTerms(element)...)
			} else {
				terms = append(terms, types.NewTerm(false, element))
			}
		}
	}
	return terms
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

// usable asks the type checker whether clients can use p with the chosen type
// arguments: Breaking if so, Compatible if not and Unknown if we can't tell.
// They can't write a private one, but Go may infer it, either from the values
// they pass or, as in use(A, F), from a function that takes target. In that
// case, Go may infer another argument if F takes the replacement.
func (c comparison) usable(p *producer, target, replacement types.Type) Compatibility {
	client := types.NewPackage("client", "client")
	declare := func(name string, t types.Type) string {
		client.Scope().Insert(types.NewVar(token.NoPos, client, name, t))
		return name
	}
	compiles := func(format string, args ...any) bool {
		_, err := types.Eval(token.NewFileSet(), client, token.NoPos, fmt.Sprintf(format, args...))
		return err == nil
	}
	breakingIf := func(proven bool) Compatibility {
		if proven {
			return Breaking
		}
		return Unknown
	}
	name := p.Name()
	fn, _ := p.Object.(*types.Func)
	if p.receiver() != nil {
		receiver := fn.Signature().Recv().Type()
		if len(p.receiverParams()) > 0 {
			instance, ok := c.counterpart(receiver)
			if !ok || !c.obtainable(instance) {
				return Unknown
			}
			receiver = instance
			method, _, _ := types.LookupFieldOrMethod(receiver, true, p.Pkg(), p.Name())
			if fn, ok = method.(*types.Func); !ok {
				return Unknown
			}
		}
		name = declare("receiver", receiver) + "." + name
	} else {
		client.Scope().Insert(p.Object)
	}
	// The name with no type arguments, with the first one, and so on.
	prefixes := []string{name}
	var explicit []string
	args := make([]types.Type, len(p.params))
	for i, param := range p.params {
		args[i] = c.arguments[param]
		if len(explicit) == i && !c.private(args[i]) {
			explicit = append(explicit, fmt.Sprint("t", i))
			client.Scope().Insert(types.NewTypeName(token.NoPos, client, explicit[i], args[i]))
			prefixes = append(prefixes, name+"["+strings.Join(explicit, ",")+"]")
		}
	}
	if fn == nil {
		// They can use Box[hidden] if they have a value for func box[P any](P) Box[P].
		for i, param := range p.params {
			if c.private(args[i]) && (!c.obtainable(args[i]) || c.private(param.Constraint())) {
				return Unknown
			}
		}
		instance, err := types.Instantiate(nil, p.Type(), args, true)
		if err != nil {
			return Unknown
		}
		client.Scope().Insert(types.NewTypeName(token.NoPos, client, "instance", instance))
		return breakingIf(compiles("*new(instance)"))
	}
	if len(explicit) == len(args) {
		// They need no values for func call[P, R any](func(P) R) R.
		return breakingIf(compiles("%s", prefixes[len(args)]))
	}
	instance, err := types.Instantiate(nil, fn.Signature(), args, true)
	if err != nil {
		return Unknown
	}
	sig := instance.(*types.Signature)
	adapts := false
	if use := c.genericUse(client, sig, target); use != nil && !c.alone {
		client.Scope().Insert(use)
		take := func(t types.Type) types.Type {
			return types.NewSignatureType(nil, nil, nil, types.NewTuple(types.NewVar(token.NoPos, client, "", t)), nil, false)
		}
		declare("take", take(target))
		if replacement != nil {
			declare("takeReplacement", take(replacement))
		}
		for _, fn := range prefixes {
			if !compiles("use(%s,take)", fn) {
				continue
			}
			if replacement == nil || !compiles("use(%s,takeReplacement)", fn) {
				return Breaking
			}
			adapts = true
		}
	}
	if adapts && slices.ContainsFunc(args, func(arg types.Type) bool { return !c.available(arg) }) {
		return Compatible
	}
	var values []string
	for i := range sig.Params().Len() {
		t, optional := sig.Params().At(i).Type(), sig.Variadic() && i == sig.Params().Len()-1
		if optional && slices.ContainsFunc(prefixes, func(fn string) bool { return compiles("%s(%s)", fn, strings.Join(values, ",")) }) {
			return Breaking
		}
		if !c.obtainable(t) {
			return Unknown
		}
		value := declare(fmt.Sprint("v", i), t)
		if optional {
			value += "..."
		}
		values = append(values, value)
	}
	return breakingIf(slices.ContainsFunc(prefixes, func(fn string) bool { return compiles("%s(%s)", fn, strings.Join(values, ",")) }))
}

// available reports whether this version of the API could still involve every
// private instance in t. Without one, Go can't infer t from anything else.
func (c comparison) available(t types.Type) bool {
	facts := &c.public().clients
	return !mentions(t, func(t types.Type) bool {
		named, ok := t.(*types.Named)
		if !ok || named.Obj().Pkg() != c.new || named.TypeArgs().Len() == 0 || !c.unwritable(named) {
			return false
		}
		for _, known := range facts.available {
			if types.Identical(known.old, named) {
				return known.class == Compatible
			}
		}
		class := Compatible
		if slices.ContainsFunc(c.public().exposure[c.new.Path()][named.Obj().Name()].instances, func(known *types.Named) bool {
			return types.Identical(known, named)
		}) {
			class = Breaking
		}
		for _, p := range c.public().producers {
			if class == Compatible {
				class = c.supplies(p, named.Obj(), named, nil)
			}
		}
		facts.available = append(facts.available, replacedType{old: named, class: class})
		return class == Compatible
	})
}

// genericUse returns a function that clients can declare to combine one of type
// sig with one that takes target:
//
//	func use[R any](make func() []R, take func(R))
//
// A type parameter replaces target and each type that clients can't write. The
// result is nil if they would have to select target from such a type.
func (c comparison) genericUse(client *types.Package, sig *types.Signature, target types.Type) *types.Func {
	var params []*types.TypeParam
	fresh := func() *types.TypeParam {
		name := types.NewTypeName(token.NoPos, client, fmt.Sprint("P", len(params)), nil)
		params = append(params, types.NewTypeParam(name, types.Universe.Lookup("any").Type()))
		return params[len(params)-1]
	}
	result := fresh()
	c.arguments = map[*types.TypeParam]types.Type{}
	c.abstract = func(t types.Type) types.Type {
		if types.Identical(t, target) {
			return result
		}
		if c.unwritable(t) {
			return fresh()
		}
		if t, ok := t.(*types.Named); ok {
			if t.TypeArgs().Len() == 0 {
				return t
			}
			// The type parameters of use would need the same constraints.
			if !c.spellable(t) {
				return fresh()
			}
		}
		return nil
	}
	mapped, ok := c.counterpartSignature(sig)
	if !ok || !mentions(mapped, func(t types.Type) bool { return t == result }) {
		return nil
	}
	variable := func(t types.Type) *types.Var { return types.NewVar(token.NoPos, client, "", t) }
	take := types.NewSignatureType(nil, nil, nil, types.NewTuple(variable(result)), nil, false)
	return types.NewFunc(token.NoPos, client, "use", types.NewSignatureType(nil, nil, params, types.NewTuple(variable(mapped), variable(take)), types.NewTuple(variable(result)), false))
}

// obtainable reports whether clients can have a value of type t. The API has to
// supply any part of it that they can't write.
func (c comparison) obtainable(t types.Type) bool {
	return !mentionsExcept(t, c.spelled, func(t types.Type) bool {
		return c.unwritable(t) && !slices.ContainsFunc(c.supplied(), func(s types.Type) bool { return types.Identical(s, t) })
	})
}

// supplied lists the types that clients can't write but of which the API
// supplies values.
func (c comparison) supplied() []types.Type {
	facts := &c.public().clients
	if facts.suppliedKnown || c.unimportable {
		return facts.supplied
	}
	var sources []*types.Var
	for _, name := range c.new.Scope().Names() {
		object := c.new.Scope().Lookup(name)
		if !object.Exported() {
			continue
		}
		if p := newProducer(object); p != nil {
			c.arguments = map[*types.TypeParam]types.Type{}
			if c.completeArguments(p.params) != Breaking {
				continue
			}
		}
		if fn, ok := object.(*types.Func); ok {
			sources = slices.AppendSeq(sources, fn.Signature().Results().Variables())
		} else {
			sources = append(sources, types.NewVar(token.NoPos, nil, "", object.Type()))
		}
	}
	var supplied []types.Type
	c.reach(types.NewTuple(sources...), true, nil, func(t types.Type) bool {
		if c.unwritable(t) {
			supplied = append(supplied, t)
		}
		return true
	})
	facts.supplied, facts.suppliedKnown = supplied, true
	return supplied
}

// private reports whether clients can't write t.
func (c comparison) private(t types.Type) bool { return mentionsExcept(t, c.spelled, c.unwritable) }

// unwritable reports whether t itself has a name that clients can't use, apart
// from the types it is written with. An exported alias can stand for a type.
func (c comparison) unwritable(t types.Type) bool { return c.hidden(t) && !c.spelled(t) }

// hidden is like unwritable but ignores aliases.
func (c comparison) hidden(t types.Type) bool {
	switch t := t.(type) {
	case *types.Named:
		pkg := t.Obj().Pkg()
		return pkg != nil && (!t.Obj().Exported() || !c.importable(pkg))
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
}

// maxSpelling limits the aliases that it takes to write a type.
const maxSpelling = 4

// spelled reports whether an exported alias, such as Public[int], lets clients
// write t although it or a type that it is written with is hidden.
func (c comparison) spelled(t types.Type) bool {
	// The constraint of an alias can lead back to t, or to larger and larger
	// types, as in type Rows[T any, X ~[][]T] = []T.
	if !mentions(t, c.hidden) || len(c.spelling) == maxSpelling || slices.ContainsFunc(c.spelling, func(known types.Type) bool { return types.Identical(known, t) }) {
		return false
	}
	c.spelling, c.abstract = append(slices.Clone(c.spelling), t), nil
	packages := []*types.Package{c.new}
	if named, ok := t.(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg() != c.new {
		packages = append(packages, named.Obj().Pkg())
	}
	return slices.ContainsFunc(packages, func(pkg *types.Package) bool {
		return slices.ContainsFunc(c.exportedAliases(pkg), func(object *types.TypeName) bool {
			params := declarationParameters(object.Type())
			if len(params) == 0 {
				return types.Identical(object.Type(), t)
			}
			pattern := types.Unalias(object.Type())
			if _, ok := pattern.(*types.TypeParam); ok || mentionsTypeParam(t) {
				return false
			}
			found, ok := c.match(pattern, t, params)
			if !ok {
				return false
			}
			for _, arg := range found {
				if c.private(arg) {
					return false
				}
			}
			c.arguments = found
			return c.completeArguments(params) == Breaking
		})
	})
}

// exportedAliases lists the aliases that clients can import from pkg.
func (c comparison) exportedAliases(pkg *types.Package) []*types.TypeName {
	facts := &c.public().clients
	if known, ok := facts.aliases[pkg]; ok {
		return known
	}
	var aliases []*types.TypeName
	for _, name := range pkg.Scope().Names() {
		if object, ok := pkg.Scope().Lookup(name).(*types.TypeName); ok && object.Exported() && object.IsAlias() && c.importable(pkg) {
			aliases = append(aliases, object)
		}
	}
	if facts.aliases == nil {
		facts.aliases = map[*types.Package][]*types.TypeName{}
	}
	facts.aliases[pkg] = aliases
	return aliases
}

// importable reports whether clients of the compared packages can import pkg.
func (c comparison) importable(pkg *types.Package) bool {
	// Only packages below the parent of internal can.
	parent := func(path string) (string, bool) {
		i := strings.LastIndex("/"+path+"/", "/internal/")
		return ("/" + path)[:max(i, 0)] + "/", i >= 0
	}
	tree, internal := parent(pkg.Path())
	return !internal || pkg == c.new && !c.unimportable || slices.ContainsFunc(c.roots, func(root string) bool {
		clients, internal := parent(root)
		return internal && strings.HasPrefix(clients, tree)
	})
}
