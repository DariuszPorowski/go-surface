package compat

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/dariuszporowski/go-surface/internal/testutil"
)

func checkAPI(t testing.TB, source string) *types.Package {
	t.Helper()
	return checkSnapshot(t, source, nil)
}

// universe resolves imports within one snapshot: its own packages first, then
// one shared standard-library importer so identities stay consistent.
type universe struct {
	packages map[string]*types.Package
	std      types.Importer
}

func (u universe) Import(path string) (*types.Package, error) {
	if pkg := u.packages[path]; pkg != nil {
		return pkg, nil
	}
	return u.std.Import(path)
}

// checkSnapshot type-checks source as example.com/api in a fresh universe in
// which each support entry is the package example.com/api/<directory>, as a
// separately loaded snapshot would see it.
func checkSnapshot(t testing.TB, source string, support map[string]string) *types.Package {
	t.Helper()
	return checkVersion(t, "go1.26", source, support)
}

func checkVersion(t testing.TB, language, source string, support map[string]string) *types.Package {
	t.Helper()
	snapshot := universe{packages: map[string]*types.Package{}, std: importer.Default()}
	check := func(path, name, source string) *types.Package {
		if !strings.HasPrefix(source, "package ") {
			source = "package " + name + "\n" + source
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name+".go", source, 0)
		if err != nil {
			t.Fatal(err)
		}
		config := types.Config{GoVersion: language, Importer: snapshot}
		pkg, err := config.Check(path, fset, []*ast.File{file}, nil)
		if err != nil {
			t.Fatalf("invalid API fixture: %v\n%s", err, source)
		}
		snapshot.packages[path] = pkg
		return pkg
	}
	for _, directory := range slices.Sorted(maps.Keys(support)) {
		check("example.com/api/"+directory, directory, support[directory])
	}
	return check("example.com/api", "api", source)
}

// consumerImporter resolves the API package and everything it imports from the
// API's own snapshot, so consumers see the same package identities.
type consumerImporter struct{ api *types.Package }

func (i consumerImporter) Import(path string) (*types.Package, error) {
	seen := map[*types.Package]bool{}
	var find func(*types.Package) *types.Package
	find = func(pkg *types.Package) *types.Package {
		if seen[pkg] {
			return nil
		}
		seen[pkg] = true
		if pkg.Path() == path {
			return pkg
		}
		for _, imported := range pkg.Imports() {
			if found := find(imported); found != nil {
				return found
			}
		}
		return nil
	}
	if pkg := find(i.api); pkg != nil {
		return pkg, nil
	}
	return importer.Default().Import(path)
}

func checkConsumer(api *types.Package, source string) error {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "consumer.go", "package consumer\nimport \"example.com/api\"\n"+source, 0)
	if err != nil {
		return err
	}
	config := types.Config{GoVersion: "go1.26", Importer: consumerImporter{api}}
	_, err = config.Check("example.com/consumer", fset, []*ast.File{file}, nil)
	return err
}

func classification(events []Event) string {
	class := "none"
	for _, event := range events {
		if event.Compatibility == Breaking {
			return "breaking"
		}
		if event.Compatibility == Unknown {
			return "unknown"
		}
		if event.Compatibility == Compatible {
			class = "compatible"
		}
	}
	return class
}

func TestCompilerBackedConformance(t *testing.T) {
	families := map[string]bool{}
	for _, fixture := range testutil.Cases(t) {
		if fixture.Owner != "O-SEMANTIC" {
			continue
		}
		t.Run(fixture.ID, func(t *testing.T) {
			if fixture.Consumer == "" || fixture.Witness == "" {
				t.Fatal("missing independent evidence")
			}
			old, new := checkSnapshot(t, fixture.OldSource, fixture.Support), checkSnapshot(t, fixture.NewSource, fixture.Support)
			if err := checkConsumer(old, fixture.Consumer); err != nil {
				t.Fatalf("old consumer invalid: %v", err)
			}
			consumerErr := checkConsumer(new, fixture.Consumer)
			if (fixture.Expected == "breaking" || fixture.Expected == "incomplete") && consumerErr == nil {
				t.Fatal("breaking case lacks old-valid/new-invalid witness")
			}
			if (fixture.Expected == "none" || fixture.Expected == "compatible") && fixture.Exception == "" && consumerErr != nil {
				t.Fatalf("positive consumer invalid: %v", consumerErr)
			}
			events := Changes(old, new, Modules{})
			// An incomplete case is a relation the checker cannot qualify; it
			// must be reported as unknown, never as clean or compatible.
			want := fixture.Expected
			if want == "incomplete" {
				want = "unknown"
			}
			if got := classification(events); got != want {
				t.Fatalf("class=%s want=%s events=%+v", got, want, events)
			}
			// The selected-root path used for file selections and exposed API
			// must reach the same classification as the direct path.
			oldExposure, newExposure := Expose([]*types.Package{old}, nil), Expose([]*types.Package{new}, nil)
			if selected := ChangesSelected(old, new, oldExposure, newExposure, Modules{}); classification(selected) != want {
				t.Fatalf("selected path class=%s want=%s events=%+v", classification(selected), want, selected)
			}
			if fixture.Rule != "" {
				found := false
				for _, event := range events {
					found = found || event.RuleID == fixture.Rule
				}
				if !found {
					t.Fatalf("missing typed rule %s: %+v", fixture.Rule, events)
				}
			}
			families[fixture.Family] = true
		})
	}
	for _, family := range []string{"CF-01", "CF-02", "CF-03", "CF-04", "CF-05", "CF-06", "CF-07", "CF-19"} {
		if !families[family] {
			t.Errorf("unqualified semantic family %s", family)
		}
	}
}
