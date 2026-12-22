package surface

// SchemaVersion is the version of the JSON report a [Result] marshals to,
// published as schemas/report-v0.schema.json.
const SchemaVersion = 0

// Result is a comparison report. It marshals to the versioned JSON report.
//
// A complete report covers its whole selection. An incomplete or error report
// keeps the findings it could prove, but its API impact is unknown. Use
// [Result.ExitCode] to apply the requested failure policy.
type Result struct {
	// SchemaVersion is always SchemaVersion.
	SchemaVersion int `json:"schemaVersion"`
	// Tool identifies the producing program, engine and policy.
	Tool Tool `json:"tool"`
	// Status is the outcome of the analysis itself.
	Status Status `json:"status"`
	// APIChange is the aggregate public API impact; it is APIChangeUnknown
	// unless Status is StatusComplete.
	APIChange APIChange `json:"apiChange"`
	// Inputs records the resolved identity of both sources.
	Inputs Inputs `json:"inputs"`
	// Scope is the analyzed selection.
	Scope Scope `json:"scope"`
	// Policy is the applied policy.
	Policy Policy `json:"policy"`
	// Contexts lists the resolved build contexts.
	Contexts []BuildContext `json:"contexts"`
	// Coverage counts the analyzed module and context combinations.
	Coverage Coverage `json:"coverage"`
	// Modules lists the outcome of each analyzed module.
	Modules []ModuleResult `json:"modules"`
	// Changes lists every classified change in a stable order.
	Changes []Change `json:"changes"`
	// Diagnostics explains incomplete analysis and operational failures, and
	// names modules that the default selection left out.
	Diagnostics []Diagnostic `json:"diagnostics"`
	// Summary counts direct and exposed-dependency changes.
	Summary Counts `json:"summary"`
	// DependencySummary counts dependency-only changes.
	DependencySummary Counts `json:"dependencySummary"`
}

// Status is the outcome of the analysis itself.
type Status string

// Analysis outcomes.
const (
	// StatusComplete means the whole selection was analyzed.
	StatusComplete Status = "complete"
	// StatusIncomplete means part of the selection could not be analyzed.
	StatusIncomplete Status = "incomplete"
	// StatusError means nothing was analyzed or an operational failure
	// followed the analysis.
	StatusError Status = "error"
)

// APIChange summarizes public API impact.
type APIChange string

// Public API impact.
const (
	APIChangeNone       APIChange = "none"
	APIChangeCompatible APIChange = "compatible"
	APIChangeBreaking   APIChange = "breaking"
	APIChangeUnknown    APIChange = "unknown"
)

// Inputs records the resolved identity of both sources.
type Inputs struct {
	Old Input `json:"old"`
	New Input `json:"new"`
}

// Input records the resolved identity of one source.
type Input struct {
	// Kind is the source kind.
	Kind SourceKind `json:"kind"`
	// Requested is the logical root ("old" or "new") and requested revision.
	Requested SourceRequest `json:"requested"`
	// AnchorID is the commit the requested Git revision resolved to; it is
	// nil for directories.
	AnchorID *string `json:"anchorId"`
	// ID is the analyzed commit (the merge base for the old side of
	// ModeMergeBase) or the content fingerprint of a directory.
	ID string `json:"id"`
}

// SourceRequest is a source as requested, with a logical root.
type SourceRequest struct {
	Root string `json:"root"`
	Ref  string `json:"ref,omitempty"`
}

// Coverage counts the module and build-context combinations of a report.
type Coverage struct {
	// Requested is the number of requested combinations.
	Requested int `json:"requested"`
	// Analyzed is the number of combinations analyzed; a complete report
	// analyzes every requested combination.
	Analyzed int `json:"analyzed"`
	// Unavailable is the number of combinations that could not be analyzed.
	Unavailable int `json:"unavailable"`
	// CompleteForSelection reports whether the whole selection was analyzed.
	CompleteForSelection bool `json:"completeForSelection"`
	// WholeModules reports whether the selection is entire modules.
	WholeModules bool `json:"wholeModules"`
}

// Bump is the minimum semantic version increment a module's API change
// requires.
type Bump string

// Version increments.
const (
	BumpNone    Bump = "none"
	BumpMinor   Bump = "minor"
	BumpMajor   Bump = "major"
	BumpUnknown Bump = "unknown"
)

// ModuleResult is the outcome of one analyzed module.
type ModuleResult struct {
	// Key names the module pair: its root-relative directory or mapping key.
	Key string `json:"key"`
	// OldPath is the old module path, or nil when absent or unavailable.
	OldPath *string `json:"oldPath"`
	// NewPath is the new module path, or nil when absent or unavailable.
	NewPath *string `json:"newPath"`
	// Status is the outcome for this module.
	Status Status `json:"status"`
	// APIChange is this module's public API impact.
	APIChange APIChange `json:"apiChange"`
	// MinimumAPIBump is the API-only minimum version increment.
	MinimumAPIBump Bump `json:"minimumApiBump"`
	// VersionAdvice explains MinimumAPIBump.
	VersionAdvice VersionAdvice `json:"versionAdvice"`
}

// AdviceScope tells what a [VersionAdvice] covers.
type AdviceScope string

// Advice scopes.
const (
	AdviceWholeModule AdviceScope = "whole-module"
	AdviceSelection   AdviceScope = "selection"
)

// VersionAdvice explains a minimum version increment. Advice is API-only and
// assumes the stable v1+ convention; it does not recommend a release.
type VersionAdvice struct {
	// Basis names the advice convention.
	Basis string `json:"basis"`
	// BaselineVersion is the released version of the old module, from the
	// mapping or else from a release tag given as the old revision.
	BaselineVersion *string `json:"baselineVersion"`
	// Scope tells whether the advice covers the whole module.
	Scope AdviceScope `json:"scope"`
	// Caveats lists the conditions the advice depends on.
	Caveats []string `json:"caveats"`
}

// Compatibility classifies a [Change].
type Compatibility string

// Change classifications.
const (
	CompatibilityBreaking      Compatibility = "breaking"
	CompatibilityCompatible    Compatibility = "compatible"
	CompatibilityInformational Compatibility = "informational"
	// CompatibilityUnknown marks a change that could not be classified; it
	// makes the analysis incomplete.
	CompatibilityUnknown Compatibility = "unknown"
)

// Origin tells where a [Change] was observed.
type Origin string

// Change origins.
const (
	// OriginDirect is a change in a selected package.
	OriginDirect Origin = "direct"
	// OriginExposedDependency is a change in a dependency that the selection
	// exposes in its public API.
	OriginExposedDependency Origin = "exposed-dependency"
	// OriginDependencyOnly is a change only in a dependency, reported with
	// Policy.CompareImports.
	OriginDependencyOnly Origin = "dependency-only"
)

// Change is one classified API difference.
type Change struct {
	// ID is a stable identifier of the change.
	ID string `json:"id"`
	// RuleID names the compatibility rule, such as "declaration.removed".
	RuleID string `json:"ruleId"`
	// Compatibility classifies the change.
	Compatibility Compatibility `json:"compatibility"`
	// Module is the key of the module the change belongs to.
	Module string `json:"module"`
	// Package is the import path of the changed package, if any.
	Package *string `json:"package"`
	// Symbol is the changed package-level declaration, if any.
	Symbol *string `json:"symbol"`
	// Origin tells where the change was observed.
	Origin Origin `json:"origin"`
	// Contexts lists the IDs of the build contexts that observed the change.
	Contexts []string `json:"contexts"`
	// OldLocation is the old declaration, if any.
	OldLocation *Location `json:"oldLocation"`
	// NewLocation is the new declaration, if any.
	NewLocation *Location `json:"newLocation"`
	// Details carries the typed facts of the change.
	Details Details `json:"details"`
	// Reason explains the change.
	Reason string `json:"reason"`
}

// Details carries the typed facts of a [Change]. Which fields are guaranteed
// depends on the rule; see docs/report.md in the repository.
type Details struct {
	Old           *string `json:"old,omitempty"`
	New           *string `json:"new,omitempty"`
	TypeParameter *int    `json:"typeParameter,omitempty"`
	OldConstraint *string `json:"oldConstraint,omitempty"`
	NewConstraint *string `json:"newConstraint,omitempty"`
	Member        *string `json:"member,omitempty"`
}

// Side tells which source a [Location] is in.
type Side string

// Sides.
const (
	SideOld Side = "old"
	SideNew Side = "new"
)

// Location is a position in a source file. File is relative to the module root
// and uses forward slashes; Line and Column start at one, and Column counts
// bytes.
type Location struct {
	Side   Side   `json:"side"`
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// Diagnostic explains incomplete analysis or an operational failure, or names
// modules that the default selection left out.
type Diagnostic struct {
	// Code is a stable identifier, such as "analysis.unavailable".
	Code string `json:"code"`
	// Message is a human-readable explanation.
	Message string `json:"message"`
	// Context is the ID of the affected build context, if any.
	Context *string `json:"context"`
}

// Counts tallies changes by compatibility.
type Counts struct {
	Breaking      int `json:"breaking"`
	Compatible    int `json:"compatible"`
	Informational int `json:"informational"`
	Unknown       int `json:"unknown"`
}

// Validate reports whether r is a well-formed report, as for a report read
// from JSON.
func (r Result) Validate() error {
	return engineResult(r).Validate()
}

// ExitCode applies the report's failure policy: 0 when a complete analysis
// passes, 1 when it violates Policy.FailOn, and 2 when the report is invalid
// or the analysis did not complete.
func (r Result) ExitCode() int {
	return engineResult(r).ExitCode()
}
