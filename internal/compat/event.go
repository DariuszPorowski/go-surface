// Package compat classifies API changes between two type-checked snapshots of
// a Go package. Classification is delegated to golang.org/x/exp/apidiff; this
// package turns its report into typed events and adds the checks listed in
// supplement.go for changes the upstream report does not cover.
package compat

import (
	"cmp"
	"encoding/json"
	"go/types"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Compatibility is the classification of a single semantic event.
type Compatibility string

const (
	Breaking   Compatibility = "breaking"
	Compatible Compatibility = "compatible"
	Unknown    Compatibility = "unknown"
)

// Event is one typed API classification. RuleID is the stable identity of the rule.
type Event struct {
	RuleID        string
	Compatibility Compatibility
	Symbol        string
	Member        string
	Old, New      *string
	TypeParameter *int
	OldConstraint *string
	NewConstraint *string
	Reason        string
	OldObject     types.Object
	NewObject     types.Object
}

// Modules holds the path of the compared module on each side. Its packages
// correspond by their path within the module, so a new module path, such as
// one that gains /v2, does not make every type of the module a different one.
type Modules struct {
	Old, New string
	// Moved maps new import paths to old ones for packages owned by the
	// compared module on both sides. A nested module can share its prefix.
	Moved map[string]string
	// Kept holds the paths of old packages that the new version still imports
	// although it has its own version of them, such as api next to api/v2.
	// The own packages are the ones that correspond to the old ones.
	Kept map[string]bool
	// Importable pairs the old and new versions of the packages that callers
	// can import, such as the API and its public dependencies. Callers combine
	// them, as one package can return a type that another takes.
	Importable [][2]*types.Package
}

// OldPath returns the import path in the old version of the package that has
// path in the new one.
func (m Modules) OldPath(path string) string {
	if old, ok := m.Moved[path]; ok {
		return old
	}
	return path
}

func (m Modules) samePackage(a, b string) bool {
	if a == b {
		return !m.Kept[a]
	}
	return a == m.OldPath(b) || b == m.OldPath(a)
}

type comparisonScope int

const (
	wholePackage comparisonScope = iota
	selectedDeclarations
	exposedDependency
)

// Changes classifies the public API of old against new: the exported
// declarations and the unexported types they expose (see [Expose]). A nil
// side means the package is absent on that side.
func Changes(old, new *types.Package, modules Modules) []Event {
	return changes(old, new, Expose([]*types.Package{old}, nil), Expose([]*types.Package{new}, nil), wholePackage, modules)
}

// ChangesSelected classifies only what oldExposure and newExposure, computed
// by [Expose] for selected declarations, expose in old and new.
func ChangesSelected(old, new *types.Package, oldExposure, newExposure Exposure, modules Modules) []Event {
	return changes(old, new, oldExposure, newExposure, selectedDeclarations, modules)
}

// DependencyChanges compares uses that the selected API already exposed.
func DependencyChanges(old, new *types.Package, oldExposure, newExposure Exposure, modules Modules) []Event {
	return changes(old, new, oldExposure, newExposure, exposedDependency, modules)
}

func changes(old, new *types.Package, oldExposure, newExposure Exposure, scope comparisonScope, modules Modules) []Event {
	if old == nil && new == nil {
		return nil
	}
	if old != nil && new != nil {
		next := pairedExposure(old, new, oldExposure[old.Path()], newExposure[new.Path()], scope == exposedDependency)
		newExposure = Exposure{new.Path(): next}
	}
	selected := oldExposure.Names(old)
	maps.Copy(selected, newExposure.Names(new))
	if scope != wholePackage && len(selected) == 0 {
		return nil
	}
	if old == nil {
		return []Event{{RuleID: "package.added", Compatibility: Compatible, New: pointer(new.Path()), Reason: "An importable package was added."}}
	}
	if new == nil {
		return []Event{{RuleID: "package.removed", Compatibility: Breaking, Old: pointer(old.Path()), Reason: "An importable package was removed."}}
	}
	// Clients can't have used a type that only the new version exposes. If a
	// selection only includes it there, check what the old version exposes.
	public := func(pkg *types.Package) func() *exposer {
		return sync.OnceValue(func() *exposer {
			e := newExposer()
			e.expose([]*types.Package{pkg}, nil)
			return e
		})
	}
	// Callers reach a dependency through what they can import. Any other package
	// is compared as an API of its own, even an internal one.
	if own := [2]*types.Package{old, new}; scope != exposedDependency && !slices.Contains(modules.Importable, own) {
		modules.Importable = append(slices.Clip(modules.Importable), own)
	}
	c := comparison{old: old, new: new, modules: modules, public: public(old), newPublic: public(new), notes: &notes{swapped: map[*types.TypeName]bool{}}, selectedNew: newExposure[new.Path()]}
	c.search = sync.OnceValue(func() *search { return newSearch(c) })
	access := map[string]Access{}
	maps.Copy(access, oldExposure[old.Path()])
	for name, next := range c.selectedNew {
		previous := access[name]
		needValue := next.Held && !previous.Held
		needOuter := len(next.embeddings) > 0 && len(previous.embeddings) == 0
		if (needValue || needOuter) && old.Scope().Lookup(name) != nil {
			prior := c.public().exposure[old.Path()][name]
			if needValue && prior.Held {
				previous = prior
			}
			if needOuter {
				previous.embeddings = prior.embeddings
			}
			access[name] = previous
		}
	}
	var events []Event
	if old.Name() != new.Name() {
		events = append(events, Event{RuleID: "package.name.changed", Compatibility: Breaking,
			Old: pointer(old.Name()), New: pointer(new.Name()), Reason: "The package clause changed."})
	}
	differences, err := runApidiff(old, new)
	if err != nil {
		events = append(events, Event{RuleID: "apidiff.failed", Compatibility: Unknown,
			Reason: "Some changes in this package may be missing: " + err.Error()})
	}
	var reported []Event
	for _, change := range differences {
		// Upstream also compares types that clients reach only through
		// unexported fields of unnamed structs; the exposure leaves them out.
		event, ok := c.translate(change)
		if !ok || !selected[event.Symbol] {
			continue
		}
		// An implementation loss belongs to the selection only if callers
		// could use both the implementing type and the interface.
		if scope != wholePackage && event.RuleID == "interface.implementation.lost" && old.Scope().Lookup(event.Member) != nil && !selected[event.Member] {
			continue
		}
		reported = append(reported, event)
	}
	c.selectedOld = access
	events = append(events, c.supplement(reported, selected)...)
	slices.SortFunc(events, func(a, b Event) int {
		uninstantiated := func(e Event) int {
			if e.Old != nil && strings.Contains(e.Reason, *e.Old) {
				return 0
			}
			return 1
		}
		return cmp.Or(strings.Compare(eventKey(a), eventKey(b)), cmp.Compare(uninstantiated(a), uninstantiated(b)), strings.Compare(a.Reason, b.Reason))
	})
	return slices.CompactFunc(events, func(a, b Event) bool { return eventKey(a) == eventKey(b) })
}

func pointer[T any](value T) *T { return new(value) }

func eventKey(event Event) string {
	data, _ := json.Marshal(struct {
		Rule, Symbol, Member                   string
		Class                                  Compatibility
		Old, New, OldConstraint, NewConstraint *string
		Parameter                              *int
	}{event.RuleID, event.Symbol, event.Member, event.Compatibility, event.Old, event.New, event.OldConstraint, event.NewConstraint, event.TypeParameter})
	return string(data)
}
