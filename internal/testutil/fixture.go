package testutil

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type Case struct {
	ID        string `json:"id"`
	Family    string `json:"family"`
	Expected  string `json:"expected"`
	Context   string `json:"context"`
	Owner     string `json:"owner"`
	Witness   string `json:"witness"`
	Exception string `json:"exception,omitempty"`
	OldSource string `json:"old,omitempty"`
	NewSource string `json:"new,omitempty"`
	Consumer  string `json:"consumer,omitempty"`
	Rule      string `json:"rule,omitempty"`
	Check     string `json:"check,omitempty"`
	// Support maps a package directory below example.com/api to its source
	// (without the package clause). Both snapshots contain the same packages.
	Support map[string]string `json:"support,omitempty"`
}

func ContractJSON(t testing.TB) []byte {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "cases", "report-v0.json"))
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func Outputs(t testing.TB, filename string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	values := map[string]string{}
	for i := 0; i < len(lines); i++ {
		if name, delimiter, ok := strings.Cut(lines[i], "<<"); ok {
			start := i + 1
			for i++; i < len(lines) && lines[i] != delimiter; i++ {
			}
			if i == len(lines) {
				t.Fatal("unterminated environment output")
			}
			values[name] = strings.Join(lines[start:i], "\n")
		} else if name, value, ok := strings.Cut(lines[i], "="); ok {
			values[name] = value
		}
	}
	return values
}

func Cases(t testing.TB) []Case {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "testdata", "cases", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []Case
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func Write(t testing.TB, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func Git(t testing.TB, root, input string, args ...string) string {
	t.Helper()
	home := t.TempDir()
	command := exec.Command("git", append([]string{"-c", "core.hooksPath=" + os.DevNull,
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "init.templateDir=", "-C", root}, args...)...)
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		upper := strings.ToUpper(key)
		if !strings.HasPrefix(upper, "GIT_") && upper != "HOME" && upper != "USERPROFILE" && upper != "XDG_CONFIG_HOME" {
			command.Env = append(command.Env, item)
		}
	}
	command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"HOME="+home, "USERPROFILE="+home, "XDG_CONFIG_HOME="+home,
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
	command.Stdin = strings.NewReader(input)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %v: %v %s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

// FileURL returns a Git file URL, including an escaped absolute Windows path.
func FileURL(t testing.TB, root string) string {
	t.Helper()
	absolute, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.ToSlash(absolute)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

// SourcePair is one ordered old/new source-kind combination of the qualification matrix.
type SourcePair struct {
	Name          string
	Old, New      string
	SeparateRoots bool
}

// SourcePairs returns the four ordered direct pairs plus Git/Git across separate repositories.
func SourcePairs() []SourcePair {
	return []SourcePair{
		{Name: "git-to-git", Old: "git", New: "git"},
		{Name: "git-to-local", Old: "git", New: "directory"},
		{Name: "local-to-git", Old: "directory", New: "git"},
		{Name: "local-to-local", Old: "directory", New: "directory"},
		{Name: "git-to-git-separate-repositories", Old: "git", New: "git", SeparateRoots: true},
	}
}

// SelectionScopes are the selections every source pair must support.
var SelectionScopes = []string{"module", "package", "file", "isolated"}

// MatrixDirection is one explicit semantic expectation applied to every matrix cell.
type MatrixDirection struct {
	Name                   string
	OldVariant, NewVariant string
	RuleID, APIChange      string
	Breaking, Compatible   int
	Exit                   int
}

func MatrixDirections() []MatrixDirection {
	return []MatrixDirection{
		{Name: "removal", OldVariant: "with", NewVariant: "without", RuleID: "declaration.removed", APIChange: "breaking", Breaking: 1, Exit: 1},
		{Name: "addition", OldVariant: "without", NewVariant: "with", RuleID: "declaration.added", APIChange: "compatible", Compatible: 1},
		{Name: "control", OldVariant: "without", NewVariant: "without", APIChange: "none"},
	}
}

// MatrixCells returns the fixed source/selection denominator and fails when it drifts.
func MatrixCells(t testing.TB) []string {
	t.Helper()
	var cells []string
	kinds := map[string]bool{}
	for _, pair := range SourcePairs() {
		if !pair.SeparateRoots {
			kinds[pair.Old+">"+pair.New] = true
		}
		for _, scope := range SelectionScopes {
			cell := pair.Name + "/" + scope
			if slices.Contains(cells, cell) {
				t.Fatalf("duplicate matrix cell %s", cell)
			}
			cells = append(cells, cell)
		}
	}
	if len(cells) != 20 || len(kinds) != 4 {
		t.Fatalf("source/selection denominator changed: %d cells, ordered pairs %v", len(cells), kinds)
	}
	return cells
}

// MatrixFiles returns one module variant. "with" exports Removed; other names
// besides "without" export a distinguishable distractor declaration.
func MatrixFiles(variant string) map[string]string {
	api := "package pkg\n\nfunc New() T { return T{} }\n"
	switch variant {
	case "with":
		api += "\nfunc Removed() {}\n"
	case "without":
	default:
		api += "\nfunc " + variant + "() {}\n"
	}
	return map[string]string{
		"go.mod":          "module example.com/matrix\n\ngo 1.26.0\n",
		"pkg/api.go":      api,
		"pkg/types.go":    "package pkg\n\ntype T struct{ Field int }\n",
		"pkg/excluded.go": "//go:build go_surface_never\n\npackage pkg\n\nfunc Excluded() {}\n",
		"other/other.go":  "package other\n\nconst Value = 1\n",
	}
}

func matrixCommit(t testing.TB, repo, variant, message string, parents ...string) string {
	t.Helper()
	for name, content := range MatrixFiles(variant) {
		Write(t, repo, name, content)
	}
	Git(t, repo, "", "add", "-A")
	args := []string{"commit-tree", Git(t, repo, "", "write-tree")}
	for _, parent := range parents {
		args = append(args, "-p", parent)
	}
	return Git(t, repo, message+"\n", args...)
}

// perturb leaves a staged index version, dirty tracked content and an
// untracked file so tests can prove sources and caller state are respected.
func perturb(t testing.TB, repo string, worktree map[string]string) {
	t.Helper()
	Write(t, repo, "pkg/api.go", MatrixFiles("Staged")["pkg/api.go"])
	Git(t, repo, "", "add", "--", "pkg/api.go")
	for name, content := range worktree {
		Write(t, repo, name, content)
	}
	Write(t, repo, "untracked.txt", "caller-owned untracked file\n")
}

// MatrixRepository creates a Git repository whose ref names a commit of variant.
func MatrixRepository(t testing.TB, repo, ref, variant, message string) string {
	t.Helper()
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	Git(t, repo, "", "init", "--quiet")
	commit := matrixCommit(t, repo, variant, message)
	Git(t, repo, "", "update-ref", "refs/heads/"+ref, commit)
	Git(t, repo, "", "symbolic-ref", "HEAD", "refs/heads/"+ref)
	return commit
}

// MatrixSide is one concrete source; Commit is set only for Git.
type MatrixSide struct {
	Kind, Root, Ref, Commit string
}

// MatrixSources are test-owned roots for one pair and direction. RepoPath is the
// shared Git fallback: a resolvable but distinguishable sentinel unless both
// sides deliberately use one repository. Workspace is an unrelated process CWD.
type MatrixSources struct {
	Old, New  MatrixSide
	RepoPath  string
	Workspace string
	Roots     []string
}

func opposite(variant string) string {
	if variant == "with" {
		return "without"
	}
	return "with"
}

// localTree creates a Git-backed working directory whose HEAD and index differ
// from its working content, proving local inputs use what is on disk.
func localTree(t testing.TB, root, variant string) {
	t.Helper()
	MatrixRepository(t, root, "main", opposite(variant), "local head")
	perturb(t, root, MatrixFiles(variant))
}

func BuildMatrixSources(t testing.TB, pair SourcePair, direction MatrixDirection) MatrixSources {
	t.Helper()
	base := t.TempDir()
	path := func(name string) string { return filepath.Join(base, name) }
	sources := MatrixSources{RepoPath: path("fallback sentinel"), Workspace: path("unrelated cwd")}
	if err := os.Mkdir(sources.Workspace, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := MatrixRepository(t, sources.RepoPath, "fixture-ref", "Sentinel", "sentinel")
	for _, ref := range []string{"base", "topic", "release", "trunk"} {
		Git(t, sources.RepoPath, "", "update-ref", "refs/heads/"+ref, sentinel)
	}
	sources.Roots = append(sources.Roots, sources.RepoPath)
	dirty := MatrixFiles("Dirty")
	switch {
	case pair.SeparateRoots:
		oldRoot, newRoot := path("release repository"), path("trunk repository Ä")
		old := MatrixRepository(t, oldRoot, "release", direction.OldVariant, "release line")
		perturb(t, oldRoot, dirty)
		root := MatrixRepository(t, newRoot, "trunk", "Unrelated", "unrelated trunk root")
		new := matrixCommit(t, newRoot, direction.NewVariant, "trunk", root)
		Git(t, newRoot, "", "update-ref", "refs/heads/trunk", new)
		perturb(t, newRoot, dirty)
		sources.Old = MatrixSide{"git", oldRoot, "release", old}
		sources.New = MatrixSide{"git", newRoot, "trunk", new}
		sources.Roots = append(sources.Roots, oldRoot, newRoot)
	case pair.Old == "git" && pair.New == "git":
		repo := path("git repository Ä")
		old := MatrixRepository(t, repo, "base", direction.OldVariant, "base")
		new := matrixCommit(t, repo, direction.NewVariant, "topic", old)
		Git(t, repo, "", "update-ref", "refs/heads/topic", new)
		Git(t, repo, "", "symbolic-ref", "HEAD", "refs/heads/topic")
		perturb(t, repo, dirty)
		sources.Old = MatrixSide{"git", repo, "base", old}
		sources.New = MatrixSide{"git", repo, "topic", new}
		sources.RepoPath = repo
		sources.Roots = append(sources.Roots, repo)
	default:
		sides := []*MatrixSide{&sources.Old, &sources.New}
		for i, kind := range []string{pair.Old, pair.New} {
			name := []string{"old", "new"}[i]
			variant := []string{direction.OldVariant, direction.NewVariant}[i]
			if kind == "git" {
				root := path(name + " git repository Ä")
				commit := MatrixRepository(t, root, "fixture-ref", variant, name+" fixture")
				perturb(t, root, dirty)
				*sides[i] = MatrixSide{"git", root, "fixture-ref", commit}
				sources.Roots = append(sources.Roots, root)
			} else {
				root := path(name + " local tree")
				localTree(t, root, variant)
				*sides[i] = MatrixSide{Kind: "directory", Root: root}
				sources.Roots = append(sources.Roots, root)
			}
		}
	}
	return sources
}

// SourceArgs selects both sources for the CLI; shared-repository Git/Git uses
// the classic repo-path, every other Git side its explicit root.
func (s MatrixSources) SourceArgs() []string {
	args := []string{"--repo-path", s.RepoPath, "--mode", "direct", "--cgo=false"}
	for i, side := range []MatrixSide{s.Old, s.New} {
		prefix := []string{"--old-", "--new-"}[i]
		if side.Kind == "git" {
			args = append(args, prefix+"ref", side.Ref)
			if side.Root != s.RepoPath {
				args = append(args, prefix+"root", side.Root)
			}
		} else {
			args = append(args, prefix+"dir", side.Root)
		}
	}
	return args
}

func (s MatrixSources) CLIArgs(scope string) []string {
	cli, _ := ScopeInputs(scope)
	return append(s.SourceArgs(), cli...)
}

// ActionInputs maps the sources and one selection scope to the
// GO_SURFACE_INPUT_* variables that `gsfc github request` reads.
func (s MatrixSources) ActionInputs(scope string) map[string]string {
	inputs := map[string]string{"GO_SURFACE_INPUT_REPO_PATH": s.RepoPath, "GO_SURFACE_INPUT_MODE": "direct", "GO_SURFACE_INPUT_OFFLINE": "true"}
	for i, side := range []MatrixSide{s.Old, s.New} {
		names := [][3]string{{"BASE_REF", "OLD_ROOT", "OLD_DIR"}, {"HEAD_REF", "NEW_ROOT", "NEW_DIR"}}[i]
		if side.Kind == "git" {
			inputs["GO_SURFACE_INPUT_"+names[0]] = side.Ref
			if side.Root != s.RepoPath {
				inputs["GO_SURFACE_INPUT_"+names[1]] = side.Root
			}
		} else {
			inputs["GO_SURFACE_INPUT_"+names[2]] = side.Root
		}
	}
	_, action := ScopeInputs(scope)
	maps.Copy(inputs, action)
	return inputs
}

// ScopeInputs maps one selection scope to equivalent CLI flags and Action inputs.
func ScopeInputs(scope string) ([]string, map[string]string) {
	files := []string{"pkg/api.go", "pkg/types.go"}
	switch scope {
	case "package":
		return []string{"--scope", "package", "--package", "./pkg"},
			map[string]string{"GO_SURFACE_INPUT_SCOPE": "package", "GO_SURFACE_INPUT_PACKAGES": `["./pkg"]`}
	case "file":
		return []string{"--scope", "file", "--file", files[0]},
			map[string]string{"GO_SURFACE_INPUT_SCOPE": "file", "GO_SURFACE_INPUT_FILES": `["pkg/api.go"]`}
	case "isolated":
		return []string{"--scope", "file", "--file-mode", "isolated", "--old-file", files[0], "--old-file", files[1], "--new-file", files[0], "--new-file", files[1]},
			map[string]string{"GO_SURFACE_INPUT_SCOPE": "file", "GO_SURFACE_INPUT_FILE_MODE": "isolated",
				"GO_SURFACE_INPUT_OLD_FILES": `["pkg/api.go","pkg/types.go"]`, "GO_SURFACE_INPUT_NEW_FILES": `["pkg/api.go","pkg/types.go"]`}
	default:
		return []string{"--scope", "module"}, map[string]string{"GO_SURFACE_INPUT_SCOPE": "module"}
	}
}

// Fingerprint covers working content, logical index entries, HEAD, refs and
// status of each root without taking optional Git locks.
func Fingerprint(t testing.TB, roots ...string) string {
	t.Helper()
	hash := sha256.New()
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(hash, "%s\x00%s\x00%d\x00", root, filepath.ToSlash(relative), len(data)); err != nil {
				return err
			}
			_, err = hash.Write(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
			for _, args := range [][]string{{"ls-files", "--stage"}, {"rev-parse", "HEAD"}, {"status", "--porcelain=v1", "--untracked-files=all"}, {"for-each-ref"}} {
				state := Git(t, root, "", append([]string{"--no-optional-locks"}, args...)...)
				if _, err := fmt.Fprintf(hash, "%s\x00%s\n", strings.Join(args, " "), state); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

type matrixInput struct {
	Kind      string `json:"kind"`
	Requested struct {
		Root string `json:"root"`
		Ref  string `json:"ref"`
	} `json:"requested"`
	AnchorID *string `json:"anchorId"`
	ID       string  `json:"id"`
}

type matrixCounts struct {
	Breaking      int `json:"breaking"`
	Compatible    int `json:"compatible"`
	Informational int `json:"informational"`
	Unknown       int `json:"unknown"`
}

var fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// CheckMatrixReport verifies one cell against its explicit expectation and
// returns the semantic projection that must not depend on source kind.
func CheckMatrixReport(t testing.TB, data []byte, code int, sources MatrixSources, scope string, direction MatrixDirection) string {
	t.Helper()
	var report struct {
		Status    string `json:"status"`
		APIChange string `json:"apiChange"`
		Inputs    struct {
			Old matrixInput `json:"old"`
			New matrixInput `json:"new"`
		} `json:"inputs"`
		Scope struct {
			Kind     string  `json:"kind"`
			FileMode *string `json:"fileMode"`
		} `json:"scope"`
		Changes []struct {
			ID            string  `json:"id"`
			RuleID        string  `json:"ruleId"`
			Compatibility string  `json:"compatibility"`
			Origin        string  `json:"origin"`
			Package       *string `json:"package"`
			Symbol        *string `json:"symbol"`
		} `json:"changes"`
		Diagnostics       []json.RawMessage `json:"diagnostics"`
		Summary           matrixCounts      `json:"summary"`
		DependencySummary matrixCounts      `json:"dependencySummary"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("%s %s: invalid report: %v %s", scope, direction.Name, err, data)
	}
	var problems []string
	expect := func(ok bool, format string, args ...any) {
		if !ok {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}
	wantKind, wantMode := scope, ""
	switch scope {
	case "isolated":
		wantKind, wantMode = "file", "isolated"
	case "file":
		wantMode = "package"
	}
	mode := ""
	if report.Scope.FileMode != nil {
		mode = *report.Scope.FileMode
	}
	expect(code == direction.Exit, "exit %d, want %d", code, direction.Exit)
	expect(report.Status == "complete" && report.APIChange == direction.APIChange, "status/api %s/%s", report.Status, report.APIChange)
	expect(report.Scope.Kind == wantKind && mode == wantMode, "scope %s/%s", report.Scope.Kind, mode)
	expect(report.Summary == matrixCounts{Breaking: direction.Breaking, Compatible: direction.Compatible}, "summary %+v", report.Summary)
	expect(report.DependencySummary == matrixCounts{}, "dependency summary %+v", report.DependencySummary)
	expect(len(report.Diagnostics) == 0, "diagnostics %s", report.Diagnostics)
	expect(len(report.Changes) == direction.Breaking+direction.Compatible, "changes %+v", report.Changes)
	for _, change := range report.Changes {
		expect(change.RuleID == direction.RuleID && change.Origin == "direct" && change.Symbol != nil && *change.Symbol == "Removed",
			"change %s/%s/%v", change.RuleID, change.Origin, change.Symbol)
	}
	for i, side := range []MatrixSide{sources.Old, sources.New} {
		input := []matrixInput{report.Inputs.Old, report.Inputs.New}[i]
		expect(input.Kind == side.Kind && input.Requested.Root == []string{"old", "new"}[i], "input %d kind/root %+v", i, input)
		if side.Kind == "git" {
			expect(input.Requested.Ref == side.Ref && input.AnchorID != nil && *input.AnchorID == side.Commit && input.ID == side.Commit,
				"Git input %d resolved %+v, want %s at %s", i, input, side.Ref, side.Commit)
		} else {
			expect(input.Requested.Ref == "" && input.AnchorID == nil && fingerprintPattern.MatchString(input.ID), "directory input %d %+v", i, input)
		}
	}
	if len(problems) > 0 {
		t.Fatalf("%s %s: %s\n%s", scope, direction.Name, strings.Join(problems, "; "), data)
	}
	var projection strings.Builder
	fmt.Fprintf(&projection, "%s|%s|%+v|", report.Status, report.APIChange, report.Summary)
	for _, change := range report.Changes {
		pkg := ""
		if change.Package != nil {
			pkg = *change.Package
		}
		fmt.Fprintf(&projection, "%s %s %s %s %s;", change.ID, change.RuleID, change.Compatibility, change.Origin, pkg)
	}
	return projection.String()
}
