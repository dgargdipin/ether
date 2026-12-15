package localmedia

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

func (s *Service) mountLinkPaths(ctx context.Context, folder string) scan.LinkPaths {
	if s.linkPaths == nil {
		return scan.LinkPaths{}
	}
	return s.linkPaths(ctx, folder)
}

func (s *Service) linkResolver(ctx context.Context, root Root) scan.LinkResolver {
	folders := []string{root.Path}
	if roots, err := s.ListRoots(ctx, 0); err == nil {
		for _, other := range roots {
			folders = append(folders, other.Path)
		}
	}
	return scan.NewLinkResolver(folders, s.mountLinkPaths(ctx, root.Path))
}

// fileOpener keeps ordinary reads rooted in their library and loads mount
// permissions only when a link needs them. Parts of a stacked or disc source
// reuse the same resolver.
func (s *Service) fileOpener(ctx context.Context, root Root) func(string) (*os.File, error) {
	links := sync.OnceValue(func() scan.LinkResolver {
		return s.linkResolver(ctx, root)
	})
	return func(full string) (*os.File, error) {
		if rel, err := filepath.Rel(root.Path, full); err == nil && filepath.IsLocal(rel) {
			if library, err := os.OpenRoot(root.Path); err == nil {
				f, err := library.Open(rel)
				_ = library.Close()
				if err == nil {
					return f, nil
				}
			}
		}
		return links().Open(full)
	}
}
