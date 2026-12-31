package compat

import (
	"go/types"
	"reflect"
	"slices"
)

// A producer pairs the uses of one declaration that survive in both versions.
// The zero declaration represents uses that need no instantiation.
type producer struct {
	before, after producerSide
	uses          []producerUse
}

type producerUse struct {
	before, after types.Type
	// A caller can use a public alias pattern to infer a component.
	// Its constraints may depend on arguments not yet chosen.
	via *aliasBinding
}

type aliasBinding struct {
	source producerUse
	alias  *producer
	x, y   []types.Type
	index  int
}

// A method has two sets of arguments: those needed to reach its receiver
// and those of the method itself. Their parameter indexes can overlap.
type producerSide struct {
	relationSide
	parent *producerSide
}

func substitutions(params []*types.TypeParam, args []types.Type) map[*types.TypeParam]types.Type {
	bound := make(map[*types.TypeParam]types.Type, len(args))
	for i, arg := range args {
		bound[params[i]] = arg
	}
	return bound
}

func (d producerSide) method(fn *types.Func) producerSide {
	sig := fn.Signature()
	params := slices.AppendSeq(slices.Clone(d.params), sig.TypeParams().TypeParams())
	return producerSide{relationSide{fn, sig, params}, &d}
}

func (d producerSide) symbolic() types.Type {
	if sig, ok := d.origin.(*types.Signature); ok {
		return types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())
	}
	return d.relationSide.symbolic()
}

func (d producerSide) instance(args []types.Type) types.Type {
	if d.parent == nil || len(d.parent.params) == 0 {
		return d.instantiate(args, true)
	}
	n := len(d.parent.params)
	if d.parent.instance(args[:n]) == nil {
		return nil
	}
	// Look up the method on the concrete receiver so that constraints such
	// as Get[U ~[]T] are checked with the chosen receiver argument T.
	fn := d.object.(*types.Func)
	sub := comparison{old: fn.Pkg(), new: fn.Pkg(), arguments: substitutions(d.parent.params, args[:n])}
	recv, ok := sub.counterpart(fn.Signature().Recv().Type())
	if !ok {
		return nil
	}
	member, _, _ := types.LookupFieldOrMethod(recv, true, fn.Pkg(), fn.Name())
	method, ok := member.(*types.Func)
	if !ok {
		return nil
	}
	return relationSide{method, method.Type(), d.params[n:]}.instantiate(args[n:], true)
}

// Collect the pairs lazily once per comparison. Ordinary declarations can
// supply arguments to generic ones, even outside a file selection.
func (c comparison) producerUses() []producer {
	var aliases, generic []producer
	var roots [][2]types.Type
	for _, name := range c.old.Scope().Names() {
		a, b := c.old.Scope().Lookup(name), c.new.Scope().Lookup(name)
		if !a.Exported() || b == nil {
			continue
		}
		x, y := a.Type(), b.Type()
		prev, oldType := a.(*types.TypeName)
		next, newType := b.(*types.TypeName)
		if oldType != newType {
			continue
		}
		if oldType {
			// Unlike functions, types require all arguments explicitly.
			if typeParameters(x).Len() != typeParameters(y).Len() {
				continue
			}
			if typeParameters(x).Len() > 0 {
				p := producer{
					before: producerSide{relationSide: relationSide{a, x, declarationParameters(x)}},
					after:  producerSide{relationSide: relationSide{b, y, declarationParameters(y)}},
				}
				generic = append(generic, p)
				if prev.IsAlias() || next.IsAlias() {
					aliases = append(aliases, p)
				}
				continue
			}
		}
		roots = append(roots, [2]types.Type{x, y})
	}

	// Stop recursive method chains, but don't let a method reached through
	// A[T ~string] rule out the same method reached through B[T any].
	seen := map[[3]*types.Signature]bool{}
	var walk func(*producer, *aliasBinding) func(types.Type, types.Type)
	walk = func(p *producer, via *aliasBinding) func(types.Type, types.Type) {
		method := func(a, b *types.Func) {
			if p.before.parent != nil {
				parent := p.before.object.(*types.Func).Origin().Signature()
				key := [3]*types.Signature{parent, methodSignature(a), methodSignature(b)}
				if seen[key] {
					return
				}
				seen[key] = true
			}
			generic = append(generic, producer{before: p.before.method(a), after: p.after.method(b)})
		}
		var match func(types.Type, types.Type)
		match = matchUses(c.old, c.new, method, func(a, b types.Type) bool {
			x, oldFunc := a.(*types.Signature)
			y, newFunc := b.(*types.Signature)
			if oldFunc && newFunc && x.TypeParams().Len()+y.TypeParams().Len() > 0 {
				generic = append(generic, producer{
					before: producerSide{relationSide: relationSide{origin: x, params: slices.Collect(x.TypeParams().TypeParams())}},
					after:  producerSide{relationSide: relationSide{origin: y, params: slices.Collect(y.TypeParams().TypeParams())}},
				})
				return false
			}
			if reflect.TypeOf(a) != reflect.TypeOf(b) {
				// Keep matching components, not the union of the types on
				// either side: [1]S and []S have the same indexed selectors.
				matchShapes(a, b, match)
				return false
			}
			use := producerUse{a, b, via}
			p.uses = append(p.uses, use)
			if oldFunc {
				// A constraint on the whole function value can accept both
				// result orders, e.g. ~func()(T, int) | ~func()(int, T).
				c.matchMoved(x.Results(), y.Results(), match)
				c.matchMoved(x.Params(), y.Params(), match)
			}
			if n, ok := a.(*types.Named); ok {
				m := b.(*types.Named)
				if n.Obj().Exported() && n.Obj().Name() == m.Obj().Name() && c.samePackage(n.Obj().Pkg(), m.Obj().Pkg()) {
					for i := range min(n.TypeArgs().Len(), m.TypeArgs().Len()) {
						match(n.TypeArgs().At(i), m.TypeArgs().At(i))
					}
					// A client declaration "type D api.T" drops T's methods,
					// which can otherwise hide promoted fields.
					if n.Obj().Pkg() == c.old && m.Obj().Pkg() == c.new {
						match(n.Underlying(), m.Underlying())
					}
				}
			}
			// A public alias can reveal a private wrapper's argument, or
			// even the type of a field the caller cannot select directly.
			for step := via; step != nil; step = step.source.via {
				if step.source.before == a && step.source.after == b {
					return true
				}
			}
			for i := range aliases {
				alias := &aliases[i]
				if reflect.TypeOf(types.Unalias(alias.before.origin)) == reflect.TypeOf(a) &&
					reflect.TypeOf(types.Unalias(alias.after.origin)) == reflect.TypeOf(b) {
					c.inferArguments(alias, use, func(binding *aliasBinding) {
						// Each path has different constraints. A restricted alias
						// must not mark a later direct use as already visited.
						walk(p, binding)(binding.x[binding.index], binding.y[binding.index])
					})
				}
			}
			return true
		})
		return match
	}
	var concrete producer
	match := walk(&concrete, nil)
	for _, pair := range roots {
		match(pair[0], pair[1])
	}
	all := []producer{concrete}
	for i := 0; i < len(generic); i++ {
		p := generic[i]
		walk(&p, nil)(p.before.symbolic(), p.after.symbolic())
		all = append(all, p)
	}
	return all
}

func (c comparison) matchMoved(old, current *types.Tuple, match func(types.Type, types.Type)) {
	if old.Len() == 0 || current.Len() == 0 || max(old.Len(), current.Len()) < 2 {
		return
	}
	for i := range old.Len() {
		t := old.At(i).Type()
		if i < current.Len() && c.same(t, current.At(i).Type()) {
			continue
		}
		for j := range current.Len() {
			if i != j && c.same(t, current.At(j).Type()) {
				match(t, current.At(j).Type())
			}
		}
	}
}

// An indexing expression can survive a change from array to slice. A generic
// helper can also relate T to *T, even though the types differ in shape.
func matchShapes(a, b types.Type, match func(types.Type, types.Type)) {
	type container interface{ Elem() types.Type }
	x, left := a.(container)
	y, right := b.(container)
	if left && right {
		match(x.Elem(), y.Elem())
	} else if left {
		match(x.Elem(), b)
	} else if right {
		match(a, y.Elem())
	} else if n, ok := a.(*types.Named); ok {
		match(n.Underlying(), b)
	} else if n, ok := b.(*types.Named); ok {
		match(a, n.Underlying())
	}
}

// A caller can infer T from a value of private type wrap[T] if an exported
// alias spells that pattern. An alias that ignores T reveals nothing about it.
func (c comparison) inferArguments(p *producer, use producerUse, match func(*aliasBinding)) {
	left, ok := p.before.bindings(c.old, p.before.origin, use.before)
	if !ok || len(left) == 0 {
		return
	}
	right, ok := p.after.bindings(c.new, p.after.origin, use.after)
	if !ok || len(right) == 0 {
		return
	}
	choices := make([][][2]types.Type, len(p.before.params))
	for i, param := range p.before.params {
		x, y := left[param], right[p.after.params[i]]
		if x != nil && y != nil {
			choices[i] = [][2]types.Type{{x, y}}
		} else if x == nil && y == nil {
			// An unused argument can be written explicitly in the alias
			// pattern, but is not itself an inference source.
			choices[i] = c.producerCandidates(param, p.after.params[i], nil, true)
		}
	}
	for x, y := range combinations(choices) {
		if (!mentionsTypeParam(use.before) && p.before.instance(x) == nil) ||
			(!mentionsTypeParam(use.after) && p.after.instance(y) == nil) {
			continue
		}
		for i, param := range p.before.params {
			if left[param] != nil {
				match(&aliasBinding{use, p, x, y, i})
			}
		}
		return
	}
}

func (u producerUse) checkAliases(left, right map[*types.TypeParam]types.Type) availability {
	check := func(alias producerSide, bound map[*types.TypeParam]types.Type, pattern []types.Type) availability {
		sub := comparison{old: alias.object.Pkg(), new: alias.object.Pkg(), arguments: bound}
		actual := make([]types.Type, len(pattern))
		for i, t := range pattern {
			arg, ok := sub.counterpart(t)
			if !ok {
				return undetermined
			}
			actual[i] = arg
		}
		if alias.instance(actual) == nil {
			return unavailable
		}
		return available
	}
	result := available
	for step := u.via; step != nil; step = step.source.via {
		result = min(result, check(step.alias.before, left, step.x), check(step.alias.after, right, step.y))
	}
	return result
}

// replacedInstance classifies the replacement of a generic instance by a
// basic type. Clients must have a surviving use of the original instance.
func (c comparison) replacedInstance(old *types.Named) Compatibility {
	c.missed = nil
	if old.Obj().Exported() {
		return Breaking
	}
	c.clientTypes = true
	s := producerSearch{comparison: c}
	result := unavailable
	if mentionsTypeParam(old) {
		result = s.openInstance(old)
	} else if current, ok := c.counterpart(old); ok {
		result = s.supplies(old, current)
	}
	switch result {
	case available:
		return Breaking
	case unavailable:
		return Compatible
	default:
		return Unknown
	}
}

// All arguments of a call are required (min), but one successful call
// suffices to demonstrate a break (max).
type availability int

const (
	unavailable availability = iota
	undetermined
	available
)

type producerSearch struct {
	comparison
	// An argument cannot be inferred solely from a producer that needs it.
	active []types.Type
	// An explicit argument needs a spelling, not just a value elsewhere.
	explicit bool
	// A call cannot supply its own input.
	calling types.Type
}

// F[T](id[T]) can accept B() id[int] and A[X,Y]() id[Y]. The indexes of
// T and Y in their declarations say nothing about whether their constraints
// overlap. Try a concrete instance common to the consumer and a surviving use.
func (s producerSearch) openInstance(old *types.Named) availability {
	params := parametersIn(old)
	if s.consumer != nil {
		params = slices.Collect(s.consumer.TypeParams().TypeParams())
	}
	result := unavailable
	for _, p := range s.producers() {
		for _, use := range p.uses {
			a, ok := use.before.(*types.Named)
			b, named := use.after.(*types.Named)
			if !ok || !named || a.Origin() != old.Origin() || b.Obj().Pkg() != s.new || b.Obj().Name() != old.Obj().Name() {
				continue
			}
			if s.consumer != nil && s.consumer.RecvTypeParams().Len() != 0 {
				// A method on an open receiver cannot be instantiated alone.
				return undetermined
			}
			choices, exhaustive := s.consumerArguments(old, a, params)
			if !exhaustive {
				result = undetermined
			}
			if len(choices) == 0 {
				continue
			}
			for args := range combinations(choices) {
				if s.consumer != nil {
					if _, err := types.Instantiate(nil, s.consumer, args, true); err != nil {
						continue
					}
				}
				sub := comparison{old: s.old, new: s.old, arguments: substitutions(params, args)}
				target, ok := sub.counterpart(old)
				if !ok {
					continue
				}
				current, ok := s.counterpart(target)
				if !ok {
					continue
				}
				result = max(result, s.supply(p, use, target, current))
				if result == available {
					return result
				}
			}
		}
	}
	return result
}

func parametersIn(t types.Type) []*types.TypeParam {
	var params []*types.TypeParam
	mentions(t, func(p *types.TypeParam) bool {
		if !slices.Contains(params, p) {
			params = append(params, p)
		}
		return false
	})
	return params
}

// consumerArguments returns choices for the consumer's parameters and
// whether they exhaust the possibilities. A disjoint pair needs no guesses.
func (s producerSearch) consumerArguments(old, source *types.Named, params []*types.TypeParam) ([][][2]types.Type, bool) {
	for i := range old.TypeArgs().Len() {
		a, b := types.Unalias(old.TypeArgs().At(i)), types.Unalias(source.TypeArgs().At(i))
		_, left := a.(*types.TypeParam)
		_, right := b.(*types.TypeParam)
		if !left && !right && reflect.TypeOf(a) != reflect.TypeOf(b) {
			return nil, true
		}
	}
	inferred := map[*types.TypeParam][]types.Type{}
	s.bind(old, source, params, inferred)
	samples := map[*types.TypeParam][]types.Type{}
	sourceParams := parametersIn(source)
	if len(sourceParams) == 0 {
		if _, ok := (relationSide{params: params}).bindings(s.old, old, source); !ok {
			return nil, true
		}
	} else {
		// In id[T] versus id[[]X], a candidate for X gives a candidate
		// for T, not the other way round. Try the reverse direction too.
		for args := range s.combinations(sourceParams, nil) {
			sub := comparison{old: s.old, new: s.old, arguments: substitutions(sourceParams, args)}
			if instance, ok := sub.counterpart(source); ok {
				s.bind(old, instance, params, samples)
			}
		}
	}
	choices := make([][][2]types.Type, len(params))
	exhaustive, count := true, 1
	for i, p := range params {
		set := s.typeSet(p.Constraint())
		comparable := types.Comparable(p)
		if mentionsTypeParam(p.Constraint()) {
			if s.consumer == nil {
				return nil, false
			}
			set = termSet{all: true} // Validated on the instantiated signature.
		}
		for _, t := range inferred[p] {
			if q, ok := t.(*types.TypeParam); ok {
				if !mentionsTypeParam(q.Constraint()) {
					set = s.intersect(set, s.typeSet(q.Constraint()))
					comparable = comparable || types.Comparable(q)
				}
			} else if !mentionsTypeParam(t) {
				set = s.intersect(set, termSet{terms: []term{{typ: t}}})
			} else if !set.all {
				set.terms = slices.DeleteFunc(set.terms, func(item term) bool {
					return reflect.TypeOf(item.typ.Underlying()) != reflect.TypeOf(t.Underlying())
				})
			}
		}
		if comparable && !set.all {
			set.terms = slices.DeleteFunc(set.terms, func(t term) bool { return !types.Comparable(t.typ) })
		}
		if !set.all && len(set.terms) == 0 {
			return nil, true
		}
		var hints []types.Type
		for _, term := range set.terms {
			hints = append(hints, term.typ)
			exhaustive = exhaustive && !term.tilde
		}
		exhaustive = exhaustive && !set.all && len(hints) <= maxArgumentCandidates
		choices[i] = s.argumentCandidates(p, append(hints, samples[p]...), func(t, _ types.Type) bool {
			return accepts(p, t) && (set.all || slices.ContainsFunc(set.terms, func(bound term) bool {
				return s.termSubset(term{typ: t}, bound)
			}))
		})
		if exhaustive {
			count *= len(choices[i])
			exhaustive = count <= maxWitnessCombinations
		}
	}
	return choices, exhaustive
}

func (s producerSearch) supplies(old, current types.Type) availability {
	if slices.ContainsFunc(s.active, func(t types.Type) bool { return types.Identical(t, old) }) {
		return unavailable
	}
	result := unavailable
	for _, p := range s.producers() {
		for _, use := range p.uses {
			result = max(result, s.supply(p, use, old, current))
			if result == available {
				return available
			}
		}
	}
	return result
}

func (s producerSearch) supply(p producer, use producerUse, old, current types.Type) availability {
	if reflect.TypeOf(use.before) != reflect.TypeOf(old) || reflect.TypeOf(use.after) != reflect.TypeOf(current) {
		return unavailable
	}
	if p.before.origin == nil {
		if types.Identical(use.before, old) && types.Identical(use.after, current) {
			return available
		}
		return unavailable
	}
	if p.before.origin == s.calling {
		return unavailable
	}
	s.active = append(s.active, old)
	return s.instantiate(p, use, old, current)
}

// Match the complete component, not just the parts that bind an argument.
// For example id[struct{X T; Y string}] binds T to int even if Y was bool.
func (side relationSide) bindings(pkg *types.Package, pattern, target types.Type) (map[*types.TypeParam]types.Type, bool) {
	pattern = types.Unalias(pattern)
	if n, ok := pattern.(*types.Named); ok {
		m, ok := target.(*types.Named)
		if !ok || n.Origin() != m.Origin() {
			return nil, false
		}
	}
	inferred := map[*types.TypeParam][]types.Type{}
	c := comparison{old: pkg, new: pkg, arguments: map[*types.TypeParam]types.Type{}}
	c.bind(pattern, target, side.params, inferred)
	for p, args := range inferred {
		if len(args) != 1 {
			return nil, false
		}
		c.arguments[p] = args[0]
	}
	instance, ok := c.counterpart(pattern)
	return c.arguments, ok && types.Identical(instance, target)
}

func (s producerSearch) instantiate(p producer, use producerUse, old, current types.Type) availability {
	left, ok := p.before.bindings(s.old, use.before, old)
	if !ok {
		return unavailable
	}
	right, ok := p.after.bindings(s.new, use.after, current)
	if !ok {
		return unavailable
	}
	aliases := use.checkAliases(left, right)
	if aliases == unavailable {
		return unavailable
	}
	// Arguments on the receiver and the method belong to separate lists.
	// Never pair the end of one with the beginning of the other.
	if p.before.parent != nil && len(p.before.parent.params) != len(p.after.parent.params) {
		return undetermined
	}
	// The same explicit prefix must be usable on both sides. A longer
	// function signature can infer a suffix from the ordinary arguments.
	common := min(len(p.before.params), len(p.after.params))
	candidates := make([][][2]types.Type, common)
	written := 0
	open := false
	context := len(s.active) == 1 && use.inSignature(p)
	for i, param := range p.before.params[:common] {
		a, b := left[param], right[p.after.params[i]]
		if !context || (p.before.parent != nil && i < len(p.before.parent.params)) ||
			(a == nil && !inPattern(p.before.origin, param)) || (b == nil && !inPattern(p.after.origin, p.after.params[i])) {
			written = i + 1
		}
		if a == nil && b != nil {
			a, ok = s.reverse().counterpart(b)
			if !ok {
				return unavailable
			}
			left[param] = a
		}
		if a != nil {
			next, ok := s.counterpart(a)
			if !ok || (b != nil && !types.Identical(next, b)) {
				return unavailable
			}
			if !accepts(param, a) || !accepts(p.after.params[i], next) {
				return unavailable
			}
			candidates[i] = [][2]types.Type{{a, next}}
			continue
		}
		open = true
		set := s.typeSet(param.Constraint())
		if emptyConstraint(set, param) || emptyConstraint(s.typeSet(p.after.params[i].Constraint()), p.after.params[i]) {
			return unavailable
		}
		var choices []types.Type
		sub := comparison{old: s.old, new: s.old, arguments: left}
		for _, term := range set.terms {
			if t, ok := sub.counterpart(term.typ); ok {
				choices = append(choices, t)
			}
		}
		candidates[i] = s.producerCandidates(param, p.after.params[i], choices, false)
	}
	known := available
	for _, param := range p.before.params[:written] {
		if arg := left[param]; arg != nil {
			known = min(known, s.argument(arg))
		}
	}
	if known == unavailable {
		return unavailable
	}
	possible := undetermined
	for args, next := range combinations(candidates) {
		a, b := p.before, p.after
		if len(a.params) != len(b.params) {
			if len(a.params) > common {
				args = s.reverse().inferSuffix(a, args, b.instance(next), left)
			} else {
				next = s.inferSuffix(b, next, a.instance(args), right)
			}
			if args == nil || next == nil {
				continue
			}
		}
		before, after := a.instance(args), b.instance(next)
		if before == nil || after == nil {
			continue
		}
		if aliases == undetermined && use.checkAliases(substitutions(a.params, args), substitutions(b.params, next)) != available {
			continue
		}
		usable := available
		for i, param := range a.params[:common] {
			if left[param] != nil || s.nameable(args[i]) {
				continue
			}
			access := s.inferInput(p, i, before, after, args, next)
			if i >= written {
				access = max(access, s.argument(args[i]))
			}
			if access == unavailable && s.cannotName(param) {
				possible = unavailable
			}
			usable = min(usable, access)
		}
		if usable == available {
			return known
		}
	}
	if open {
		// A bounded search cannot prove that no client type satisfies a
		// method constraint or a constraint involving another argument.
		return possible
	}
	return unavailable
}

// A caller can pass A and F to a generic helper that infers a common type
// from their signatures. It cannot infer that type by selecting A().V.
func (u producerUse) inSignature(p producer) bool {
	a, oldFunc := p.before.origin.(*types.Signature)
	b, newFunc := p.after.origin.(*types.Signature)
	if !oldFunc || !newFunc {
		return false
	}
	for u.via != nil {
		step := u.via
		if !inPattern(step.x[step.index], u.before) || !inPattern(step.y[step.index], u.after) {
			return false
		}
		u = step.source
	}
	return inPattern(a, u.before) && inPattern(b, u.after)
}

func inPattern(t, target types.Type) bool {
	t = types.Unalias(t)
	if types.Identical(t, target) {
		return true
	}
	switch t := t.(type) {
	case *types.Signature:
		return inPattern(t.Params(), target) || inPattern(t.Results(), target)
	case *types.Tuple:
		for v := range t.Variables() {
			if inPattern(v.Type(), target) {
				return true
			}
		}
	case *types.Named:
		if t.Obj().Exported() {
			for arg := range t.TypeArgs().Types() {
				if inPattern(arg, target) {
					return true
				}
			}
		}
	case *types.Struct:
		found := false
		for f := range t.Fields() {
			if !f.Exported() {
				return false
			}
			found = found || inPattern(f.Type(), target)
		}
		return found
	case *types.Map:
		return inPattern(t.Key(), target) || inPattern(t.Elem(), target)
	case interface{ Elem() types.Type }:
		return inPattern(t.Elem(), target)
	}
	return false
}

func accepts(p *types.TypeParam, arg types.Type) bool {
	constraint := p.Constraint()
	return mentionsTypeParam(constraint) || types.Satisfies(arg, constraint.Underlying().(*types.Interface))
}

func (c comparison) producerCandidates(p, q *types.TypeParam, hints []types.Type, explicit bool) [][2]types.Type {
	accept := func(a, b types.Type) bool {
		return accepts(p, a) && accepts(q, b) && (!explicit || c.nameable(a))
	}
	choices := c.argumentCandidates(p, hints, accept)
	if len(choices) != 0 || p.Constraint().Underlying().(*types.Interface).NumMethods() == 0 {
		return choices
	}
	// An exported generic type or alias may be the only spelling of a
	// type with a required method. Try its own bounded set of arguments.
	for _, name := range c.old.Scope().Names() {
		obj, ok := c.old.Scope().Lookup(name).(*types.TypeName)
		if !ok || !obj.Exported() || typeParameters(obj.Type()).Len() == 0 {
			continue
		}
		decl := relationSide{obj, obj.Type(), declarationParameters(obj.Type())}
		for args := range c.combinations(decl.params, nil) {
			t := decl.instantiate(args, true)
			if t != nil && accepts(p, t) {
				if mapped, ok := c.counterpart(t); ok && accept(t, mapped) {
					choices = append(choices, [2]types.Type{t, mapped})
					if len(choices) == maxArgumentCandidates {
						return choices
					}
				}
			}
		}
	}
	return choices
}

func emptyConstraint(set termSet, param *types.TypeParam) bool {
	return !set.all && len(set.terms) == 0 && !mentionsTypeParam(param.Constraint())
}

func (s producerSearch) reverse() comparison {
	return comparison{old: s.new, new: s.old, modules: s.modules, clientTypes: true}
}

// A value of an unnameable type elsewhere in the API doesn't let a caller
// write A[int, hidden](). For A[int](x), check the actual input that would
// determine the missing argument, including any wrapper around it.
func (s producerSearch) inferInput(p producer, i int, before, after types.Type, args, next []types.Type) availability {
	a, b := p.before, p.after
	x, y := a.params[i], b.params[i]
	if s.exactType(x.Constraint()) && s.exactType(y.Constraint()) {
		return available
	}
	if a.parent != nil && i < len(a.parent.params) {
		if b.parent == nil || i >= len(b.parent.params) {
			return undetermined
		}
		parent := producer{before: *a.parent, after: *b.parent}
		args, next = args[:len(a.parent.params)], next[:len(b.parent.params)]
		return s.inferInput(parent, i, a.parent.instance(args), b.parent.instance(next), args, next)
	}
	left, ok := a.origin.(*types.Signature)
	right, paired := b.origin.(*types.Signature)
	if !ok || !paired {
		return unavailable
	}
	inferred := func(t types.Type, param *types.TypeParam) bool {
		isParam := func(q *types.TypeParam) bool { return q == param }
		if types.Unalias(t) == param {
			return true
		}
		if types.IsInterface(t) {
			for m := range t.Underlying().(*types.Interface).Methods() {
				if mentions(m.Type(), isParam) {
					return true
				}
			}
			return false
		}
		return mentions(t, isParam)
	}
	s.calling = a.origin
	result := unavailable
	for j := range min(left.Params().Len(), right.Params().Len()) {
		if inferred(left.Params().At(j).Type(), x) && inferred(right.Params().At(j).Type(), y) {
			input := before.(*types.Signature).Params().At(j).Type()
			if t, ok := s.counterpart(input); ok && types.Identical(t, after.(*types.Signature).Params().At(j).Type()) {
				result = max(result, s.argument(input))
			}
		}
	}
	return result
}

// Only this package can declare its private method on a basic type.
// With no exported spelling for such a type, further guesses cannot help.
func (c comparison) cannotName(p *types.TypeParam) bool {
	set := c.typeSet(p.Constraint())
	if set.all || mentionsTypeParam(p.Constraint()) {
		return false
	}
	iface := p.Constraint().Underlying().(*types.Interface)
	seal := unexportedMethod(iface)
	if seal == nil || seal.Pkg() != c.old {
		return false
	}
	for _, term := range set.terms {
		if _, basic := term.typ.Underlying().(*types.Basic); !basic {
			return false
		}
	}
	for _, name := range c.old.Scope().Names() {
		obj, ok := c.old.Scope().Lookup(name).(*types.TypeName)
		if !ok || !obj.Exported() {
			continue
		}
		side := relationSide{obj, obj.Type(), declarationParameters(obj.Type())}
		t := side.symbolic()
		if types.Satisfies(t, iface) && (mentionsTypeParam(t) || c.nameable(t)) {
			return false
		}
	}
	return true
}

func (c comparison) inferSuffix(longer producerSide, prefix []types.Type, shorter types.Type, required map[*types.TypeParam]types.Type) []types.Type {
	sig, ok := shorter.(*types.Signature)
	if !ok {
		return nil
	}
	pattern := longer.origin.(*types.Signature)
	if sig.Params().Len() != pattern.Params().Len() || sig.Variadic() != pattern.Variadic() {
		return nil
	}
	inferred := map[*types.TypeParam][]types.Type{}
	for i := range sig.Params().Len() {
		arg, ok := c.counterpart(sig.Params().At(i).Type())
		if !ok {
			return nil
		}
		c.bind(pattern.Params().At(i).Type(), arg, longer.params, inferred)
	}
	// Unlike a call, a use as a function value can infer from results.
	// Require the entire instantiated signature to fit that context.
	var contextual *types.Signature
	for _, p := range longer.params[len(prefix):] {
		if len(inferred[p]) == 0 && c.exactType(p.Constraint()) {
			// Go can also infer a suffix from a single non-tilde term.
			sub := comparison{old: c.new, new: c.new, arguments: substitutions(longer.params, prefix)}
			if arg, ok := sub.counterpart(c.typeSet(p.Constraint()).terms[0].typ); ok {
				inferred[p] = []types.Type{arg}
			}
		}
		if len(inferred[p]) == 0 && contextual == nil {
			var ok bool
			contextual, ok = c.counterpartSignature(sig)
			if !ok {
				return nil
			}
			c.bind(pattern, contextual, longer.params, inferred)
		}
		if len(inferred[p]) != 1 || (required[p] != nil && !types.Identical(inferred[p][0], required[p])) {
			return nil
		}
		prefix = append(prefix, inferred[p][0])
	}
	if contextual != nil {
		instance := longer.instance(prefix)
		if instance == nil || !types.Identical(instance, contextual) {
			return nil
		}
	}
	return prefix
}

func (c comparison) nameable(t types.Type) bool {
	return (producerSearch{comparison: c, explicit: true}).argument(t) == available
}

// argument checks whether a witness can use t. Clients can use an otherwise
// unnameable type as a whole through an exported alias or a generic helper
// that infers it from another API use.
func (s producerSearch) argument(t types.Type) availability {
	t = types.Unalias(t)
	parts := available
	require := func(part types.Type) {
		if parts != unavailable {
			parts = min(parts, s.argument(part))
		}
	}
	switch x := t.(type) {
	case *types.Basic:
		return available
	case *types.Named:
		if x.Obj().Pkg() != nil && !x.Obj().Exported() {
			parts = unavailable
		}
		for arg := range x.TypeArgs().Types() {
			require(arg)
		}
	case *types.Struct:
		for f := range x.Fields() {
			if !f.Exported() {
				parts = unavailable
				break
			}
			require(f.Type())
		}
	case *types.Interface:
		for m := range x.ExplicitMethods() {
			if !m.Exported() {
				parts = unavailable
				break
			}
			require(m.Type())
		}
		for embedded := range x.EmbeddedTypes() {
			require(embedded)
		}
	case *types.Signature:
		for v := range x.Params().Variables() {
			require(v.Type())
		}
		for v := range x.Results().Variables() {
			require(v.Type())
		}
	case *types.Map:
		require(x.Key())
		require(x.Elem())
	case interface{ Elem() types.Type }:
		require(x.Elem())
	default:
		return unavailable
	}
	if parts == available {
		return available
	}
	if current, ok := s.counterpart(t); ok {
		if s.explicit {
			if s.namedByAlias(t, current) {
				return available
			}
			return parts
		}
		return max(parts, s.supplies(t, current))
	}
	return parts
}

func (s producerSearch) namedByAlias(old, current types.Type) bool {
	if slices.ContainsFunc(s.active, func(t types.Type) bool { return types.Identical(t, old) }) {
		return false
	}
	s.active = append(s.active, old)
	for _, name := range s.old.Scope().Names() {
		a, ok := s.old.Scope().Lookup(name).(*types.TypeName)
		if !ok || !a.Exported() || !a.IsAlias() {
			continue
		}
		b, ok := s.new.Scope().Lookup(name).(*types.TypeName)
		if !ok || typeParameters(a.Type()).Len() != typeParameters(b.Type()).Len() {
			continue
		}
		left := relationSide{a, a.Type(), declarationParameters(a.Type())}
		right := relationSide{b, b.Type(), declarationParameters(b.Type())}
		inferred := map[*types.TypeParam][]types.Type{}
		s.bind(a.Type(), old, left.params, inferred)
		for x, y := range s.combinations(left.params, inferred) {
			if types.Identical(left.instantiate(x, true), old) && types.Identical(right.instantiate(y, true), current) &&
				!slices.ContainsFunc(x, func(t types.Type) bool { return s.argument(t) != available }) {
				return true
			}
		}
	}
	return false
}
