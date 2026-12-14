package diff

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

const SchemaVersion = 0

// EngineID and PolicyID are the only tool identities a valid report carries.
const (
	EngineID = "go-surface-compat"
	PolicyID = "go-public-source-v0"
)

type Status string
type APIChange string
type Compatibility string
type Origin string

const (
	Complete   Status = "complete"
	Incomplete Status = "incomplete"
	Error      Status = "error"

	None     APIChange = "none"
	Additive APIChange = "compatible"
	Breaking APIChange = "breaking"
	Unknown  APIChange = "unknown"

	Incompatible  Compatibility = "breaking"
	Compatible    Compatibility = "compatible"
	Informational Compatibility = "informational"
	Unqualified   Compatibility = "unknown"

	Direct         Origin = "direct"
	Exposed        Origin = "exposed-dependency"
	DependencyOnly Origin = "dependency-only"
)

type Tool struct {
	Version  string `json:"version"`
	Revision string `json:"revision"`
	Engine   string `json:"engine"`
	Policy   string `json:"policy"`
}

type SourceRequest struct {
	Root string `json:"root"`
	Ref  string `json:"ref,omitempty"`
}

type Input struct {
	Kind      string        `json:"kind"`
	Requested SourceRequest `json:"requested"`
	AnchorID  *string       `json:"anchorId"`
	ID        string        `json:"id"`
}

type Inputs struct {
	Old Input `json:"old"`
	New Input `json:"new"`
}

type Selectors struct {
	Modules  []string `json:"modules"`
	Packages []string `json:"packages"`
	Files    []string `json:"files"`
	OldFiles []string `json:"oldFiles,omitempty"`
	NewFiles []string `json:"newFiles,omitempty"`
}

type Scope struct {
	Kind      string    `json:"kind"`
	FileMode  *string   `json:"fileMode"`
	Selectors Selectors `json:"selectors"`
}

type Policy struct {
	FailOn         string `json:"failOn"`
	CompareImports bool   `json:"compareImports"`
	Offline        bool   `json:"offline"`
}

type BuildContext struct {
	ID        string   `json:"id"`
	GoVersion string   `json:"goVersion"`
	GOOS      string   `json:"goos"`
	GOARCH    string   `json:"goarch"`
	Cgo       bool     `json:"cgo"`
	Tags      []string `json:"tags"`
}

type Coverage struct {
	Requested            int  `json:"requested"`
	Analyzed             int  `json:"analyzed"`
	Unavailable          int  `json:"unavailable"`
	CompleteForSelection bool `json:"completeForSelection"`
	WholeModules         bool `json:"wholeModules"`
}

type VersionAdvice struct {
	Basis           string   `json:"basis"`
	BaselineVersion *string  `json:"baselineVersion"`
	Scope           string   `json:"scope"`
	Caveats         []string `json:"caveats"`
}

type ModuleResult struct {
	Key            string        `json:"key"`
	OldPath        *string       `json:"oldPath"`
	NewPath        *string       `json:"newPath"`
	Status         Status        `json:"status"`
	APIChange      APIChange     `json:"apiChange"`
	MinimumAPIBump string        `json:"minimumApiBump"`
	VersionAdvice  VersionAdvice `json:"versionAdvice"`
}

// Locations use one-based byte columns and logical slash-separated source paths.
type Location struct {
	Side   string `json:"side"`
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

type Details struct {
	Old           *string `json:"old,omitempty"`
	New           *string `json:"new,omitempty"`
	TypeParameter *int    `json:"typeParameter,omitempty"`
	OldConstraint *string `json:"oldConstraint,omitempty"`
	NewConstraint *string `json:"newConstraint,omitempty"`
	Member        *string `json:"member,omitempty"`
}

// RuleDetails lists the typed details each known rule always carries, so
// consumers never recover them from the reason text. Rules not listed, such as
// the apidiff.unclassified fallback and rules whose upstream subject may lie in
// another package, carry optional details. The published schema encodes the
// same table.
var RuleDetails = map[string][]string{
	"package.added":                      {"new"},
	"package.removed":                    {"old"},
	"package.name.changed":               {"old", "new"},
	"package.path.changed":               {"old", "new"},
	"module.added":                       {"new"},
	"module.removed":                     {"old"},
	"module.path.changed":                {"old", "new"},
	"constant.value.changed":             {"old", "new"},
	"type.parameter.arity.changed":       {"old", "new"},
	"type.parameter.constraint.narrowed": {"typeParameter", "oldConstraint", "newConstraint"},
	"type.parameter.constraint.widened":  {"typeParameter", "oldConstraint", "newConstraint"},
	"type.constraint.narrowed":           {"oldConstraint", "newConstraint"},
	"type.constraint.widened":            {"oldConstraint", "newConstraint"},
	"type.constraint.changed":            {"oldConstraint", "newConstraint"},
	"field.added":                        {"member"},
	"field.removed":                      {"member"},
	"member.added":                       {"member"},
	"member.removed":                     {"member"},
	"method.added":                       {"member"},
	"method.value.removed":               {"member"},
	"method.pointer.removed":             {"member"},
}

// validate checks field invariants and the details a known rule requires.
func (d Details) validate(rule string) error {
	if d.TypeParameter != nil && *d.TypeParameter < 0 {
		return errors.New("negative type parameter index")
	}
	for name, value := range map[string]*string{"oldConstraint": d.OldConstraint, "newConstraint": d.NewConstraint, "member": d.Member} {
		if value != nil && *value == "" {
			return fmt.Errorf("empty %s", name)
		}
	}
	present := map[string]bool{"old": d.Old != nil, "new": d.New != nil, "typeParameter": d.TypeParameter != nil,
		"oldConstraint": d.OldConstraint != nil, "newConstraint": d.NewConstraint != nil, "member": d.Member != nil}
	for _, field := range RuleDetails[rule] {
		if !present[field] {
			return fmt.Errorf("%s requires %s", rule, field)
		}
	}
	if rule == "type.parameter.arity.changed" {
		for _, count := range []string{*d.Old, *d.New} {
			if count == "" || strings.Trim(count, "0123456789") != "" {
				return errors.New("type parameter counts must be decimal integers")
			}
		}
	}
	return nil
}

type Change struct {
	ID            string        `json:"id"`
	RuleID        string        `json:"ruleId"`
	Compatibility Compatibility `json:"compatibility"`
	Module        string        `json:"module"`
	Package       *string       `json:"package"`
	Symbol        *string       `json:"symbol"`
	Origin        Origin        `json:"origin"`
	Contexts      []string      `json:"contexts"`
	OldLocation   *Location     `json:"oldLocation"`
	NewLocation   *Location     `json:"newLocation"`
	Details       Details       `json:"details"`
	Reason        string        `json:"reason"`
}

type Diagnostic struct {
	Code    string  `json:"code"`
	Message string  `json:"message"`
	Context *string `json:"context"`
}

type Counts struct {
	Breaking      int `json:"breaking"`
	Compatible    int `json:"compatible"`
	Informational int `json:"informational"`
	Unknown       int `json:"unknown"`
}

type Result struct {
	SchemaVersion     int            `json:"schemaVersion"`
	Tool              Tool           `json:"tool"`
	Status            Status         `json:"status"`
	APIChange         APIChange      `json:"apiChange"`
	Inputs            Inputs         `json:"inputs"`
	Scope             Scope          `json:"scope"`
	Policy            Policy         `json:"policy"`
	Contexts          []BuildContext `json:"contexts"`
	Coverage          Coverage       `json:"coverage"`
	Modules           []ModuleResult `json:"modules"`
	Changes           []Change       `json:"changes"`
	Diagnostics       []Diagnostic   `json:"diagnostics"`
	Summary           Counts         `json:"summary"`
	DependencySummary Counts         `json:"dependencySummary"`
}

// Pointer returns a pointer to a copy of v.
func Pointer[T any](v T) *T { return new(v) }

func (c Change) StableID() string {
	identity := struct {
		Rule     string
		Module   string
		Package  *string
		Symbol   *string
		Origin   Origin
		Contexts []string
		Details  Details
	}{c.RuleID, c.Module, c.Package, c.Symbol, c.Origin, c.Contexts, c.Details}
	data, _ := json.Marshal(identity)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// mergeContexts reports a finding that several build contexts observed
// identically once, listing every context that observed it. It never shares
// a Contexts slice with changes.
func mergeContexts(changes []Change) []Change {
	merged := make([]Change, 0, len(changes))
	index := map[string]int{}
	for _, c := range changes {
		key, _ := json.Marshal(struct {
			Rule, Module, Reason     string
			Compatibility            Compatibility
			Package, Symbol          *string
			Origin                   Origin
			OldLocation, NewLocation *Location
			Details                  Details
		}{c.RuleID, c.Module, c.Reason, c.Compatibility, c.Package, c.Symbol, c.Origin, c.OldLocation, c.NewLocation, c.Details})
		if i, ok := index[string(key)]; ok {
			merged[i].Contexts = append(merged[i].Contexts, c.Contexts...)
			continue
		}
		index[string(key)] = len(merged)
		c.Contexts = slices.Clone(c.Contexts)
		merged = append(merged, c)
	}
	return merged
}

func addCount(counts *Counts, class Compatibility) {
	switch class {
	case Incompatible:
		counts.Breaking++
	case Compatible:
		counts.Compatible++
	case Informational:
		counts.Informational++
	case Unqualified:
		counts.Unknown++
	}
}

func impact(changes []Change, module string) APIChange {
	class := None
	for _, c := range changes {
		if c.Origin == DependencyOnly || (module != "" && c.Module != module) {
			continue
		}
		switch c.Compatibility {
		case Unqualified:
			return Unknown
		case Incompatible:
			class = Breaking
		case Compatible:
			if class == None {
				class = Additive
			}
		}
	}
	return class
}

func (r *Result) Canonicalize() {
	if r.Changes == nil {
		r.Changes = []Change{}
	}
	r.Changes = mergeContexts(r.Changes)
	if r.Diagnostics == nil {
		r.Diagnostics = []Diagnostic{}
	}
	if r.Modules == nil {
		r.Modules = []ModuleResult{}
	}
	if r.Contexts == nil {
		r.Contexts = []BuildContext{}
	}
	if r.Scope.Selectors.Modules == nil {
		r.Scope.Selectors.Modules = []string{}
	}
	if r.Scope.Selectors.Packages == nil {
		r.Scope.Selectors.Packages = []string{}
	}
	if r.Scope.Selectors.Files == nil {
		r.Scope.Selectors.Files = []string{}
	}
	r.Summary, r.DependencySummary = Counts{}, Counts{}
	for i := range r.Changes {
		c := &r.Changes[i]
		slices.Sort(c.Contexts)
		c.Contexts = slices.Compact(c.Contexts)
		c.ID = c.StableID()
		if c.Origin == DependencyOnly {
			addCount(&r.DependencySummary, c.Compatibility)
		} else {
			addCount(&r.Summary, c.Compatibility)
		}
	}
	slices.SortFunc(r.Changes, func(a, b Change) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(r.Modules, func(a, b ModuleResult) int { return strings.Compare(a.Key, b.Key) })
	slices.SortFunc(r.Contexts, func(a, b BuildContext) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(r.Diagnostics, func(a, b Diagnostic) int {
		context := func(d Diagnostic) string {
			if d.Context == nil {
				return ""
			}
			return *d.Context
		}
		return cmp.Or(strings.Compare(a.Code, b.Code), strings.Compare(a.Message, b.Message), strings.Compare(context(a), context(b)))
	})
	r.APIChange = impact(r.Changes, "")
	if r.Status != Complete {
		r.APIChange = Unknown
	}
	for i := range r.Modules {
		r.Modules[i] = r.withAdvice(r.Modules[i])
	}
}

func (r *Result) withAdvice(m ModuleResult) ModuleResult {
	m.APIChange = impact(r.Changes, m.Key)
	m.MinimumAPIBump = "unknown"
	advice := &m.VersionAdvice
	advice.Basis, advice.Scope = "api-only-stable-v1-plus", "whole-module"
	advice.Caveats = []string{"api-only-not-behavioral-or-numerical"}
	if advice.BaselineVersion == nil {
		advice.Caveats = append(advice.Caveats, "baseline-version-unverified")
	}
	if !r.Coverage.WholeModules {
		advice.Scope = "selection"
		advice.Caveats = append(advice.Caveats, "partial-module-coverage")
	}
	switch {
	case r.Status != Complete || m.Status != Complete:
		m.APIChange = Unknown
		advice.Caveats = append(advice.Caveats, "incomplete-analysis")
	case !r.Coverage.WholeModules:
		// Version advice needs whole modules.
	case advice.BaselineVersion != nil && (semver.Major(*advice.BaselineVersion) == "v0" || semver.Prerelease(*advice.BaselineVersion) != ""):
		advice.Caveats = append(advice.Caveats, "unstable-version-policy-caller-owned")
	default:
		m.MinimumAPIBump = map[APIChange]string{None: "none", Additive: "minor", Breaking: "major", Unknown: "unknown"}[m.APIChange]
	}
	return m
}

// MarkExecutionFailure records an operational failure that happened after the
// analysis produced valid facts, such as a worker that failed after reporting
// or snapshot cleanup that did not finish. The report keeps its findings,
// inputs and analysis counters but becomes an error report: unknown API
// impact, no complete coverage and no version advice. Recording the same
// diagnostic again has no further effect.
func (r *Result) MarkExecutionFailure(code, message string) {
	r.Status = Error
	r.Coverage.CompleteForSelection = false
	diagnostic := Diagnostic{Code: code, Message: message}
	if !slices.ContainsFunc(r.Diagnostics, func(d Diagnostic) bool { return d.Code == code && d.Message == message && d.Context == nil }) {
		r.Diagnostics = append(r.Diagnostics, diagnostic)
	}
	r.Canonicalize()
}

func (r Result) Validate() error {
	if r.Tool.Engine != EngineID || r.Tool.Policy != PolicyID || r.Tool.Version == "" || r.Tool.Revision == "" {
		return errors.New("invalid tool/policy identity")
	}
	if r.SchemaVersion != SchemaVersion || !slices.Contains([]Status{Complete, Incomplete, Error}, r.Status) {
		return errors.New("unsupported report schema or status")
	}
	if !slices.Contains([]APIChange{None, Additive, Breaking, Unknown}, r.APIChange) {
		return errors.New("invalid API class")
	}
	if !slices.Contains([]string{"breaking", "any", "never"}, r.Policy.FailOn) {
		return errors.New("invalid failure policy")
	}
	if !slices.Contains([]string{"module", "package", "file"}, r.Scope.Kind) {
		return errors.New("invalid scope")
	}
	if r.Scope.Kind == "file" {
		if r.Scope.FileMode == nil || !slices.Contains([]string{"package", "isolated"}, *r.Scope.FileMode) {
			return errors.New("file scope requires an explicit file mode")
		}
		if *r.Scope.FileMode == "isolated" && (len(r.Scope.Selectors.OldFiles) == 0 || len(r.Scope.Selectors.NewFiles) == 0) {
			return errors.New("isolated report requires explicit old/new file provenance")
		}
	} else if r.Scope.FileMode != nil {
		return errors.New("file mode is not applicable to module/package scope")
	}
	if (r.Scope.Kind != "file" || *r.Scope.FileMode != "isolated") && len(r.Scope.Selectors.OldFiles)+len(r.Scope.Selectors.NewFiles) > 0 {
		return errors.New("isolated file provenance conflicts with report scope")
	}
	if r.Coverage.WholeModules && r.Scope.Kind != "module" {
		return errors.New("package/file selection cannot certify whole-module coverage")
	}
	if r.Coverage.Analyzed < 0 || r.Coverage.Requested < 0 || r.Coverage.Unavailable < 0 {
		return errors.New("negative coverage")
	}
	if r.Coverage.Requested != len(r.Modules)*len(r.Contexts) ||
		r.Coverage.Analyzed != r.Coverage.Requested-r.Coverage.Unavailable {
		return errors.New("coverage does not account for every module and build context pair")
	}
	if r.Status == Complete {
		if !r.Coverage.CompleteForSelection || r.Coverage.Unavailable != 0 || r.Coverage.Analyzed != r.Coverage.Requested {
			return errors.New("complete report has incomplete coverage")
		}
	} else if r.APIChange != Unknown || r.Coverage.CompleteForSelection {
		return errors.New("incomplete analysis cannot certify compatibility")
	}
	for _, input := range []Input{r.Inputs.Old, r.Inputs.New} {
		if !slices.Contains([]string{"git", "directory"}, input.Kind) || input.ID == "" ||
			(input.Kind == "git" && (input.AnchorID == nil || *input.AnchorID == "")) ||
			(input.Kind == "directory" && input.AnchorID != nil) {
			return errors.New("invalid input identity")
		}
	}
	contexts := map[string]bool{}
	if r.Status == Complete && (len(r.Contexts) == 0 || len(r.Modules) == 0) {
		return errors.New("complete analysis requires modules and contexts")
	}
	for _, c := range r.Contexts {
		if c.ID == "" || contexts[c.ID] || c.GoVersion == "" || c.GOOS == "" || c.GOARCH == "" {
			return errors.New("invalid or duplicate build context")
		}
		contexts[c.ID] = true
	}
	var summary, dependencies Counts
	ids := map[string]bool{}
	for _, c := range r.Changes {
		if !slices.Contains([]Compatibility{Incompatible, Compatible, Informational, Unqualified}, c.Compatibility) ||
			!slices.Contains([]Origin{Direct, Exposed, DependencyOnly}, c.Origin) || c.RuleID == "" || c.Reason == "" ||
			c.ID != c.StableID() || ids[c.ID] || len(c.Contexts) == 0 {
			return fmt.Errorf("invalid change %q", c.ID)
		}
		ids[c.ID] = true
		for _, context := range c.Contexts {
			if !contexts[context] {
				return fmt.Errorf("undeclared change context %q", context)
			}
		}
		for side, location := range map[string]*Location{"old": c.OldLocation, "new": c.NewLocation} {
			if location != nil && (location.Line < 1 || location.Column < 1 ||
				location.Side != side || !fs.ValidPath(location.File) || location.File == "." || strings.Contains(location.File, "\\")) {
				return errors.New("invalid logical source location")
			}
		}
		if strings.HasPrefix(c.RuleID, "requirement.") && (c.Compatibility != Informational || c.Origin != Direct || c.Details.Old == nil || c.Details.New == nil) {
			return errors.New("invalid requirement observation")
		}
		if err := c.Details.validate(c.RuleID); err != nil {
			return fmt.Errorf("invalid change %q details: %w", c.ID, err)
		}
		if c.Origin == DependencyOnly {
			addCount(&dependencies, c.Compatibility)
		} else {
			addCount(&summary, c.Compatibility)
		}
	}
	if summary != r.Summary || dependencies != r.DependencySummary {
		return errors.New("report counts do not match unfiltered changes")
	}
	if r.Status == Complete && summary.Unknown+dependencies.Unknown != 0 {
		return errors.New("unqualified findings require incomplete analysis")
	}
	want := impact(r.Changes, "")
	if r.Status != Complete {
		want = Unknown
	}
	if r.APIChange != want {
		return errors.New("API class does not match proven public impact")
	}
	moduleKeys := map[string]bool{}
	for _, m := range r.Modules {
		if m.Key == "" || moduleKeys[m.Key] || (m.VersionAdvice.BaselineVersion != nil && !semver.IsValid(*m.VersionAdvice.BaselineVersion)) {
			return errors.New("invalid module key or baseline version")
		}
		moduleKeys[m.Key] = true
		if !slices.Contains([]Status{Complete, Incomplete, Error}, m.Status) || (r.Status == Complete && m.Status != Complete) {
			return errors.New("module status does not match the report")
		}
		want := r.withAdvice(m)
		if m.APIChange != want.APIChange || m.MinimumAPIBump != want.MinimumAPIBump ||
			m.VersionAdvice.Basis != want.VersionAdvice.Basis || m.VersionAdvice.Scope != want.VersionAdvice.Scope ||
			!slices.Equal(m.VersionAdvice.Caveats, want.VersionAdvice.Caveats) {
			return errors.New("module advice does not match coverage and public impact")
		}
	}
	for _, change := range r.Changes {
		if !moduleKeys[change.Module] {
			return errors.New("finding references an undeclared module")
		}
	}
	return nil
}

func (r Result) ExitCode() int {
	if r.Validate() != nil || r.Status != Complete {
		return 2
	}
	if r.Policy.FailOn == "never" {
		return 0
	}
	counts := r.Summary
	if r.Policy.CompareImports {
		counts.Breaking += r.DependencySummary.Breaking
		counts.Compatible += r.DependencySummary.Compatible
		counts.Informational += r.DependencySummary.Informational
	}
	if counts.Breaking > 0 || (r.Policy.FailOn == "any" && counts.Compatible+counts.Informational > 0) {
		return 1
	}
	return 0
}
