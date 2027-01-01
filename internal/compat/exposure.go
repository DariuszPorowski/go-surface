package compat

import (
	"go/types"
	"strconv"
)

// Exposure records how clients reach each package-level object, by package
// path and name.
type Exposure map[string]map[string]Access

// Access distinguishes a value from fields and methods promoted by an
// unnamed struct. For private generic types, clients can use only the
// instances exposed by the selection.
type Access struct {
	Held bool
	// Set by pairedExposure when a surviving declaration changes types.
	replacesHeld bool
	embeddings   []embedding
	instances    []*types.Named
}

func (a Access) embeddingOnly() bool { return !a.Held && len(a.embeddings) > 0 }

type embedding struct {
	outer *types.Struct
	index int
}

// Expose returns what the package-level declarations of roots accepted by
// include expose: the declarations themselves and every named type or alias,
// in any package and exported or not, that clients reach through their types,
// exported and embedded fields, exported methods, interface methods, type
// arguments and constraints. A nil include accepts exported declarations.
func Expose(roots []*types.Package, include func(types.Object) bool) Exposure {
	return newExposer().expose(roots, include)
}

// reachedByApidiff returns the names of the types in pkg that apidiff compares.
// It doesn't look into types of other packages, even if their type arguments
// are types of pkg.
func reachedByApidiff(pkg *types.Package) map[string]bool {
	e := newExposer()
	e.only = pkg
	return e.expose([]*types.Package{pkg}, nil).Held(pkg)
}

func (e *exposer) expose(roots []*types.Package, include func(types.Object) bool) Exposure {
	for _, pkg := range roots {
		if pkg == nil {
			continue
		}
		for _, name := range pkg.Scope().Names() {
			object := pkg.Scope().Lookup(name)
			if (include == nil && object.Exported()) || (include != nil && include(object)) {
				e.record(object, Access{Held: true})
				e.produce(object)
				e.visit(object.Type(), true)
			}
		}
	}
	return e.exposure
}

// ExposeMethod returns what a method's parameters and results expose,
// without the other members of its receiver.
func ExposeMethod(method *types.Func) Exposure {
	e := newExposer()
	e.visit(method.Type(), true)
	return e.exposure
}

type exposer struct {
	exposure Exposure
	// Unnamed structs and interfaces can supply promoted methods, too.
	unnamed []types.Type
	// Generic declarations can supply private instances not written out in the
	// API.
	producers []*producer
	produced  map[types.Object]bool
	// What canProduce has worked out about this version of the package.
	clients clientFacts
	expansion
	// A type is visited again only when clients can do more with it: hold its
	// values (2) rather than only use its members (1) or neither (0).
	visited map[types.Type]int
	// If only is set, types of other packages are not visited.
	only *types.Package
}

func newExposer() *exposer {
	return &exposer{exposure: Exposure{}, visited: map[types.Type]int{}, produced: map[types.Object]bool{}}
}

func (e *exposer) produce(object types.Object) {
	if p := newProducer(object); p != nil && !e.produced[object] {
		e.produced[object] = true
		e.producers = append(e.producers, p)
	}
}

// maxExpansions limits the instances of one declaration.
const maxExpansions = 200

// expansion stops at types that generic methods lead to over and over again.
// The List[U] that func (List[T]) Map[U any](func(T) U) List[U] returns has a
// Map method with a type parameter of its own, and so on.
type expansion struct {
	params map[*types.TypeParam]string
	seen   map[string]bool
	count  map[string]int
}

func (e *expansion) enter(method *types.Func) {
	for p := range method.Signature().TypeParams().TypeParams() {
		if e.params == nil {
			e.params, e.seen, e.count = map[*types.TypeParam]string{}, map[string]bool{}, map[string]int{}
		}
		e.params[p] = method.FullName() + ":" + strconv.Itoa(p.Index())
	}
}

// repeats reports whether another call had the same kind and instances that look
// like these. Methods that each replace one of many type parameters lead to
// every combination, so there is a limit for each declaration.
func (e *expansion) repeats(kind string, instances ...*types.Named) bool {
	if e.params == nil {
		return false
	}
	declaration, key := kind, kind
	// A[T ~string] and B[T any] both return box[T], but only the latter
	// can provide box[int]. The spelling of the result isn't a cycle key.
	for _, t := range instances {
		mentions(t, func(t types.Type) bool {
			if p, ok := t.(*types.TypeParam); ok && e.params[p] != "" {
				key += " " + e.params[p]
			}
			return false
		})
	}
	if key == kind {
		return false
	}
	for _, t := range instances {
		declaration += " " + types.TypeString(t.Origin(), nil)
		key += " " + types.TypeString(t, nil)
	}
	if e.seen[key] || e.count[declaration] >= maxExpansions {
		return true
	}
	e.seen[key] = true
	e.count[declaration]++
	return false
}

func (e *exposer) record(object types.Object, access Access) {
	if object.Pkg() == nil {
		return
	}
	e.exposure.add(object.Pkg().Path(), object.Name(), access)
}

func (e Exposure) add(path, name string, access Access) {
	if e[path] == nil {
		e[path] = map[string]Access{}
	}
	prev := e[path][name]
	prev.Held = prev.Held || access.Held
	prev.embeddings = append(prev.embeddings, access.embeddings...)
	prev.instances = append(prev.instances, access.instances...)
	e[path][name] = prev
}

func (e *exposer) visit(t types.Type, held bool) { e.visitAs(t, held, held) }

func (e *exposer) constraints(parameters *types.TypeParamList) {
	if parameters != nil {
		for parameter := range parameters.TypeParams() {
			e.visit(parameter.Constraint(), false)
		}
	}
}

func (e *exposer) visitAs(t types.Type, self, members bool) {
	level := 0
	if self {
		level = 2
	} else if members {
		level = 1
	}
	if prior, seen := e.visited[t]; t == nil || (seen && prior >= level) {
		return
	}
	e.visited[t] = level
	switch t := t.(type) {
	case *types.Alias:
		e.record(t.Obj(), Access{Held: self})
		e.constraints(t.TypeParams())
		// apidiff only looks at the type that the alias stands for.
		if e.only == nil {
			for argument := range t.TypeArgs().Types() {
				e.visit(argument, members)
			}
		}
		// An alias of an unnamed struct still exposes its promoted methods.
		e.visitAs(t.Rhs(), self, members)
	case *types.Named:
		if e.only != nil && t.Obj().Pkg() != e.only {
			return
		}
		access := Access{Held: self}
		if self && !t.Obj().Exported() && t.TypeArgs().Len() > 0 {
			access.instances = []*types.Named{t}
		}
		e.record(t.Obj(), access)
		e.constraints(t.TypeParams())
		for argument := range t.TypeArgs().Types() {
			e.visit(argument, members)
		}
		// Clients hold a defined struct or interface under its own name.
		switch underlying := t.Underlying().(type) {
		case *types.Struct, *types.Interface:
			e.visitAs(underlying, false, members)
		default:
			e.visit(underlying, members)
		}
		// Only a generic method introduces fresh type parameters. Even a
		// repeated instance can have an argument we haven't visited yet.
		repeated := e.repeats(strconv.Itoa(level), t)
		for _, receiver := range []types.Type{t, types.NewPointer(t)} {
			for method := range types.NewMethodSet(receiver).Methods() {
				fn := method.Obj().(*types.Func)
				if !fn.Exported() || repeated && fn.Signature().TypeParams().Len() > 0 {
					continue
				}
				if members {
					e.produce(fn)
				}
				e.enter(fn)
				e.visit(fn.Type(), members)
			}
		}
	case *types.Pointer:
		e.visitAs(t.Elem(), self, members)
	case *types.Slice:
		e.visit(t.Elem(), members)
	case *types.Array:
		e.visit(t.Elem(), members)
	case *types.Map:
		e.visit(t.Key(), members)
		e.visit(t.Elem(), members)
	case *types.Chan:
		e.visit(t.Elem(), members)
	case *types.Signature:
		e.constraints(t.TypeParams())
		e.constraints(t.RecvTypeParams())
		e.visit(t.Params(), members)
		e.visit(t.Results(), members)
	case *types.Tuple:
		for v := range t.Variables() {
			e.visit(v.Type(), members)
		}
	case *types.Struct:
		if self {
			e.unnamed = append(e.unnamed, t)
		}
		for i := range t.NumFields() {
			field := t.Field(i)
			if self && field.Embedded() {
				// Resolve selectors on the whole struct, where another
				// embedded field may shadow them or make them ambiguous.
				base := types.Unalias(field.Type())
				if pointer, ok := base.(*types.Pointer); ok {
					base = types.Unalias(pointer.Elem())
				}
				if named, ok := base.(*types.Named); ok {
					e.record(named.Obj(), Access{embeddings: []embedding{{t, i}}})
				}
			}
			if field.Exported() {
				e.visit(field.Type(), members)
			} else if field.Embedded() {
				e.visitAs(field.Type(), false, members)
			}
		}
	case *types.Interface:
		if self {
			e.unnamed = append(e.unnamed, t)
		}
		t.Complete()
		for method := range t.Methods() {
			// Clients cannot call an unexported method.
			e.visit(method.Type(), members && method.Exported())
		}
		for etyp := range t.EmbeddedTypes() {
			named, ok := etyp.(*types.Named)
			e.visitAs(etyp, self || (members && (!ok || named.Obj().Exported())), members)
		}
	case *types.TypeParam:
		e.visit(t.Constraint(), false)
	case *types.Union:
		for term := range t.Terms() {
			e.visit(term.Type(), members)
		}
	}
}

// Names returns the names exposed in pkg; a nil pkg exposes nothing.
func (e Exposure) Names(pkg *types.Package) map[string]bool {
	names := map[string]bool{}
	if pkg != nil {
		for name := range e[pkg.Path()] {
			names[name] = true
		}
	}
	return names
}

// Held returns the names exposed in pkg whose values clients can hold.
func (e Exposure) Held(pkg *types.Package) map[string]bool {
	names := map[string]bool{}
	if pkg != nil {
		for name, access := range e[pkg.Path()] {
			if access.Held {
				names[name] = true
			}
		}
	}
	return names
}

// Add merges the declarations and instances exposed by either selection.
func (e Exposure) Add(other Exposure) {
	for path, names := range other {
		for name, access := range names {
			e.add(path, name, access)
		}
	}
}
