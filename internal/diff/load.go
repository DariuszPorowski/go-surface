package diff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/version"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"golang.org/x/tools/go/packages"
)

// minimumGo is the oldest Go release the analysis supports: the previous
// major release, the oldest one the Go team still supports. Raise it with the
// go directive in go.mod after each major Go release.
const minimumGo = "go1.26.0"

// supportedGo reports whether a release named by `go version`, such as
// go1.26.3, is a stable release no older than minimumGo.
func supportedGo(release string) bool {
	return version.IsValid(release) && !strings.Contains(release, "rc") && !strings.Contains(release, "beta") &&
		version.Compare(release, minimumGo) >= 0
}

type ModuleMapping struct {
	Key             string  `json:"key"`
	Old             string  `json:"old"`
	New             string  `json:"new"`
	BaselineVersion *string `json:"baselineVersion,omitempty"`
}

type ReplacementMapping struct {
	Old          string `json:"old"`
	New          string `json:"new"`
	OldDirectory string `json:"oldDirectory"`
	NewDirectory string `json:"newDirectory"`
}

type Mapping struct {
	Modules      []ModuleMapping      `json:"modules"`
	Replacements []ReplacementMapping `json:"replacements"`
}

type LoadOptions struct {
	Scope           Scope        `json:"scope"`
	Context         BuildContext `json:"-"`
	Offline         bool         `json:"-"`
	IncludeInternal bool         `json:"includeInternal"`
	Mapping         Mapping      `json:"mapping"`
	IsolatedOld     []string     `json:"oldFiles"`
	IsolatedNew     []string     `json:"newFiles"`
}

type LoadedModule struct {
	Key      string
	Path     string
	Root     string
	Manifest *modfile.File
	Packages map[string]*packages.Package
	All      map[string]*packages.Package
	// Selected maps each file a file scope selects to its selector.
	Selected map[string]string
}

func goEnvironment(context BuildContext, offline bool) ([]string, error) {
	for _, key := range []string{"GOFLAGS", "GOPACKAGESDRIVER", "GOCACHEPROG"} {
		if value := os.Getenv(key); value != "" && (key != "GOPACKAGESDRIVER" || value != "off") {
			return nil, fmt.Errorf("unmodeled ambient %s is not supported; unset it and supply explicit context", key)
		}
	}
	env := make([]string, 0, len(os.Environ()))
	replace := []string{"GOTOOLCHAIN", "GOWORK", "GOFLAGS", "GOOS", "GOARCH", "CGO_ENABLED", "GOPACKAGESDRIVER", "GOCACHEPROG", "GO111MODULE", "GIT_TERMINAL_PROMPT",
		// The worker's identity is withheld from the go command and everything it runs.
		WorkerEnvironment, workerTokenEnvironment}
	if offline {
		replace = append(replace, "GOPROXY", "GONOPROXY", "GOSUMDB", "GONOSUMDB", "GOVCS", "GOAUTH")
	}
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if !slices.Contains(replace, strings.ToUpper(key)) {
			env = append(env, item)
		}
	}
	cgo := "0"
	if context.Cgo {
		cgo = "1"
	}
	env = append(env, "GOTOOLCHAIN=local", "GOWORK=off", "GOFLAGS=-mod=readonly", "GOPACKAGESDRIVER=off",
		"GOCACHEPROG=", "GOOS="+context.GOOS, "GOARCH="+context.GOARCH, "CGO_ENABLED="+cgo,
		"GO111MODULE=on", "GIT_TERMINAL_PROMPT=0")
	if offline {
		env = append(env, "GOPROXY=off", "GONOPROXY=none", "GOSUMDB=off", "GONOSUMDB=*", "GOVCS=*:off", "GOAUTH=off")
	}
	return env, nil
}

func ResolveContext(ctx context.Context, requested BuildContext, offline bool) (BuildContext, error) {
	if requested.GOOS == "" {
		requested.GOOS = os.Getenv("GOOS")
		if requested.GOOS == "" {
			requested.GOOS = runtime.GOOS
		}
	}
	if requested.GOARCH == "" {
		requested.GOARCH = os.Getenv("GOARCH")
		if requested.GOARCH == "" {
			requested.GOARCH = runtime.GOARCH
		}
	}
	slices.Sort(requested.Tags)
	requested.Tags = slices.Compact(requested.Tags)
	if requested.Tags == nil {
		requested.Tags = []string{}
	}
	env, err := goEnvironment(requested, offline)
	if err != nil {
		return requested, err
	}
	command := exec.CommandContext(ctx, "go", "version")
	command.Env = env
	data, err := command.Output()
	if ctx.Err() != nil {
		return requested, ctx.Err()
	}
	if err != nil {
		return requested, fmt.Errorf("installed Go toolchain required: %w", err)
	}
	fields := strings.Fields(string(data))
	if len(fields) < 3 || !supportedGo(fields[2]) {
		return requested, fmt.Errorf("installed stable Go %s or later required; automatic toolchain installation is disabled", strings.TrimPrefix(minimumGo, "go"))
	}
	// -changed lists only settings that differ from the defaults, whether they
	// come from the environment or from GOENV. Naming the keys skips the
	// C compiler probe, which opens the build cache and so would start a
	// persisted GOCACHEPROG before it could be rejected.
	keys := []string{"GOFLAGS", "GOCACHEPROG"}
	if variable, ok := archVariables[requested.GOARCH]; ok {
		keys = append(keys, variable)
	}
	configuration := exec.CommandContext(ctx, "go", append([]string{"env", "-changed", "-json"}, keys...)...)
	configuration.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOOS="+requested.GOOS, "GOARCH="+requested.GOARCH)
	settingsJSON, err := configuration.Output()
	if ctx.Err() != nil {
		return requested, ctx.Err()
	}
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && len(exit.Stderr) > 0 {
		err = errors.New(strings.TrimSpace(string(exit.Stderr)))
	}
	if err != nil {
		return requested, fmt.Errorf("cannot inspect effective Go build settings: %w", err)
	}
	var settings map[string]string
	if err := json.Unmarshal(settingsJSON, &settings); err != nil {
		return requested, fmt.Errorf("invalid effective Go build settings: %w", err)
	}
	if settings["GOFLAGS"] != "" || settings["GOCACHEPROG"] != "" {
		return requested, errors.New("unmodeled persisted GOFLAGS/GOCACHEPROG is not supported; remove it from GOENV and supply explicit context")
	}
	requested.GoVersion = fields[2]
	// A setting such as GOAMD64=v3 selects files with architecture feature
	// build tags such as amd64.v3, so it is part of the context.
	arch := requested.GOARCH
	if variable, ok := archVariables[arch]; ok && settings[variable] != "" {
		arch += "." + settings[variable]
	}
	requested.ID = fmt.Sprintf("%s-%s-cgo%t", requested.GOOS, arch, requested.Cgo)
	if len(requested.Tags) > 0 {
		requested.ID += "-" + strings.Join(requested.Tags, "+")
	}
	return requested, nil
}

// archVariables names the setting that selects the architecture feature
// build tags of each GOARCH.
var archVariables = map[string]string{
	"386": "GO386", "amd64": "GOAMD64", "arm": "GOARM", "arm64": "GOARM64",
	"mips": "GOMIPS", "mipsle": "GOMIPS", "mips64": "GOMIPS64", "mips64le": "GOMIPS64",
	"ppc64": "GOPPC64", "ppc64le": "GOPPC64", "riscv64": "GORISCV64", "wasm": "GOWASM",
}

func logicalRoot(root, selector string) (string, error) {
	if selector == "." {
		return root, nil
	}
	if err := safeName(selector); err != nil {
		return "", err
	}
	target := filepath.Join(root, filepath.FromSlash(selector))
	if !within(root, target) {
		return "", errors.New("module selector escapes source root")
	}
	return target, nil
}

// DiscoverModules pairs the modules of the two snapshots. Request.Validate
// has already checked module selectors and mappings. A release tag as the old
// revision gives a module its baseline version unless the mapping has one.
func DiscoverModules(old, new Snapshot, options LoadOptions) ([]ModuleMapping, error) {
	mappings := slices.Clone(options.Mapping.Modules)
	if selectors := slices.Clone(options.Scope.Selectors.Modules); len(selectors) > 0 {
		slices.Sort(selectors)
		for _, selector := range slices.Compact(selectors) {
			mappings = append(mappings, ModuleMapping{Key: selector, Old: selector, New: selector})
		}
	} else if len(mappings) == 0 {
		members := map[string]ModuleMapping{}
		for i, snapshot := range []Snapshot{old, new} {
			dirs, err := defaultModuleDirs(snapshot.Root)
			if err != nil {
				return nil, err
			}
			// Without either file the root is not a Go module source, such as
			// a wrong directory or an empty checkout. Treating it as a version
			// without modules would report the other side as an addition.
			if dirs == nil {
				return nil, fmt.Errorf("the %s side has no go.mod or go.work at its root; to compare with a version without them, select the modules explicitly (--module)", []string{"old", "new"}[i])
			}
			for _, dir := range dirs {
				m := members[dir]
				m.Key = dir
				if i == 0 {
					m.Old = dir
				} else {
					m.New = dir
				}
				members[dir] = m
			}
		}
		if len(members) == 0 {
			return nil, errors.New("go.work lists no modules on either side")
		}
		for _, key := range slices.Sorted(maps.Keys(members)) {
			mappings = append(mappings, members[key])
		}
	}
	for i := range mappings {
		if mappings[i].BaselineVersion == nil && mappings[i].Old != "" {
			mappings[i].BaselineVersion = taggedVersion(old, mappings[i].Old)
		}
	}
	return mappings, nil
}

// taggedVersion returns the version that the snapshot's tag gives the module in
// directory dir, or nil if it is not a release tag of that module. The tags of
// a nested module omit a trailing /vN directory only when it matches the
// major version suffix declared in go.mod.
func taggedVersion(snapshot Snapshot, dir string) *string {
	tagDir, release := path.Split(snapshot.Tag)
	if release == "" || semver.Canonical(release) != release {
		return nil
	}
	// The tag can belong to a module with another major version. LoadModule
	// reports a go.mod file that can't be read.
	manifest, err := os.ReadFile(filepath.Join(snapshot.Root, filepath.FromSlash(dir), "go.mod"))
	if err != nil {
		return nil
	}
	_, major, ok := module.SplitPathVersion(modfile.ModulePath(manifest))
	if !ok || module.CheckPathMajor(release, major) != nil {
		return nil
	}
	moduleDir := path.Join("/", dir)
	if strings.HasPrefix(major, "/") {
		moduleDir = strings.TrimSuffix(moduleDir, major)
	}
	if path.Join("/", tagDir) != path.Join("/", moduleDir) {
		return nil
	}
	return &release
}

// NestedModules is the code of the diagnostic about modules that the default
// selection leaves out. Unlike the others, it does not explain a failure.
const NestedModules = "selection.nested-modules"

// nestedModules lists the directories of the modules below root, which the
// default selection leaves out without a go.work file. Like go, it ignores
// vendor, testdata and names that start with "." or "_".
func nestedModules(root string) ([]string, error) {
	if _, err := os.Stat(filepath.Join(root, "go.work")); err == nil {
		return nil, nil
	}
	var nested []string
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == root {
			return err
		}
		if entry.IsDir() {
			if base := entry.Name(); base == "vendor" || base == "testdata" || strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
				return filepath.SkipDir
			}
			return nil
		}
		if dir := filepath.Dir(name); entry.Name() == "go.mod" && dir != root {
			relative, err := filepath.Rel(root, dir)
			nested = append(nested, filepath.ToSlash(relative))
			return err
		}
		return nil
	})
	return nested, err
}

// Discover each side independently: one can have a root module while the
// other uses a workspace, or the two workspaces can list different members.
func defaultModuleDirs(root string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(root, "go.work"))
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		return []string{"."}, nil
	}
	if err != nil {
		return nil, err
	}
	work, err := modfile.ParseWork("go.work", data, nil)
	if err != nil {
		return nil, err
	}
	dirs := []string{}
	for _, use := range work.Use {
		dir := filepath.ToSlash(filepath.Clean(use.Path))
		member, err := logicalRoot(root, dir)
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(member, "go.mod")); err != nil {
			return nil, fmt.Errorf("go.work member %q: %w", dir, err)
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

func readManifest(root string) (*modfile.File, error) {
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, err
	}
	file, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return nil, err
	}
	if file.Module == nil || file.Module.Mod.Path == "" {
		return nil, errors.New("go.mod requires an explicit module path")
	}
	return file, nil
}

func prepareReplacements(ctx context.Context, snapshot Snapshot, root string, manifest *modfile.File, options LoadOptions, side string, copies map[string]string) (func() error, error) {
	cleanup := func() error { return nil }
	if len(manifest.Replace) == 0 {
		return cleanup, nil
	}
	manifestPath := filepath.Join(root, "go.mod")
	original, err := os.ReadFile(manifestPath)
	if err != nil {
		return cleanup, err
	}
	info, err := os.Stat(manifestPath)
	if err != nil {
		return cleanup, err
	}
	var owned []string
	changed := false
	cleanup = func() error {
		var failures []error
		if changed {
			if err := os.Chmod(manifestPath, info.Mode().Perm()|0200); err != nil {
				failures = append(failures, err)
			} else {
				failures = append(failures, os.WriteFile(manifestPath, original, info.Mode().Perm()), os.Chmod(manifestPath, info.Mode().Perm()))
			}
		}
		for _, directory := range owned {
			failures = append(failures, removeOwned(directory))
		}
		return errors.Join(failures...)
	}
	data, err := manifest.Format()
	if err != nil {
		return cleanup, err
	}
	execution, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return cleanup, err
	}
	for _, replacement := range execution.Replace {
		if replacement.New.Version != "" {
			continue
		}
		target := filepath.Clean(filepath.Join(root, replacement.New.Path))
		if filepath.IsAbs(replacement.New.Path) {
			target = replacement.New.Path
		}
		if within(snapshot.Root, target) {
			continue
		}
		var directory string
		for _, mapping := range options.Mapping.Replacements {
			logical, mapped := mapping.Old, mapping.OldDirectory
			if side == "new" {
				logical, mapped = mapping.New, mapping.NewDirectory
			}
			if logical == replacement.New.Path {
				if directory != "" {
					return cleanup, errors.New("conflicting replacement mappings")
				}
				directory = mapped
			}
		}
		if directory == "" {
			return cleanup, fmt.Errorf("external local replacement %q requires an explicit %s directory mapping", replacement.New.Path, side)
		}
		destination := copies[directory]
		if destination == "" {
			destination, err = os.MkdirTemp(filepath.Dir(snapshot.Root), ".go-surface-mapped-")
			if err != nil {
				return cleanup, err
			}
			owned = append(owned, destination)
			if _, err := copyDirectory(ctx, directory, destination); err != nil {
				return cleanup, err
			}
			if _, err := readManifest(destination); err != nil {
				return cleanup, err
			}
			copies[directory] = destination
		}
		if err := execution.AddReplace(replacement.Old.Path, replacement.Old.Version, filepath.ToSlash(destination), ""); err != nil {
			return cleanup, err
		}
		changed = true
	}
	if changed {
		data, err := execution.Format()
		if err != nil {
			return cleanup, err
		}
		if err := os.Chmod(manifestPath, info.Mode().Perm()|0200); err != nil {
			return cleanup, err
		}
		return cleanup, os.WriteFile(manifestPath, data, 0600)
	}
	return cleanup, nil
}

func LoadModule(ctx context.Context, snapshot Snapshot, mapping ModuleMapping, options LoadOptions, side string) (loaded *LoadedModule, err error) {
	selector := mapping.Old
	if side == "new" {
		selector = mapping.New
	}
	if selector == "" { // Not a workspace member on this side.
		return nil, nil
	}
	root, err := logicalRoot(snapshot.Root, selector)
	if err != nil {
		return nil, err
	}
	manifest, err := readManifest(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	env, err := goEnvironment(options.Context, options.Offline)
	if err != nil {
		return nil, err
	}
	vendorRoot := root
	members := []string{root}
	if data, readErr := os.ReadFile(filepath.Join(snapshot.Root, "go.work")); readErr == nil {
		work, err := modfile.ParseWork("go.work", data, nil)
		if err != nil {
			return nil, err
		}
		var uses []string
		for _, use := range work.Use {
			target := filepath.Join(snapshot.Root, use.Path)
			if filepath.IsAbs(use.Path) || !within(snapshot.Root, target) {
				return nil, errors.New("workspace use escapes the input; provide explicit contained module mappings")
			}
			uses = append(uses, target)
		}
		// A module that go.work does not use, such as tools/, loads on its own.
		if slices.Contains(uses, root) {
			for _, replacement := range work.Replace {
				if replacement.New.Version == "" {
					target := filepath.Join(snapshot.Root, replacement.New.Path)
					if filepath.IsAbs(replacement.New.Path) || !within(snapshot.Root, target) {
						return nil, errors.New("workspace replacement escapes input; provide a contained explicit analysis workspace")
					}
				}
			}
			for i, item := range env {
				if strings.HasPrefix(item, "GOWORK=") {
					env[i] = "GOWORK=" + filepath.Join(snapshot.Root, "go.work")
				}
			}
			vendorRoot = snapshot.Root
			members = append(members, uses...)
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return nil, readErr
	}
	flags := []string{"-mod=readonly"}
	if info, err := os.Stat(filepath.Join(vendorRoot, "vendor")); err == nil && info.IsDir() {
		flags = []string{"-mod=vendor"}
		// Go reads vendored code and never the replacement directories.
		members = nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect vendor directory: %w", err)
	}
	// Go applies replace directives from every workspace member, including
	// those outside the selected module. Check them all before invoking Go.
	copies := map[string]string{}
	restore := func(cleanup func() error) { err = errors.Join(err, cleanup()) }
	slices.Sort(members)
	for _, member := range slices.Compact(members) {
		file := manifest
		if member != root {
			file, err = readManifest(member)
			if err != nil {
				return nil, err
			}
		}
		cleanup, err := prepareReplacements(ctx, snapshot, member, file, options, side, copies)
		defer restore(cleanup)
		if err != nil {
			return nil, err
		}
	}
	if len(options.Context.Tags) > 0 {
		flags = append(flags, "-tags="+strings.Join(options.Context.Tags, ","))
	}
	isolated := options.Scope.Kind == "file" && options.Scope.FileMode != nil && *options.Scope.FileMode == "isolated"
	patterns := []string{"./..."}
	if isolated {
		files := options.IsolatedOld
		if side == "new" {
			files = options.IsolatedNew
		}
		patterns = nil
		for _, file := range files {
			selected, err := logicalRoot(root, file)
			if err != nil || !strings.HasSuffix(file, ".go") {
				return nil, errors.New("isolated file selectors must name contained Go source files")
			}
			patterns = append(patterns, selected)
		}
	}
	config := packages.Config{
		Context: ctx, Dir: root, Env: env, BuildFlags: flags,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
			packages.NeedDeps | packages.NeedTypes | packages.NeedTypesSizes | packages.NeedModule |
			packages.NeedSyntax | packages.NeedTypesInfo | packages.NeedEmbedFiles,
	}
	if options.Scope.Kind == "package" || (options.Scope.Kind == "file" && !isolated) {
		patterns, err = selectedPatterns(config, snapshot, manifest.Module.Mod.Path, options)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
	}
	var pkgs []*packages.Package
	if len(patterns) > 0 {
		pkgs, err = packages.Load(&config, patterns...)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, fmt.Errorf("load selected module: %w", err)
		}
	}
	loaded = &LoadedModule{Key: mapping.Key, Path: manifest.Module.Mod.Path, Root: root, Manifest: manifest,
		Packages: map[string]*packages.Package{}, All: map[string]*packages.Package{}, Selected: map[string]string{}}
	// checked lists the selected packages, including any that an error leaves
	// without files, so that their errors still count.
	var checked []*packages.Package
	for _, pkg := range pkgs {
		if pkg.PkgPath != "command-line-arguments" && (pkg.Module == nil || pkg.Module.Path != loaded.Path) {
			continue
		}
		if pkg.Name == "main" || (!options.IncludeInternal && internalPath(pkg.PkgPath)) {
			continue
		}
		relative := strings.TrimPrefix(strings.TrimPrefix(pkg.PkgPath, loaded.Path), "/")
		if pkg.PkgPath == "command-line-arguments" {
			relative = "."
		}
		if options.Scope.Kind == "package" && !matchesPackage(pkg.PkgPath, relative, options.Scope.Selectors.Packages) {
			continue
		}
		if options.Scope.Kind == "file" && (options.Scope.FileMode == nil || *options.Scope.FileMode != "isolated") {
			selected := false
			for _, file := range options.Scope.Selectors.Files {
				full, err := logicalRoot(snapshot.Root, file)
				if err != nil {
					return nil, err
				}
				if slices.Contains(pkg.GoFiles, full) || slices.Contains(pkg.CompiledGoFiles, full) {
					selected = true
					loaded.Selected[full] = file
				} else if pkg.Dir != "" && filepath.Dir(full) == filepath.Clean(pkg.Dir) {
					// The file's package without the file, as after a rename,
					// still answers for the declarations the other side selects.
					selected = true
				}
			}
			if !selected {
				continue
			}
		}
		checked = append(checked, pkg)
		// Test-only packages and packages without files for this build
		// context cannot be imported.
		if len(pkg.GoFiles) > 0 {
			loaded.Packages[relative] = pkg
		}
	}
	// Only the selected packages and their imports must type-check, and only
	// they belong in the dependency inventory: ./... also returns commands and
	// internal tools that the API never reaches. Without a selected package,
	// every error explains why.
	inventory := len(checked) > 0
	if !inventory {
		checked = pkgs
	}
	var loadErrors []error
	for pkg := range packages.Postorder(checked) {
		for _, diagnostic := range pkg.Errors {
			loadErrors = append(loadErrors, errors.New(strings.ReplaceAll(diagnostic.Error(), snapshot.Root, side)))
		}
		if pkg.IllTyped || pkg.Types == nil {
			loadErrors = append(loadErrors, fmt.Errorf("incomplete type data for %s", pkg.PkgPath))
		}
		if inventory {
			loaded.All[pkg.PkgPath] = pkg
		}
	}
	if len(loadErrors) != 0 {
		return nil, errors.Join(loadErrors...)
	}
	return loaded, nil
}

// selectedPatterns lists the module's packages without type-checking them and
// returns the import paths a package or package-context file scope selects.
// Only those packages and their dependency graph are loaded and validated, so
// a broken package outside that graph cannot block a narrow comparison.
// Errors in a selected package, its sibling files or its imports still do.
// A package that cannot be listed cleanly but matches the selection is still
// selected, so its errors surface during loading instead of being skipped.
//
// Any number of import paths may be returned: within a single packages.Load,
// go/packages splits the patterns into go list invocations of at most 16,383
// characters each (below the 32,767-character Windows command-line limit) and
// type-checks the merged result once, so every selection size loads in one
// type universe. TestLargeNarrowSelection guards this.
func selectedPatterns(config packages.Config, snapshot Snapshot, modulePath string, options LoadOptions) ([]string, error) {
	config.Mode = packages.NeedName | packages.NeedFiles | packages.NeedModule
	listed, err := packages.Load(&config, "./...")
	if err != nil {
		return nil, fmt.Errorf("list selected module: %w", err)
	}
	var files []string
	for _, file := range options.Scope.Selectors.Files {
		full, err := logicalRoot(snapshot.Root, file)
		if err != nil {
			return nil, err
		}
		files = append(files, full)
	}
	var patterns []string
	for _, pkg := range listed {
		inModule := pkg.PkgPath == modulePath || strings.HasPrefix(pkg.PkgPath, modulePath+"/")
		if (pkg.Module != nil && pkg.Module.Path != modulePath) || (pkg.Module == nil && !inModule) {
			continue
		}
		relative := strings.TrimPrefix(strings.TrimPrefix(pkg.PkgPath, modulePath), "/")
		selected := pkg.Name != "main" && (options.IncludeInternal || !internalPath(pkg.PkgPath))
		if options.Scope.Kind == "package" {
			selected = selected && matchesPackage(pkg.PkgPath, relative, options.Scope.Selectors.Packages)
		} else {
			selected = selected && slices.ContainsFunc(files, func(file string) bool {
				return (pkg.Dir != "" && filepath.Dir(file) == filepath.Clean(pkg.Dir)) ||
					slices.Contains(pkg.GoFiles, file) || slices.Contains(pkg.IgnoredFiles, file)
			})
		}
		if selected {
			patterns = append(patterns, pkg.PkgPath)
		}
	}
	return patterns, nil
}

func internalPath(path string) bool {
	return slices.Contains(strings.Split(path, "/"), "internal")
}

func matchesPackage(importPath, relative string, selectors []string) bool {
	for _, selector := range selectors {
		selector = strings.TrimPrefix(selector, "./")
		for _, candidate := range []string{importPath, relative} {
			if selector == candidate || (selector == "." && candidate == "") || selector == "..." {
				return true
			}
			if prefix, ok := strings.CutSuffix(selector, "/..."); ok && (candidate == prefix || strings.HasPrefix(candidate, prefix+"/")) {
				return true
			}
		}
	}
	return false
}

func ValidateSelection(old, new *LoadedModule, options LoadOptions) error {
	if old == nil && new == nil {
		return errors.New("found no go.mod file on either side")
	}
	if options.Scope.Kind == "package" {
		for _, selector := range options.Scope.Selectors.Packages {
			found := false
			for _, module := range []*LoadedModule{old, new} {
				if module == nil {
					continue
				}
				for relative, pkg := range module.Packages {
					found = found || matchesPackage(pkg.PkgPath, relative, []string{selector})
				}
			}
			if !found {
				return fmt.Errorf("package selector %q matches no package to analyze on either side; main, test-only and internal packages are skipped by default", selector)
			}
		}
	}
	if options.Scope.Kind == "file" && (options.Scope.FileMode == nil || *options.Scope.FileMode != "isolated") {
		for _, selector := range options.Scope.Selectors.Files {
			found := false
			for _, module := range []*LoadedModule{old, new} {
				if module == nil {
					continue
				}
				for _, chosen := range module.Selected {
					found = found || chosen == selector
				}
			}
			if !found {
				return fmt.Errorf("file selector %q matches no analyzed file on either side; it may be missing or build-excluded, and main, test-only and internal packages are skipped by default", selector)
			}
		}
	}
	count := 0
	for _, module := range []*LoadedModule{old, new} {
		if module != nil {
			count += len(module.Packages)
		}
	}
	if count == 0 {
		return errors.New("found no packages to analyze on either side; main, test-only and internal packages are skipped by default")
	}
	return nil
}

func RequirementChanges(old, new *LoadedModule, context string) []Change {
	if old == nil || new == nil {
		return nil
	}
	var changes []Change
	add := func(rule, before, after, reason string) {
		if before != after {
			changes = append(changes, Change{RuleID: rule, Module: old.Key, Compatibility: Informational,
				Origin: Direct, Contexts: []string{context}, Details: Details{Old: Pointer(before), New: Pointer(after)}, Reason: reason})
		}
	}
	// Go assumes go 1.16 for a go.mod without a go directive.
	goVersion := func(file *modfile.File) string {
		if file.Go == nil {
			return "1.16"
		}
		return file.Go.Version
	}
	if before, after := goVersion(old.Manifest), goVersion(new.Manifest); version.Compare("go"+before, "go"+after) < 0 {
		add("requirement.go", before, after, fmt.Sprintf("The declared minimum Go version increased from %s to %s.", before, after))
	}
	requirements := func(file *modfile.File) string {
		var entries []string
		for _, require := range file.Require {
			entries = append(entries, require.Mod.Path+"@"+require.Mod.Version)
		}
		slices.Sort(entries)
		return strings.Join(entries, "\n")
	}
	replacements := func(file *modfile.File) string {
		var entries []string
		for _, replace := range file.Replace {
			entries = append(entries, replace.Old.Path+"@"+replace.Old.Version+"=>"+replace.New.Path+"@"+replace.New.Version)
		}
		slices.Sort(entries)
		return strings.Join(entries, "\n")
	}
	add("requirement.module", requirements(old.Manifest), requirements(new.Manifest), "Declared module requirements changed.")
	add("requirement.replace", replacements(old.Manifest), replacements(new.Manifest), "Declared replacement requirements changed.")
	return changes
}
