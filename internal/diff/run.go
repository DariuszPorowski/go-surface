package diff

import (
	"errors"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

type Request struct {
	Old      Source         `json:"old"`
	New      Source         `json:"new"`
	Mode     string         `json:"mode"`
	Load     LoadOptions    `json:"load"`
	Contexts []BuildContext `json:"contexts"`
	Policy   Policy         `json:"policy"`
	Tool     Tool           `json:"tool"`
}

func (r Request) Validate() error {
	for _, source := range []Source{r.Old, r.New} {
		if err := validateSource(source, r.Policy.Offline); err != nil {
			return err
		}
	}
	if !slices.Contains([]string{"direct", "merge-base"}, r.Mode) {
		return errors.New("comparison mode must be direct or merge-base")
	}
	if r.Mode == "merge-base" && (r.Old.Kind != "git" || r.New.Kind != "git") {
		return errors.New("merge-base requires two Git revisions")
	}
	if !slices.Contains([]string{"breaking", "any", "never"}, r.Policy.FailOn) {
		return errors.New("fail-on must be breaking, any or never")
	}
	scope := r.Load.Scope
	if (len(scope.Selectors.OldFiles) > 0 && !slices.Equal(scope.Selectors.OldFiles, r.Load.IsolatedOld)) ||
		(len(scope.Selectors.NewFiles) > 0 && !slices.Equal(scope.Selectors.NewFiles, r.Load.IsolatedNew)) {
		return errors.New("isolated selector provenance must match load.oldFiles/load.newFiles")
	}
	if !slices.Contains([]string{"module", "package", "file"}, scope.Kind) {
		return errors.New("scope must be module, package or file")
	}
	if scope.Kind != "file" && (scope.FileMode != nil || len(scope.Selectors.Files)+len(r.Load.IsolatedOld)+len(r.Load.IsolatedNew) != 0) {
		return errors.New("file selectors and file mode need the file scope (--scope file)")
	}
	if scope.Kind != "package" && len(scope.Selectors.Packages) != 0 {
		return errors.New("package selectors need the package scope (--scope package)")
	}
	if scope.Kind == "package" && len(scope.Selectors.Packages) == 0 {
		return errors.New("package scope requires package selectors")
	}
	if scope.Kind == "file" {
		if scope.FileMode == nil || !slices.Contains([]string{"package", "isolated"}, *scope.FileMode) {
			return errors.New("file mode must be package or isolated")
		}
	}
	if len(r.Load.Mapping.Modules) > 0 && len(scope.Selectors.Modules) > 0 {
		return errors.New("module mappings conflict with module selectors")
	}
	keys := map[string]bool{}
	for _, mapping := range r.Load.Mapping.Modules {
		if mapping.Key == "" || keys[mapping.Key] {
			return errors.New("module mapping keys must be unique and nonempty")
		}
		keys[mapping.Key] = true
		if mapping.BaselineVersion != nil && !semver.IsValid(*mapping.BaselineVersion) {
			return errors.New("baseline version must be a valid v-prefixed semantic version")
		}
		for _, selector := range []string{mapping.Old, mapping.New} {
			if selector != "." {
				if err := safeName(selector); err != nil {
					return err
				}
			}
		}
	}
	oldReplacements, newReplacements := map[string]bool{}, map[string]bool{}
	for _, mapping := range r.Load.Mapping.Replacements {
		if mapping.Old == "" || mapping.New == "" || mapping.OldDirectory == "" || mapping.NewDirectory == "" ||
			oldReplacements[mapping.Old] || newReplacements[mapping.New] {
			return errors.New("replacement mappings require unique logical old/new paths and explicit paired directories")
		}
		oldReplacements[mapping.Old], newReplacements[mapping.New] = true, true
	}
	if scope.Kind == "file" {
		if *scope.FileMode == "package" && (len(scope.Selectors.Files) == 0 || len(r.Load.IsolatedOld)+len(r.Load.IsolatedNew) != 0) {
			return errors.New("package-context files require file selectors, not isolated sets")
		}
		if *scope.FileMode == "isolated" && (len(r.Load.IsolatedOld) == 0 || len(r.Load.IsolatedNew) == 0 || len(scope.Selectors.Files) != 0) {
			return errors.New("isolated mode requires separate old/new file sets, not package-context selectors")
		}
	}
	for _, group := range [][]string{scope.Selectors.Modules, scope.Selectors.Packages, scope.Selectors.Files, r.Load.IsolatedOld, r.Load.IsolatedNew} {
		if slices.Contains(group, "") {
			return errors.New("selectors cannot be empty")
		}
	}
	for _, selector := range scope.Selectors.Modules {
		if selector != "." {
			if err := safeName(selector); err != nil {
				return err
			}
		}
	}
	for _, build := range r.Contexts {
		for _, tag := range build.Tags {
			if tag == "" || strings.ContainsAny(tag, ", \t\r\n") {
				return errors.New("build tags must be nonempty individual identifiers")
			}
		}
	}
	return nil
}
