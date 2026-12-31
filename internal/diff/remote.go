package diff

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/storer"
	"github.com/go-git/go-git/v6/plumbing/transport"
	"github.com/go-git/go-git/v6/storage/memory"
)

// gitURL distinguishes explicit transports from local paths, including Windows
// drive paths on other hosts. Git remote helpers are not accepted as sources.
func gitURL(root string) (bool, error) {
	if strings.ContainsAny(root, "\x00\r\n") {
		return false, errors.New("source root contains a control character")
	}
	if len(root) >= 2 && root[1] == ':' && ((root[0] >= 'A' && root[0] <= 'Z') || (root[0] >= 'a' && root[0] <= 'z')) {
		return false, nil
	}
	u, err := transport.ParseURL(root)
	if err != nil {
		return true, errors.New("invalid Git repository URL or path")
	}
	if u.Scheme == "file" && !strings.Contains(root, "://") {
		return false, nil
	}
	if u.Scheme == "ssh" && !strings.Contains(root, "://") && strings.HasPrefix(u.Path, ":") {
		return true, errors.New("remote helper syntax is not supported; use an explicit Git URL")
	}
	switch u.Scheme {
	case "http", "https", "ssh", "git":
		if u.Hostname() == "" || u.Path == "" || strings.HasPrefix(u.Hostname(), "-") {
			return true, errors.New("repository URL requires a host and repository path")
		}
	case "file":
		if _, err := fileURLPath(root); err != nil {
			return true, err
		}
	default:
		return true, errors.New("unsupported URL scheme; Git URLs must use https, http, ssh, git or file")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return true, errors.New("URL queries and fragments are not supported; supply the Git revision separately")
	}
	if u.User != nil {
		if _, password := u.User.Password(); password || u.Scheme != "ssh" {
			return true, errors.New("embedded URL credentials are not supported; use SSH agent authentication or a local repository")
		}
	}
	return true, nil
}

func fileURLPath(root string) (string, error) {
	u, err := url.Parse(root)
	if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.User != nil || u.Path == "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("file Git URLs require an absolute local path and no remote host")
	}
	path := u.Path
	if runtime.GOOS == "windows" && len(path) >= 3 && path[0] == '/' && path[2] == ':' {
		path = path[1:]
	}
	path = filepath.FromSlash(path)
	if !filepath.IsAbs(path) {
		return "", errors.New("file Git URLs require an absolute local path")
	}
	return path, nil
}

func validateSource(source Source, offline bool) error {
	if source.Root == "" || (source.Kind != "git" && source.Kind != "directory") ||
		(source.Kind == "git" && source.Ref == "") || (source.Kind == "directory" && source.Ref != "") {
		return errors.New("each source requires an explicit kind/root and Git-only revision")
	}
	if strings.ContainsAny(source.Ref, "\x00\r\n") {
		return errors.New("revision contains a control character")
	}
	if source.Kind == "directory" {
		if strings.ContainsRune(source.Root, '\x00') {
			return errors.New("directory root contains a NUL character")
		}
		return nil
	}
	remote, err := gitURL(source.Root)
	if err != nil {
		return err
	}
	if remote && offline {
		return errors.New("offline mode rejects Git URL inputs; use a local repository with the required objects")
	}
	return nil
}

func remoteRevision(ctx context.Context, source Source, options []client.Option) (string, plumbing.Hash, error) {
	ref := source.Ref
	if id, ok := plumbing.FromHex(ref); ok {
		return id.String(), id, nil
	}
	name := plumbing.ReferenceName(ref)
	if !name.IsUnderRefs() && ref != "HEAD" {
		name = plumbing.NewBranchReferenceName(ref)
	}
	if err := name.Validate(); err != nil || strings.HasPrefix(ref, "-") {
		return "", plumbing.ZeroHash, errors.New("URL revisions must be HEAD, a branch, a tag, a fully qualified ref or a full commit ID; revision expressions require a local Git repository")
	}
	candidates := []string{ref}
	if ref != "HEAD" && !strings.HasPrefix(ref, "refs/") {
		candidates = []string{"refs/heads/" + ref, "refs/tags/" + ref}
	}
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "source", URLs: []string{source.Root}})
	references, err := remote.ListContext(ctx, &git.ListOptions{ClientOptions: options})
	if err != nil {
		return "", plumbing.ZeroHash, fmt.Errorf("list Git URL references: %w", errors.Join(err, ctx.Err()))
	}
	refs := memory.ReferenceStorage{}
	for _, reference := range references {
		refs[reference.Name()] = reference
	}
	matches := 0
	var matchedRef string
	var id plumbing.Hash
	for _, candidate := range candidates {
		reference, err := storer.ResolveReference(refs, plumbing.ReferenceName(candidate))
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			continue
		}
		if err != nil {
			return "", plumbing.ZeroHash, err
		}
		matches++
		matchedRef, id = candidate, reference.Hash()
	}
	if matches == 0 {
		return "", plumbing.ZeroHash, fmt.Errorf("remote revision %q is unavailable; supply an advertised ref or full commit ID", ref)
	}
	if matches != 1 {
		return "", plumbing.ZeroHash, fmt.Errorf("remote revision %q is ambiguous; use a fully qualified ref or commit identity", ref)
	}
	return matchedRef, id, nil
}

type fetchedRevision struct {
	id, tag string
}

func fetchSource(ctx context.Context, source Source, root string, repository *git.Repository) (*git.Repository, fetchedRevision, error) {
	endpoint, err := transport.ParseURL(source.Root)
	if err != nil {
		return repository, fetchedRevision{}, err
	}
	if allowed, ok := os.LookupEnv("GIT_ALLOW_PROTOCOL"); ok && !slices.Contains(strings.Split(allowed, ":"), endpoint.Scheme) {
		return repository, fetchedRevision{}, fmt.Errorf("transport %q is disabled by GIT_ALLOW_PROTOCOL", endpoint.Scheme)
	}
	if endpoint.Scheme == "file" {
		// The beta treats file:// escapes literally. Pass the decoded local
		// path to its file transport, without altering the requested source.
		source.Root, err = fileURLPath(source.Root)
		if err != nil {
			return repository, fetchedRevision{}, err
		}
	}
	options := []client.Option{client.WithProxyEnvironment()}
	ref, id, err := remoteRevision(ctx, source, options)
	if err != nil {
		return repository, fetchedRevision{}, err
	}
	if repository == nil {
		format := formatcfg.SHA1
		if len(id.String()) == 64 {
			format = formatcfg.SHA256
		}
		repository, err = git.PlainInit(root, true, git.WithObjectFormat(format))
		if err != nil {
			return repository, fetchedRevision{}, err
		}
	}
	remote := git.NewRemote(repository.Storer, &config.RemoteConfig{Name: "source", URLs: []string{source.Root}})
	err = remote.FetchContext(ctx, &git.FetchOptions{
		RefSpecs: []config.RefSpec{config.RefSpec("+" + ref + ":refs/go-surface/fetched")},
		Tags:     plumbing.NoTags, ClientOptions: options,
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return repository, fetchedRevision{}, fmt.Errorf("fetch requested Git revision: %w", errors.Join(err, ctx.Err()))
	}
	// Resolve the advertised object, not the mutable ref name: a concurrent
	// remote update must never silently select a different revision.
	// Keep the tag as metadata: creating a local tag can shadow the ID.
	fetched := fetchedRevision{id: id.String()}
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		fetched.tag = tag
	}
	return repository, fetched, ctx.Err()
}
