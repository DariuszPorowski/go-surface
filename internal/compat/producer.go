package compat

import (
	"go/types"
	"reflect"
	"slices"
)

// A producer pairs the uses of one declaration that survive in both versions.
// Each pair in uses is reached by the same selector, index or argument position.
// The zero declaration represents uses that need no instantiation.
type producer struct {
	before, after relationSide
	uses          [][2]types.Type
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
				p := producer{before: relationSide{a, x, declarationParameters(x)}, after: relationSide{b, y, declarationParameters(y)}}
				generic = append(generic, p)
				if prev.IsAlias() || next.IsAlias() {
					aliases = append(aliases, p)
				}
				continue
			}
		}
		roots = append(roots, [2]types.Type{x, y})
	}

	// A generic method can return its own receiver. Don't enqueue it again
	// when walking its instantiated signature.
	seen := map[[2]*types.Signature]bool{}
	walk := func(p *producer) func(types.Type, types.Type) {
		var match func(types.Type, types.Type)
		match = matchUses(c.old, c.new, func(a, b types.Type) bool {
			x, oldFunc := a.(*types.Signature)
			y, newFunc := b.(*types.Signature)
			if oldFunc && newFunc && x.TypeParams().Len()+y.TypeParams().Len() > 0 {
				key := [2]*types.Signature{x, y}
				if seen[key] {
					return false
				}
				seen[key] = true
				generic = append(generic, producer{
					before: relationSide{origin: x, params: slices.Collect(x.TypeParams().TypeParams())},
					after:  relationSide{origin: y, params: slices.Collect(y.TypeParams().TypeParams())},
				})
				return false
			}
			if reflect.TypeOf(a) != reflect.TypeOf(b) {
				// Keep matching components, not the union of the types on
				// either side: [1]S and []S have the same indexed selectors.
				matchShapes(a, b, match)
				return false
			}
			p.uses = append(p.uses, [2]types.Type{a, b})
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
			switch a.(type) {
			case *types.Named, *types.Struct, *types.Interface:
				for _, alias := range aliases {
					c.inferArguments(alias, a, b, match)
				}
			}
			return true
		})
		return match
	}
	var concrete producer
	match := walk(&concrete)
	for _, pair := range roots {
		match(pair[0], pair[1])
	}
	all := []producer{concrete}
	for i := 0; i < len(generic); i++ {
		p := generic[i]
		walk(&p)(p.before.symbolic(), p.after.symbolic())
		all = append(all, p)
	}
	return all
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
func (c comparison) inferArguments(p producer, a, b types.Type, match func(types.Type, types.Type)) {
	left, ok := p.before.bindings(c.old, p.before.origin, a)
	if !ok || len(left) == 0 {
		return
	}
	right, ok := p.after.bindings(c.new, p.after.origin, b)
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
			for _, arg := range c.argumentCandidates(param, nil) {
				if _, basic := arg[0].(*types.Basic); basic {
					choices[i] = append(choices[i], arg)
				}
			}
		}
	}
	for x, y := range combinations(choices) {
		if p.before.instantiate(x, true) == nil || p.after.instantiate(y, true) == nil {
			continue
		}
		for i, param := range p.before.params {
			if left[param] != nil {
				match(x[i], y[i])
			}
		}
		return
	}
}

// replacedInstance classifies the replacement of a generic instance by a
// basic type. Clients must have a surviving use of the original instance.
func (c comparison) replacedInstance(old *types.Named) Compatibility {
	c.missed = nil
	if old.Obj().Exported() {
		return Breaking
	}
	if mentionsTypeParam(old) {
		// No concrete substitution is available for an open instance.
		// Compare the two uses symbolically, not against newly added fields.
		c.declared = [2]*types.TypeParamList{}
		for _, p := range c.producers() {
			for _, pair := range p.uses {
				if c.same(old, pair[0]) && c.same(old, pair[1]) {
					return Breaking
				}
			}
		}
		return Compatible
	}
	c.clientTypes = true
	current, ok := c.counterpart(old)
	if !ok {
		return Compatible
	}
	s := producerSearch{comparison: c}
	switch s.supplies(old, current) {
	case available:
		return Breaking
	case unavailable:
		return Compatible
	default:
		return Unknown
	}
}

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
}

func (s producerSearch) supplies(old, current types.Type) availability {
	if slices.ContainsFunc(s.active, func(t types.Type) bool { return types.Identical(t, old) }) {
		return unavailable
	}
	s.active = append(s.active, old)
	result := unavailable
	for _, p := range s.producers() {
		for _, use := range p.uses {
			if reflect.TypeOf(use[0]) != reflect.TypeOf(old) || reflect.TypeOf(use[1]) != reflect.TypeOf(current) {
				continue
			}
			if p.before.origin == nil {
				if types.Identical(use[0], old) && types.Identical(use[1], current) {
					return available
				}
				continue
			}
			result = max(result, s.instantiate(p, use, old, current))
			if result == available {
				return available
			}
		}
	}
	return result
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

func (s producerSearch) instantiate(p producer, use [2]types.Type, old, current types.Type) availability {
	left, ok := p.before.bindings(s.old, use[0], old)
	if !ok {
		return unavailable
	}
	right, ok := p.after.bindings(s.new, use[1], current)
	if !ok {
		return unavailable
	}
	// The same explicit prefix must be usable on both sides. A longer
	// function signature can infer a suffix from the ordinary arguments.
	common := min(len(p.before.params), len(p.after.params))
	candidates := make([][][2]types.Type, common)
	written := 0
	open := false
	context := p.before.object == nil && len(s.active) == 1 && inSignature(p.before.origin, use[0])
	for i, param := range p.before.params[:common] {
		a, b := left[param], right[p.after.params[i]]
		if !context || a == nil || b == nil {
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
		candidates[i] = s.argumentCandidates(param, choices)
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
	for args, next := range combinations(candidates) {
		a, b := p.before, p.after
		if len(a.params) != len(b.params) {
			if len(a.params) > common {
				args = s.reverse().inferSuffix(a, args, b.instantiate(next, true), left)
			} else {
				next = s.inferSuffix(b, next, a.instantiate(args, true), right)
			}
			if args == nil || next == nil {
				continue
			}
		}
		if a.instantiate(args, true) == nil || b.instantiate(next, true) == nil {
			continue
		}
		if !open || !slices.ContainsFunc(args[:written], func(t types.Type) bool { return s.argument(t) != available }) {
			return known
		}
	}
	if open {
		// A bounded search cannot prove that no client type satisfies a
		// method constraint or a constraint involving another argument.
		return undetermined
	}
	return unavailable
}

// A caller can pass A and F to a generic helper that infers a common type
// from their signatures. It cannot infer that type by selecting A().V.
func inSignature(t, target types.Type) bool {
	t = types.Unalias(t)
	if types.Identical(t, target) {
		return true
	}
	switch t := t.(type) {
	case *types.Signature:
		return inSignature(t.Params(), target) || inSignature(t.Results(), target)
	case *types.Tuple:
		for v := range t.Variables() {
			if inSignature(v.Type(), target) {
				return true
			}
		}
	case *types.Map:
		return inSignature(t.Key(), target) || inSignature(t.Elem(), target)
	case interface{ Elem() types.Type }:
		return inSignature(t.Elem(), target)
	}
	return false
}

func accepts(p *types.TypeParam, arg types.Type) bool {
	constraint := p.Constraint()
	return mentionsTypeParam(constraint) || types.Satisfies(arg, constraint.Underlying().(*types.Interface))
}

func emptyConstraint(set termSet, param *types.TypeParam) bool {
	return !set.all && len(set.terms) == 0 && !mentionsTypeParam(param.Constraint())
}

func (s producerSearch) reverse() comparison {
	return comparison{old: s.new, new: s.old, modules: s.modules, clientTypes: true}
}

func (c comparison) inferSuffix(longer relationSide, prefix []types.Type, shorter types.Type, required map[*types.TypeParam]types.Type) []types.Type {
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
	for _, p := range longer.params[len(prefix):] {
		if len(inferred[p]) == 0 && c.exactType(p.Constraint()) {
			// Go can also infer a suffix from a single non-tilde term.
			sub := comparison{old: c.new, new: c.new, arguments: map[*types.TypeParam]types.Type{}}
			for i, arg := range prefix {
				sub.arguments[longer.params[i]] = arg
			}
			if arg, ok := sub.counterpart(c.typeSet(p.Constraint()).terms[0].typ); ok {
				inferred[p] = []types.Type{arg}
			}
		}
		if len(inferred[p]) != 1 || (required[p] != nil && !types.Identical(inferred[p][0], required[p])) {
			return nil
		}
		prefix = append(prefix, inferred[p][0])
	}
	return prefix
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
		return max(parts, s.supplies(t, current))
	}
	return parts
}
