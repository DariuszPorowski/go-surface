package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/diff"
	"github.com/dariuszporowski/go-surface/internal/testutil"
)

func reportFixture(t *testing.T) diff.Result {
	t.Helper()
	var result diff.Result
	if err := json.Unmarshal(testutil.ContractJSON(t), &result); err != nil {
		t.Fatal(err)
	}
	for _, class := range []diff.Compatibility{diff.Incompatible, diff.Compatible} {
		reason := "literal `markdown` | <script> \x1b[31m\n::warning::not a command \u009b31m \u202e \U000e0001 www.example.com"
		if class == diff.Compatible {
			reason = "printable ##[error]legacy workflow command"
		}
		result.Changes = append(result.Changes, diff.Change{RuleID: "test." + string(class), Compatibility: class, Module: ".", Origin: diff.Direct,
			Contexts: []string{"host"}, Symbol: new("Symbol"), Reason: reason})
	}
	result.Canonicalize()
	return result
}

func TestRendererInvariantsAndLiterals(t *testing.T) {
	result := reportFixture(t)
	before, _ := json.Marshal(result)
	for _, format := range []string{"text", "json", "markdown"} {
		for _, show := range []bool{false, true} {
			var output, again bytes.Buffer
			if err := Render(&output, result, Options{format, show}); err != nil {
				t.Fatal(err)
			}
			if err := Render(&again, result, Options{format, show}); err != nil {
				t.Fatal(err)
			}
			if output.String() != again.String() {
				t.Fatal("nondeterministic output")
			}
			if bytes.Contains(output.Bytes(), []byte{27}) || strings.Contains(output.String(), "\n::warning::") || strings.Contains(output.String(), "##[") {
				t.Fatal("source text became control data")
			}
			if strings.ContainsAny(output.String(), "\u009b\u202e\U000e0001") {
				t.Fatal("source text contains unescaped terminal or invisible format characters")
			}
			if format == "markdown" && (strings.Contains(output.String(), "<script>") || strings.Contains(output.String(), "www.")) {
				t.Fatal("literal HTML or a link was interpreted")
			}
			if format == "json" {
				var decoded diff.Result
				if err := json.Unmarshal(output.Bytes(), &decoded); err != nil || decoded.Validate() != nil || decoded.Summary != result.Summary || decoded.ExitCode() != 1 {
					t.Fatalf("JSON lost facts: %v", err)
				}
				for i, change := range decoded.Changes {
					if change.Reason != result.Changes[i].Reason {
						t.Fatal("JSON escaping changed a finding's reason")
					}
				}
			}
		}
	}
	after, _ := json.Marshal(result)
	if !bytes.Equal(before, after) {
		t.Fatal("renderer mutated canonical facts")
	}
}

func TestLiteral(t *testing.T) {
	for value, want := range map[string]string{
		"Hello":                        "Hello",
		"func(string, Options) string": "func(string, Options) string",
		"Grüße":                        "Grüße",
		"":                             `""`,
		"a\nb":                         `"a\nb"`,
		"\x1b[31mred":                  `"\x1b[31mred"`,
		"\u202eevil":                   `"\u202eevil"`,
		"\xff":                         `"\xff"`,
		"tab\there":                    `"tab\there"`,
		"a ##[error]b":                 `"a \x23\x23[error]b"`,
		"::warning::x":                 `"::warning::x"`,
		"a # b":                        "a # b",
	} {
		if got := Literal(value); got != want {
			t.Errorf("Literal(%q) = %s, want %s", value, got, want)
		}
	}
}

func gitInput(ref, anchor, id string) diff.Input {
	return diff.Input{Kind: "git", Requested: diff.SourceRequest{Root: "old", Ref: ref}, AnchorID: new(strings.Repeat(anchor, 40)), ID: strings.Repeat(id, 40)}
}

func TestSource(t *testing.T) {
	commit := strings.Repeat("a", 40)
	for want, input := range map[string]diff.Input{
		"main (aaaaaaaaaaaa)":                    gitInput("main", "a", "a"),
		"main (merge base bbbbbbbbbbbb)":         gitInput("main", "a", "b"),
		"aaaaaaaaaaaa":                           gitInput(commit, "a", "a"),
		"aaaaaaaaaaaa (merge base bbbbbbbbbbbb)": gitInput(commit, "a", "b"),
		"local directory (cccccccccccc)":         {Kind: "directory", ID: strings.Repeat("c", 64)},
	} {
		if got := source(input); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

// presentationFixture has a merged two-context finding, a finding in one
// context, a module-level finding and an exposed dependency.
func presentationFixture(t *testing.T) diff.Result {
	t.Helper()
	var result diff.Result
	if err := json.Unmarshal(testutil.ContractJSON(t), &result); err != nil {
		t.Fatal(err)
	}
	result.Contexts = append(result.Contexts, diff.BuildContext{ID: "linux-386-cgofalse", GoVersion: "go1.27.0", GOOS: "linux", GOARCH: "386", Tags: []string{}})
	result.Coverage.Requested, result.Coverage.Analyzed = 2, 2
	result.Modules[0].NewPath = new("example.com/api")
	result.Inputs.Old = gitInput("v1.2.3", "a", "a")
	change := func(rule string, class diff.Compatibility, pkg, symbol, member *string, origin diff.Origin, reason string, contexts ...string) diff.Change {
		return diff.Change{RuleID: rule, Compatibility: class, Module: ".", Package: pkg, Symbol: symbol, Origin: origin,
			Contexts: contexts, Details: diff.Details{Member: member}, Reason: reason}
	}
	api, dep := new("example.com/api"), new("example.com/dep")
	result.Changes = []diff.Change{
		change("field.added", diff.Compatible, api, new("Options"), new("Prefix"), diff.Direct, "added", "host"),
		change("declaration.removed", diff.Incompatible, dep, new("T"), nil, diff.Exposed, "removed", "host"),
		change("declaration.removed", diff.Incompatible, dep, new("T"), nil, diff.Exposed, "removed", "linux-386-cgofalse"),
		change("declaration.removed", diff.Incompatible, api, new("Removed"), nil, diff.Direct, "removed", "linux-386-cgofalse", "host"),
		{RuleID: "requirement.go", Compatibility: diff.Informational, Module: ".", Origin: diff.Direct, Contexts: []string{"host", "linux-386-cgofalse"},
			Details: diff.Details{Old: new("1.26"), New: new("1.27")}, Reason: "The declared minimum Go version increased."},
	}
	result.Canonicalize()
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestHumanPresentation(t *testing.T) {
	result := presentationFixture(t)
	if len(result.Changes) != 4 || result.Summary != (diff.Counts{Breaking: 2, Compatible: 1, Informational: 1}) {
		t.Fatalf("findings observed in several contexts were not merged: %+v", result.Summary)
	}
	for _, tc := range []struct {
		format string
		show   bool
		want   string
	}{
		{"text", true, `Status: complete; public API: breaking; scope: module
Compared: v1.2.3 (aaaaaaaaaaaa) with local directory (new-fingerpr)
Build contexts: host, linux-386-cgofalse
Public changes: 2 breaking, 1 compatible, 1 informational, 0 unknown

Module . (example.com/api)
  Minimum API bump: major (whole-module)
  Caveats: api-only-not-behavioral-or-numerical, baseline-version-unverified
  informational: The declared minimum Go version increased. [requirement.go]

example.com/api
  breaking: Removed: removed [declaration.removed]
  compatible: Options.Prefix: added [field.added; host]

example.com/dep (exposed dependency)
  breaking: T: removed [declaration.removed]
`},
		{"markdown", false, `## Go API compatibility

- Status: complete; public API: breaking; scope: module
- Compared: v1.2.3 (aaaaaaaaaaaa) with local directory (new-fingerpr)
- Build contexts: host, linux-386-cgofalse
- Public changes: 2 breaking, 1 compatible, 1 informational, 0 unknown

### Module . (example.com/api)

- Minimum API bump: major (whole-module)
- Caveats: api-only-not-behavioral-or-numerical, baseline-version-unverified
- informational: The declared minimum Go version increased. [requirement.go]

### example.com/api

- **breaking**: Removed: removed [declaration.removed]

### example.com/dep (exposed dependency)

- **breaking**: T: removed [declaration.removed]
`},
	} {
		var output bytes.Buffer
		if err := Render(&output, result, Options{tc.format, tc.show}); err != nil {
			t.Fatal(err)
		}
		if got := output.String(); got != tc.want {
			t.Errorf("%s presentation:\n%s\nwant:\n%s", tc.format, got, tc.want)
		}
	}
}

type failingWriter struct{ short bool }

func (w failingWriter) Write(data []byte) (int, error) {
	if w.short {
		return len(data) - 1, nil
	}
	return 0, errors.New("transport failed")
}

func TestWriteFailuresAndAtomicProtection(t *testing.T) {
	result := reportFixture(t)
	for _, writer := range []io.Writer{failingWriter{}, failingWriter{true}} {
		if err := Render(writer, result, Options{"json", false}); err == nil {
			t.Fatal("writer failure suppressed")
		}
	}
	root := t.TempDir()
	source := filepath.Join(root, "input")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(filepath.Join(source, "api.go"), []string{source}, result, Options{"json", false}); err == nil {
		t.Fatal("source overwrite allowed")
	}
	target := filepath.Join(root, "report.json")
	if err := os.WriteFile(target, []byte("old report"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(target, []string{source}, result, Options{"invalid", false}); err == nil {
		t.Fatal("invalid format passed")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != "old report" {
		t.Fatal("failed transport replaced last complete report")
	}
	if err := WriteFile(target, []string{source}, result, Options{"json", false}); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(target)
	if err != nil || !json.Valid(data) {
		t.Fatal("atomic output invalid")
	}
	entries, err := filepath.Glob(filepath.Join(root, ".go-surface-report-*"))
	if err != nil || len(entries) != 0 {
		t.Fatal("owned output temporary leaked")
	}
	if err := WriteFile(target, []string{source, filepath.Join(root, "absent")}, result, Options{"json", false}); err != nil {
		t.Fatalf("absent protected root blocked an ordinary report: %v", err)
	}
	aliases := map[string]error{}
	link := filepath.Join(root, "source-link")
	aliases[link] = os.Symlink(source, link)
	if runtime.GOOS == "windows" {
		// Junctions need no privilege and filepath.EvalSymlinks does not resolve
		// them, so only the file-identity check can catch this alias.
		junction := filepath.Join(root, "source-junction")
		if output, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", junction, source).CombinedOutput(); err != nil {
			aliases[junction] = fmt.Errorf("%v %s", err, output)
		} else {
			aliases[junction] = nil
		}
	}
	for alias, aliasErr := range aliases {
		if aliasErr != nil {
			t.Logf("aliased output case %s unavailable: %v", alias, aliasErr)
			continue
		}
		for _, destination := range []string{filepath.Join(alias, "report.json"), filepath.Join(alias, "api.go")} {
			if err := WriteFile(destination, []string{source}, result, Options{"json", false}); err == nil {
				t.Fatalf("aliased parent bypassed source protection: %s", destination)
			}
		}
		written, err := os.ReadDir(source)
		if err != nil || len(written) != 0 {
			t.Fatalf("aliased output wrote into a protected root: %v %v", written, err)
		}
		// The protected root itself may be named through the alias.
		if err := WriteFile(filepath.Join(root, "aliased-root.json"), []string{alias}, result, Options{"json", false}); err != nil {
			t.Fatalf("aliased protected root blocked an ordinary report: %v", err)
		}
		if err := WriteFile(filepath.Join(source, "fresh.json"), []string{alias}, result, Options{"json", false}); err == nil {
			t.Fatal("protected root named through an alias was not enforced")
		}
	}
}
