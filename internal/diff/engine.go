package diff

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode"

	"github.com/dariuszporowski/go-surface/internal/compat"
	"golang.org/x/tools/go/packages"
)

type workerRequest struct {
	Old     Snapshot `json:"old"`
	New     Snapshot `json:"new"`
	Request Request  `json:"request"`
}

// WorkerFlag and WorkerEnvironment identify a process that Compare started as
// its analysis worker: the flag is the only argument and the variable is "1".
const (
	WorkerFlag        = "--internal-analysis-worker"
	WorkerEnvironment = "GO_SURFACE_INTERNAL_WORKER"
)

// workerTokenEnvironment carries the worker's one-time authorization.
const workerTokenEnvironment = "GO_SURFACE_INTERNAL_WORKER_TOKEN"

// IsWorker reports whether a process with args (excluding the program name)
// and environment lookup getenv was started as an analysis worker.
func IsWorker(args []string, getenv func(string) string) bool {
	return getenv(WorkerEnvironment) == "1" && len(args) == 1 && args[0] == WorkerFlag
}

// Package-private seams that tests replace to inject failures after a valid
// report while still exercising the production worker and cleanup paths.
var (
	workerArguments = []string{WorkerFlag}
	resolveSources  = ResolvePair
)

// prepare validates request, resolves its build contexts and materializes both
// sources into an owned snapshot that the returned cleanup removes.
func prepare(ctx context.Context, request Request) (Request, Snapshot, Snapshot, func() error, error) {
	if err := request.Validate(); err != nil {
		return request, Snapshot{}, Snapshot{}, nil, err
	}
	requested := request.Contexts
	if len(requested) == 0 {
		requested = []BuildContext{{}}
	}
	var contexts []BuildContext
	for _, build := range requested {
		resolved, err := ResolveContext(ctx, build, request.Policy.Offline)
		if err != nil {
			return request, Snapshot{}, Snapshot{}, nil, err
		}
		// Analyze a context once even if it is requested twice, for example by
		// name and as the default.
		if !slices.ContainsFunc(contexts, func(c BuildContext) bool { return c.ID == resolved.ID && slices.Equal(c.Tags, resolved.Tags) }) {
			contexts = append(contexts, resolved)
		}
	}
	request.Contexts = contexts
	old, new, cleanup, err := resolveSources(ctx, request.Old, request.New, request.Mode)
	return request, old, new, cleanup, err
}

// snapshotDiagnostic hides the owned snapshot location from a report message.
func snapshotDiagnostic(old Snapshot, message string) string {
	return safeDiagnostic(strings.ReplaceAll(message, filepath.Dir(old.Root), "analysis"))
}

// CompareInProcess analyzes request in the calling process. Unlike Compare, it
// cannot prove that every descendant of the go commands it runs has exited
// before the snapshot is removed; a removal that fails is reported as an
// execution.cleanup diagnostic.
func CompareInProcess(ctx context.Context, request Request) (*Result, error) {
	request, old, new, cleanup, err := prepare(ctx, request)
	if err != nil {
		return nil, err
	}
	result, analysisErr := AnalyzeSnapshots(ctx, old, new, request)
	cleanupErr := cleanup()
	if ctx.Err() != nil {
		return nil, errors.Join(ctx.Err(), analysisErr, cleanupErr)
	}
	if result == nil {
		return nil, errors.Join(analysisErr, cleanupErr)
	}
	if cleanupErr != nil {
		result.MarkExecutionFailure("execution.cleanup", snapshotDiagnostic(old, "analysis snapshot cleanup failed: "+cleanupErr.Error()))
	}
	return result, errors.Join(analysisErr, cleanupErr)
}

// Compare analyzes request in an owned worker process started from executable,
// which must route WorkerFlag to ExecuteWorker. The worker's descendants are
// proven to have exited before the snapshot is removed.
func Compare(ctx context.Context, request Request, executable string) (*Result, error) {
	request, old, new, cleanup, err := prepare(ctx, request)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(workerRequest{old, new, request})
	if err != nil {
		return nil, errors.Join(err, cleanup())
	}
	authorization := rand.Text()
	if err := os.WriteFile(filepath.Join(filepath.Dir(old.Root), ".worker-authorization"), []byte(authorization), 0600); err != nil {
		return nil, errors.Join(err, cleanup())
	}
	output, stderr, workerErr := runOwnedWorker(ctx, executable, workerArguments,
		append(os.Environ(), WorkerEnvironment+"=1", workerTokenEnvironment+"="+authorization), payload)
	var cleanupErr error
	if errors.Is(workerErr, errUndrained) {
		// Never delete a snapshot that a live owned process may still use.
		cleanupErr = fmt.Errorf("owned snapshot %s was kept because owned analysis processes may still be running", filepath.Dir(old.Root))
	} else {
		cleanupErr = cleanup()
	}
	if ctx.Err() != nil {
		return nil, errors.Join(ctx.Err(), workerErr, cleanupErr)
	}
	if len(output) == 0 {
		// The start of a crash dump names the cause; the rest lists goroutines.
		message, limit := safeDiagnostic(string(stderr)), 2048
		if len(message) > limit {
			message = strings.ToValidUTF8(message[:limit], "") + " [truncated]"
		}
		return nil, errors.Join(fmt.Errorf("analysis worker failed without a report: %s", message), workerErr, cleanupErr)
	}
	var result Result
	decoder := json.NewDecoder(strings.NewReader(string(output)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil {
		return nil, errors.Join(fmt.Errorf("invalid analysis-worker result: %w", err), workerErr, cleanupErr)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.Join(errors.New("unexpected trailing analysis-worker output"), workerErr, cleanupErr)
	}
	if err := result.Validate(); err != nil {
		return nil, errors.Join(err, workerErr, cleanupErr)
	}
	// The worker's documented exit after an incomplete report is the
	// analysis's own outcome. Any other worker failure after a valid report,
	// or snapshot cleanup that did not finish, is an execution error the
	// report must carry before anything presents it.
	sanitize := func(message string) string { return snapshotDiagnostic(old, message) }
	switch {
	case errors.Is(workerErr, errUndrained):
		result.MarkExecutionFailure("execution.lifecycle", sanitize("owned analysis processes were not proven to exit: "+workerErr.Error()))
	case workerErr != nil && (result.Status == Complete || !incompleteWorkerExit(workerErr)):
		result.MarkExecutionFailure("execution.worker", sanitize("analysis worker failed after reporting: "+workerErr.Error()))
	}
	if cleanupErr != nil {
		result.MarkExecutionFailure("execution.cleanup", sanitize("analysis snapshot cleanup failed: "+cleanupErr.Error()))
	}
	return &result, errors.Join(workerErr, cleanupErr)
}

func ExecuteWorker(input io.Reader, output, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var work workerRequest
	decoder := json.NewDecoder(input)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&work); err != nil {
		_, _ = fmt.Fprintln(stderr, "invalid internal analysis request")
		return 2
	}
	if err := work.Request.Validate(); err != nil {
		_, _ = fmt.Fprintln(stderr, safeDiagnostic(err.Error()))
		return 2
	}
	parent := filepath.Dir(work.Old.Root)
	token, tokenErr := os.ReadFile(filepath.Join(parent, ".worker-authorization"))
	expected := os.Getenv(workerTokenEnvironment)
	if tokenErr != nil || expected == "" || subtle.ConstantTimeCompare(token, []byte(expected)) != 1 ||
		filepath.Base(work.Old.Root) != "old" || filepath.Base(work.New.Root) != "new" ||
		filepath.Dir(work.New.Root) != parent || !strings.HasPrefix(filepath.Base(parent), "go-surface-sources-") {
		_, _ = fmt.Fprintln(stderr, "unauthorized internal analysis workspace")
		return 2
	}
	result, err := AnalyzeSnapshots(ctx, work.Old, work.New, work.Request)
	if result == nil {
		_, _ = fmt.Fprintln(stderr, safeDiagnostic(err.Error()))
		return 2
	}
	if writeErr := json.NewEncoder(output).Encode(result); writeErr != nil {
		_, _ = fmt.Fprintln(stderr, "cannot write internal analysis result")
		return 2
	}
	if err != nil {
		return 2
	}
	return 0
}

func AnalyzeSnapshots(ctx context.Context, old, new Snapshot, request Request) (*Result, error) {
	mappings, err := DiscoverModules(old, new, request.Load)
	if err != nil {
		return nil, err
	}
	result := &Result{
		SchemaVersion: SchemaVersion, Tool: request.Tool, Status: Complete,
		Inputs: Inputs{old.Input, new.Input}, Scope: request.Load.Scope, Policy: request.Policy,
		Contexts: request.Contexts, Coverage: Coverage{Requested: len(mappings) * len(request.Contexts),
			CompleteForSelection: true, WholeModules: request.Load.Scope.Kind == "module"},
	}
	for _, mapping := range mappings {
		result.Modules = append(result.Modules, ModuleResult{Key: mapping.Key, Status: Complete,
			VersionAdvice: VersionAdvice{BaselineVersion: mapping.BaselineVersion}})
	}
	result.Scope.Selectors.OldFiles = slices.Clone(request.Load.IsolatedOld)
	result.Scope.Selectors.NewFiles = slices.Clone(request.Load.IsolatedNew)
	if request.Load.Scope.Kind == "module" && len(request.Load.Scope.Selectors.Modules)+len(request.Load.Mapping.Modules) == 0 {
		var nested []string
		for _, snapshot := range []Snapshot{old, new} {
			dirs, err := nestedModules(snapshot.Root)
			if err != nil {
				return nil, err
			}
			nested = append(nested, dirs...)
		}
		slices.Sort(nested)
		nested = slices.Compact(nested)
		if len(nested) > 0 {
			names := strings.Join(nested[:min(3, len(nested))], ", ")
			if len(nested) > 3 {
				names += fmt.Sprintf(" and %d more", len(nested)-3)
			}
			result.Diagnostics = append(result.Diagnostics, Diagnostic{Code: NestedModules,
				Message: safeDiagnostic("Only the root module was checked. Use --module to select nested modules: " + names)})
		}
	}
	var failures []error
	for _, build := range request.Contexts {
		for i, mapping := range mappings {
			options := request.Load
			options.Context, options.Offline = build, request.Policy.Offline
			before, oldErr := LoadModule(ctx, old, mapping, options, "old")
			var after *LoadedModule
			var newErr error
			if ctx.Err() == nil {
				after, newErr = LoadModule(ctx, new, mapping, options, "new")
			} else {
				newErr = ctx.Err()
			}
			if before != nil {
				result.Modules[i].OldPath = Pointer(before.Path)
			}
			if after != nil {
				result.Modules[i].NewPath = Pointer(after.Path)
			}
			analysisErr := errors.Join(oldErr, newErr)
			if analysisErr == nil {
				analysisErr = ValidateSelection(before, after, options)
			}
			if analysisErr != nil {
				failures = append(failures, analysisErr)
				result.Status, result.Modules[i].Status = Incomplete, Incomplete
				result.Coverage.CompleteForSelection = false
				result.Coverage.Unavailable++
				message := strings.ReplaceAll(strings.ReplaceAll(analysisErr.Error(), old.Root, "old"), new.Root, "new")
				if filepath.Dir(old.Root) == filepath.Dir(new.Root) {
					message = strings.ReplaceAll(message, filepath.Dir(old.Root), "analysis")
				}
				if len(mappings) > 1 || mapping.Key != "." {
					message = "module " + mapping.Key + ": " + message
				}
				result.Diagnostics = append(result.Diagnostics, Diagnostic{"analysis.unavailable", safeDiagnostic(message), Pointer(build.ID)})
				continue
			}
			result.Coverage.Analyzed++
			result.Changes = append(result.Changes, RequirementChanges(before, after, build.ID)...)
			moduleChanges := compareModule(before, after, options, request.Policy.CompareImports)
			for _, change := range moduleChanges {
				if change.Compatibility == Unqualified {
					result.Status, result.Modules[i].Status = Incomplete, Incomplete
					result.Coverage.CompleteForSelection = false
					failures = append(failures, fmt.Errorf("unqualified semantic rule %s", change.RuleID))
				}
			}
			result.Changes = append(result.Changes, moduleChanges...)
		}
	}
	if result.Status != Complete && result.Coverage.Analyzed == 0 {
		result.Status = Error
	}
	result.Canonicalize()
	if err := result.Validate(); err != nil {
		return nil, errors.Join(err, errors.Join(failures...))
	}
	return result, errors.Join(failures...)
}

func compareModule(old, new *LoadedModule, options LoadOptions, compareImports bool) []Change {
	var changes []Change
	key := ""
	before, after := map[string]*packages.Package{}, map[string]*packages.Package{}
	if old != nil {
		key, before = old.Key, old.Packages
	}
	if new != nil {
		key, after = new.Key, new.Packages
	}
	context := options.Context.ID
	moduleChange := func(rule string, class Compatibility, previous, current *string, reason string) {
		changes = append(changes, Change{RuleID: rule, Compatibility: class, Module: key, Origin: Direct,
			Contexts: []string{context}, Details: Details{Old: previous, New: current}, Reason: reason})
	}
	switch {
	case old == nil:
		moduleChange("module.added", Compatible, nil, Pointer(new.Path), "An explicitly selected module was added.")
	case new == nil:
		moduleChange("module.removed", Incompatible, Pointer(old.Path), nil, "An explicitly selected module was removed.")
	case old.Path != new.Path:
		moduleChange("module.path.changed", Incompatible, Pointer(old.Path), Pointer(new.Path),
			fmt.Sprintf("The module path changed from %s to %s.", old.Path, new.Path))
	}
	modules := modulePaths(old, new)
	oldExposure, oldMethods := exposureForSelection(old, options)
	newExposure, newMethods := exposureForSelection(new, options)
	for _, relative := range unionKeys(before, after) {
		a, b := before[relative], after[relative]
		var oldPackage, newPackage *types.Package
		var oldPath, newPath string
		if a != nil {
			oldPackage, oldPath = a.Types, a.PkgPath
		}
		if b != nil {
			newPackage, newPath = b.Types, b.PkgPath
		}
		var events []compat.Event
		if options.Scope.Kind == "file" {
			events = compat.ChangesSelected(oldPackage, newPackage, oldExposure, newExposure, modules)
			events = slices.DeleteFunc(events, func(event compat.Event) bool {
				return outsideSelection(event, oldPath, newPath, oldExposure, newExposure, oldMethods, newMethods)
			})
		} else {
			events = compat.Changes(oldPackage, newPackage, modules)
		}
		changes = append(changes, translateEvents(events, a, b, key, context, Direct, old, new)...)
	}
	oldAll, newAll := map[string]*packages.Package{}, map[string]*packages.Package{}
	if old != nil {
		oldAll = old.All
	}
	if new != nil {
		for path, pkg := range new.All {
			if !modules.Kept[path] {
				newAll[modules.OldPath(path)] = pkg
			}
		}
	}
	directPaths := map[string]bool{}
	for _, group := range []map[string]*packages.Package{before, after} {
		for _, pkg := range group {
			directPaths[pkg.PkgPath] = true
		}
	}
	// A declaration may have moved into the selected file. Check the old
	// package to see which dependency types callers could already use.
	if options.Scope.Kind == "file" && old != nil {
		baseline := PublicExposure(before)
		for path, names := range newExposure {
			path = modules.OldPath(path)
			for name, current := range names {
				// Do not import other files' instances of an already selected type.
				prior, selected := oldExposure[path][name]
				if access, ok := baseline[path][name]; ok && (!selected || (!prior.Held && current.Held)) {
					oldExposure.Add(compat.Exposure{path: {name: access}})
				}
			}
		}
	}
	for _, path := range unionKeys(oldAll, newAll) {
		a, b := oldAll[path], newAll[path]
		// A dependency the selection starts or stops importing has no API
		// change of its own; any effect on callers already shows in the
		// selected packages' declarations.
		if directPaths[path] || a == nil || b == nil {
			continue
		}
		oldPackage, newPackage := a.Types, b.Types
		public := map[string]bool{}
		// If only the new API exposes a type, report changes to that type
		// only when the caller asks to compare imports. An unexported one can
		// replace a type that the old API exposes, though.
		exposed, current := oldExposure[oldPackage.Path()], newExposure[newPackage.Path()]
		selected := maps.Clone(current)
		maps.DeleteFunc(selected, func(name string, _ compat.Access) bool {
			_, known := exposed[name]
			return known || token.IsExported(name)
		})
		if len(selected) > 0 {
			// An inferred variable such as var V = dep.New() can expose a
			// private receiver. Start from names reachable on both sides,
			// not every private declaration that still exists.
			used := compat.Expose([]*types.Package{newPackage}, func(object types.Object) bool {
				_, before := exposed[object.Name()]
				_, after := current[object.Name()]
				return before && after
			}).Names(newPackage)
			replaced := slices.ContainsFunc(slices.Collect(maps.Keys(exposed)), func(name string) bool { return !token.IsExported(name) && !used[name] })
			maps.DeleteFunc(selected, func(name string, _ compat.Access) bool { return !replaced || !used[name] })
		}
		// Keep the concrete instances that both selections expose, even
		// when the dependency only declares a generic result.
		for name, access := range current {
			if access.Held && exposed[name].Held {
				selected[name] = access
			}
		}
		events := compat.ChangesSelected(oldPackage, newPackage, oldExposure, compat.Exposure{newPackage.Path(): selected}, modules)
		for _, event := range events {
			public[eventIdentity(event)] = true
		}
		changes = append(changes, translateEvents(events, a, b, key, context, Exposed, old, new)...)
		if compareImports {
			var inventory []compat.Event
			for _, event := range compat.Changes(oldPackage, newPackage, modules) {
				if !public[eventIdentity(event)] {
					inventory = append(inventory, event)
				}
			}
			changes = append(changes, translateEvents(inventory, a, b, key, context, DependencyOnly, old, new)...)
		}
	}
	return changes
}

func modulePaths(old, new *LoadedModule) compat.Modules {
	if old == nil || new == nil || old.Path == new.Path {
		return compat.Modules{}
	}
	m := compat.Modules{Old: old.Path, New: new.Path, Moved: map[string]string{}, Kept: map[string]bool{}}
	for path, pkg := range new.All {
		if pkg.Module == nil || pkg.Module.Path != new.Path {
			continue
		}
		oldPath := old.Path + strings.TrimPrefix(path, new.Path)
		if prev := old.All[oldPath]; prev == nil || prev.Module == nil || prev.Module.Path != old.Path {
			continue
		}
		m.Moved[path] = oldPath
		if new.All[oldPath] != nil {
			m.Kept[oldPath] = true
		}
	}
	return m
}

func unionKeys[T any](old, new map[string]T) []string {
	keys := make([]string, 0, len(old)+len(new))
	for key := range old {
		keys = append(keys, key)
	}
	for key := range new {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// receiverMethods maps a receiver type, by package path and name, to the
// methods a file selection selects without the receiver's declaration.
type receiverMethods map[[2]string]map[string]bool

// exposureForSelection returns what the selection exposes in module and, for
// a file selection, the receivers it exposes only through selected methods.
// Clients reach such a receiver through those methods, not its other members.
func exposureForSelection(module *LoadedModule, options LoadOptions) (compat.Exposure, receiverMethods) {
	if module == nil {
		return nil, nil
	}
	if options.Scope.Kind != "file" || (options.Scope.FileMode != nil && *options.Scope.FileMode == "isolated") {
		return PublicExposure(module.Packages), nil
	}
	selected := func(object types.Object) bool {
		for _, pkg := range module.Packages {
			if pkg.Fset != nil && module.Selected[sourcePosition(pkg, object, module.Root).Filename] != "" {
				return true
			}
		}
		return false
	}
	exposure := publicExposure(module.Packages, func(object types.Object) bool { return object.Exported() && selected(object) })
	full := PublicExposure(module.Packages)
	methods, receivers := receiverMethods{}, map[[2]string]compat.Access{}
	for _, pkg := range module.Packages {
		for _, object := range pkg.TypesInfo.Defs {
			method, ok := object.(*types.Func)
			if !ok || !method.Exported() || !selected(method) {
				continue
			}
			signature, ok := method.Type().(*types.Signature)
			if !ok || signature.Recv() == nil {
				continue
			}
			receiver := signature.Recv().Type()
			if pointer, ok := receiver.(*types.Pointer); ok {
				receiver = pointer.Elem()
			}
			named, ok := types.Unalias(receiver).(*types.Named)
			// Methods of function-local interfaces are not package API, even
			// when the local type shadows an exposed package-level name.
			if !ok || named.Obj().Parent() != named.Obj().Pkg().Scope() {
				continue
			}
			key := [2]string{named.Obj().Pkg().Path(), named.Obj().Name()}
			if _, exposed := full[key[0]][key[1]]; !exposed {
				continue
			}
			// A selected method exposes what its signature mentions; clients
			// hold values of its receiver only as the full API allows.
			exposure.Add(compat.ExposeMethod(method))
			if methods[key] == nil {
				methods[key] = map[string]bool{}
			}
			methods[key][method.Name()] = true
			receivers[key] = full[key[0]][key[1]]
		}
	}
	for key := range methods {
		if _, exposed := exposure[key[0]][key[1]]; exposed {
			delete(methods, key)
		}
	}
	for key, access := range receivers {
		exposure.Add(compat.Exposure{key[0]: {key[1]: access}})
	}
	return exposure, methods
}

// outsideSelection reports whether event concerns a member of a receiver
// that neither side exposes beyond its selected methods.
func outsideSelection(event compat.Event, oldPath, newPath string, oldExposure, newExposure compat.Exposure, oldMethods, newMethods receiverMethods) bool {
	oldSelected, inOld := oldMethods[[2]string{oldPath, event.Symbol}]
	newSelected, inNew := newMethods[[2]string{newPath, event.Symbol}]
	if inOld && (event.RuleID == "declaration.removed" || event.RuleID == "declaration.kind.changed") {
		return false // Losing the receiver also removes its selected methods.
	}
	if !inOld && !inNew {
		return false
	}
	// A side that exposes the receiver otherwise exposes all of it.
	if _, exposed := oldExposure[oldPath][event.Symbol]; !inOld && exposed {
		return false
	}
	if _, exposed := newExposure[newPath][event.Symbol]; !inNew && exposed {
		return false
	}
	return !oldSelected[event.Member] && !newSelected[event.Member]
}

func eventIdentity(event compat.Event) string {
	identity := struct {
		Rule, Symbol, Member         string
		Old, New                     *string
		TypeParameter                *int
		OldConstraint, NewConstraint *string
	}{
		event.RuleID, event.Symbol, event.Member, event.Old, event.New, event.TypeParameter, event.OldConstraint, event.NewConstraint}
	data, _ := json.Marshal(identity)
	return string(data)
}

func translateEvents(events []compat.Event, oldPkg, newPkg *packages.Package, module, context string, origin Origin, old, new *LoadedModule) []Change {
	var changes []Change
	for _, event := range events {
		change := Change{RuleID: event.RuleID, Compatibility: Compatibility(event.Compatibility), Module: module,
			Origin: origin, Contexts: []string{context}, Reason: event.Reason,
			Details: Details{Old: event.Old, New: event.New, TypeParameter: event.TypeParameter, OldConstraint: event.OldConstraint, NewConstraint: event.NewConstraint}}
		if event.Symbol != "" {
			change.Symbol = Pointer(event.Symbol)
		}
		if event.Member != "" {
			change.Details.Member = Pointer(event.Member)
		}
		if newPkg != nil {
			change.Package = Pointer(newPkg.PkgPath)
		} else if oldPkg != nil {
			change.Package = Pointer(oldPkg.PkgPath)
		}
		change.OldLocation = objectLocation(event.OldObject, oldPkg, old, "old")
		change.NewLocation = objectLocation(event.NewObject, newPkg, new, "new")
		changes = append(changes, change)
	}
	return changes
}

func sourcePosition(pkg *packages.Package, object types.Object, root string) token.Position {
	// Report the declaration in the analyzed Go file, even when generated
	// source has a //line directive pointing at a template.
	position := pkg.Fset.PositionFor(object.Pos(), false)
	if !within(root, position.Filename) {
		// cgo type-checks intermediate files outside the module and maps
		// declarations back to the original source with line directives.
		position = pkg.Fset.Position(object.Pos())
	}
	return position
}

func objectLocation(object types.Object, pkg *packages.Package, module *LoadedModule, side string) *Location {
	if object == nil || pkg == nil || pkg.Fset == nil || module == nil {
		return nil
	}
	position := sourcePosition(pkg, object, module.Root)
	if !position.IsValid() || position.Column == 0 || !within(module.Root, position.Filename) {
		return nil
	}
	file, err := filepath.Rel(module.Root, position.Filename)
	if err != nil {
		return nil
	}
	return &Location{Side: side, File: filepath.ToSlash(file), Line: position.Line, Column: position.Column}
}

var credentialURL = regexp.MustCompile(`(?i)(https?://)[^/\s@]+@`)

func safeDiagnostic(message string) string {
	message = credentialURL.ReplaceAllString(message, "${1}[redacted]@")
	// Joined errors stay readable on one line.
	message = strings.ReplaceAll(strings.ReplaceAll(strings.TrimRight(message, "\r\n"), "\r\n", "\n"), "\n", "; ")
	var safe strings.Builder
	for _, r := range message {
		if unicode.IsControl(r) {
			fmt.Fprintf(&safe, "\\u%04x", r)
		} else {
			safe.WriteRune(r)
		}
	}
	return safe.String()
}
