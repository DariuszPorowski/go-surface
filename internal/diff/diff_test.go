package diff

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/testutil"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func contractResult(t testing.TB) Result {
	t.Helper()
	var r Result
	if err := json.Unmarshal(testutil.ContractJSON(t), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

type ruleDetailFixture struct {
	name   string
	result Result
	valid  bool
}

// ruleDetailFixtures returns one-change reports for the typed-details contract
// that Result.Validate and the published schema must both enforce.
func ruleDetailFixtures(t testing.TB) []ruleDetailFixture {
	t.Helper()
	var fixtures []ruleDetailFixture
	add := func(name, rule string, details Details, valid bool) {
		r := contractResult(t)
		r.Changes = []Change{{RuleID: rule, Module: ".", Compatibility: Incompatible, Origin: Direct,
			Contexts: []string{"host"}, Details: details, Reason: "fixture"}}
		r.Canonicalize()
		fixtures = append(fixtures, ruleDetailFixture{name, r, valid})
	}
	value := func(rule, field string) Details {
		switch field {
		case "old":
			if rule == "type.parameter.arity.changed" {
				return Details{Old: new("1")}
			}
			return Details{Old: new("before")}
		case "new":
			if rule == "type.parameter.arity.changed" {
				return Details{New: new("2")}
			}
			return Details{New: new("after")}
		case "typeParameter":
			return Details{TypeParameter: new(0)}
		case "oldConstraint":
			return Details{OldConstraint: new("any")}
		case "newConstraint":
			return Details{NewConstraint: new("comparable")}
		case "member":
			return Details{Member: new("M")}
		}
		t.Fatalf("unknown detail field %s", field)
		return Details{}
	}
	merge := func(a, b Details) Details {
		return Details{Old: cmp.Or(b.Old, a.Old), New: cmp.Or(b.New, a.New), TypeParameter: cmp.Or(b.TypeParameter, a.TypeParameter),
			OldConstraint: cmp.Or(b.OldConstraint, a.OldConstraint), NewConstraint: cmp.Or(b.NewConstraint, a.NewConstraint), Member: cmp.Or(b.Member, a.Member)}
	}
	for _, rule := range slices.Sorted(maps.Keys(RuleDetails)) {
		fields := RuleDetails[rule]
		complete := Details{}
		for _, field := range fields {
			complete = merge(complete, value(rule, field))
		}
		add(rule+"/complete", rule, complete, true)
		for _, missing := range fields {
			partial := Details{}
			for _, field := range fields {
				if field != missing {
					partial = merge(partial, value(rule, field))
				}
			}
			add(rule+"/missing-"+missing, rule, partial, false)
		}
	}
	add("arity/non-numeric", "type.parameter.arity.changed", Details{Old: new("one"), New: new("2")}, false)
	add("constraint/negative-index", "type.parameter.constraint.narrowed",
		Details{TypeParameter: new(-1), OldConstraint: new("any"), NewConstraint: new("comparable")}, false)
	add("constraint/empty", "type.constraint.changed", Details{OldConstraint: new(""), NewConstraint: new("comparable")}, false)
	add("member/empty", "field.removed", Details{Member: new("")}, false)
	add("lifecycle/added-without-old", "package.added", Details{New: new("example.com/api/extra")}, true)
	add("lifecycle/removed-without-new", "module.removed", Details{Old: new("example.com/api")}, true)
	add("unclassified/without-details", "apidiff.unclassified", Details{}, true)
	add("other-package-subject/without-details", "declaration.removed", Details{}, true)
	return fixtures
}

func TestResultContract(t *testing.T) {
	r := contractResult(t)
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	r.Changes = []Change{{RuleID: "requirement.go", Module: ".", Compatibility: Informational,
		Origin: Direct, Contexts: []string{"host"}, Details: Details{Old: new("1.26"), New: new("1.27")}, Reason: "Go requirement raised"}}
	r.Canonicalize()
	if r.APIChange != None || r.Summary.Informational != 1 || r.Modules[0].MinimumAPIBump != "none" {
		t.Fatalf("requirement treated as API: %+v", r)
	}
	r.Policy.FailOn = "any"
	if r.ExitCode() != 1 {
		t.Fatal("requirement should trigger any policy")
	}
	encoded, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Result
	if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.Validate() != nil {
		t.Fatalf("round trip: %v", err)
	}
	r.Summary.Informational = 0
	if r.Validate() == nil {
		t.Fatal("accepted inconsistent counts")
	}
	for _, fixture := range ruleDetailFixtures(t) {
		if err := fixture.result.Validate(); (err == nil) != fixture.valid {
			t.Errorf("%s: valid=%v, err=%v", fixture.name, fixture.valid, err)
		}
	}

	failed := contractResult(t)
	failed.Changes = []Change{{RuleID: "object.removed", Module: ".", Compatibility: Incompatible, Origin: Direct, Contexts: []string{"host"}, Reason: "removed"}}
	failed.Canonicalize()
	coverage, id, diagnostics := failed.Coverage, failed.Changes[0].ID, len(failed.Diagnostics)
	for range 2 {
		failed.MarkExecutionFailure("execution.cleanup", "analysis snapshot cleanup failed")
	}
	if err := failed.Validate(); err != nil || failed.Status != Error || failed.APIChange != Unknown || failed.Coverage.CompleteForSelection ||
		failed.Coverage.Analyzed != coverage.Analyzed || failed.Coverage.Requested != coverage.Requested ||
		len(failed.Changes) != 1 || failed.Changes[0].ID != id || failed.Summary.Breaking != 1 || len(failed.Diagnostics) != diagnostics+1 {
		t.Fatalf("execution failure lost or certified facts: %+v, err=%v", failed, err)
	}
	for _, policy := range []string{"breaking", "any", "never"} {
		failed.Policy.FailOn = policy
		if code := failed.ExitCode(); code != 2 {
			t.Fatalf("execution failure exit %d under %s", code, policy)
		}
	}
}

func TestResultRejectsContradictoryEvidence(t *testing.T) {
	r := contractResult(t)
	r.Coverage.Requested, r.Coverage.Analyzed = 0, 0
	if r.Validate() == nil || r.ExitCode() != 2 {
		t.Fatal("a complete report cannot omit the requested module/context pair")
	}
	r.Status, r.Coverage.Requested, r.Coverage.CompleteForSelection = Incomplete, 1, false
	r.Canonicalize()
	if r.Validate() == nil {
		t.Fatal("a requested pair must be analyzed or unavailable even in an incomplete report")
	}
	r = contractResult(t)
	r.Modules[0].Status = Incomplete
	r.Canonicalize()
	if r.Validate() == nil || r.ExitCode() != 2 {
		t.Fatal("a report with an incomplete module must not pass")
	}
	r = contractResult(t)
	r.Changes = []Change{{RuleID: "declaration.removed", Module: ".", Compatibility: Incompatible, Origin: Direct,
		Contexts: []string{"host"}, Reason: "removed", OldLocation: &Location{"old", "pkg/api.go", 1, 1}}}
	r.Canonicalize()
	for _, file := range []string{"", ".", "..", "pkg/../api.go", "/api.go"} {
		r.Changes[0].OldLocation.File = file
		if r.Validate() == nil {
			t.Errorf("accepted non-module-relative location %q", file)
		}
	}
	r.Changes[0].OldLocation = &Location{"new", "pkg/api.go", 1, 1}
	if r.Validate() == nil {
		t.Fatal("accepted a new-side position as the old declaration")
	}
}

func TestAdviceTruthTable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version *string
		whole   bool
		status  Status
		failure bool
		want    string
	}{
		{"stable", new("v1.2.3"), true, Complete, false, "major"},
		{"stable-build-metadata", new("v1.2.3+2026-01-01"), true, Complete, false, "major"},
		{"unverified", nil, true, Complete, false, "major"},
		{"v0", new("v0.2.3"), true, Complete, false, "unknown"},
		{"v0-major", new("v0"), true, Complete, false, "unknown"},
		{"prerelease", new("v1.2.3-rc.1"), true, Complete, false, "unknown"},
		{"selection", nil, false, Complete, false, "unknown"},
		{"incomplete", nil, true, Incomplete, false, "unknown"},
		{"incomplete-selection", nil, false, Incomplete, false, "unknown"},
		{"execution-failure", new("v1.2.3"), true, Complete, true, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := contractResult(t)
			r.Status, r.Coverage.WholeModules = tc.status, tc.whole
			r.Coverage.CompleteForSelection = tc.status == Complete
			r.Modules[0].VersionAdvice.BaselineVersion = tc.version
			r.Changes = []Change{{RuleID: "object.removed", Module: ".", Compatibility: Incompatible, Origin: Direct, Contexts: []string{"host"}, Reason: "removed"}}
			r.Canonicalize()
			if tc.failure {
				r.MarkExecutionFailure("execution.worker", "analysis worker failed after reporting")
				if r.Modules[0].APIChange != Unknown || !slices.Contains(r.Modules[0].VersionAdvice.Caveats, "incomplete-analysis") {
					t.Fatalf("execution failure kept module impact: %+v", r.Modules[0])
				}
			}
			scope := "whole-module"
			if !tc.whole {
				scope = "selection"
			}
			if err := r.Validate(); err != nil || r.Modules[0].MinimumAPIBump != tc.want || r.Modules[0].VersionAdvice.Scope != scope {
				t.Fatalf("advice=%+v, err=%v", r.Modules[0], err)
			}
		})
	}
}

func TestStableIdentity(t *testing.T) {
	c := Change{RuleID: "object.removed", Module: ".", Contexts: []string{"host"}, Details: Details{Old: new("exact")}}
	id := c.StableID()
	c.Reason, c.OldLocation = "different prose", &Location{"old", "api.go", 42, 1}
	if c.StableID() != id {
		t.Fatal("identity depends on prose/location")
	}
}

func TestCoverageRegistry(t *testing.T) {
	cases := testutil.Cases(t)
	families, ids := map[string]bool{}, map[string]bool{}
	for _, c := range cases {
		if ids[c.ID] || c.Owner == "" || c.Context == "" || (c.Witness == "" && c.Exception == "") ||
			!slices.Contains([]string{"none", "compatible", "breaking", "informational", "error", "incomplete"}, c.Expected) {
			t.Fatalf("invalid case %+v", c)
		}
		families[c.Family], ids[c.ID] = true, true
	}
	const familyCount = 19
	if len(families) != familyCount {
		t.Fatalf("coverage registry contains %d families, want %d", len(families), familyCount)
	}
	for i := 1; i <= familyCount; i++ {
		if !families[fmt.Sprintf("CF-%02d", i)] {
			t.Fatalf("missing family CF-%02d", i)
		}
	}
}

func TestPublishedSchema(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "schemas", "report-v0.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("report-v0.schema.json", document); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("report-v0.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	data, err = json.Marshal(contractResult(t))
	if err != nil {
		t.Fatal(err)
	}
	var valid map[string]any
	if err := json.Unmarshal(data, &valid); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(valid); err != nil {
		t.Fatalf("valid result rejected by shipped schema: %v", err)
	}
	empty := maps.Clone(valid)
	empty["coverage"] = map[string]any{"requested": 0, "analyzed": 0, "unavailable": 0, "completeForSelection": true, "wholeModules": true}
	if schema.Validate(empty) == nil {
		t.Fatal("schema accepted a complete report with no analyzed pairs")
	}
	for _, field := range []string{"tool", "contexts", "scope", "coverage", "changes", "diagnostics", "summary"} {
		malformed := map[string]any{}
		for key, value := range valid {
			if key != field {
				malformed[key] = value
			}
		}
		if schema.Validate(malformed) == nil {
			t.Fatalf("schema accepted missing %s", field)
		}
	}
	valid["apiChange"] = "invented"
	if schema.Validate(valid) == nil {
		t.Fatal("schema accepted undeclared enum")
	}
	for _, fixture := range ruleDetailFixtures(t) {
		data, err := json.Marshal(fixture.result)
		if err != nil {
			t.Fatal(err)
		}
		var document any
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(document); (err == nil) != fixture.valid {
			t.Errorf("schema %s: valid=%v, err=%v", fixture.name, fixture.valid, err)
		}
	}
}
