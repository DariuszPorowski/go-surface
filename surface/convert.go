package surface

import (
	"slices"

	"github.com/dariuszporowski/go-surface/internal/diff"
)

// The public model mirrors the engine model field for field. Conversions to
// the engine deep-copy every slice because the engine sorts some in place;
// conversions from the engine share them because the engine copy is
// discarded. TestModelParity proves that every field survives a round trip.

func mapSlice[S, T any](items []S, convert func(S) T) []T {
	if items == nil {
		return nil
	}
	converted := make([]T, len(items))
	for i, item := range items {
		converted[i] = convert(item)
	}
	return converted
}

func engineRequest(r Request) diff.Request {
	return diff.Request{
		Old:  diff.Source{Kind: string(r.Old.Kind), Root: r.Old.Root, Ref: r.Old.Ref},
		New:  diff.Source{Kind: string(r.New.Kind), Root: r.New.Root, Ref: r.New.Ref},
		Mode: string(r.Mode),
		Load: diff.LoadOptions{
			Scope:           engineScope(r.Load.Scope),
			IncludeInternal: r.Load.IncludeInternal,
			Mapping: diff.Mapping{
				Modules: mapSlice(r.Load.Mapping.Modules, func(m ModuleMapping) diff.ModuleMapping {
					m.BaselineVersion = clonePointer(m.BaselineVersion)
					return diff.ModuleMapping(m)
				}),
				Replacements: mapSlice(r.Load.Mapping.Replacements, func(m ReplacementMapping) diff.ReplacementMapping {
					return diff.ReplacementMapping(m)
				}),
			},
			IsolatedOld: slices.Clone(r.Load.OldFiles),
			IsolatedNew: slices.Clone(r.Load.NewFiles),
		},
		Contexts: mapSlice(r.Contexts, engineContext),
		Policy:   diff.Policy{FailOn: string(r.Policy.FailOn), CompareImports: r.Policy.CompareImports, Offline: r.Policy.Offline},
		Tool:     diff.Tool(r.Tool),
	}
}

func engineScope(s Scope) diff.Scope {
	var fileMode *string
	if s.FileMode != nil {
		fileMode = new(string(*s.FileMode))
	}
	selectors := diff.Selectors{
		Modules:  slices.Clone(s.Selectors.Modules),
		Packages: slices.Clone(s.Selectors.Packages),
		Files:    slices.Clone(s.Selectors.Files),
		OldFiles: slices.Clone(s.Selectors.OldFiles),
		NewFiles: slices.Clone(s.Selectors.NewFiles),
	}
	return diff.Scope{Kind: string(s.Kind), FileMode: fileMode, Selectors: selectors}
}

func publicScope(s diff.Scope) Scope {
	var fileMode *FileMode
	if s.FileMode != nil {
		fileMode = new(FileMode(*s.FileMode))
	}
	return Scope{Kind: ScopeKind(s.Kind), FileMode: fileMode, Selectors: Selectors(s.Selectors)}
}

func engineContext(c BuildContext) diff.BuildContext {
	c.Tags = slices.Clone(c.Tags)
	return diff.BuildContext(c)
}

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	return new(*value)
}

func publicResult(r diff.Result) Result {
	input := func(i diff.Input) Input {
		return Input{Kind: SourceKind(i.Kind), Requested: SourceRequest(i.Requested), AnchorID: i.AnchorID, ID: i.ID}
	}
	location := func(l *diff.Location) *Location {
		if l == nil {
			return nil
		}
		return &Location{Side: Side(l.Side), File: l.File, Line: l.Line, Column: l.Column}
	}
	return Result{
		SchemaVersion: r.SchemaVersion,
		Tool:          Tool(r.Tool),
		Status:        Status(r.Status),
		APIChange:     APIChange(r.APIChange),
		Inputs:        Inputs{Old: input(r.Inputs.Old), New: input(r.Inputs.New)},
		Scope:         publicScope(r.Scope),
		Policy:        Policy{FailOn: FailOn(r.Policy.FailOn), CompareImports: r.Policy.CompareImports, Offline: r.Policy.Offline},
		Contexts:      mapSlice(r.Contexts, func(c diff.BuildContext) BuildContext { return BuildContext(c) }),
		Coverage:      Coverage(r.Coverage),
		Modules: mapSlice(r.Modules, func(m diff.ModuleResult) ModuleResult {
			return ModuleResult{
				Key: m.Key, OldPath: m.OldPath, NewPath: m.NewPath, Status: Status(m.Status), APIChange: APIChange(m.APIChange),
				MinimumAPIBump: Bump(m.MinimumAPIBump),
				VersionAdvice: VersionAdvice{Basis: m.VersionAdvice.Basis, BaselineVersion: m.VersionAdvice.BaselineVersion,
					Scope: AdviceScope(m.VersionAdvice.Scope), Caveats: m.VersionAdvice.Caveats},
			}
		}),
		Changes: mapSlice(r.Changes, func(c diff.Change) Change {
			return Change{
				ID: c.ID, RuleID: c.RuleID, Compatibility: Compatibility(c.Compatibility), Module: c.Module,
				Package: c.Package, Symbol: c.Symbol, Origin: Origin(c.Origin), Contexts: c.Contexts,
				OldLocation: location(c.OldLocation), NewLocation: location(c.NewLocation), Details: Details(c.Details), Reason: c.Reason,
			}
		}),
		Diagnostics:       mapSlice(r.Diagnostics, func(d diff.Diagnostic) Diagnostic { return Diagnostic(d) }),
		Summary:           Counts(r.Summary),
		DependencySummary: Counts(r.DependencySummary),
	}
}

func engineResult(r Result) diff.Result {
	input := func(i Input) diff.Input {
		return diff.Input{Kind: string(i.Kind), Requested: diff.SourceRequest(i.Requested), AnchorID: clonePointer(i.AnchorID), ID: i.ID}
	}
	location := func(l *Location) *diff.Location {
		if l == nil {
			return nil
		}
		return &diff.Location{Side: string(l.Side), File: l.File, Line: l.Line, Column: l.Column}
	}
	return diff.Result{
		SchemaVersion: r.SchemaVersion,
		Tool:          diff.Tool(r.Tool),
		Status:        diff.Status(r.Status),
		APIChange:     diff.APIChange(r.APIChange),
		Inputs:        diff.Inputs{Old: input(r.Inputs.Old), New: input(r.Inputs.New)},
		Scope:         engineScope(r.Scope),
		Policy:        diff.Policy{FailOn: string(r.Policy.FailOn), CompareImports: r.Policy.CompareImports, Offline: r.Policy.Offline},
		Contexts:      mapSlice(r.Contexts, engineContext),
		Coverage:      diff.Coverage(r.Coverage),
		Modules: mapSlice(r.Modules, func(m ModuleResult) diff.ModuleResult {
			return diff.ModuleResult{
				Key: m.Key, OldPath: clonePointer(m.OldPath), NewPath: clonePointer(m.NewPath), Status: diff.Status(m.Status),
				APIChange: diff.APIChange(m.APIChange), MinimumAPIBump: string(m.MinimumAPIBump),
				VersionAdvice: diff.VersionAdvice{Basis: m.VersionAdvice.Basis, BaselineVersion: clonePointer(m.VersionAdvice.BaselineVersion),
					Scope: string(m.VersionAdvice.Scope), Caveats: slices.Clone(m.VersionAdvice.Caveats)},
			}
		}),
		Changes: mapSlice(r.Changes, func(c Change) diff.Change {
			details := diff.Details{
				Old: clonePointer(c.Details.Old), New: clonePointer(c.Details.New), TypeParameter: clonePointer(c.Details.TypeParameter),
				OldConstraint: clonePointer(c.Details.OldConstraint), NewConstraint: clonePointer(c.Details.NewConstraint), Member: clonePointer(c.Details.Member),
			}
			return diff.Change{
				ID: c.ID, RuleID: c.RuleID, Compatibility: diff.Compatibility(c.Compatibility), Module: c.Module,
				Package: clonePointer(c.Package), Symbol: clonePointer(c.Symbol), Origin: diff.Origin(c.Origin), Contexts: slices.Clone(c.Contexts),
				OldLocation: location(c.OldLocation), NewLocation: location(c.NewLocation), Details: details, Reason: c.Reason,
			}
		}),
		Diagnostics: mapSlice(r.Diagnostics, func(d Diagnostic) diff.Diagnostic {
			d.Context = clonePointer(d.Context)
			return diff.Diagnostic(d)
		}),
		Summary:           diff.Counts(r.Summary),
		DependencySummary: diff.Counts(r.DependencySummary),
	}
}
