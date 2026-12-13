package cmd

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dariuszporowski/go-surface/internal/diff"
	"github.com/dariuszporowski/go-surface/internal/report"
	"github.com/dariuszporowski/go-surface/surface"
	"github.com/spf13/cobra"
)

const legacyLimit = 32 * 1024
const summaryLimit = 128 * 1024

// githubAdapter versions the contract between action/index.mjs and the
// gsfc github commands: their flags and the GO_SURFACE_INPUT_* variables.
// Change it, and GITHUB_ADAPTER in action/index.mjs, whenever that
// contract changes.
const githubAdapter = "1"

func githubCommand(metadata Metadata) *cobra.Command {
	var adapter string
	group := &cobra.Command{Use: "github", Short: "Internal adapter for the go-surface GitHub Action", Hidden: true,
		PersistentPreRunE: func(*cobra.Command, []string) error {
			if adapter != githubAdapter {
				return fmt.Errorf("gsfc %s implements GitHub Action adapter %s, not %q; install the gsfc release that matches the Action", metadata.Version, githubAdapter, adapter)
			}
			return nil
		}}
	group.PersistentFlags().StringVar(&adapter, "adapter", "", "GitHub Action adapter version the caller implements")
	var destination string
	request := &cobra.Command{Use: "request", Args: cobra.NoArgs, Short: "Normalize Action inputs from explicit GO_SURFACE_INPUT_* environment data",
		RunE: func(c *cobra.Command, _ []string) error {
			if destination == "" {
				return errors.New("request requires --output")
			}
			normalized, err := actionRequest(os.Getenv)
			if err != nil {
				return err
			}
			normalized.Tool = surface.Tool{Version: metadata.Version, Revision: metadata.Revision, Engine: diff.EngineID, Policy: diff.PolicyID}
			data, err := json.Marshal(normalized)
			if err != nil {
				return err
			}
			file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, writeErr := io.Copy(file, bytes.NewReader(data))
			return errors.Join(writeErr, file.Close())
		}}
	request.Flags().StringVar(&destination, "output", "", "Fresh normalized-request file")
	var reportPath, outputPath, summaryPath string
	var exitCode int
	var show bool
	publish := &cobra.Command{Use: "publish", Args: cobra.NoArgs, Short: "Validate a fresh typed report and publish bounded environment-file outputs",
		RunE: func(c *cobra.Command, _ []string) error {
			return publishGitHub(reportPath, outputPath, summaryPath, exitCode, show)
		}}
	publish.Flags().StringVar(&reportPath, "report", "", "Fresh canonical JSON report")
	publish.Flags().StringVar(&outputPath, "output-file", "", "Explicit GitHub output file")
	publish.Flags().StringVar(&summaryPath, "summary-file", "", "Explicit GitHub step summary file")
	publish.Flags().IntVar(&exitCode, "exit-code", -1, "Exit code of the analysis process")
	publish.Flags().BoolVar(&show, "print-compatible", true, "Include compatible findings in human presentation")
	group.AddCommand(request, publish)
	return group
}

func input(getenv func(string) string, name, defaultValue string) string {
	value := getenv("GO_SURFACE_INPUT_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")))
	if value == "" {
		return defaultValue
	}
	return value
}

func inlineJSON[T any](value string, target *T) error {
	return decodeJSON(strings.NewReader(value), target)
}

func actionRequest(getenv func(string) string) (surface.Request, error) {
	var request surface.Request
	read := func(name, defaultValue string) string { return input(getenv, name, defaultValue) }
	request.Mode = surface.Mode(read("mode", ""))
	request.Load.Scope.Kind = surface.ScopeKind(read("scope", "module"))
	fileMode := surface.FileMode(read("file-mode", "package"))
	if request.Load.Scope.Kind == "file" {
		request.Load.Scope.FileMode = new(fileMode)
	} else if fileMode != surface.FileModePackage {
		return request, errors.New("file-mode requires file scope")
	}
	for _, item := range []struct {
		name   string
		target *[]string
	}{
		{"modules", &request.Load.Scope.Selectors.Modules}, {"packages", &request.Load.Scope.Selectors.Packages},
		{"files", &request.Load.Scope.Selectors.Files}, {"old-files", &request.Load.OldFiles}, {"new-files", &request.Load.NewFiles},
	} {
		if err := inlineJSON(read(item.name, "[]"), item.target); err != nil {
			return request, fmt.Errorf("%s must be a JSON string array: %w", item.name, err)
		}
	}
	for _, item := range []struct {
		name   string
		target *bool
	}{
		{"offline", &request.Policy.Offline}, {"compare-imports", &request.Policy.CompareImports}, {"include-internal", &request.Load.IncludeInternal},
	} {
		value, err := strconv.ParseBool(read(item.name, "false"))
		if err != nil {
			return request, fmt.Errorf("invalid %s boolean", item.name)
		}
		*item.target = value
	}
	request.Policy.FailOn = surface.FailOn(read("fail-on", "breaking"))
	if err := inlineJSON(read("mapping", "{}"), &request.Load.Mapping); err != nil {
		return request, fmt.Errorf("invalid mapping: %w", err)
	}
	if filename := read("mapping-file", ""); filename != "" {
		if read("mapping", "") != "" && read("mapping", "") != "{}" {
			return request, errors.New("mapping conflicts with mapping-file")
		}
		if err := readJSON(filename, &request.Load.Mapping); err != nil {
			return request, err
		}
	}
	if err := inlineJSON(read("contexts", "[]"), &request.Contexts); err != nil {
		return request, fmt.Errorf("invalid contexts: %w", err)
	}
	if filename := read("contexts-file", ""); filename != "" {
		if len(request.Contexts) > 0 {
			return request, errors.New("contexts conflicts with contexts-file")
		}
		if err := readJSON(filename, &request.Contexts); err != nil {
			return request, err
		}
		if len(request.Contexts) == 0 {
			return request, errors.New("contexts-file must list at least one build context")
		}
	}
	var tags, targets []string
	if err := inlineJSON(read("tags", "[]"), &tags); err != nil {
		return request, err
	}
	if err := inlineJSON(read("targets", "[]"), &targets); err != nil {
		return request, err
	}
	if slices.Contains(targets, "") {
		return request, errors.New("target cannot be empty")
	}
	cgo, err := strconv.ParseBool(read("cgo", "false"))
	if err != nil {
		return request, errors.New("invalid cgo boolean")
	}
	if len(request.Contexts) > 0 {
		if len(tags)+len(targets) > 0 || cgo {
			return request, errors.New("contexts conflicts with targets/tags/cgo")
		}
	} else {
		if len(targets) == 0 {
			targets = []string{""}
		}
		for _, target := range targets {
			build := surface.BuildContext{Cgo: cgo, Tags: tags}
			if target != "" {
				parts := strings.Split(target, "/")
				if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
					return request, errors.New("target must be GOOS/GOARCH")
				}
				build.GOOS, build.GOARCH = parts[0], parts[1]
			}
			request.Contexts = append(request.Contexts, build)
		}
	}
	base, head := read("base-ref", ""), read("head-ref", "")
	if request.Mode == "merge-result" && head != "" {
		return request, errors.New("merge-result requires pull_request event-derived head")
	}
	oldDir, newDir := read("old-dir", ""), read("new-dir", "")
	if getenv("GITHUB_EVENT_NAME") == "pull_request" && oldDir == "" && newDir == "" && request.Mode == "" {
		request.Mode = "merge-base"
	}
	oldRoot, newRoot := read("old-root", ""), read("new-root", "")
	if (oldDir != "" && (base != "" || oldRoot != "")) || (newDir != "" && (head != "" || newRoot != "")) {
		return request, errors.New("directory and Git inputs conflict on the same side")
	}
	if oldDir == "" && newDir == "" && (base == "" || head == "") {
		var event struct {
			PullRequest struct {
				Base struct {
					SHA string `json:"sha"`
				} `json:"base"`
				Head struct {
					SHA string `json:"sha"`
				} `json:"head"`
			} `json:"pull_request"`
			MergeGroup struct {
				Base string `json:"base_sha"`
				Head string `json:"head_sha"`
			} `json:"merge_group"`
		}
		eventName := getenv("GITHUB_EVENT_NAME")
		if eventName != "pull_request" && eventName != "merge_group" {
			return request, errors.New("this event requires explicit base-ref and head-ref (or directories)")
		}
		data, err := os.ReadFile(getenv("GITHUB_EVENT_PATH"))
		if err != nil {
			return request, err
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return request, err
		}
		defaultBase, defaultHead := event.MergeGroup.Base, event.MergeGroup.Head
		if eventName == "pull_request" {
			defaultBase, defaultHead = event.PullRequest.Base.SHA, event.PullRequest.Head.SHA
			if request.Mode == "merge-result" {
				// The test merge commit that actions/checkout fetches.
				defaultHead = getenv("GITHUB_SHA")
				request.Mode = "direct"
			}
		}
		if base == "" {
			base = defaultBase
		}
		if head == "" {
			head = defaultHead
		}
	}
	if request.Mode == "" {
		request.Mode = "direct"
	}
	if request.Mode == "merge-result" {
		return request, errors.New("merge-result requires pull_request event-derived head")
	}
	// repo-path is only the fallback for a side without its own Git root.
	repo := read("repo-path", ".")
	if oldRoot == "" {
		oldRoot = repo
	}
	if newRoot == "" {
		newRoot = repo
	}
	request.Old = surface.GitSource(oldRoot, base)
	request.New = surface.GitSource(newRoot, head)
	if oldDir != "" {
		request.Old = surface.DirectorySource(oldDir)
	}
	if newDir != "" {
		request.New = surface.DirectorySource(newDir)
	}
	for _, source := range []surface.Source{request.Old, request.New} {
		if source.Kind == "git" && (source.Ref == "" || strings.Trim(source.Ref, "0") == "") {
			return request, errors.New("missing or zero Git revision; provide a ref or commit ID and, for local repositories, the required objects (fetch-depth: 0)")
		}
	}
	return request, request.Validate()
}

func bounded(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	notice := "\n[truncated; see full JSON report]\n"
	end := limit - len(notice)
	for end > 0 && !utf8.ValidString(text[:end]) {
		end--
	}
	return text[:end] + notice, true
}

func appendFile(filename string, data []byte) error {
	file, err := os.OpenFile(filename, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := io.Copy(file, bytes.NewReader(data))
	return errors.Join(writeErr, file.Sync(), file.Close())
}

func environmentValue(output *bytes.Buffer, name, value string) {
	delimiter := "go-surface_" + rand.Text()
	for strings.Contains(value, delimiter) {
		delimiter = "go-surface_" + rand.Text()
	}
	fmt.Fprintf(output, "%s<<%s\n%s\n%s\n", name, delimiter, value, delimiter)
}

// readReport decodes a JSON report and requires it to be exactly what gsfc
// writes for its content. A typed decode cannot tell a missing field, such as
// schemaVersion, from its zero value.
func readReport(filename string, result *diff.Result) error {
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	if err := decodeJSON(bytes.NewReader(data), result); err != nil {
		return err
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return err
	}
	var original, canonical any
	if err := errors.Join(json.Unmarshal(data, &original), json.Unmarshal(encoded, &canonical)); err != nil {
		return err
	}
	if !reflect.DeepEqual(original, canonical) {
		return errors.New("report is missing fields of report schema version 0")
	}
	return nil
}

func publishGitHub(reportPath, outputPath, summaryPath string, code int, show bool) error {
	if reportPath == "" || outputPath == "" || !slicesExitCode(code) {
		return errors.New("publish requires report, output-file and actual exit-code (0/1/2/130)")
	}
	var result diff.Result
	if err := readReport(reportPath, &result); err != nil {
		return err
	}
	if err := result.Validate(); err != nil {
		return err
	}
	if code < 2 && (result.Status != diff.Complete || result.ExitCode() != code) {
		return errors.New("report and actual process exit disagree")
	}
	// Exit code 2 with an incomplete or error report is the analysis's own
	// outcome. Any other failure exit means the analysis process failed after
	// writing a complete report, so the saved report must say so as well.
	if code >= 2 && (code != 2 || result.Status == diff.Complete) {
		result.MarkExecutionFailure("execution.failed", fmt.Sprintf("The analysis process exited with code %d after writing its report; its findings are kept.", code))
		if err := report.WriteFile(reportPath, nil, result, report.Options{Format: "json"}); err != nil {
			return fmt.Errorf("cannot mark the report as failed: %w", err)
		}
	}
	if err := deliverGitHub(reportPath, outputPath, summaryPath, code, show, result); err != nil {
		return err
	}
	// The completion marker is written only after every other write.
	var marker bytes.Buffer
	environmentValue(&marker, "analysis-complete", strconv.FormatBool(code < 2 && result.Status == diff.Complete))
	return appendFile(outputPath, marker.Bytes())
}

// deliverGitHub writes the step summary and every output except the final
// completion marker.
func deliverGitHub(reportPath, outputPath, summaryPath string, code int, show bool, result diff.Result) error {
	var human, summary bytes.Buffer
	if err := report.Render(&human, result, report.Options{Format: "text", PrintCompatible: show}); err != nil {
		return err
	}
	if err := report.Render(&summary, result, report.Options{Format: "markdown", PrintCompatible: show}); err != nil {
		return err
	}
	legacy, legacyTruncated := bounded(human.String(), legacyLimit)
	summaryText, summaryTruncated := bounded(summary.String(), summaryLimit)
	if summaryPath != "" {
		if err := appendFile(summaryPath, []byte(summaryText)); err != nil {
			return err
		}
	}
	// publishGitHub reconciled the report with the exit code, so its status
	// and API change are final.
	status, api, semver := string(result.Status), string(result.APIChange), ""
	if code < 2 && result.Status == diff.Complete && result.Coverage.WholeModules && len(result.Modules) == 1 {
		semver = map[string]string{"none": "patch", "minor": "minor", "major": "major"}[result.Modules[0].MinimumAPIBump]
	}
	var outputs bytes.Buffer
	for _, value := range []struct{ name, value string }{
		{"status", status}, {"api-change", api}, {"report-path", reportPath}, {"semver-type", semver}, {"output", legacy},
		{"output-truncated", strconv.FormatBool(legacyTruncated)}, {"summary-truncated", strconv.FormatBool(summaryTruncated)},
		{"breaking", strconv.Itoa(result.Summary.Breaking)}, {"compatible", strconv.Itoa(result.Summary.Compatible)},
		{"informational", strconv.Itoa(result.Summary.Informational)}, {"unknown", strconv.Itoa(result.Summary.Unknown)},
		{"dependency-breaking", strconv.Itoa(result.DependencySummary.Breaking)}, {"dependency-compatible", strconv.Itoa(result.DependencySummary.Compatible)},
		{"dependency-informational", strconv.Itoa(result.DependencySummary.Informational)}, {"dependency-unknown", strconv.Itoa(result.DependencySummary.Unknown)},
	} {
		environmentValue(&outputs, value.name, value.value)
	}
	return appendFile(outputPath, outputs.Bytes())
}

func slicesExitCode(code int) bool { return code == 0 || code == 1 || code == 2 || code == 130 }
