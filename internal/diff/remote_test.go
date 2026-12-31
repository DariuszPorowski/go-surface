package diff

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dariuszporowski/go-surface/internal/testutil"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/go-git/go-git/v6/backend"
	"github.com/go-git/go-git/v6/plumbing/transport"
)

func TestGitURLClassification(t *testing.T) {
	for _, root := range []string{".", "../repo", "./repo:name", "/repos/name", `C:\repos\name`, `C:relative`, `\\server\repo`, "path with spaces"} {
		if remote, err := gitURL(root); remote || err != nil {
			t.Fatalf("local path %q classified as URL: %v %v", root, remote, err)
		}
	}
	for _, root := range []string{
		"https://example.invalid/repo.git", "http://localhost:1234/repo",
		"ssh://git@example.invalid/repo.git", "git@example.invalid:owner/repo.git",
		"host:repo", "git://example.invalid/repo", testutil.FileURL(t, t.TempDir()),
	} {
		if remote, err := gitURL(root); !remote || err != nil {
			t.Fatalf("URL %q rejected: %v %v", root, remote, err)
		}
		if err := validateSource(Source{"git", root, "main"}, true); err == nil || !strings.Contains(err.Error(), "offline") {
			t.Fatalf("offline accepted %q: %v", root, err)
		}
	}
	for _, root := range []string{
		"https://example.invalid", "https:///repo", "https://example.invalid/repo#main",
		"https://example.invalid/repo?token=secret", "https://user:secret@example.invalid/repo",
		"ssh://git:secret@example.invalid/repo", "file://elsewhere/repo", "ext::command",
		"custom://example.invalid/repo", "-host:repo", "host:", "host:\nrepo",
	} {
		if _, err := gitURL(root); err == nil {
			t.Fatalf("accepted invalid URL %q", root)
		} else if strings.Contains(err.Error(), "secret") {
			t.Fatal("URL validation leaked credentials")
		}
	}
}

func TestGitURLSources(t *testing.T) {
	root, old, head := fixtureRepo(t)
	fixtureGit(t, root, "", "update-ref", "refs/heads/topic/nested", head)
	fixtureGit(t, root, "", "update-ref", "refs/pull/42/head", head)
	fixtureGit(t, root, "", "update-ref", "refs/tags/lightweight", old)
	fixtureGit(t, root, "", "update-ref", "refs/heads/ambiguous", head)
	fixtureGit(t, root, "", "update-ref", "refs/tags/ambiguous", old)
	fixtureGit(t, root, "", "update-ref", "refs/heads/v0.3.0", head)
	fixtureGit(t, root, "", "update-server-info")
	before := testutil.Fingerprint(t, root)
	server := httptest.NewServer(backend.New(transport.NewFilesystemLoader(osfs.New(root), false)))
	defer server.Close()
	for name, repository := range map[string]string{"file": testutil.FileURL(t, root), "http": server.URL + "/"} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct{ ref, id, tag string }{
				{"HEAD", head, ""}, {"fixture", head, ""}, {"topic/nested", head, ""}, {"v0.3.0", head, ""},
				{"v1", old, "v1"}, {"lightweight", old, "lightweight"}, {"refs/tags/v1", old, "v1"},
				{"refs/heads/fixture", head, ""}, {"refs/pull/42/head", head, ""},
				{"refs/heads/ambiguous", head, ""}, {"refs/tags/ambiguous", old, "ambiguous"},
				{old, old, ""},
			} {
				t.Run(tc.ref, func(t *testing.T) {
					a, b, cleanup, err := ResolvePair(t.Context(), Source{"git", repository, tc.ref}, Source{"git", root, head}, "direct")
					if err != nil {
						t.Fatal(err)
					}
					if a.Input.ID != tc.id || *a.Input.AnchorID != tc.id || a.Input.Requested.Ref != tc.ref || a.Tag != tc.tag ||
						a.Input.Requested.Root != "old" || b.Input.ID != head {
						t.Fatalf("wrong ref identity: %+v %+v", a, b.Input)
					}
					data, err := os.ReadFile(filepath.Join(a.Root, "api.go"))
					value := "= 2"
					if tc.id == old {
						value = "= 1"
					}
					if err != nil || !strings.Contains(string(data), value) {
						t.Fatalf("wrong committed content: %s %v", data, err)
					}
					owned := filepath.Dir(a.Root)
					if err := cleanup(); err != nil {
						t.Fatal(err)
					}
					if _, err := os.Stat(owned); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("temporary repository remains: %v", err)
					}
				})
			}
			for _, ref := range []string{"missing", "ambiguous", "--help", "HEAD~1", "main:refs/heads/injected", "refs/heads/*"} {
				_, _, cleanup, err := ResolvePair(t.Context(), Source{"git", repository, ref}, Source{"git", root, head}, "direct")
				if err == nil {
					t.Fatalf("accepted missing, ambiguous or invalid ref %q", ref)
				}
				if ref == "ambiguous" && !strings.Contains(err.Error(), "ambiguous") {
					t.Fatalf("ambiguity was not reported: %v", err)
				}
				if err := cleanup(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	if after := testutil.Fingerprint(t, root); before != after {
		t.Fatal("URL comparison modified its source repository")
	}
}

func TestRemoteTagNamedAfterCommit(t *testing.T) {
	root, old, _ := fixtureRepo(t)
	tag := "refs/tags/" + old
	fixtureGit(t, root, "", "update-ref", tag, old)
	server := httptest.NewServer(backend.New(transport.NewFilesystemLoader(osfs.New(root), false)))
	defer server.Close()
	url := server.URL + "/"
	a, b, cleanup, err := ResolvePair(t.Context(), Source{"git", url, tag}, Source{"git", url, old}, "direct")
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if a.Tag != old || b.Tag != "" || a.Input.ID != old || b.Input.ID != old {
		t.Fatalf("tag and object lost their distinct identities: %+v %+v", a, b)
	}
}

func TestGitSourcesWithoutExecutable(t *testing.T) {
	root, old, head := fixtureRepo(t)
	server := httptest.NewServer(backend.New(transport.NewFilesystemLoader(osfs.New(root), false)))
	defer server.Close()
	t.Setenv("PATH", t.TempDir())
	for _, repository := range []string{root, testutil.FileURL(t, root), server.URL + "/"} {
		a, b, cleanup, err := ResolvePair(t.Context(), Source{"git", repository, "v1"}, Source{"git", repository, "HEAD"}, "direct")
		if err != nil {
			t.Fatal(err)
		}
		if a.Input.ID != old || b.Input.ID != head {
			t.Fatalf("wrong commits without native Git: %+v %+v", a.Input, b.Input)
		}
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGitURLRejectsDumbHTTP(t *testing.T) {
	root, _, _ := fixtureRepo(t)
	fixtureGit(t, root, "", "update-server-info")
	server := httptest.NewServer(http.FileServer(http.Dir(filepath.Join(root, ".git"))))
	defer server.Close()
	t.Setenv("PATH", t.TempDir())
	source := Source{"git", server.URL + "/", "HEAD"}
	_, _, cleanup, err := ResolvePair(t.Context(), source, source, "direct")
	if err == nil {
		t.Fatal("unsupported dumb HTTP unexpectedly succeeded")
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
}

func TestGitURLPairsAndMergeBase(t *testing.T) {
	root, old, head := fixtureRepo(t)
	other := filepath.Join(t.TempDir(), "fork")
	fixtureGit(t, filepath.Dir(other), "", "clone", "--quiet", root, other)
	tree := fixtureGit(t, other, "", "rev-parse", head+"^{tree}")
	fork := fixtureGit(t, other, "fork\n", "commit-tree", tree, "-p", old)
	fixtureGit(t, other, "", "update-ref", "refs/heads/topic", fork)
	fixtureGit(t, root, "", "update-ref", "refs/tags/latest", head)
	file := testutil.FileURL(t, root)
	forkURL := testutil.FileURL(t, other)
	for _, tc := range []struct {
		name, mode string
		old, new   Source
		wantOld    string
		wantNew    string
		wantTag    string
	}{
		{"same-url", "direct", Source{"git", file, "v1"}, Source{"git", file, "HEAD"}, old, head, "v1"},
		{"same-url-merge-base", "merge-base", Source{"git", file, "HEAD"}, Source{"git", file, "v1"}, old, old, ""},
		{"url-to-directory", "direct", Source{"git", file, "v1"}, Source{"directory", root, ""}, old, "", "v1"},
		{"directory-to-url", "direct", Source{"directory", root, ""}, Source{"git", file, "HEAD"}, "", head, ""},
		{"local-to-url", "direct", Source{"git", root, "v1"}, Source{"git", file, "HEAD"}, old, head, "v1"},
		{"fork-urls", "merge-base", Source{"git", file, "HEAD"}, Source{"git", forkURL, "topic"}, old, fork, ""},
		{"fork-url-local", "merge-base", Source{"git", file, "HEAD"}, Source{"git", other, "topic"}, old, fork, ""},
		{"fork-local-url", "merge-base", Source{"git", root, "HEAD"}, Source{"git", forkURL, "topic"}, old, fork, ""},
		{"tag-at-merge-base", "merge-base", Source{"git", root, "v1"}, Source{"git", other, "topic"}, old, fork, "v1"},
		{"fork-tag-after-merge-base", "merge-base", Source{"git", root, "latest"}, Source{"git", other, "topic"}, old, fork, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b, cleanup, err := ResolvePair(t.Context(), tc.old, tc.new, tc.mode)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantOld != "" && a.Input.ID != tc.wantOld || tc.wantNew != "" && b.Input.ID != tc.wantNew || a.Tag != tc.wantTag {
				t.Fatalf("wrong effective commits: %+v %+v", a, b.Input)
			}
			if strings.HasPrefix(tc.name, "fork-") && *a.Input.AnchorID != head {
				t.Fatal("merge-base lost requested anchor")
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGitURLSHA256(t *testing.T) {
	root := t.TempDir()
	fixtureGit(t, root, "", "init", "--quiet", "--object-format=sha256")
	testutil.Write(t, root, "api.go", "package api\nconst Value = 1\n")
	fixtureGit(t, root, "", "add", "api.go")
	tree := fixtureGit(t, root, "", "write-tree")
	id := fixtureGit(t, root, "sha256\n", "commit-tree", tree)
	fixtureGit(t, root, "", "update-ref", "refs/heads/topic", id)
	fixtureGit(t, root, "", "symbolic-ref", "HEAD", "refs/heads/topic")
	for _, n := range []int{39, 40, 41, 42, 48, 63} {
		ref := strings.ToUpper(id[:n])
		a, _, cleanup, err := ResolvePair(t.Context(), Source{"git", root, ref}, Source{"git", root, "HEAD"}, "direct")
		if err != nil {
			t.Errorf("%d-digit SHA-256 prefix: %v", n, err)
			continue
		}
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
		if a.Input.ID != id {
			t.Errorf("%d-digit SHA-256 prefix selected %s, want %s", n, a.Input.ID, id)
		}
	}
	for _, ref := range []string{"HEAD", "topic", id} {
		a, b, cleanup, err := ResolvePair(t.Context(), Source{"git", testutil.FileURL(t, root), ref}, Source{"git", root, id}, "direct")
		if err != nil {
			t.Fatal(err)
		}
		if len(a.Input.ID) != 64 || a.Input.ID != id || b.Input.ID != id {
			t.Fatalf("wrong SHA-256 identity: %+v %+v", a.Input, b.Input)
		}
		if err := cleanup(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGitURLCancellationAndOffline(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	source := Source{"git", server.URL + "/repo", "HEAD"}
	request := Request{Old: source, New: source, Policy: Policy{Offline: true}}
	if err := request.Validate(); err == nil || !strings.Contains(err.Error(), "offline") || calls.Load() != 0 {
		t.Fatalf("offline did not reject before retrieval: %v, calls=%d", err, calls.Load())
	}
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp)
	t.Setenv("TEMP", temp)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
		}
	}()
	bounded, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	_, _, cleanup, err := ResolvePair(bounded, source, source, "direct")
	if !errors.Is(err, context.Canceled) || calls.Load() == 0 {
		t.Fatalf("transport cancellation: %v, calls=%d", err, calls.Load())
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(temp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed fetch left temporary repositories: %v %v", entries, err)
	}
}

func TestGitURLProtectedRoots(t *testing.T) {
	root, _, _ := fixtureRepo(t)
	file := Source{"git", testutil.FileURL(t, root), "HEAD"}
	remote := Source{"git", "https://example.invalid/repo.git", "HEAD"}
	roots, err := ProtectedRoots(t.Context(), remote, remote, nil)
	if err != nil || len(roots) != 0 {
		t.Fatalf("remote URL treated as filesystem path: %v %v", roots, err)
	}

	roots, err = ProtectedRoots(t.Context(), file, remote, nil)
	if err != nil || !slices.Contains(roots, root) || !slices.Contains(roots, filepath.Join(root, ".git")) {
		t.Fatalf("file URL lost output protection: %v %v", roots, err)
	}
}

func TestGitSubdirectoryProtectsWholeCheckout(t *testing.T) {
	root, _, _ := fixtureRepo(t)
	subdir := filepath.Join(root, "subdir")
	if err := os.Mkdir(subdir, 0700); err != nil {
		t.Fatal(err)
	}
	source := Source{"git", subdir, "HEAD"}
	roots, err := ProtectedRoots(t.Context(), source, source, nil)
	if err != nil || !slices.Contains(roots, root) {
		t.Fatalf("checkout root missing from protected paths: %v, %v", roots, err)
	}
}
