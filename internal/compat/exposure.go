package compat

import "go/types"

// Exposure records, by package path, the names of the package-level objects
// that a selection of declarations exposes to clients, and whether clients can
// hold values of each. An unexported type exposed only through an unexported
// embedded field, an unexported interface method or a constraint offers
// clients its promoted fields and methods, not values of its own.
type Exposure map[string]map[string]bool

// Expose returns what the package-level declarations of roots accepted by
// include expose: the declarations themselves and every named type or alias,
// in any package and exported or not, that clients reach through their types,
// exported and embedded fields, exported methods, interface methods, type
// arguments and constraints. A nil include accepts exported declarations.
func Expose(roots []*types.Package, include func(types.Object) bool) Exposure {
	exposure := Exposure{}
	record := func(object types.Object, held bool) {
		if object.Pkg() == nil {
			return
		}
		path := object.Pkg().Path()
		if exposure[path] == nil {
			exposure[path] = map[string]bool{}
		}
		exposure[path][object.Name()] = exposure[path][object.Name()] || held
	}
	// A type is visited again only when clients can do more with it: hold its
	// values (2) rather than only use its members (1) or neither (0).
	visited := map[types.Type]int{}
	var visitAs func(t types.Type, self, members bool)
	visit := func(t types.Type, held bool) { visitAs(t, held, held) }
	constraints := func(parameters *types.TypeParamList) {
		if parameters != nil {
			for parameter := range parameters.TypeParams() {
				visit(parameter.Constraint(), false)
			}
		}
	}
	visitAs = func(t types.Type, self, members bool) {
		level := 0
		if self {
			level = 2
		} else if members {
			level = 1
		}
		if prior, seen := visited[t]; t == nil || (seen && prior >= level) {
			return
		}
		visited[t] = level
		switch t := t.(type) {
		case *types.Alias:
			record(t.Obj(), self)
			constraints(t.TypeParams())
			for argument := range t.TypeArgs().Types() {
				visit(argument, members)
			}
			visitAs(t.Rhs(), self, members)
		case *types.Named:
			record(t.Obj(), self)
			constraints(t.TypeParams())
			for argument := range t.TypeArgs().Types() {
				visit(argument, members)
			}
			visit(t.Underlying(), members)
			for _, receiver := range []types.Type{t, types.NewPointer(t)} {
				for method := range types.NewMethodSet(receiver).Methods() {
					if method.Obj().Exported() {
						visit(method.Obj().Type(), members)
					}
				}
			}
		case *types.Pointer:
			visitAs(t.Elem(), self, members)
		case *types.Slice:
			visit(t.Elem(), members)
		case *types.Array:
			visit(t.Elem(), members)
		case *types.Map:
			visit(t.Key(), members)
			visit(t.Elem(), members)
		case *types.Chan:
			visit(t.Elem(), members)
		case *types.Signature:
			constraints(t.TypeParams())
			constraints(t.RecvTypeParams())
			visit(t.Params(), members)
			visit(t.Results(), members)
		case *types.Tuple:
			for v := range t.Variables() {
				visit(v.Type(), members)
			}
		case *types.Struct:
			for field := range t.Fields() {
				if field.Exported() {
					visit(field.Type(), members)
				} else if field.Embedded() {
					// Clients cannot select an unexported embedded field,
					// only the fields and methods it promotes.
					visitAs(field.Type(), false, members)
				}
			}
		case *types.Interface:
			t.Complete()
			for method := range t.Methods() {
				// Clients cannot call an unexported method.
				visit(method.Type(), members && method.Exported())
			}
			for etyp := range t.EmbeddedTypes() {
				visit(etyp, members)
			}
		case *types.TypeParam:
			visit(t.Constraint(), false)
		case *types.Union:
			for term := range t.Terms() {
				visit(term.Type(), members)
			}
		}
	}
	for _, pkg := range roots {
		if pkg == nil {
			continue
		}
		for _, name := range pkg.Scope().Names() {
			object := pkg.Scope().Lookup(name)
			if (include == nil && object.Exported()) || (include != nil && include(object)) {
				record(object, true)
				visit(object.Type(), true)
			}
		}
	}
	return exposure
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
