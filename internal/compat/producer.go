package compat

import (
	"fmt"
	"go/token"
	"go/types"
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
		if t := symbolicType(object.Type()); t != nil {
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

// clientFacts caches the answers of supplied, links, open, available and
// replacedInstance.
type clientFacts struct {
	supplied      []types.Type
	suppliedKnown bool
	parts         []genericPart
	partsKnown    bool
	connections   map[linkKey][]connection
	links         map[openKey]declarationLinks
	available     []replacedType
	open          map[openKey]link
	aliases       map[*types.Package][]*types.TypeName
	spellings     map[types.Type]bool
	replaced      []replacedType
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
	if old.Obj().Exported() || types.Comparable(old) && !types.Comparable(replacement) {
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
	class = c.instanceLoss(old, replacement)
	if class == Breaking {
		return Breaking
	}
	for _, use := range c.uses().named[old.Obj()] {
		if use.old.TypeArgs().Len() == 0 || types.Identical(use.new, replacement) {
			continue
		}
		// Clients can combine values from different declarations. Look at
		// all their uses before ignoring either one, regardless of selection
		// or the order in which the declarations are compared.
		result := Breaking
		if !types.Identical(use.old, old) {
			result = c.producerUse(use, old, replacement)
		}
		if result == Breaking && !use.uncertain {
			return Breaking
		}
		if result != Compatible {
			class = Unknown
		}
	}
	return class
}

// producerUse requires the same selector path and a usable instantiation on
// both sides. A nil target means that the type arguments couldn't be mapped.
func (c comparison) producerUse(use instancePair, old *types.Named, replacement types.Type) Compatibility {
	before, after := c.within(c.public()), c.within(c.newPublic())
	if !mentionsTypeParam(use.old) {
		// A concrete result can also supply a generic consumer.
		params := appendParameters(nil, old)
		if len(params) == 0 {
			return Compatible
		}
		if c.consumer != nil {
			for p := range c.consumer.TypeParams().TypeParams() {
				if !slices.Contains(params, p) {
					params = append(params, p)
				}
			}
		}
		var ok bool
		if before.arguments, ok = before.match(old, use.old, params); !ok {
			return Compatible
		}
		if class := before.completeArguments(params); class != Breaking || c.consumer == nil {
			return class
		}
		args, prefix := before.callArguments(c.consumer.TypeParams())
		if !acceptsPrefix(c.consumer, args, prefix) {
			return Compatible
		}
		return Breaking
	}
	current, ok := use.new.(*types.Named)
	if !ok {
		return Compatible
	}
	var previous, target *types.Named
	if !mentionsTypeParam(old) {
		previous = old
		args, ok := before.match(use.old, old, appendParameters(nil, use.old))
		if !ok {
			return Compatible
		}
		if mapped, ok := c.applyArguments(current, args); ok {
			if types.Identical(mapped, replacement) {
				return Compatible
			}
			target, _ = mapped.(*types.Named)
		} else if mapped, ok := c.counterpart(old); ok {
			// A[T, U] may now return id[U] instead of id[T]. Try the same
			// instance on both sides, as in A[int, int].
			if same, ok := types.Unalias(mapped).(*types.Named); ok && same.Obj() == current.Obj() {
				target = same
			}
		}
	}
	class := Compatible
	for _, p := range c.public().producers {
		prior := before.supplies(p, use.old, previous, nil)
		if prior == Compatible {
			continue
		}
		// A(int) can preserve the call A(1) to a formerly generic A[T](T).
		// There is no new generic producer in that case.
		if fn, ok := p.Object.(*types.Func); ok && previous != nil && !c.unimportable {
			for _, sig := range c.uses().specialized[fn.Signature()] {
				next := c.specializedCall(p, use.old, previous, sig)
				if prior == Breaking && next == Breaking {
					return Breaking
				}
				if next != Compatible {
					class = Unknown
				}
			}
		}
		for _, q := range c.newPublic().producers {
			same, certain := c.sameProducer(p, q)
			if !same {
				continue
			}
			// The selected API can wrap a function that clients can't import.
			direct := !c.unimportable || c.selects(q.receiver())
			if !direct && !c.selectsGeneric() {
				continue
			}
			next := after.supplies(q, current, target, replacement)
			if prior == Breaking && next == Breaking && certain && direct {
				next = c.sameCall(p, q, use, previous, target, replacement)
				if next == Breaking {
					return Breaking
				}
			}
			if next != Compatible {
				class = Unknown
			}
		}
	}
	return class
}

func (c comparison) specializedCall(p *producer, pattern, target *types.Named, current *types.Signature) Compatibility {
	sig := p.Object.(*types.Func).Signature()
	if sig.RecvTypeParams() != nil {
		return Unknown
	}
	left := c.within(c.public())
	var ok bool
	if left.arguments, ok = left.match(pattern, target, p.params); !ok || left.completeArguments(p.params) != Breaking {
		return Unknown
	}
	args, _ := left.callArguments(sig.TypeParams())
	if !acceptsPrefix(sig, args, 0) {
		return Compatible
	}
	instance, err := types.Instantiate(nil, sig, args, true)
	if err != nil || !c.same(instance, current) {
		return Unknown
	}
	return left.usable(p, target, nil, 0)
}

// sameCall requires a single choice of type arguments, not two independently
// valid instantiations. Either result can determine an argument that the other
// leaves open.
func (c comparison) sameCall(p, q *producer, use instancePair, old, current *types.Named, replacement types.Type) Compatibility {
	a, b := append(p.receiverParams(), p.params...), append(q.receiverParams(), q.params...)
	if len(a) != len(b) || len(p.params) != len(q.params) {
		return Unknown
	}
	left, right := c.within(c.public()), c.within(c.newPublic())
	var ok bool
	if left.arguments, ok = left.match(use.old, old, a); !ok {
		return Unknown
	}
	if right.arguments, ok = right.match(use.new, current, b); !ok {
		return Unknown
	}
	reverse := c
	reverse.old, reverse.new = c.new, c.old
	for i, x := range a {
		y := b[i]
		u, v := left.arguments[x], right.arguments[y]
		switch {
		case u != nil && v != nil:
			if !c.same(u, v) {
				return Unknown
			}
		case u != nil:
			if arg, ok := c.counterpart(u); ok {
				right.arguments[y] = arg
			} else {
				return Unknown
			}
		case v != nil:
			if arg, ok := reverse.counterpart(v); ok {
				left.arguments[x] = arg
			} else {
				return Unknown
			}
		}
	}
	if class := left.completeArguments(a); class != Breaking {
		return class
	}
	if class := right.completeArguments(b); class != Breaking {
		return class
	}
	for i, x := range a {
		// Completion may have determined further arguments via constraints.
		u, v := left.arguments[x], right.arguments[b[i]]
		_, openLeft := u.(*types.TypeParam)
		_, openRight := v.(*types.TypeParam)
		if openLeft && openRight {
			continue // Both sides can use the same caller parameter.
		}
		if openLeft || openRight || !c.same(u, v) {
			return Unknown
		}
	}
	if f, ok := p.Object.(*types.Func); ok {
		g := q.Object.(*types.Func)
		args, n := left.callArguments(f.Signature().TypeParams())
		next, m := right.callArguments(g.Signature().TypeParams())
		prefix := min(n, m)
		if !acceptsPrefix(f.Signature(), args, prefix) || !acceptsPrefix(g.Signature(), next, prefix) {
			return Unknown
		}
		if prefix < len(args) && (left.usable(p, old, nil, prefix) != Breaking || right.usable(q, current, replacement, prefix) != Breaking) {
			return Unknown
		}
	}
	return Breaking
}

// callArguments returns a full argument list and the longest prefix that
// callers can write. They can't skip a private argument and name a later one.
func (c comparison) callArguments(params *types.TypeParamList) ([]types.Type, int) {
	args := make([]types.Type, params.Len())
	prefix := 0
	for i := range args {
		args[i] = c.arguments[params.At(i)]
		if i == prefix && !c.private(args[i]) {
			prefix++
		}
	}
	return args, prefix
}

// acceptsPrefix checks whether even the full instantiated function type
// supplies enough context to infer the arguments after the given prefix.
// This catches parameters erased by an empty interface and constraints
// whose unions have no common underlying type.
func acceptsPrefix(sig *types.Signature, args []types.Type, prefix int) bool {
	return prefix == len(args) || inferredUses(sig, args, prefix)&asValue != 0
}

type inference uint8

const (
	asValue inference = 1 << iota
	withArguments
	withoutOptional
)

// A result can help infer a function value, but not a call. Even a parameter
// can stop helping when the caller passes nil or omits a variadic argument.
func inferredUses(sig *types.Signature, args []types.Type, prefix int) inference {
	// Instantiate expects a method of an instance, not the declaration
	// with its receiver parameters still bound.
	if sig.RecvTypeParams() != nil {
		for m := range methodSetOf(sig.Recv().Type()).Methods() {
			fn := m.Obj().(*types.Func)
			if fn.Origin().Signature() == sig {
				sig = fn.Signature()
				break
			}
		}
		if sig.RecvTypeParams() != nil {
			return 0
		}
	}
	instance, err := types.Instantiate(nil, sig, args, true)
	if err != nil {
		return 0
	}
	client := types.NewPackage("client", "client")
	client.Scope().Insert(types.NewFunc(token.NoPos, client, "f", sig))
	param := types.NewVar(token.NoPos, client, "", instance)
	take := types.NewSignatureType(nil, nil, nil, types.NewTuple(param), nil, false)
	client.Scope().Insert(types.NewFunc(token.NoPos, client, "take", take))
	name := "f"
	if prefix > 0 {
		names := make([]string, prefix)
		for i := range names {
			names[i] = fmt.Sprint("t", i)
			client.Scope().Insert(types.NewTypeName(token.NoPos, client, names[i], args[i]))
		}
		name += "[" + strings.Join(names, ",") + "]"
	}
	var uses inference
	check := func(form inference, expr string) {
		if _, err := types.Eval(token.NewFileSet(), client, token.NoPos, expr); err == nil {
			uses |= form
		}
	}
	check(asValue, "take("+name+")")
	var all, required []string
	params := instance.(*types.Signature).Params()
	for i := range params.Len() {
		t := params.At(i).Type()
		v := fmt.Sprint("v", i)
		client.Scope().Insert(types.NewVar(token.NoPos, client, v, t))
		if sig.Variadic() && i == params.Len()-1 {
			all = append(all, v+"...")
			break
		}
		all = append(all, v)
		if types.AssignableTo(types.Typ[types.UntypedNil], t) {
			v = "nil"
		}
		required = append(required, v)
	}
	check(withArguments, name+"("+strings.Join(all, ",")+")")
	if !slices.Equal(all, required) {
		check(withoutOptional, name+"("+strings.Join(required, ",")+")")
	} else if uses&withArguments != 0 {
		uses |= withoutOptional
	}
	return uses
}

// A caller can pass F[U] and F to the same generic helper. Even if every
// occurrence of id[P] becomes int, the second F may stop inferring P.
func lostInference(old, current *types.Signature) bool {
	if old.TypeParams().Len() != current.TypeParams().Len() {
		return false
	}
	args := make([]types.Type, old.TypeParams().Len())
	for i := range args {
		args[i] = callerParameter()
	}
	lost := func() bool {
		for prefix := range args {
			if inferredUses(old, args, prefix)&^inferredUses(current, args, prefix) != 0 {
				return true
			}
		}
		return false
	}
	if lost() {
		return true
	}
	// For F[P any](id[P], P), a caller can pass nil for the second
	// argument when the first fixes P to a pointer.
	for v := range old.Params().Variables() {
		p, ok := types.Unalias(v.Type()).(*types.TypeParam)
		if !ok || p.Index() < 0 || p.Index() >= len(args) || old.TypeParams().At(p.Index()) != p {
			continue
		}
		previous := args[p.Index()]
		args[p.Index()] = types.NewPointer(types.Typ[types.Int])
		if lost() {
			return true
		}
		args[p.Index()] = previous
	}
	return false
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
	for _, pair := range c.uses().methods {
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
	pkg, selected := c.old, c.selectedOld
	if version == c.newPublic() {
		pkg, selected = c.new, c.selectedNew
	}
	public := func() *exposer { return version }
	return comparison{old: pkg, new: pkg, public: public, newPublic: public, selectedOld: selected, selectedNew: selected,
		unimportable: c.unimportable, roots: c.roots}
}

// supplies checks whether clients can obtain target from p through pattern,
// or through any path if pattern is nil. A result can be that instance or lead
// to it, as in *A[int]() or A[int]()[0]. A parameter will do, too:
// func zero[P any](func(P)) (p P) turns it into a value. A nil target stands
// for an unknown instance. A use that also works with the replacement doesn't
// count.
func (c comparison) supplies(p *producer, pattern, target *types.Named, replacement types.Type) Compatibility {
	if !p.found {
		var instances []reachedInstance
		for _, level := range []link{held, possible} {
			c.reach(p.variables, level == held, c.transparent(level), func(t types.Type) bool {
				if named, ok := t.(*types.Named); ok &&
					!slices.ContainsFunc(instances, func(known reachedInstance) bool { return known.Named == named }) {
					instances = append(instances, reachedInstance{named, level == held})
				}
				// Paired uses cover what doesn't depend on type parameters.
				return mentionsTypeParam(t)
			})
		}
		p.instances, p.found = instances, true
	}
	class := Compatible
	for _, instance := range p.instances {
		if pattern != nil && !types.Identical(instance.Named, pattern) {
			continue
		}
		if target == nil {
			return Unknown
		}
		if instance.Obj() != target.Obj() {
			continue
		}
		own := append(p.receiverParams(), p.params...)
		// A method that leads to the instance can have type parameters, too.
		all := appendParameters(slices.Clone(own), instance.Named)
		var ok bool
		if c.arguments, ok = c.match(instance.Named, target, all); !ok {
			continue
		}
		found := c.completeArguments(own)
		if found == Breaking && len(all) == len(own) {
			if fn, ok := p.Object.(*types.Func); ok && c.missingArgument(fn.Signature(), p.params) {
				continue
			}
			found = c.usable(p, target, replacement, -1)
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

type declarationLinks map[types.Object]link

// A connection has to match the entire instance: Open[T](box[T, T])
// doesn't accept a box[id[int], string].
type connection struct {
	pattern *types.Named
	part    genericPart
	level   link
}

// transparent returns a function that reports whether clients can get to a type
// argument of t without selecting it, given at least that link. A function such
// as func use[R any](Box[R]) can infer it.
func (c comparison) transparent(level link) func(*types.Named, int) bool {
	return func(t *types.Named, i int) bool {
		if c.spellable(t) {
			return true
		}
		for _, strength := range c.links(t, i) {
			if strength >= level {
				return true
			}
		}
		return false
	}
}

// spellable reports whether clients can write t with other type arguments.
func (c comparison) spellable(t *types.Named) bool {
	// An alias of a single instance doesn't name the generic declaration.
	// Generic aliases that expose an argument are handled by link.
	if c.hidden(t) {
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
		if !ok || named.TypeArgs().Len() == 0 || !c.hidden(t) {
			return c.hidden(t) && !c.obtainable(t)
		}
		return !slices.ContainsFunc(c.public().producers, func(p *producer) bool {
			return c.supplies(p, nil, named, nil) == Breaking
		}) && !c.obtainable(t)
	})
}

// Keep links by declaration: a new accessor can't preserve a call through
// a removed one, even if both expose exactly the same type argument.
func (c comparison) links(t *types.Named, index int) declarationLinks {
	facts := &c.public().clients
	key := openKey{t, index}
	if known, ok := facts.links[key]; ok {
		return known
	}
	found := declarationLinks{}
	if c.spellable(t) {
		found[t.Obj()] = linked
	}
	for _, use := range c.connections(t.Obj(), index) {
		if use.level <= found[use.part.Object] {
			continue
		}
		level := use.level
		var ok bool
		c.arguments, ok = c.match(use.pattern, t, use.part.params)
		if !ok {
			// The producer may admit a more specific instantiation.
			if mentionsTypeParam(t) {
				found[use.part.Object] = max(found[use.part.Object], possible)
			}
			continue
		}
		class := c.completeArguments(use.part.params)
		if class == Breaking {
			if fn, ok := use.part.Object.(*types.Func); ok {
				sig := fn.Signature()
				args, prefix := c.callArguments(sig.TypeParams())
				if !acceptsPrefix(sig, args, prefix) {
					continue
				}
			} else if slices.ContainsFunc(use.part.params, func(p *types.TypeParam) bool {
				return c.private(c.arguments[p]) && c.private(p.Constraint())
			}) {
				// A helper cannot declare Box[R] if the necessary constraint
				// on R is itself private.
				continue
			}
		}
		switch class {
		case Compatible:
			if !mentionsTypeParam(t) {
				continue
			}
			level = possible
		case Unknown:
			level = possible
		}
		found[use.part.Object] = max(found[use.part.Object], level)
	}
	if facts.links == nil {
		facts.links = map[openKey]declarationLinks{}
	}
	facts.links[key] = found
	return found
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
				return use.part.Object == part.Object && use.level >= level && types.Identical(use.pattern, named)
			}) {
				found = append(found, connection{named, part, level})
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
	*producer
	t types.Type
	// certain is unset if clients need a method that they might not be able to
	// call, and direct is set for one of the variables itself.
	certain, direct bool
}

// link returns how the part connects p with the type argument of generic at
// index. In a function, it takes another use of p to make the connection.
func (part genericPart) link(p *types.TypeParam, generic *types.TypeName, index int, unwritable func(types.Type) bool) link {
	elsewhere := func(skip func(types.Type) bool) bool {
		for v := range part.variables.Variables() {
			if mentionsOutside(v.Type(), p, skip) {
				return true
			}
		}
		return false
	}
	if _, function := part.Object.(*types.Func); !function || elsewhere(unwritable) {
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

// An argument after the writable prefix needs a source of inference.
// If there is one, usable still checks the call with the type checker.
func (c comparison) missingArgument(sig *types.Signature, params []*types.TypeParam) bool {
	_, prefix := c.callArguments(sig.TypeParams())
	return slices.ContainsFunc(params[prefix:], func(p *types.TypeParam) bool {
		isParam := func(t types.Type) bool { return t == p }
		return !mentions(sig, isParam) && !hasExactTerm(p.Constraint()) && !slices.ContainsFunc(params, func(other *types.TypeParam) bool {
			return other != p && mentions(other.Constraint().Underlying(), isParam)
		})
	})
}

// genericParts lists what clients can reach from each generic declaration.
func (c comparison) genericParts() []genericPart {
	facts := &c.public().clients
	if facts.partsKnown {
		return facts.parts
	}
	var parts []genericPart
	follow := func(part genericPart) {
		variables := slices.Collect(part.variables.Variables())
		for _, part.certain = range []bool{true, false} {
			skipped := c.reach(part.variables, part.certain, func(t *types.Named, _ int) bool { return c.spellable(t) }, func(t types.Type) bool {
				if !mentionsTypeParam(t) {
					return false
				}
				part.t = t
				part.direct = slices.ContainsFunc(variables, func(v *types.Var) bool { return types.Unalias(v.Type()) == t })
				parts = append(parts, part)
				return true
			})
			if !skipped {
				return
			}
		}
	}
	// Each instance of a generic type has methods of its own.
	seen := map[string]bool{}
	for _, p := range c.public().producers {
		// Exported names alone don't let a client call an internal
		// dependency's accessor. A method of a supplied receiver can.
		if c.unimportable && !c.selects(p.receiver()) {
			continue
		}
		if fn, ok := p.Object.(*types.Func); ok && fn.Signature().Recv() != nil {
			key := fn.Origin().FullName() + types.TypeString(fn.Type(), nil)
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		follow(genericPart{producer: p})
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
		if !visit(t) {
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
		case *types.Pointer:
			next(u.Elem())
			return // Visiting the element includes pointer methods.
		case interface{ Elem() types.Type }:
			next(u.Elem())
		}
		repeated := named != nil && methods.repeats("", named)
		for method := range types.NewMethodSet(addressable).Methods() {
			fn := method.Obj().(*types.Func)
			if !fn.Exported() || repeated && fn.Signature().TypeParams().Len() > 0 {
				continue
			}
			class := c.instantiable(fn.Signature())
			if class == Breaking || (class == Unknown && !certain) {
				methods.enter(fn)
				next(fn.Signature())
			}
			skipped = skipped || (class == Unknown && certain)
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

// completeArguments first propagates the arguments forced by a use, such
// as E when S is []int in [S ~[]E, E any]. Only then can the caller choose
// the remaining arguments. It returns Breaking for a valid instantiation,
// Compatible for a contradiction, and Unknown if the choice didn't settle it.
func (c comparison) completeArguments(params []*types.TypeParam) Compatibility {
	unsatisfied := Compatible
	for {
		var open []*types.TypeParam
		unresolved, inferred := false, false
		for _, p := range params {
			arg := c.arguments[p]
			if arg == nil {
				open = append(open, p)
				continue
			}
			if constraint, ok := c.counterpart(p.Constraint()); ok {
				if !types.Satisfies(arg, constraint.Underlying().(*types.Interface)) {
					return unsatisfied
				}
				continue
			}
			unresolved = true
			added, possible := c.inferFrom(p.Constraint(), arg, params)
			if !possible {
				return unsatisfied
			}
			inferred = inferred || added
		}
		if inferred {
			continue
		}
		if len(open) == 0 {
			if unresolved {
				return Unknown
			}
			return Breaking
		}
		// Go checks a generic caller even if nobody can instantiate it.
		// U's empty type set is a subset of every constraint's type set:
		// func f[U interface{int; string}]() { F(A[int, U]()) }
		// A caller can also use the same U in a producer and an interface.
		// Check the resulting substitution with types.Satisfies above.
		witness := callerParameter()
		for _, p := range open {
			c.arguments[p] = witness
		}
		unsatisfied = Unknown
	}
}

func callerParameter() *types.TypeParam {
	empty := types.NewInterfaceType(nil, []types.Type{types.Typ[types.Int], types.Typ[types.String]}).Complete()
	return types.NewTypeParam(types.NewTypeName(token.NoPos, nil, "U", nil), empty)
}

// inferFrom adds the type arguments that a known one determines through its
// constraint, such as E in [S ~[]E, E any]. possible is false if arg can't
// satisfy the constraint.
func (c comparison) inferFrom(constraint, arg types.Type, params []*types.TypeParam) (added, possible bool) {
	iface := constraint.Underlying().(*types.Interface)
	// All the methods have to agree on one binding for each parameter.
	inferred := map[*types.TypeParam][]types.Type{}
	for m := range iface.Methods() {
		own, _, _ := types.LookupFieldOrMethod(arg, false, m.Pkg(), m.Name())
		if _, ok := own.(*types.Func); !ok {
			return false, false
		}
		c.bind(m.Type(), own.Type(), params, inferred)
		c.bind(own.Type(), m.Type(), params, inferred)
	}
	for p, args := range inferred {
		if len(args) != 1 {
			return false, false
		}
		if c.arguments[p] == nil {
			c.arguments[p], added = args[0], true
		}
	}
	for element := range iface.EmbeddedTypes() {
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

// hasExactTerm is a necessary, not sufficient, condition for inference from
// a constraint alone. usable leaves the final decision to the type checker.
func hasExactTerm(t types.Type) bool {
	switch t := t.Underlying().(type) {
	case *types.Union:
		for term := range t.Terms() {
			if !term.Tilde() && hasExactTerm(term.Type()) {
				return true
			}
		}
	case *types.Interface:
		for element := range t.EmbeddedTypes() {
			if hasExactTerm(element) {
				return true
			}
		}
	default:
		return true
	}
	return false
}

// usable asks the type checker whether clients can use p with the chosen type
// arguments: Breaking if so, Compatible if not and Unknown if we can't tell.
// They can't write a private one, but Go may infer it, either from the values
// they pass or, as in use(A, F), from a function that takes target. In that
// case, Go may infer another argument if F takes the replacement. A negative
// prefix tries every writable prefix; otherwise check exactly that many.
func (c comparison) usable(p *producer, target, replacement types.Type, prefix int) Compatibility {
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
	if prefix >= 0 {
		if prefix >= len(prefixes) {
			return Unknown
		}
		prefixes = prefixes[prefix : prefix+1]
	}
	if len(explicit) == len(args) && (prefix < 0 || prefix == len(args)) {
		// They need no values for func call[P, R any](func(P) R) R.
		return breakingIf(compiles("%s", prefixes[len(prefixes)-1]))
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
				class = c.supplies(p, nil, named, nil)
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
		if _, ok := t.(*types.TypeParam); ok {
			return t // A parameter of the generic caller.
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
		return c.hidden(t) && !slices.ContainsFunc(c.supplied(), func(s types.Type) bool { return types.Identical(s, t) })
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
func (c comparison) private(t types.Type) bool { return mentionsExcept(t, c.spelled, c.hidden) }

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

type aliasLookup struct {
	target types.Type
	outer  *aliasLookup
	cyclic bool
}

// spelled reports whether an exported alias, such as Public[int], lets clients
// write t although it or a type that it is written with is hidden.
func (c comparison) spelled(t types.Type) bool {
	facts := &c.public().clients
	if known, ok := facts.spellings[t]; ok {
		return known
	}
	if !mentions(t, c.hidden) {
		return false
	}
	// A constraint can infer the original type as an argument. A failed
	// lookup inside this cycle may succeed once the outer lookup finishes.
	for q := c.spelling; q != nil; q = q.outer {
		if types.Identical(q.target, t) {
			for inner := c.spelling; inner != q; inner = inner.outer {
				inner.cyclic = true
			}
			return false
		}
	}
	c.spelling = &aliasLookup{target: t, outer: c.spelling}
	c.abstract = nil
	packages := []*types.Package{c.new}
	if named, ok := t.(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg() != c.new {
		packages = append(packages, named.Obj().Pkg())
	}
	found := slices.ContainsFunc(packages, func(pkg *types.Package) bool {
		return slices.ContainsFunc(c.exportedAliases(pkg), func(object *types.TypeName) bool {
			return c.aliasSpells(object, t)
		})
	})
	if found || !c.spelling.cyclic {
		if facts.spellings == nil {
			facts.spellings = map[types.Type]bool{}
		}
		facts.spellings[t] = found
	}
	return found
}

func (c comparison) aliasSpells(alias *types.TypeName, t types.Type) bool {
	params := declarationParameters(alias.Type())
	if len(params) == 0 {
		return types.Identical(alias.Type(), t)
	}
	pattern := types.Unalias(alias.Type())
	if _, ok := pattern.(*types.TypeParam); ok || mentionsTypeParam(t) {
		return false
	}
	var ok bool
	if c.arguments, ok = c.match(pattern, t, params); !ok {
		return false
	}
	if c.completeArguments(params) != Breaking {
		return false
	}
	// Go requires every alias argument explicitly, including those that
	// completion deduced from another argument's constraint.
	return !slices.ContainsFunc(params, func(p *types.TypeParam) bool { return c.private(c.arguments[p]) })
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
