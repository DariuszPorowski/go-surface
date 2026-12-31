package diff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/filemode"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/storage"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

type Source struct {
	Kind string `json:"kind"`
	Root string `json:"root"`
	Ref  string `json:"ref,omitempty"`
}

type Snapshot struct {
	Root  string
	Input Input
	// Tag is the name of the tag that was requested, or empty if the snapshot
	// has another commit, such as the merge base.
	Tag string
}

// go-git's revision and history walkers have no context parameter. Guard their
// object reads as well as the transport operations.
type gitReadStorage struct {
	storage.Storer
	ctx context.Context
}

func (s gitReadStorage) EncodedObject(kind plumbing.ObjectType, id plumbing.Hash) (plumbing.EncodedObject, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	return s.Storer.EncodedObject(kind, id)
}

func openGitRepository(root string) (*git.Repository, error) {
	repository, err := git.PlainOpen(root)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		repository, err = git.PlainOpenWithOptions(root, &git.PlainOpenOptions{DetectDotGit: true})
	}
	if errors.Is(err, git.ErrUnknownExtension) {
		return nil, fmt.Errorf("open Git repository without fetching: %w; this go-git version does not support the repository extension; use a full clone or hydrated directory source", err)
	}
	if err != nil {
		return nil, fmt.Errorf("open Git repository without fetching: %w", err)
	}
	return repository, nil
}

// objectIDs returns the IDs of the objects that start with an abbreviated ID.
func objectIDs(store storage.Storer, abbreviated string) ([]plumbing.Hash, error) {
	index, ok := store.(*filesystem.Storage)
	if !ok {
		return nil, errors.New("this repository does not support abbreviated commit IDs")
	}
	// go-git limits loose-object searches to 20 bytes even for SHA-256.
	// Filter the candidates below using every digit, including an odd one.
	n := min(len(abbreviated)&^1, formatcfg.SHA1.HexSize())
	prefix, err := hex.DecodeString(abbreviated[:n])
	if err != nil {
		return nil, err
	}
	ids, err := index.HashesWithPrefix(prefix)
	return slices.DeleteFunc(ids, func(id plumbing.Hash) bool { return !strings.HasPrefix(id.String(), strings.ToLower(abbreviated)) }), err
}

func resolveCommit(ctx context.Context, repository *git.Repository, ref string) (*object.Commit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, "\x00\r\n") {
		return nil, errors.New("git source requires a nonempty revision")
	}
	base, ancestry := ref, ""
	if end := strings.IndexAny(base, "^~"); end >= 0 {
		ancestry = base[end:]
		base = base[:end]
	}
	if base == "@" {
		base = "HEAD"
	}
	matches := 0
	for _, rule := range plumbing.RefRevParseRules {
		_, err := repository.Reference(plumbing.ReferenceName(fmt.Sprintf(rule, base)), true)
		switch {
		case err == nil:
			matches++
		case errors.Is(err, plumbing.ErrReferenceNotFound), errors.Is(err, plumbing.ErrInvalidReferenceName):
		default:
			return nil, err
		}
	}
	// go-git chooses the first hash/ref match. Our source policy rejects
	// ambiguous names and abbreviated object IDs instead.
	hexPrefix := len(base) >= 4 && len(base) <= 64 && strings.Trim(base, "0123456789abcdefABCDEF") == ""
	var abbreviated []plumbing.Hash
	if hexPrefix && !plumbing.IsHash(base) {
		var err error
		if abbreviated, err = objectIDs(repository.Storer, base); err != nil {
			return nil, err
		}
		matches += len(abbreviated)
	}
	if matches > 1 || (matches > 0 && plumbing.IsHash(base)) {
		return nil, fmt.Errorf("resolve revision %q: ambiguous revision; use a fully qualified ref or commit identity", ref)
	}
	if matches == 0 && !plumbing.IsHash(base) {
		return nil, fmt.Errorf("resolve revision %q: reference or commit not found (required history may need fetch-depth: 0)", ref)
	}
	if len(abbreviated) == 1 {
		// go-git would read every object to expand the ID again.
		base = abbreviated[0].String()
	}
	reader := &git.Repository{Storer: gitReadStorage{repository.Storer, ctx}}
	id, err := reader.ResolveRevision(plumbing.Revision(base))
	if err != nil {
		return nil, fmt.Errorf("resolve revision %q (required history may need fetch-depth: 0): %w", ref, errors.Join(err, ctx.Err()))
	}
	commit, err := reader.CommitObject(*id)
	if err != nil {
		return nil, err
	}
	for ancestry != "" {
		if strings.HasPrefix(ancestry, "^{}") {
			ancestry = ancestry[3:]
			continue
		}
		if strings.HasPrefix(ancestry, "^{commit}") {
			ancestry = ancestry[9:]
			continue
		}
		operator := ancestry[0]
		if operator != '^' && operator != '~' {
			return nil, fmt.Errorf("unsupported Git revision expression %q; use a ref, commit ID or ^/~ ancestry", ref)
		}
		ancestry = ancestry[1:]
		end := 0
		for end < len(ancestry) && ancestry[end] >= '0' && ancestry[end] <= '9' {
			end++
		}
		count := 1
		if end > 0 {
			count, err = strconv.Atoi(ancestry[:end])
			if err != nil {
				return nil, fmt.Errorf("invalid Git ancestry in %q: %w", ref, err)
			}
		}
		ancestry = ancestry[end:]
		// The beta's ResolveRevision maps every ^n with n>1 to parent two.
		// Use the typed parent API to retain Git's actual parent semantics.
		if operator == '^' && count > 0 {
			commit, err = commit.Parent(count - 1)
		} else if operator == '~' {
			for range count {
				commit, err = commit.Parent(0)
				if err != nil {
					break
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("resolve revision %q: %w", ref, err)
		}
	}
	return commit, nil
}

func ResolvePair(ctx context.Context, old, new Source, mode string) (a Snapshot, b Snapshot, cleanup func() error, err error) {
	var empty Snapshot
	cleanup = func() error { return nil }
	// Request.Validate has checked the mode; the sources are rechecked here
	// because gitURL's error is ignored below.
	sources := []Source{old, new}
	for _, source := range sources {
		if err := validateSource(source, false); err != nil {
			return empty, empty, cleanup, err
		}
	}
	owned, err := os.MkdirTemp("", "go-surface-sources-")
	if err != nil {
		return empty, empty, cleanup, err
	}
	cleanup = func() error { return removeOwned(owned) }
	var opened []*git.Repository
	defer func() {
		for _, repository := range opened {
			err = errors.Join(err, repository.Close())
		}
		if err != nil {
			err = errors.Join(err, cleanup())
			a, b = empty, empty
		}
	}()
	repositories := make([]*git.Repository, 2)
	remotes := map[string]*git.Repository{}
	anchors := make([]*object.Commit, 2)
	var tags [2]string
	for i, source := range sources {
		if err := ctx.Err(); err != nil {
			return empty, empty, cleanup, err
		}
		if source.Kind == "git" {
			ref := source.Ref
			if remote, _ := gitURL(source.Root); remote {
				prior := remotes[source.Root]
				var fetched fetchedRevision
				repositories[i], fetched, err = fetchSource(ctx, source, filepath.Join(owned, fmt.Sprintf("repository-%d", i)), prior)
				ref, tags[i] = fetched.id, fetched.tag
				if repositories[i] != nil && prior == nil {
					opened = append(opened, repositories[i])
					remotes[source.Root] = repositories[i]
				}
			} else {
				repositories[i], err = openGitRepository(source.Root)
				if repositories[i] != nil {
					opened = append(opened, repositories[i])
					tag := strings.TrimPrefix(source.Ref, "refs/tags/")
					if _, tagErr := repositories[i].Reference(plumbing.NewTagReferenceName(tag), false); tagErr == nil {
						tags[i] = tag
					}
				}
			}
			if err != nil {
				return empty, empty, cleanup, fmt.Errorf("resolve revision %q: %w", source.Ref, err)
			}
			anchors[i], err = resolveCommit(ctx, repositories[i], ref)
			if err != nil {
				return empty, empty, cleanup, err
			}
		}
	}
	effective := slices.Clone(anchors)
	if mode == "merge-base" {
		bases, err := anchors[0].MergeBase(anchors[1])
		if err != nil {
			return empty, empty, cleanup, fmt.Errorf("merge-base requires available common history: %w", err)
		}
		if len(bases) != 1 {
			return empty, empty, cleanup, errors.New("merge-base requires exactly one common base; choose explicit direct inputs for criss-cross history")
		}
		// MergeBase in the pinned beta can suppress a traversal error. Verify
		// both histories up to the base before certifying that it is unique.
		stop := object.CommitFilter(func(commit *object.Commit) bool { return commit.Hash == bases[0].Hash })
		for _, anchor := range anchors {
			iter := object.NewFilterCommitIter(anchor, nil, &stop)
			if err := iter.ForEach(func(*object.Commit) error { return ctx.Err() }); err != nil {
				return empty, empty, cleanup, fmt.Errorf("merge-base history is incomplete: %w", err)
			}
		}
		effective[0] = bases[0]
	}
	snapshots := make([]Snapshot, 2)
	for i, source := range sources {
		root := filepath.Join(owned, []string{"old", "new"}[i])
		if err := os.Mkdir(root, 0700); err != nil {
			return empty, empty, cleanup, err
		}
		input := Input{Kind: source.Kind, Requested: SourceRequest{Root: []string{"old", "new"}[i], Ref: source.Ref}}
		if source.Kind == "git" {
			input.AnchorID, input.ID = Pointer(anchors[i].Hash.String()), effective[i].Hash.String()
			err = materializeGit(ctx, repositories[i], effective[i], root)
		} else {
			input.ID, err = copyDirectory(ctx, source.Root, root)
		}
		if err != nil {
			return empty, empty, cleanup, err
		}
		snapshots[i] = Snapshot{Root: root, Input: input}
		if source.Kind == "git" && *input.AnchorID == input.ID {
			snapshots[i].Tag = tags[i]
		}
	}
	return snapshots[0], snapshots[1], cleanup, nil
}

// removalRetryBudget caps the total delay spent retrying deletion of an owned
// tree after transient Windows sharing or pending-delete failures.
const removalRetryBudget = 2 * time.Second

// Package-private seams for deterministic removal tests.
var (
	removeTree   = os.RemoveAll
	removalSleep = time.Sleep
)

// removeOwned deletes a tree this process created. Only transient failures
// are retried, within removalRetryBudget; a persistent failure names the
// remaining path for local diagnosis and keeps the final cause.
func removeOwned(path string) error {
	err := removeTree(path)
	delay, spent := 25*time.Millisecond, time.Duration(0)
	for err != nil && transientRemoval(err) && spent < removalRetryBudget {
		delay = min(delay, removalRetryBudget-spent)
		removalSleep(delay)
		spent += delay
		delay *= 2
		err = removeTree(path)
	}
	if err != nil {
		return fmt.Errorf("owned snapshot cleanup did not finish; %s remains: %w", path, err)
	}
	return nil
}

func safeName(name string) error {
	if name == "" || name == "." || path.IsAbs(name) || path.Clean(name) != name || strings.ContainsRune(name, '\x00') ||
		(runtime.GOOS == "windows" && strings.ContainsRune(name, '\\')) {
		return fmt.Errorf("unsafe source path %q", name)
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == ".." || strings.EqualFold(part, ".git") {
			return fmt.Errorf("unsafe source path %q", name)
		}
		if runtime.GOOS == "windows" {
			base, _, _ := strings.Cut(strings.ToUpper(part), ".")
			reserved := slices.Contains([]string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$"}, base) ||
				(len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9')
			if reserved || strings.ContainsAny(part, ":*?\"<>|") || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
				return fmt.Errorf("path %q is not representable on Windows", name)
			}
		}
	}
	return nil
}

func within(root, target string) bool {
	relative, err := filepath.Rel(root, target)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

// writeEntry writes one entry of a snapshot under root. created holds every
// path prefix the snapshot has written. A prefix that already exists under a
// spelling the snapshot never wrote is an alias of another entry, as on a
// case-insensitive or Unicode-normalizing filesystem, and is rejected.
func writeEntry(root, name string, data []byte, mode fs.FileMode, symlink bool, created map[string]bool) error {
	if err := safeName(name); err != nil {
		return err
	}
	parts := strings.Split(name, "/")
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		if created[prefix] {
			continue
		}
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(prefix))); err == nil {
			return fmt.Errorf("source path %q collides with another path on this filesystem", prefix)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		created[prefix] = true
	}
	target := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	if symlink {
		link := string(data)
		if filepath.IsAbs(link) || strings.ContainsRune(link, '\x00') ||
			(runtime.GOOS == "windows" && strings.ContainsRune(link, '\\')) ||
			!within(root, filepath.Join(filepath.Dir(target), filepath.FromSlash(link))) {
			return fmt.Errorf("symlink %q escapes its source root", name)
		}
		if err := os.Symlink(filepath.FromSlash(link), target); err != nil {
			return fmt.Errorf("cannot materialize required symlink %q: %w", name, err)
		}
		return nil
	}
	if strings.HasSuffix(name, ".go") && bytes.HasPrefix(data, []byte("version https://git-lfs.github.com/spec/v1\n")) {
		return fmt.Errorf("required LFS content unavailable for %q; provide an explicit hydrated directory input", name)
	}
	file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(data)
	return errors.Join(writeErr, file.Chmod(mode), file.Close())
}

func materializeGit(ctx context.Context, repository *git.Repository, commit *object.Commit, destination string) error {
	store := gitReadStorage{repository.Storer, ctx}
	tree, err := object.GetTree(store, commit.TreeHash)
	if err != nil {
		return err
	}
	type link struct {
		name string
		data []byte
	}
	var links []link
	created := map[string]bool{}
	type subtree struct {
		tree   *object.Tree
		prefix string
	}
	pending := []subtree{{tree: tree}}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		// Apply Git's fsck tree rules. Git rejects entry names with a slash or
		// duplicates, which could otherwise write through an earlier symlink.
		if err := current.tree.Validate(); err != nil {
			return fmt.Errorf("tree %q: %w", strings.TrimSuffix(current.prefix, "/"), err)
		}
		// TreeWalker treats a missing subtree as EOF in this beta. Reading
		// entries explicitly prevents incomplete trees from looking clean.
		for _, entry := range current.tree.Entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := current.prefix + entry.Name
			if err := safeName(name); err != nil {
				return err
			}
			switch entry.Mode {
			case filemode.Dir:
				child, err := object.GetTree(store, entry.Hash)
				if err != nil {
					return fmt.Errorf("required tree %q unavailable without fetching: %w", name, err)
				}
				pending = append(pending, subtree{child, name + "/"})
				continue
			case filemode.Submodule:
				return fmt.Errorf("required gitlink %q is unavailable; provide a mapped hydrated directory input", name)
			case filemode.Regular, filemode.Executable, filemode.Symlink:
			default:
				return fmt.Errorf("unsupported Git entry %q", name)
			}
			blob, err := object.GetBlob(store, entry.Hash)
			if err != nil {
				return fmt.Errorf("required blob %q unavailable without fetching: %w", name, err)
			}
			reader, err := blob.Reader()
			if err != nil {
				return err
			}
			data, readErr := io.ReadAll(reader)
			if err := errors.Join(readErr, reader.Close()); err != nil {
				return err
			}
			if entry.Mode == filemode.Symlink {
				links = append(links, link{name, data})
				continue
			}
			mode := fs.FileMode(0644)
			if entry.Mode == filemode.Executable {
				mode = 0755
			}
			if err := writeEntry(destination, name, data, mode, false, created); err != nil {
				return err
			}
		}
	}
	for _, link := range links {
		if err := writeEntry(destination, link.name, link.data, 0, true, created); err != nil {
			return err
		}
	}
	return validateLinks(destination)
}

// validateLinks requires every symlink under root to resolve inside it. Both
// sides of the containment check are canonical, so an aliased spelling of
// root, such as macOS /var for /private/var or a Windows short name, cannot
// make a contained link look like an escape.
func validateLinks(root string) error {
	canonical, err := canonicalPath(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			resolved, err := canonicalPath(name)
			if err != nil || !within(canonical, resolved) {
				return fmt.Errorf("required symlink %q is dangling, cyclic or escaping", name)
			}
		}
		return nil
	})
}

func directoryDigest(ctx context.Context, root string, destination string) (string, error) {
	hash := sha256.New()
	created := map[string]bool{}
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == root {
			return nil
		}
		if strings.EqualFold(entry.Name(), ".git") {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		var content []byte
		symlink := info.Mode()&os.ModeSymlink != 0
		if symlink {
			resolved, err := canonicalPath(name)
			if err != nil || !within(root, resolved) {
				return fmt.Errorf("directory symlink %q is dangling, cyclic or escaping", relative)
			}
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			content = []byte(filepath.ToSlash(target))
		} else if info.Mode().IsRegular() {
			content, err = os.ReadFile(name)
			if err != nil {
				return err
			}
		} else {
			return fmt.Errorf("unsupported source entry %q", relative)
		}
		if err := safeName(relative); err != nil {
			return err
		}
		_, _ = io.WriteString(hash, relative+"\x00"+strconv.FormatUint(uint64(info.Mode()), 8)+"\x00"+strconv.Itoa(len(content))+"\x00")
		_, _ = hash.Write(content)
		if destination != "" {
			mode := info.Mode().Perm()
			return writeEntry(destination, relative, content, mode, symlink, created)
		}
		return nil
	})
	return hex.EncodeToString(hash.Sum(nil)), err
}

func copyDirectory(ctx context.Context, source, destination string) (string, error) {
	root, err := filepath.Abs(source)
	if err != nil {
		return "", err
	}
	root, err = canonicalPath(root)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("directory %s does not exist", source)
	}
	if err != nil {
		return "", fmt.Errorf("directory input is unavailable: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("directory input is unavailable: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("directory input must name a directory, not a regular file")
	}
	target, err := canonicalPath(destination)
	if err != nil {
		return "", err
	}
	if within(root, target) {
		return "", errors.New("snapshot destination must not be inside input")
	}
	first, err := directoryDigest(ctx, root, destination)
	if err != nil {
		return "", err
	}
	second, err := directoryDigest(ctx, root, "")
	if err != nil || first != second {
		return "", errors.Join(errors.New("source changed during snapshot"), err)
	}
	return first, validateLinks(destination)
}
