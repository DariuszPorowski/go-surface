package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dariuszporowski/go-surface/internal/diff"
	"github.com/dariuszporowski/go-surface/internal/testutil"
	"github.com/dariuszporowski/go-surface/surface"
)

func TestActionEventAndSelectorMapping(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "event.json", `{"pull_request":{"base":{"sha":"1111111111111111111111111111111111111111"},"head":{"sha":"2222222222222222222222222222222222222222"},"merge_commit_sha":"9999999999999999999999999999999999999999"},"merge_group":{"base_sha":"4444444444444444444444444444444444444444","head_sha":"5555555555555555555555555555555555555555"}}`)
	for _, tc := range []struct{ event, mode, wantMode, wantHead string }{
		{"pull_request", "", "merge-base", "2222222222222222222222222222222222222222"},
		{"pull_request", "direct", "direct", "2222222222222222222222222222222222222222"},
		{"pull_request", "merge-result", "direct", "3333333333333333333333333333333333333333"},
		{"merge_group", "", "direct", "5555555555555555555555555555555555555555"},
	} {
		env := map[string]string{"GITHUB_EVENT_NAME": tc.event, "GITHUB_EVENT_PATH": filepath.Join(root, "event.json"), "GO_SURFACE_INPUT_MODE": tc.mode,
			"GITHUB_SHA": "3333333333333333333333333333333333333333"}
		get := func(name string) string { return env[name] }
		request, err := actionRequest(get)
		if err != nil || request.Mode != surface.Mode(tc.wantMode) || request.New.Ref != tc.wantHead {
			t.Fatalf("event mapping: %+v %v", request, err)
		}

		env["GITHUB_EVENT_NAME"] = "push"
		if _, err := actionRequest(get); err == nil {
			t.Fatal("push inferred unsafe defaults")
		}
		env["GO_SURFACE_INPUT_BASE_REF"] = "old"
		env["GO_SURFACE_INPUT_HEAD_REF"] = "new"
		env["GO_SURFACE_INPUT_MODE"] = "direct"
		if _, err := actionRequest(get); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{
		"GO_SURFACE_INPUT_OLD_DIR": "old space Ä", "GO_SURFACE_INPUT_NEW_DIR": "new space Ä",
		"GO_SURFACE_INPUT_SCOPE": "file", "GO_SURFACE_INPUT_FILE_MODE": "isolated",
		"GO_SURFACE_INPUT_OLD_FILES": `["old space.go"]`, "GO_SURFACE_INPUT_NEW_FILES": `["new space.go"]`,
		"GO_SURFACE_INPUT_CONTEXTS": `[{"goos":"linux","goarch":"386","tags":["go_surface_extra"],"cgo":false}]`,
		"GO_SURFACE_INPUT_OFFLINE":  "true", "GO_SURFACE_INPUT_FAIL_ON": "never", "GO_SURFACE_INPUT_COMPARE_IMPORTS": "true",
		"GO_SURFACE_INPUT_MAPPING": `{"modules":[{"key":"api","old":".","new":".","baselineVersion":"v1.2.3"}]}`,
	}
	get := func(name string) string { return env[name] }
	request, err := actionRequest(get)
	if err != nil || request.Load.NewFiles[0] != "new space.go" || request.Contexts[0].GOARCH != "386" ||
		!request.Policy.Offline || !request.Policy.CompareImports || request.Load.Mapping.Modules[0].BaselineVersion == nil {
		t.Fatalf("structured selectors lost: %+v %v", request, err)
	}
	env["GO_SURFACE_INPUT_TARGETS"] = `["linux/amd64"]`
	if _, err := actionRequest(get); err == nil {
		t.Fatal("context conflict accepted")
	}
	delete(env, "GO_SURFACE_INPUT_TARGETS")
	env["GO_SURFACE_INPUT_OLD_FILES"] = "not a JSON array"
	if _, err := actionRequest(get); err == nil {
		t.Fatal("malformed selector accepted")
	}
	env["GO_SURFACE_INPUT_OLD_FILES"] = `["old space.go"]`
	env["GO_SURFACE_INPUT_TARGETS"] = `[""]`
	if _, err := actionRequest(get); err == nil {
		t.Fatal("explicit empty target accepted")
	}
	delete(env, "GO_SURFACE_INPUT_TARGETS")
	env["GO_SURFACE_INPUT_FILES"] = "null"
	if _, err := actionRequest(get); err == nil {
		t.Fatal("null selector accepted as array")
	}
}

func TestActionRejectsEmptyContextFile(t *testing.T) {
	root := t.TempDir()
	env := map[string]string{
		"GO_SURFACE_INPUT_OLD_DIR": root, "GO_SURFACE_INPUT_NEW_DIR": root,
		"GO_SURFACE_INPUT_CONTEXTS_FILE": filepath.Join(root, "contexts.json"),
	}
	for _, data := range []string{`[]`, `null`, `[{"cgos":true}]`, `[] {}`} {
		testutil.Write(t, root, "contexts.json", data)
		if _, err := actionRequest(func(name string) string { return env[name] }); err == nil {
			t.Errorf("silently accepted contexts-file %s", data)
		}
	}
}

func TestActionIndependentRoots(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "event.json", `{"pull_request":{"base":{"sha":"1111111111111111111111111111111111111111"},"head":{"sha":"2222222222222222222222222222222222222222"}}}`)
	event := filepath.Join(root, "event.json")
	for _, tc := range []struct {
		name     string
		env      map[string]string
		old, new surface.Source
		mode     surface.Mode
	}{
		{"pull-request-default-roots", map[string]string{"GITHUB_EVENT_NAME": "pull_request", "GITHUB_EVENT_PATH": event},
			surface.Source{Kind: "git", Root: ".", Ref: "1111111111111111111111111111111111111111"},
			surface.Source{Kind: "git", Root: ".", Ref: "2222222222222222222222222222222222222222"}, "merge-base"},
		{"pull-request-old-root-only", map[string]string{"GITHUB_EVENT_NAME": "pull_request", "GITHUB_EVENT_PATH": event,
			"GO_SURFACE_INPUT_REPO_PATH": "shared", "GO_SURFACE_INPUT_OLD_ROOT": "baseline repo"},
			surface.Source{Kind: "git", Root: "baseline repo", Ref: "1111111111111111111111111111111111111111"},
			surface.Source{Kind: "git", Root: "shared", Ref: "2222222222222222222222222222222222222222"}, "merge-base"},
		{"separate-git-roots", map[string]string{"GITHUB_EVENT_NAME": "push", "GO_SURFACE_INPUT_MODE": "direct",
			"GO_SURFACE_INPUT_REPO_PATH": "sentinel", "GO_SURFACE_INPUT_OLD_ROOT": "old repo Ä", "GO_SURFACE_INPUT_NEW_ROOT": "new repo",
			"GO_SURFACE_INPUT_BASE_REF": "refs/heads/release", "GO_SURFACE_INPUT_HEAD_REF": "refs/heads/trunk"},
			surface.Source{Kind: "git", Root: "old repo Ä", Ref: "refs/heads/release"},
			surface.Source{Kind: "git", Root: "new repo", Ref: "refs/heads/trunk"}, "direct"},
		{"git-to-local", map[string]string{"GITHUB_EVENT_NAME": "push", "GO_SURFACE_INPUT_REPO_PATH": "sentinel",
			"GO_SURFACE_INPUT_OLD_ROOT": "repo", "GO_SURFACE_INPUT_BASE_REF": "v1", "GO_SURFACE_INPUT_NEW_DIR": "candidate"},
			surface.Source{Kind: "git", Root: "repo", Ref: "v1"}, surface.Source{Kind: "directory", Root: "candidate"}, "direct"},
		{"local-to-git-with-fallback", map[string]string{"GITHUB_EVENT_NAME": "pull_request", "GITHUB_EVENT_PATH": event,
			"GO_SURFACE_INPUT_REPO_PATH": "repo", "GO_SURFACE_INPUT_OLD_DIR": "baseline", "GO_SURFACE_INPUT_HEAD_REF": "HEAD"},
			surface.Source{Kind: "directory", Root: "baseline"}, surface.Source{Kind: "git", Root: "repo", Ref: "HEAD"}, "direct"},
		{"git-url-fallback", map[string]string{"GITHUB_EVENT_NAME": "push", "GO_SURFACE_INPUT_REPO_PATH": "https://example.invalid/repo.git",
			"GO_SURFACE_INPUT_BASE_REF": "v1", "GO_SURFACE_INPUT_HEAD_REF": "main"},
			surface.GitSource("https://example.invalid/repo.git", "v1"), surface.GitSource("https://example.invalid/repo.git", "main"), "direct"},
		{"git-url-to-local", map[string]string{"GITHUB_EVENT_NAME": "push", "GO_SURFACE_INPUT_OLD_ROOT": "git@example.invalid:owner/repo.git",
			"GO_SURFACE_INPUT_BASE_REF": "refs/tags/v1", "GO_SURFACE_INPUT_NEW_DIR": "candidate"},
			surface.GitSource("git@example.invalid:owner/repo.git", "refs/tags/v1"), surface.DirectorySource("candidate"), "direct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := actionRequest(func(name string) string { return tc.env[name] })
			if err != nil || request.Old != tc.old || request.New != tc.new || request.Mode != tc.mode {
				t.Fatalf("root mapping: %+v %+v %s %v", request.Old, request.New, request.Mode, err)
			}
		})
	}
	for _, env := range []map[string]string{
		{"GITHUB_EVENT_NAME": "push", "GO_SURFACE_INPUT_OLD_DIR": "baseline", "GO_SURFACE_INPUT_OLD_ROOT": "repo", "GO_SURFACE_INPUT_HEAD_REF": "HEAD"},
		{"GITHUB_EVENT_NAME": "push", "GO_SURFACE_INPUT_NEW_DIR": "candidate", "GO_SURFACE_INPUT_NEW_ROOT": "repo", "GO_SURFACE_INPUT_BASE_REF": "v1"},
		{"GITHUB_EVENT_NAME": "pull_request", "GITHUB_EVENT_PATH": event, "GO_SURFACE_INPUT_OLD_DIR": "baseline", "GO_SURFACE_INPUT_NEW_ROOT": "repo"},
		{"GITHUB_EVENT_NAME": "pull_request", "GITHUB_EVENT_PATH": event, "GO_SURFACE_INPUT_OLD_ROOT": "repo", "GO_SURFACE_INPUT_NEW_DIR": "candidate"},
		{"GITHUB_EVENT_NAME": "push", "GO_SURFACE_INPUT_REPO_PATH": "https://example.invalid/repo.git",
			"GO_SURFACE_INPUT_BASE_REF": "v1", "GO_SURFACE_INPUT_HEAD_REF": "main", "GO_SURFACE_INPUT_OFFLINE": "true"},
	} {
		if request, err := actionRequest(func(name string) string { return env[name] }); err == nil {
			t.Fatalf("conflicting or ref-less mixed roots accepted: %v -> %+v", env, request)
		}
	}
}

func TestActionRejectsIgnoredFileMode(t *testing.T) {
	for _, scope := range []string{"module", "package"} {
		for _, mode := range []string{"isolated", "invalid"} {
			t.Run(scope+"/"+mode, func(t *testing.T) {
				env := map[string]string{
					"GO_SURFACE_INPUT_OLD_DIR":   "old",
					"GO_SURFACE_INPUT_NEW_DIR":   "new",
					"GO_SURFACE_INPUT_SCOPE":     scope,
					"GO_SURFACE_INPUT_FILE_MODE": mode,
				}
				if scope == "package" {
					env["GO_SURFACE_INPUT_PACKAGES"] = `["."]`
				}
				if _, err := actionRequest(func(name string) string { return env[name] }); err == nil {
					t.Fatal("file-mode silently ignored outside file scope")
				}
			})
		}
	}
}

func TestGitHubPublicationAndCaps(t *testing.T) {
	var result diff.Result
	if err := json.Unmarshal(testutil.ContractJSON(t), &result); err != nil {
		t.Fatal(err)
	}
	result.Changes = []diff.Change{{RuleID: "fixture.break", Compatibility: diff.Incompatible, Module: ".", Origin: diff.Direct, Contexts: []string{"host"},
		Reason: strings.Repeat("Ä`|\n::warning::\x1b", 20000)}}
	result.Canonicalize()
	root := t.TempDir()
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, root, "report.json", string(data))
	reportPath := filepath.Join(root, "report.json")
	outputPath, summaryPath := filepath.Join(root, "output"), filepath.Join(root, "summary")
	if err := publishGitHub(reportPath, outputPath, summaryPath, 1, true); err != nil {
		t.Fatal(err)
	}
	outputs := testutil.Outputs(t, outputPath)
	if outputs["semver-type"] != "major" || outputs["analysis-complete"] != "true" || outputs["output-truncated"] != "true" ||
		len(outputs["output"]) > legacyLimit || !utf8.ValidString(outputs["output"]) || outputs["summary-truncated"] != "true" {
		t.Fatalf("publication/cap contract: %+v", outputs)
	}
	summary, err := os.ReadFile(summaryPath)
	if err != nil || len(summary) > summaryLimit || bytes.Contains(summary, []byte{27}) {
		t.Fatal("unsafe/oversized summary")
	}
	if err := publishGitHub(reportPath, outputPath, summaryPath, 2, true); err != nil {
		t.Fatal(err)
	}
	outputs = testutil.Outputs(t, outputPath)
	if outputs["semver-type"] != "" || outputs["analysis-complete"] != "false" || outputs["api-change"] != "unknown" ||
		outputs["status"] != "error" || outputs["report-path"] != reportPath {
		t.Fatal("operational error yielded major/pass advice")
	}
	// The saved report is reconciled with the actual exit before publication.
	savedReport := func(cause string) {
		t.Helper()
		var saved diff.Result
		if err := readJSON(reportPath, &saved); err != nil || saved.Validate() != nil || saved.Status != diff.Error || saved.APIChange != diff.Unknown ||
			saved.Coverage.CompleteForSelection || len(saved.Changes) != 1 || saved.Changes[0].ID != result.Changes[0].ID || saved.Modules[0].MinimumAPIBump != "unknown" ||
			!slices.ContainsFunc(saved.Diagnostics, func(d diff.Diagnostic) bool { return d.Code == cause }) {
			t.Fatalf("saved report does not carry %s: %+v, err=%v", cause, saved, err)
		}
	}
	savedReport("execution.failed")
	restore := func() {
		t.Helper()
		testutil.Write(t, root, "report.json", string(data))
	}
	directory := t.TempDir()
	for _, failure := range []struct{ output, summary string }{{outputPath, directory}, {directory, summaryPath}} {
		restore()
		before, _ := os.ReadFile(outputPath)
		if err := publishGitHub(reportPath, failure.output, failure.summary, 1, true); err == nil {
			t.Fatal("mandatory summary/output failure suppressed")
		}
		after, _ := os.ReadFile(outputPath)
		if bytes.Contains(after[len(before):], []byte("analysis-complete")) {
			t.Fatal("completion marker written after a delivery failure")
		}
	}
	restore()
	before, _ := os.ReadFile(outputPath)
	if err := publishGitHub(reportPath, outputPath, summaryPath, 0, true); err == nil {
		t.Fatal("report/process mismatch accepted")
	}
	after, _ := os.ReadFile(outputPath)
	if !bytes.Equal(before, after) {
		t.Fatal("invalid result published partial success")
	}
	testutil.Write(t, root, "bad.json", `{"schemaVersion":99}`)
	if err := publishGitHub(filepath.Join(root, "bad.json"), outputPath, summaryPath, 0, true); err == nil {
		t.Fatal("unsupported schema accepted")
	}
	// A required field that decodes to its zero value is still missing.
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "schemaVersion")
	missing, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, root, "missing.json", string(missing))
	if err := publishGitHub(filepath.Join(root, "missing.json"), outputPath, summaryPath, 1, true); err == nil || !strings.Contains(err.Error(), "missing fields") {
		t.Fatalf("report without schemaVersion accepted: %v", err)
	}
	for _, scope := range []string{"package", "file"} {
		result.Scope.Kind = scope
		if scope == "file" {
			result.Scope.FileMode = new("package")
		}
		result.Coverage.WholeModules = false
		result.Canonicalize()
		data, _ := json.Marshal(result)
		testutil.Write(t, root, "report.json", string(data))
		if err := publishGitHub(reportPath, outputPath, "", 1, false); err != nil {
			t.Fatal(err)
		}
		if testutil.Outputs(t, outputPath)["semver-type"] != "" {
			t.Fatal("partial coverage yielded repository semver")
		}
	}
	for _, baseline := range []string{"v0.9.0", "v1.0.0-rc.1"} {
		result.Scope.Kind = "module"
		result.Scope.FileMode = nil
		result.Coverage.WholeModules = true
		result.Modules[0].VersionAdvice.BaselineVersion = new(baseline)
		result.Canonicalize()
		data, _ := json.Marshal(result)
		testutil.Write(t, root, "report.json", string(data))
		if err := publishGitHub(reportPath, outputPath, "", 1, true); err != nil {
			t.Fatal(err)
		}
		if testutil.Outputs(t, outputPath)["semver-type"] != "" {
			t.Fatal("v0/prerelease advice presented as stable semver")
		}
	}
	result.Modules[0].VersionAdvice.BaselineVersion = nil
	second := result.Modules[0]
	second.Key = "other"
	result.Modules = append(result.Modules, second)
	result.Coverage.Requested, result.Coverage.Analyzed = 2, 2
	result.Canonicalize()
	data, _ = json.Marshal(result)
	testutil.Write(t, root, "report.json", string(data))
	if err := publishGitHub(reportPath, outputPath, "", 1, true); err != nil {
		t.Fatal(err)
	}
	if testutil.Outputs(t, outputPath)["semver-type"] != "" {
		t.Fatal("multiple modules yielded repository semver")
	}
}

func TestGitHubPublishesIncompleteAnalysis(t *testing.T) {
	var result diff.Result
	if err := json.Unmarshal(testutil.ContractJSON(t), &result); err != nil {
		t.Fatal(err)
	}
	// One of two requested build contexts could not be analyzed.
	result.Status, result.Modules[0].Status = diff.Incomplete, diff.Incomplete
	result.Contexts = append(result.Contexts, diff.BuildContext{ID: "cgo", GoVersion: "go1.27.0", GOOS: "windows", GOARCH: "amd64", Cgo: true, Tags: []string{}})
	result.Coverage.Requested, result.Coverage.Unavailable, result.Coverage.CompleteForSelection = 2, 1, false
	result.Diagnostics = []diff.Diagnostic{{Code: "analysis.unavailable", Message: "missing C compiler", Context: new("cgo")}}
	result.Canonicalize()
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	testutil.Write(t, root, "report.json", string(data))
	reportPath, outputPath := filepath.Join(root, "report.json"), filepath.Join(root, "output")
	if err := publishGitHub(reportPath, outputPath, filepath.Join(root, "summary"), 2, true); err != nil {
		t.Fatal(err)
	}
	outputs := testutil.Outputs(t, outputPath)
	if outputs["status"] != "incomplete" || outputs["api-change"] != "unknown" || outputs["semver-type"] != "" || outputs["analysis-complete"] != "false" {
		t.Fatalf("incomplete analysis published as %+v", outputs)
	}
	// An incomplete analysis is the analyzer's own outcome, not an execution
	// failure, so the saved report stays as the analyzer wrote it.
	if saved, err := os.ReadFile(reportPath); err != nil || !bytes.Equal(saved, data) {
		t.Fatalf("incomplete report rewritten: %v", err)
	}
}
