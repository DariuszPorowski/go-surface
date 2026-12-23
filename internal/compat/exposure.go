package compat

import "go/types"

// Exposure records, by package path, the names of the package-level objects
// that a selection of declarations exposes to clients, and whether clients can
// hold values of each. An unexported type exposed only through an unexported
// embedded field, an embedded interface, an unexported interface method or a
// constraint offers clients its promoted fields and methods, not values of its
// own.
type Exposure map[string]map[string]bool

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
				e.record(object, true, true)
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
	// usable holds the types whose fields and methods clients can use. They
	// can't use those of a constraint, only satisfy it.
	usable map[types.Object]bool
	// unnamed holds the struct and interface types without a name whose values
	// clients can hold.
	unnamed []types.Type
	// A type is visited again only when clients can do more with it: hold its
	// values (2) rather than only use its members (1) or neither (0).
	visited map[types.Type]int
	// If only is set, types of other packages are not visited.
	only *types.Package
}

func newExposer() *exposer {
	return &exposer{exposure: Exposure{}, usable: map[types.Object]bool{}, visited: map[types.Type]int{}}
}

func (e *exposer) record(object types.Object, held, usable bool) {
	if object.Pkg() == nil {
		return
	}
	e.usable[object] = e.usable[object] || usable
	path := object.Pkg().Path()
	if e.exposure[path] == nil {
		e.exposure[path] = map[string]bool{}
	}
	e.exposure[path][object.Name()] = e.exposure[path][object.Name()] || held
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
		e.record(t.Obj(), self, members)
		e.constraints(t.TypeParams())
		// apidiff only looks at the type that the alias stands for.
		if e.only == nil {
			for argument := range t.TypeArgs().Types() {
				e.visit(argument, members)
			}
		}
		e.visitDefinition(t.Rhs(), self, members)
	case *types.Named:
		if e.only != nil && t.Obj().Pkg() != e.only {
			return
		}
		e.record(t.Obj(), self, members)
		e.constraints(t.TypeParams())
		for argument := range t.TypeArgs().Types() {
			e.visit(argument, members)
		}
		e.visitDefinition(t.Underlying(), members, members)
		for _, receiver := range []types.Type{t, types.NewPointer(t)} {
			for method := range types.NewMethodSet(receiver).Methods() {
				if method.Obj().Exported() {
					e.visit(method.Obj().Type(), members)
				}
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
		for field := range t.Fields() {
			if field.Exported() {
				e.visit(field.Type(), members)
			} else if field.Embedded() {
				// Clients cannot select an unexported embedded field,
				// only the fields and methods it promotes.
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
			e.visitAs(etyp, members && (!ok || named.Obj().Exported()), members)
		}
	case *types.TypeParam:
		e.visit(t.Constraint(), false)
	case *types.Union:
		for term := range t.Terms() {
			e.visit(term.Type(), members)
		}
	}
}

// visitDefinition visits what a type name or alias stands for. Clients can hold
// a struct or interface only under that name.
func (e *exposer) visitDefinition(t types.Type, self, members bool) {
	switch t.(type) {
	case *types.Struct, *types.Interface:
		self = false
	}
	e.visitAs(t, self, members)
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
		for name, held := range e[pkg.Path()] {
			if held {
				names[name] = true
			}
		}
	}
	return names
}

// Add merges other into e; clients can hold a value either exposure holds.
func (e Exposure) Add(other Exposure) {
	for path, names := range other {
		if e[path] == nil {
			e[path] = map[string]bool{}
		}
		for name, held := range names {
			e[path][name] = e[path][name] || held
		}
	}
}
