package surface

import (
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/dariuszporowski/go-surface/internal/diff"
)

// ErrInvalidRequest is wrapped by every error that rejects a [Request] before
// analysis starts.
var ErrInvalidRequest = errors.New("invalid request")

// Request describes one comparison. Its JSON form is the strict document read
// by gsfc --request.
//
// The zero values of Mode, Load.Scope.Kind, Load.Scope.FileMode (for
// [ScopeFile]), Policy.FailOn and Tool are replaced with defaults; see
// [Compare].
type Request struct {
	// Old is the baseline source.
	Old Source `json:"old"`
	// New is the candidate source.
	New Source `json:"new"`
	// Mode selects which revisions are compared. Default: ModeDirect.
	Mode Mode `json:"mode"`
	// Load selects what is analyzed in each source.
	Load LoadOptions `json:"load"`
	// Contexts lists the build contexts to analyze. Empty selects one host
	// context with cgo disabled.
	Contexts []BuildContext `json:"contexts"`
	// Policy controls failure, dependency reporting and network use.
	Policy Policy `json:"policy"`
	// Tool identifies the producing program in the report. Leave it zero to
	// use the linked go-surface module; programs that embed go-surface may set
	// Version and Revision to their own build.
	Tool Tool `json:"tool"`
}

// SourceKind selects how a [Source] is read.
type SourceKind string

// Source kinds.
const (
	// SourceGit reads the committed tree of a revision in a Git repository.
	SourceGit SourceKind = "git"
	// SourceDirectory reads the files on disk, including uncommitted edits.
	SourceDirectory SourceKind = "directory"
)

// Source is one side of a comparison. Use [GitSource] or [DirectorySource] to
// construct one.
type Source struct {
	// Kind selects a Git revision or a directory.
	Kind SourceKind `json:"kind"`
	// Root is a Git repository local path or URL, or a local directory path.
	Root string `json:"root"`
	// Ref is the Git revision; it must be empty for SourceDirectory.
	Ref string `json:"ref,omitempty"`
}

// GitSource selects the committed tree of revision ref in the Git repository
// at root, which may be a local path or an explicit https://, http://, ssh://,
// git://, file:// or scp-style SSH URL. URLs fetch the selected revision and its
// history into a temporary repository; local paths never fetch.
// URL refs accept HEAD, branches, tags, fully qualified refs and full commit IDs.
// Local paths also accept abbreviated commit IDs, ^ and ~ ancestry, and the
// ^{} and ^{commit} suffixes. HTTP(S) requires smart HTTP and uses anonymous
// access; SSH uses an SSH agent and checks known hosts. Git credential helpers
// are not used, and partial clones are not supported. Uncommitted edits are
// not included. URL sources are rejected when Policy.Offline is true.
func GitSource(root, ref string) Source {
	return Source{Kind: SourceGit, Root: root, Ref: ref}
}

// DirectorySource selects the files on disk under root, including uncommitted
// edits.
func DirectorySource(root string) Source {
	return Source{Kind: SourceDirectory, Root: root}
}

// Mode selects which revisions are compared.
type Mode string

// Comparison modes.
const (
	// ModeDirect compares the old and new sources as given.
	ModeDirect Mode = "direct"
	// ModeMergeBase compares the merge base of two Git revisions with the new
	// revision, as a pull request review does.
	ModeMergeBase Mode = "merge-base"
)

// LoadOptions selects what is analyzed in each source.
type LoadOptions struct {
	// Scope selects modules, packages or files.
	Scope Scope `json:"scope"`
	// IncludeInternal includes internal library packages.
	IncludeInternal bool `json:"includeInternal"`
	// Mapping pairs modules and external replacements that cannot be matched
	// automatically.
	Mapping Mapping `json:"mapping"`
	// OldFiles lists the module-relative old files for FileModeIsolated.
	OldFiles []string `json:"oldFiles"`
	// NewFiles lists the module-relative new files for FileModeIsolated.
	NewFiles []string `json:"newFiles"`
}

// ScopeKind selects the granularity of a [Scope].
type ScopeKind string

// Scope kinds.
const (
	// ScopeModule analyzes whole modules.
	ScopeModule ScopeKind = "module"
	// ScopePackage analyzes the packages matched by Selectors.Packages.
	ScopePackage ScopeKind = "package"
	// ScopeFile analyzes the declarations of selected files.
	ScopeFile ScopeKind = "file"
)

// FileMode selects how [ScopeFile] files are loaded.
type FileMode string

// File modes.
const (
	// FileModePackage loads Selectors.Files in their complete package context.
	FileModePackage FileMode = "package"
	// FileModeIsolated loads LoadOptions.OldFiles and NewFiles on their own.
	FileModeIsolated FileMode = "isolated"
)

// Scope selects what is analyzed. Package and file selections do not cover
// an entire module, so they get no version advice.
type Scope struct {
	// Kind is the selection granularity. Default: ScopeModule.
	Kind ScopeKind `json:"kind"`
	// FileMode is set only for ScopeFile. Default: FileModePackage.
	FileMode *FileMode `json:"fileMode"`
	// Selectors lists what Kind selects.
	Selectors Selectors `json:"selectors"`
}

// Selectors lists the modules, package patterns or files of a [Scope].
type Selectors struct {
	// Modules lists contained module roots. Empty selects the root module or
	// the members of a go.work file in the source.
	Modules []string `json:"modules"`
	// Packages lists package patterns for ScopePackage, such as "./api/...".
	Packages []string `json:"packages"`
	// Files lists root-relative files for FileModePackage.
	Files []string `json:"files"`
	// OldFiles records LoadOptions.OldFiles in reports; on input it must be
	// empty or equal to it.
	OldFiles []string `json:"oldFiles,omitempty"`
	// NewFiles records LoadOptions.NewFiles in reports; on input it must be
	// empty or equal to it.
	NewFiles []string `json:"newFiles,omitempty"`
}

// Mapping pairs old and new modules and external replacement directories.
type Mapping struct {
	// Modules pairs module directories; it conflicts with Selectors.Modules.
	Modules []ModuleMapping `json:"modules"`
	// Replacements pairs the directories of external replacement modules.
	Replacements []ReplacementMapping `json:"replacements"`
}

// ModuleMapping pairs an old and a new module directory under one key.
type ModuleMapping struct {
	// Key names the pair in reports; keys are unique.
	Key string `json:"key"`
	// Old is the root-relative old module directory, or ".".
	Old string `json:"old"`
	// New is the root-relative new module directory, or ".".
	New string `json:"new"`
	// BaselineVersion is the released semantic version of Old, such as
	// "v1.2.3", used for version advice. If it is nil and the old revision is
	// a release tag, the advice uses the version of the tag.
	BaselineVersion *string `json:"baselineVersion,omitempty"`
}

// ReplacementMapping pairs the old and new directories of a replacement
// module that lies outside the sources.
type ReplacementMapping struct {
	// Old is the replacement path in the old go.mod.
	Old string `json:"old"`
	// New is the replacement path in the new go.mod.
	New string `json:"new"`
	// OldDirectory is the directory that provides Old.
	OldDirectory string `json:"oldDirectory"`
	// NewDirectory is the directory that provides New.
	NewDirectory string `json:"newDirectory"`
}

// BuildContext is one platform, cgo and build-tag combination to analyze.
type BuildContext struct {
	// ID identifies the context in reports; it is assigned by the analysis
	// and ignored on input.
	ID string `json:"id"`
	// GoVersion is the analyzing toolchain version; it is assigned by the
	// analysis and ignored on input.
	GoVersion string `json:"goVersion"`
	// GOOS is the target operating system. Empty selects $GOOS or the host.
	GOOS string `json:"goos"`
	// GOARCH is the target architecture. Empty selects $GOARCH or the host.
	GOARCH string `json:"goarch"`
	// Cgo enables cgo; it requires a C compiler for the target.
	Cgo bool `json:"cgo"`
	// Tags lists individual build tags.
	Tags []string `json:"tags"`
}

// FailOn selects which completed analyses violate the policy.
type FailOn string

// Failure policies.
const (
	// FailOnBreaking fails on breaking changes.
	FailOnBreaking FailOn = "breaking"
	// FailOnAny fails on any change, including compatible and informational
	// changes.
	FailOnAny FailOn = "any"
	// FailOnNever never fails a completed analysis.
	FailOnNever FailOn = "never"
)

// Policy controls failure, dependency reporting and network use.
type Policy struct {
	// FailOn selects the failure gate. Default: FailOnBreaking.
	FailOn FailOn `json:"failOn"`
	// CompareImports also reports dependency-only API changes, counted in
	// Result.DependencySummary, and applies FailOn to them.
	CompareImports bool `json:"compareImports"`
	// Offline turns off network access for module downloads, version control,
	// checksum lookups and authentication. Git URL sources, including file://,
	// are rejected; local repositories still work when they hold every object
	// the comparison needs.
	Offline bool `json:"offline"`
}

// Tool identifies the program, engine and policy that produced a report.
type Tool struct {
	// Version is the producing program's version.
	Version string `json:"version"`
	// Revision is the producing program's source revision.
	Revision string `json:"revision"`
	// Engine is the analysis engine identity.
	Engine string `json:"engine"`
	// Policy is the compatibility policy identity.
	Policy string `json:"policy"`
}

// Validate reports whether [Compare] accepts r after applying its defaults.
// Every error wraps [ErrInvalidRequest].
func (r Request) Validate() error {
	_, err := r.engine()
	return err
}

// engine returns the validated engine form of r after applying defaults.
func (r Request) engine() (diff.Request, error) {
	internal := engineRequest(r.withDefaults())
	if internal.Tool.Engine != diff.EngineID || internal.Tool.Policy != diff.PolicyID {
		return diff.Request{}, fmt.Errorf("%w: tool engine and policy must be empty or the go-surface identity", ErrInvalidRequest)
	}
	if err := internal.Validate(); err != nil {
		return diff.Request{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return internal, nil
}

func (r Request) withDefaults() Request {
	if r.Mode == "" {
		r.Mode = ModeDirect
	}
	if r.Load.Scope.Kind == "" {
		r.Load.Scope.Kind = ScopeModule
	}
	if r.Load.Scope.Kind == ScopeFile && r.Load.Scope.FileMode == nil {
		r.Load.Scope.FileMode = new(FileModePackage)
	}
	if r.Policy.FailOn == "" {
		r.Policy.FailOn = FailOnBreaking
	}
	if r.Tool.Engine == "" {
		r.Tool.Engine = diff.EngineID
	}
	if r.Tool.Policy == "" {
		r.Tool.Policy = diff.PolicyID
	}
	if r.Tool.Version == "" || r.Tool.Revision == "" {
		version, revision := moduleVersion()
		if r.Tool.Version == "" {
			r.Tool.Version = version
		}
		if r.Tool.Revision == "" {
			r.Tool.Revision = revision
		}
	}
	return r
}

const modulePath = "github.com/dariuszporowski/go-surface"

// moduleVersion reports the version of the linked go-surface module and, when
// it is the main module, its VCS revision.
var moduleVersion = sync.OnceValues(func() (version, revision string) {
	version, revision = "devel", "unknown"
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version, revision
	}
	for _, module := range append([]*debug.Module{&info.Main}, info.Deps...) {
		if module.Path != modulePath {
			continue
		}
		if module.Replace != nil {
			module = module.Replace
		}
		if module.Version != "" && module.Version != "(devel)" {
			version = module.Version
		}
		break
	}
	if info.Main.Path == modulePath {
		dirty := false
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				if setting.Value != "" {
					revision = setting.Value
				}
			case "vcs.modified":
				dirty = setting.Value == "true"
			}
		}
		if dirty && revision != "unknown" && !strings.HasSuffix(revision, "+dirty") {
			revision += "+dirty"
		}
	}
	return version, revision
})
