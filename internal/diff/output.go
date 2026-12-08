package diff

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/storage/filesystem"
)

// ProtectedRoots returns every caller-owned location a comparison reads: both
// source roots, the Git metadata of Git sources, and both directories of each
// explicitly mapped external replacement. A report must never be written
// inside any of them.
func ProtectedRoots(ctx context.Context, old, new Source, replacements []ReplacementMapping) ([]string, error) {
	var roots []string
	for _, source := range []Source{old, new} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if source.Kind == "git" {
			remote, err := gitURL(source.Root)
			if err != nil {
				return nil, err
			}
			if remote {
				if !strings.HasPrefix(strings.ToLower(source.Root), "file://") {
					continue
				}
				source.Root, err = fileURLPath(source.Root)
				if err != nil {
					return nil, err
				}
			}
		}
		root, err := filepath.Abs(source.Root)
		if err != nil {
			return nil, err
		}
		roots = append(roots, root)
		if source.Kind == "git" {
			repository, err := openGitRepository(root)
			if err != nil {
				return nil, err
			}
			// A path inside a checkout selects the entire Git tree.
			tree, err := repository.Worktree()
			switch {
			case err == nil:
				roots = append(roots, tree.Filesystem().Root())
			case !errors.Is(err, git.ErrIsBareRepository):
				return nil, errors.Join(err, repository.Close())
			}
			store, ok := repository.Storer.(*filesystem.Storage)
			if !ok {
				return nil, errors.Join(errors.New("repository has no Git filesystem metadata"), repository.Close())
			}
			metadata := store.Filesystem()
			objects, objectErr := metadata.Chroot("objects")
			if err := errors.Join(objectErr, repository.Close()); err != nil {
				return nil, err
			}
			roots = append(roots, metadata.Root(), filepath.Dir(objects.Root()))
		}
	}
	for _, mapping := range replacements {
		for _, directory := range []string{mapping.OldDirectory, mapping.NewDirectory} {
			root, err := filepath.Abs(directory)
			if err != nil {
				return nil, err
			}
			roots = append(roots, root)
		}
	}
	return roots, nil
}
