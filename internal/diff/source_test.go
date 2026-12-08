package diff

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dariuszporowski/go-surface/internal/testutil"
)

func fixtureGit(t *testing.T, root string, input string, args ...string) string {
	t.Helper()
	return testutil.Git(t, root, input, args...)
}

func fixtureRepo(t *testing.T) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	fixtureGit(t, root, "", "init", "--quiet")
	testutil.Write(t, root, "api.go", "package api\nconst Value = 1\n")
	testutil.Write(t, root, ".gitattributes", "api.go export-ignore\n")
	fixtureGit(t, root, "", "add", "--", "api.go", ".gitattributes")
	tree := fixtureGit(t, root, "", "write-tree")
	old := fixtureGit(t, root, "old\n", "commit-tree", tree)
	fixtureGit(t, root, "", "update-ref", "refs/heads/fixture", old)
	testutil.Write(t, root, "api.go", "package api\nconst Value = 2\n")
	fixtureGit(t, root, "", "add", "--", "api.go")
	tree = fixtureGit(t, root, "", "write-tree")
	newID := fixtureGit(t, root, "new\n", "commit-tree", tree, "-p", old)
	fixtureGit(t, root, "", "update-ref", "refs/heads/fixture", newID)
	fixtureGit(t, root, "", "symbolic-ref", "HEAD", "refs/heads/fixture")
	fixtureGit(t, root, "", "tag", "-a", "-m", "annotated", "v1", old)
	return root, old, newID
}

func TestImmutableSources(t *testing.T) {
	root, old, newID := fixtureRepo(t)
	testutil.Write(t, root, "untracked", "do not clean")
	before := fixtureGit(t, root, "", "status", "--porcelain=v1", "--untracked-files=all")
	index, err := os.ReadFile(filepath.Join(root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"direct", "merge-base"} {
		a, b, cleanup, err := ResolvePair(context.Background(), Source{"git", root, "v1"}, Source{"git", root, newID}, mode)
		if err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(filepath.Join(a.Root, "api.go"))
		if err != nil || !strings.Contains(string(content), "= 1") || a.Input.ID != old || b.Input.ID != newID {
			t.Fatalf("incorrect exact snapshot: %s %v %+v %+v", content, err, a.Input, b.Input)
		}
		owned := a.Root
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(owned); !os.IsNotExist(err) {
			t.Fatal("snapshot not cleaned")
		}
	}
	if after := fixtureGit(t, root, "", "status", "--porcelain=v1", "--untracked-files=all"); after != before {
		t.Fatal("worktree status changed")
	}
	afterIndex, err := os.ReadFile(filepath.Join(root, ".git", "index"))
	if err != nil || string(index) != string(afterIndex) {
		t.Fatal("index changed")
	}
	if fixtureGit(t, root, "", "rev-parse", "HEAD") != newID {
		t.Fatal("HEAD changed")
	}
}

func TestSourceFailuresAndRouting(t *testing.T) {
	root, old, newID := fixtureRepo(t)
	sentinel, _, sentinelHead := fixtureRepo(t)
	t.Setenv("GIT_DIR", filepath.Join(sentinel, ".git"))
	t.Setenv("GIT_WORK_TREE", sentinel)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(sentinel, ".git", "sentinel-index"))
	a, _, cleanup, err := ResolvePair(context.Background(), Source{"git", root, old}, Source{"git", root, newID}, "direct")
	if err != nil {
		t.Fatal(err)
	}
	if a.Input.ID != old {
		t.Fatal("ambient routing selected sentinel")
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if fixtureGit(t, sentinel, "", "rev-parse", "HEAD") != sentinelHead {
		t.Fatal("sentinel changed")
	}
	for _, ref := range []string{"--help", "missing", "", "HEAD^{tree}"} {
		_, _, _, err := ResolvePair(context.Background(), Source{"git", root, ref}, Source{"git", root, newID}, "direct")
		if err == nil {
			t.Fatalf("accepted invalid/noncommit ref %q", ref)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, _, err := ResolvePair(ctx, Source{"git", root, old}, Source{"git", root, newID}, "direct"); err == nil {
		t.Fatal("cancellation ignored")
	}
}

func TestDirectorySources(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "path with spaces/api.go", "package api\nconst \u0394 = 1\n")
	testutil.Write(t, root, ".git/sentinel", "not analysis data")
	a, b, cleanup, err := ResolvePair(context.Background(), Source{"directory", root, ""}, Source{"directory", root, ""}, "direct")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Error(err)
		}
	}()
	if a.Input.ID != b.Input.ID || a.Input.AnchorID != nil {
		t.Fatal("directory fingerprint unstable")
	}
	if _, err := os.Stat(filepath.Join(a.Root, ".git")); !os.IsNotExist(err) {
		t.Fatal("copied Git metadata")
	}
}

func TestUnsafeMaterialization(t *testing.T) {
	// Git refuses tree entry names with a slash; materializing one could
	// write through a symlink from an earlier entry.
	root := t.TempDir()
	fixtureGit(t, root, "", "init", "--quiet")
	blob, err := hex.DecodeString(fixtureGit(t, root, "package api\n", "hash-object", "-w", "--stdin"))
	if err != nil {
		t.Fatal(err)
	}
	tree := fixtureGit(t, root, "100644 api/api.go\x00"+string(blob), "hash-object", "-w", "--literally", "-t", "tree", "--stdin")
	commit := fixtureGit(t, root, "crafted\n", "commit-tree", tree)
	if _, _, _, err := ResolvePair(t.Context(), Source{"git", root, commit}, Source{"git", root, commit}, "direct"); err == nil || !strings.Contains(err.Error(), "slash") {
		t.Fatalf("materialized a tree entry name with a slash: %v", err)
	}
	for _, name := range []string{"../escape", "/absolute", ".git/config", "a/../b"} {
		if err := writeEntry(t.TempDir(), name, []byte("data"), 0600, false, map[string]bool{}); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	if err := writeEntry(t.TempDir(), "link", []byte("../escape"), 0, true, map[string]bool{}); err == nil {
		t.Fatal("escaping symlink accepted")
	}
	if err := writeEntry(t.TempDir(), "large.go", []byte("version https://git-lfs.github.com/spec/v1\n"), 0600, false, map[string]bool{}); err == nil {
		t.Fatal("LFS pointer accepted")
	}
	if err := writeEntry(t.TempDir(), "logo.png", []byte("version https://git-lfs.github.com/spec/v1\n"), 0600, false, map[string]bool{}); err != nil {
		t.Fatalf("LFS pointer for a non-Go file rejected: %v", err)
	}
	if runtime.GOOS == "windows" {
		for _, name := range []string{"NUL.go", "x:stream", "trailing.", "trailing ", `bad\path`} {
			if safeName(name) == nil {
				t.Fatalf("unrepresentable Windows path accepted: %s", name)
			}
		}
	} else if err := writeEntry(t.TempDir(), "NUL.go", []byte("legal"), 0600, false, map[string]bool{}); err != nil {
		t.Fatal("legal non-Windows name rejected")
	}
}

func TestConcurrentSources(t *testing.T) {
	root, old, newID := fixtureRepo(t)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, _, cleanup, err := ResolvePair(context.Background(), Source{"git", root, old}, Source{"git", root, newID}, "direct")
			if err != nil {
				t.Error(err)
				return
			}

			if err := cleanup(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if fixtureGit(t, root, "", "rev-parse", "HEAD") != newID {
		t.Fatal("concurrent read mutated HEAD")
	}
}

func TestRepositoryForms(t *testing.T) {
	root, old, newID := fixtureRepo(t)
	bare := filepath.Join(t.TempDir(), "bare.git")
	fixtureGit(t, filepath.Dir(bare), "", "clone", "--quiet", "--bare", root, bare)
	linked := filepath.Join(t.TempDir(), "linked")
	fixtureGit(t, root, "", "worktree", "add", "--quiet", "--detach", linked, newID)
	for _, repository := range []string{bare, linked} {
		a, b, cleanup, err := ResolvePair(context.Background(), Source{"git", repository, old}, Source{"git", repository, newID}, "direct")
		if err != nil {
			t.Fatal(err)
		}
		if a.Input.ID != old || b.Input.ID != newID {
			t.Fatal("incorrect repository resolution")
		}
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
	}
	fixtureGit(t, root, "", "sparse-checkout", "set", "--no-cone", "/not-present")
	a, _, cleanup, err := ResolvePair(context.Background(), Source{"git", root, old}, Source{"git", root, newID}, "direct")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.Root, "api.go")); err != nil {
		t.Fatal("sparse working tree hid object content")
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
}

func TestMissingObjectDoesNotFetch(t *testing.T) {
	root, old, newID := fixtureRepo(t)
	blob := fixtureGit(t, root, "", "rev-parse", old+":api.go")
	object := filepath.Join(root, ".git", "objects", blob[:2], blob[2:])
	if err := os.Remove(object); err != nil {
		t.Fatal(err)
	}
	_, _, cleanup, err := ResolvePair(t.Context(), Source{"git", root, old}, Source{"git", root, newID}, "direct")
	if cleanupErr := cleanup(); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	if err == nil || !strings.Contains(err.Error(), "required blob") || !strings.Contains(err.Error(), "without fetching") {
		t.Fatalf("missing ordinary blob result: %v", err)
	}
	fixtureGit(t, root, "", "config", "extensions.partialClone", "origin")
	fixtureGit(t, root, "", "config", "remote.origin.promisor", "true")
	fixtureGit(t, root, "", "config", "remote.origin.url", "https://127.0.0.1:1/no-network")
	_, _, cleanup, err = ResolvePair(context.Background(), Source{"git", root, old}, Source{"git", root, newID}, "direct")
	if cleanupErr := cleanup(); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	if err == nil || !strings.Contains(err.Error(), "without fetching") {
		t.Fatalf("missing blob result: %v", err)
	}
}

func TestGitRevisionSemantics(t *testing.T) {
	root, old, head := fixtureRepo(t)
	tree := fixtureGit(t, root, "", "rev-parse", head+"^{tree}")
	third := fixtureGit(t, root, "third parent\n", "commit-tree", tree, "-p", old)
	merge := fixtureGit(t, root, "octopus\n", "commit-tree", tree, "-p", head, "-p", old, "-p", third)
	fixtureGit(t, root, "", "update-ref", "refs/heads/merge", merge)
	fixtureGit(t, root, "", "update-ref", "refs/heads/collision", head)
	fixtureGit(t, root, "", "update-ref", "refs/tags/collision", old)
	for _, tc := range []struct{ ref, id string }{
		{"HEAD", head}, {"@", head}, {"HEAD~1", old}, {"HEAD^0", head},
		{"HEAD^{commit}", head}, {"v1^{}", old}, {"merge^3", third},
		{"merge^2", old}, {"merge^1~1", old}, {old[:12], old}, {old[:13], old},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			a, _, cleanup, err := ResolvePair(t.Context(), Source{"git", root, tc.ref}, Source{"git", root, head}, "direct")
			if err != nil {
				t.Fatal(err)
			}
			if a.Input.ID != tc.id {
				t.Fatalf("revision %q selected %s, want %s", tc.ref, a.Input.ID, tc.id)
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, ref := range []string{"collision", "collision~1", "HEAD^{tree}", "HEAD^{blob}", "HEAD:api.go", "HEAD~9999999999999999999999"} {
		_, _, cleanup, err := ResolvePair(t.Context(), Source{"git", root, ref}, Source{"git", root, head}, "direct")
		if err == nil {
			t.Errorf("accepted ambiguous or unsupported revision %q", ref)
		}
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMissingGitSubtree(t *testing.T) {
	root, _, _ := fixtureRepo(t)
	testutil.Write(t, root, "nested/api.go", "package api\nconst Missing = 1\n")
	fixtureGit(t, root, "", "add", "nested/api.go")
	tree := fixtureGit(t, root, "", "write-tree")
	commit := fixtureGit(t, root, "nested\n", "commit-tree", tree)
	subtree := fixtureGit(t, root, "", "rev-parse", commit+":nested")
	if err := os.Remove(filepath.Join(root, ".git", "objects", subtree[:2], subtree[2:])); err != nil {
		t.Fatal(err)
	}
	_, _, cleanup, err := ResolvePair(t.Context(), Source{"git", root, commit}, Source{"git", root, commit}, "direct")
	if err == nil || !strings.Contains(err.Error(), "required tree") {
		t.Fatalf("missing subtree was not reported: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
}

func TestPartialCloneRejected(t *testing.T) {
	root, old, head := fixtureRepo(t)
	fixtureGit(t, root, "", "config", "extensions.partialClone", "origin")
	before := testutil.Fingerprint(t, root)
	_, _, cleanup, err := ResolvePair(t.Context(), Source{"git", root, old}, Source{"git", root, head}, "direct")
	if err == nil || !strings.Contains(err.Error(), "partialclone") || !strings.Contains(err.Error(), "use a full clone or hydrated directory") {
		t.Fatalf("unsupported extension lacks actionable guidance: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if testutil.Fingerprint(t, root) != before {
		t.Fatal("unsupported extension handling modified the source")
	}
}

func TestSymlinkAndCollisionOutcomes(t *testing.T) {
	root := t.TempDir()
	testutil.Write(t, root, "target.go", "package api\n")
	if err := os.Symlink("target.go", filepath.Join(root, "link.go")); err != nil {
		t.Logf("native symlink creation unavailable; required symlink materialization returns error: %v", err)
	} else {
		if err := validateLinks(root); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("loop", filepath.Join(root, "loop")); err != nil {
			t.Fatal(err)
		}
		if validateLinks(root) == nil {
			t.Fatal("cyclic symlink accepted")
		}
	}
	destination := t.TempDir()
	created := map[string]bool{}
	if err := writeEntry(destination, "A/x", []byte("x"), 0600, false, created); err != nil {
		t.Fatal(err)
	}
	err := writeEntry(destination, "a/y", []byte("y"), 0600, false, created)
	_, sameFilesystem := os.Stat(filepath.Join(destination, "a", "x"))
	if sameFilesystem == nil && err == nil {
		t.Fatal("case-folding directory collision accepted")
	}
	if sameFilesystem != nil && err != nil {
		t.Fatalf("case-sensitive filesystem rejected legal paths: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "input")
	if err := os.Symlink(destination, alias); err == nil {
		snapshot := t.TempDir()
		if _, err := copyDirectory(context.Background(), alias, snapshot); err != nil {
			t.Fatalf("directory-root symlink snapshot: %v", err)
		}
		if _, err := os.Stat(filepath.Join(snapshot, "A", "x")); err != nil {
			t.Fatal("directory-root symlink silently produced an empty snapshot")
		}
	}
	if runtime.GOOS == "windows" {
		junction := filepath.Join(t.TempDir(), "junction")
		if output, err := exec.Command("cmd", "/d", "/c", "mklink", "/J", junction, destination).CombinedOutput(); err != nil {
			t.Logf("junction creation unavailable: %v %s", err, output)
		} else {
			snapshot := t.TempDir()
			digest, err := copyDirectory(context.Background(), junction, snapshot)
			if err != nil {
				t.Fatalf("directory-root junction snapshot: %v", err)
			}
			directDigest, err := copyDirectory(context.Background(), destination, t.TempDir())
			if err != nil || digest != directDigest {
				t.Fatalf("junction digest %s != target digest %s (%v)", digest, directDigest, err)
			}
			if _, err := os.Stat(filepath.Join(snapshot, "A", "x")); err != nil {
				t.Fatal("directory-root junction silently produced an empty snapshot")
			}
			nested := filepath.Join(junction, "A", "snapshot")
			if err := os.Mkdir(nested, 0700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(nested) })
			if _, err := copyDirectory(context.Background(), destination, nested); err == nil || !strings.Contains(err.Error(), "inside input") {
				t.Fatalf("snapshot inside junctioned input accepted: %v", err)
			}
		}
	}
	// A root reached through an aliased ancestor, such as macOS /var for
	// /private/var or a Windows short name, still contains its links, while a
	// link escaping it and a snapshot inside the input are still rejected.
	actual := t.TempDir()
	aliased := filepath.Join(t.TempDir(), "aliased")
	if err := os.Symlink(actual, aliased); err != nil {
		t.Logf("directory symlink unavailable; aliased-root cases skipped: %v", err)
		return
	}
	testutil.Write(t, actual, "root/target.go", "package api\n")
	testutil.Write(t, actual, "outside.go", "package api\n")
	if err := os.Symlink("target.go", filepath.Join(actual, "root", "link.go")); err != nil {
		t.Fatal(err)
	}
	if err := validateLinks(filepath.Join(aliased, "root")); err != nil {
		t.Fatalf("aliased root rejected a contained link: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "outside.go"), filepath.Join(actual, "root", "escape.go")); err != nil {
		t.Fatal(err)
	}
	if validateLinks(filepath.Join(aliased, "root")) == nil {
		t.Fatal("aliased root accepted an escaping link")
	}
	nested := filepath.Join(aliased, "root", "snapshot")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := copyDirectory(context.Background(), actual, nested); err == nil || !strings.Contains(err.Error(), "inside input") {
		t.Fatalf("aliased snapshot inside its input accepted: %v", err)
	}
}

func TestOwnedWorkerHelper(t *testing.T) {
	mode := os.Getenv("GO_SURFACE_TEST_WORKER")
	if mode == "" {
		workerReportOutcomes(t)
		return
	}
	if mode == "report" {
		// Report, then exit with the requested status. syscall.Exit bypasses
		// the test framework's os.Exit(0) guard so stdout carries only JSON.
		report, err := os.ReadFile(os.Getenv("GO_SURFACE_TEST_REPORT"))
		var work workerRequest
		if decodeErr := json.NewDecoder(os.Stdin).Decode(&work); err != nil || decodeErr != nil {
			syscall.Exit(4)
		}
		if heartbeat := os.Getenv("GO_SURFACE_TEST_LINGER"); heartbeat != "" {
			// A descendant that never finishes on its own, working inside the
			// snapshot that cleanup must not delete while it is alive.
			child := exec.Command(os.Args[0], "-test.run=^TestOwnedWorkerHelper$")
			child.Dir = work.Old.Root
			child.Env = append(os.Environ(), "GO_SURFACE_TEST_WORKER=child", "GO_SURFACE_TEST_HEARTBEAT="+heartbeat)
			if err := child.Start(); err != nil {
				syscall.Exit(4)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(heartbeat); err == nil {
					break
				}
				if time.Now().After(deadline) {
					syscall.Exit(4)
				}
			}
		}
		if _, err := os.Stdout.Write(report); err != nil {
			syscall.Exit(4)
		}
		code, _ := strconv.Atoi(os.Getenv("GO_SURFACE_TEST_EXIT"))
		syscall.Exit(code)
	}
	if mode == "child" {
		for {
			if err := os.WriteFile(os.Getenv("GO_SURFACE_TEST_HEARTBEAT"), []byte(time.Now().String()), 0600); err != nil {
				os.Exit(3)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if _, err := io.ReadAll(os.Stdin); err != nil {
		os.Exit(3)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestOwnedWorkerHelper$")
	child.Env = append(os.Environ(), "GO_SURFACE_TEST_WORKER=child")
	if err := child.Start(); err != nil {
		os.Exit(3)
	}
	if err := os.WriteFile(os.Getenv("GO_SURFACE_TEST_PID"), []byte(fmt.Sprint(child.Process.Pid)), 0600); err != nil {
		os.Exit(3)
	}
	time.Sleep(time.Hour)
}

// workerReportOutcomes drives Compare through the owned helper worker to show
// how valid reports, worker exits and snapshot cleanup failures combine.
func workerReportOutcomes(t *testing.T) {
	encode := func(status Status) string {
		r := contractResult(t)
		r.Changes = []Change{{RuleID: "object.removed", Module: ".", Compatibility: Incompatible, Origin: Direct, Contexts: []string{"host"}, Reason: "removed"}}
		r.Status, r.Coverage.CompleteForSelection = status, status == Complete
		r.Canonicalize()
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	complete, incomplete := encode(Complete), encode(Incomplete)
	defer func(arguments []string, resolve func(context.Context, Source, Source, string) (Snapshot, Snapshot, func() error, error),
		owner func(*exec.Cmd) (func() error, func() error, func() error, func() (bool, error), func() error, error), now func() time.Time, sleep func(time.Duration)) {
		workerArguments, resolveSources, ownership, drainNow, drainSleep = arguments, resolve, owner, now, sleep
	}(workerArguments, resolveSources, ownership, drainNow, drainSleep)
	workerArguments = []string{"-test.run=^TestOwnedWorkerHelper$"}
	for _, tc := range []struct {
		name, report, exit string
		cleanupFails       bool
		status             Status
		codes              []string
		linger, undrained  bool
	}{
		{"clean", complete, "0", false, Complete, nil, false, false},
		{"worker-failed-after-complete", complete, "3", false, Error, []string{"execution.worker"}, false, false},
		{"cleanup-failed-after-complete", complete, "0", true, Error, []string{"execution.cleanup"}, false, false},
		{"worker-and-cleanup-failed", complete, "3", true, Error, []string{"execution.cleanup", "execution.worker"}, false, false},
		{"honest-incomplete", incomplete, "2", false, Incomplete, nil, false, false},
		{"incomplete-worker-crashed", incomplete, "3", false, Error, []string{"execution.worker"}, false, false},
		{"incomplete-cleanup-failed", incomplete, "2", true, Error, []string{"execution.cleanup"}, false, false},
		{"malformed-report", "{", "3", false, "", nil, false, false},
		{"no-report", "", "3", true, "", nil, false, false},
		// A descendant left running by a normally exiting worker is drained
		// (terminated after the grace period) before its snapshot is deleted.
		{"lingering-descendant-drained", complete, "0", false, Complete, nil, true, false},
		// When owned processes cannot be proven gone, the snapshot is kept.
		{"drain-exhausted", complete, "0", false, Error, []string{"execution.cleanup", "execution.lifecycle"}, true, true},
		// A session membership query that fails for a reason other than the
		// process having exited cannot prove the drain either.
		{"membership-unverifiable", complete, "0", false, Error, []string{"execution.cleanup", "execution.lifecycle"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ownership, drainNow, drainSleep = processOwnership, time.Now, time.Sleep
			if tc.undrained {
				clock := time.Now()
				drainNow, drainSleep = func() time.Time { return clock }, func(d time.Duration) { clock = clock.Add(d) }
				live := func() (bool, error) { return true, nil }
				if tc.name == "membership-unverifiable" {
					live = func() (bool, error) {
						return sessionLive([]int{os.Getpid()}, -1, func(int) (int, error) { return 0, syscall.EPERM }, func(int) bool { return false })
					}
				}
				ownership = func(command *exec.Cmd) (func() error, func() error, func() error, func() (bool, error), func() error, error) {
					attach, terminate, _, _, release, err := processOwnership(command)
					return attach, terminate, func() error { return nil }, live, release, err
				}
			}
			var owned string
			resolveSources = func(context.Context, Source, Source, string) (Snapshot, Snapshot, func() error, error) {
				var err error
				if owned, err = os.MkdirTemp("", "go-surface-sources-"); err != nil {
					t.Fatal(err)
				}
				old, new := Snapshot{Root: filepath.Join(owned, "old")}, Snapshot{Root: filepath.Join(owned, "new")}
				for _, root := range []string{old.Root, new.Root} {
					if err := os.Mkdir(root, 0700); err != nil {
						t.Fatal(err)
					}
				}
				return old, new, func() error {
					err := removeOwned(owned)
					if tc.cleanupFails {
						err = errors.Join(err, fmt.Errorf("remove %s: injected lock", filepath.Join(owned, "old", "api.go")))
					}
					return err
				}, nil
			}
			heartbeat := filepath.Join(t.TempDir(), "heartbeat")
			if tc.linger {
				t.Setenv("GO_SURFACE_TEST_LINGER", heartbeat)
			} else {
				t.Setenv("GO_SURFACE_TEST_LINGER", "")
			}
			report := filepath.Join(t.TempDir(), "report.json")
			if err := os.WriteFile(report, []byte(tc.report), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GO_SURFACE_TEST_WORKER", "report")
			t.Setenv("GO_SURFACE_TEST_REPORT", report)
			t.Setenv("GO_SURFACE_TEST_EXIT", tc.exit)
			input := Source{"directory", t.TempDir(), ""}
			start := time.Now()
			result, err := Compare(context.Background(), Request{Old: input, New: input, Mode: "direct",
				Load: LoadOptions{Scope: Scope{Kind: "module"}}, Policy: Policy{FailOn: "never"}}, os.Args[0])
			elapsed := time.Since(start)
			if (err == nil) != (tc.status == Complete) {
				t.Fatalf("error=%v", err)
			}
			_, statErr := os.Stat(owned)
			if tc.undrained {
				if !errors.Is(err, errUndrained) || statErr != nil {
					t.Fatalf("snapshot deleted without a proven drain: %v, %v", err, statErr)
				}
				// The released job kills the descendant asynchronously.
				if err := removeOwned(owned); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("owned snapshot survived: %v", statErr)
			}
			if tc.linger && !tc.undrained {
				t.Logf("normal-exit drain with a lingering descendant: %s", elapsed)
				if elapsed < drainGrace || elapsed > drainDeadline+3*time.Second {
					t.Fatalf("drain took %s, outside the %s grace and %s deadline", elapsed, drainGrace, drainDeadline)
				}
				before, _ := os.ReadFile(heartbeat)
				time.Sleep(200 * time.Millisecond)
				if after, _ := os.ReadFile(heartbeat); !bytes.Equal(before, after) {
					t.Fatal("lingering owned descendant survived the drain")
				}
			}
			if tc.status == "" {
				if result != nil {
					t.Fatalf("fabricated report from invalid worker output: %+v", result)
				}
				return
			}
			if result == nil || result.Validate() != nil || result.Status != tc.status || len(result.Changes) != 1 || result.Summary.Breaking != 1 {
				t.Fatalf("result=%+v, error=%v", result, err)
			}
			var codes []string
			for _, d := range result.Diagnostics {
				if strings.HasPrefix(d.Code, "execution.") {
					codes = append(codes, d.Code)
					if strings.Contains(d.Message, owned) || strings.Contains(d.Message, os.TempDir()) {
						t.Fatalf("diagnostic exposes snapshot path: %q", d.Message)
					}
				}
			}
			if !slices.Equal(codes, tc.codes) {
				t.Fatalf("execution diagnostics %v, want %v", codes, tc.codes)
			}
			if tc.status != Complete && (result.APIChange != Unknown || result.Coverage.CompleteForSelection || result.ExitCode() != 2 ||
				result.Modules[0].MinimumAPIBump != "unknown") {
				t.Fatalf("non-complete report certified compatibility: %+v", result)
			}
		})
	}
}

func TestOwnedCleanupBudgets(t *testing.T) {
	defer func(remove func(string) error, sleep func(time.Duration), now func() time.Time, drain func(time.Duration)) {
		removeTree, removalSleep, drainNow, drainSleep = remove, sleep, now, drain
	}(removeTree, removalSleep, drainNow, drainSleep)
	windows := runtime.GOOS == "windows"
	// ERROR_SHARING_VIOLATION on Windows; an unrelated errno elsewhere.
	sharing := &os.PathError{Op: "unlinkat", Path: "owned", Err: syscall.Errno(32)}
	for _, tc := range []struct {
		name     string
		failures int
		cause    error
	}{
		{"transient-released", 3, sharing},
		{"persistent", 1000, sharing},
		{"not-transient", 1000, errors.New("not a sharing failure")},
	} {
		t.Run("removal/"+tc.name, func(t *testing.T) {
			calls, slept := 0, time.Duration(0)
			removeTree = func(string) error {
				if calls++; calls <= tc.failures {
					return tc.cause
				}
				return nil
			}
			removalSleep = func(d time.Duration) {
				if d <= 0 {
					t.Fatalf("non-positive retry delay %s", d)
				}
				slept += d
			}
			err := removeOwned("owned-path")
			retried := windows && tc.cause == sharing
			switch {
			case slept > removalRetryBudget:
				t.Fatalf("retry delay %s exceeds %s", slept, removalRetryBudget)
			case !retried && (calls != 1 || slept != 0 || err == nil):
				t.Fatalf("retried a non-transient failure: calls=%d slept=%s err=%v", calls, slept, err)
			case retried && tc.failures < 1000 && (err != nil || calls != tc.failures+1):
				t.Fatalf("transient failure not retried: calls=%d err=%v", calls, err)
			case retried && tc.failures == 1000 && (slept != removalRetryBudget || !errors.Is(err, syscall.Errno(32)) || !strings.Contains(err.Error(), "owned-path remains")):
				t.Fatalf("persistent failure: slept=%s err=%v", slept, err)
			}
		})
	}
	// Drain budget on a fake clock: ownership queries and termination consume
	// it through liveCost/terminateCost.
	for _, tc := range []struct {
		name                    string
		liveFor                 time.Duration
		terminateEnds           bool
		probeErr                error
		liveCost, terminateCost time.Duration
		wantErr                 bool
		terminates              int
	}{
		{"already-drained", 0, false, nil, 0, 0, false, 0},
		{"finishes-in-grace", 300 * time.Millisecond, false, nil, 0, 0, false, 0},
		{"terminated-after-grace", time.Hour, true, nil, 0, 0, false, 1},
		{"terminated-with-slow-calls", time.Hour, true, nil, 100 * time.Millisecond, 2 * time.Second, false, 1},
		{"exhausted", time.Hour, false, nil, 0, 0, true, 1},
		{"unverifiable", time.Hour, false, errors.New("query failed"), 0, 0, true, 0},
		{"termination-consumes-deadline", time.Hour, false, nil, 0, 6 * time.Second, true, 1},
	} {
		t.Run("drain/"+tc.name, func(t *testing.T) {
			start := time.Unix(0, 0)
			clock, terminated, terminates := start, false, 0
			drainNow, drainSleep = func() time.Time { return clock }, func(d time.Duration) { clock = clock.Add(d) }
			err := drainOwned(func() (bool, error) {
				alive := !terminated && clock.Sub(start) < tc.liveFor
				clock = clock.Add(tc.liveCost)
				return alive, tc.probeErr
			}, func() error {
				if elapsed := clock.Sub(start); elapsed < drainGrace {
					t.Errorf("terminated after %s, before the %s grace", elapsed, drainGrace)
				}
				terminates++
				terminated = tc.terminateEnds
				clock = clock.Add(tc.terminateCost)
				return nil
			})
			if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, errUndrained)) || terminates != tc.terminates {
				t.Fatalf("err=%v terminates=%d elapsed=%s", err, terminates, clock.Sub(start))
			}
			if limit := drainDeadline + tc.liveCost + tc.terminateCost; clock.Sub(start) > limit {
				t.Fatalf("drain ran %s, past %s", clock.Sub(start), limit)
			}
		})
	}
	// POSIX session membership: only a process that has exited (ESRCH) or
	// belongs to another session is excluded; any other query failure leaves
	// the drain unproven unless a live member is found anyway.
	const owner = 42
	for _, tc := range []struct {
		name     string
		sessions map[int]error
		zombie   bool
		live     bool
		failure  error
	}{
		{"owned-member", map[int]error{10: nil, 11: nil}, false, true, nil},
		{"owned-zombie", map[int]error{11: nil}, true, false, nil},
		{"unrelated-and-exited", map[int]error{10: nil, 12: syscall.ESRCH}, false, false, nil},
		{"unverifiable", map[int]error{10: nil, 12: syscall.EPERM}, false, false, syscall.EPERM},
		{"unverifiable-with-owned-member", map[int]error{12: syscall.EIO, 11: nil}, false, true, nil},
	} {
		t.Run("membership/"+tc.name, func(t *testing.T) {
			pids := slices.Sorted(maps.Keys(tc.sessions))
			getsid := func(pid int) (int, error) {
				if err := tc.sessions[pid]; err != nil {
					return 0, err
				}
				return map[bool]int{true: owner, false: 1}[pid == 11], nil
			}
			alive, err := sessionLive(pids, owner, getsid, func(int) bool { return tc.zombie })
			if alive != tc.live || !errors.Is(err, tc.failure) || (tc.failure == nil) != (err == nil) {
				t.Fatalf("alive=%v err=%v", alive, err)
			}
			if tc.failure != nil {
				drainNow, drainSleep = time.Now, time.Sleep
				if err := drainOwned(func() (bool, error) { return sessionLive(pids, owner, getsid, func(int) bool { return false }) },
					func() error { return nil }); !errors.Is(err, errUndrained) || !errors.Is(err, tc.failure) {
					t.Fatalf("unverifiable membership drained: %v", err)
				}
			}
		})
	}
	removeTree, removalSleep = os.RemoveAll, time.Sleep
	// Native held-handle controls: a handle released during the retry budget
	// is tolerated; one held past it fails explicitly with the remaining path.
	for _, released := range []bool{true, false} {
		t.Run(fmt.Sprintf("held-handle/released=%v", released), func(t *testing.T) {
			owned := filepath.Join(t.TempDir(), "owned")
			testutil.Write(t, filepath.Join(owned, "old"), "api.go", "package api\n")
			held, err := os.Open(filepath.Join(owned, "old", "api.go"))
			if err != nil {
				t.Fatal(err)
			}
			var closer sync.WaitGroup
			if released {
				closer.Go(func() {
					time.Sleep(300 * time.Millisecond)
					held.Close()
				})
			}
			start := time.Now()
			err = removeOwned(owned)
			elapsed := time.Since(start)
			closer.Wait()
			if !released {
				held.Close()
			}
			t.Logf("removal with held handle (released=%v): %s, %v", released, elapsed, err)
			switch {
			case !windows || released:
				if err != nil || elapsed > removalRetryBudget+3*time.Second {
					t.Fatalf("removal failed: %s %v", elapsed, err)
				}
			case err == nil || !errors.Is(err, syscall.Errno(32)) || !strings.Contains(err.Error(), owned) || elapsed < removalRetryBudget || elapsed > removalRetryBudget+3*time.Second:
				t.Fatalf("persistent lock not explicit within budget: %s %v", elapsed, err)
			}
			if err := os.RemoveAll(owned); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("early-snapshot-failure", func(t *testing.T) {
		old := t.TempDir()
		temp := t.TempDir()
		t.Setenv("TMP", temp)
		t.Setenv("TEMP", temp)
		t.Setenv("TMPDIR", temp)
		if _, _, _, err := ResolvePair(context.Background(), Source{"directory", old, ""}, Source{"directory", filepath.Join(temp, "missing"), ""}, "direct"); err == nil {
			t.Fatal("missing source accepted")
		}
		if entries, err := os.ReadDir(temp); err != nil || len(entries) != 0 {
			t.Fatalf("early failure left owned snapshots: %v %v", entries, err)
		}
	})
}

func TestOwnedWorkerCancellation(t *testing.T) {
	root := t.TempDir()
	heartbeat, pidFile := filepath.Join(root, "heartbeat"), filepath.Join(root, "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, stderr, err := runOwnedWorker(ctx, os.Args[0], []string{"-test.run=^TestOwnedWorkerHelper$"},
			append(os.Environ(), "GO_SURFACE_TEST_WORKER=parent", "GO_SURFACE_TEST_HEARTBEAT="+heartbeat, "GO_SURFACE_TEST_PID="+pidFile), []byte("{}"))
		if len(stderr) != 0 {
			t.Logf("worker stderr: %s", stderr)
		}
		result <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(heartbeat); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("owned child failed to start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("cancelled worker reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("owned worker did not terminate")
	}
	time.Sleep(100 * time.Millisecond)
	before, err := os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	after, err := os.ReadFile(heartbeat)
	if err != nil || string(before) != string(after) {
		t.Fatal("analysis descendant survived cancellation")
	}
}
