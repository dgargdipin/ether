package app

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

type localArrScanFolder struct {
	path     string
	resolved bool
}

// localArrScanPaths belongs to one Arr lookup for a local root.
type localArrScanPaths struct {
	diskRoot      string
	root          string
	folders       map[string]localArrScanFolder
	links         scan.LinkResolver
	byTarget      map[string][]string
	observeDir    func(string) error
	observeShared func(string) error
	observeErr    error
	visitKnown    func(func(localmedia.Entry) error) error
	addAlias      func(string, string) error
	aliases       func(string) ([]string, error)
	aliasesReady  bool
}

func (p *localArrScanPaths) observe(dir string) {
	if p.observeDir != nil && p.observeErr == nil && filepath.IsAbs(dir) {
		p.observeErr = p.observeDir(dir)
	}
}

func (p *localArrScanPaths) observeCommon(name string) {
	if p.observeShared != nil && p.observeErr == nil && filepath.IsAbs(name) {
		p.observeErr = p.observeShared(name)
	}
}

// mountAliases maps a translated Arr mount path back to file names in the
// library. Build the index once, only if an Arr snapshot names a mount target.
func (p *localArrScanPaths) mountAliases(ctx context.Context, name string, entries []localmedia.Entry, managedLookup bool) []string {
	if !p.aliasesReady {
		p.aliasesReady = true
		if p.addAlias == nil {
			p.byTarget = make(map[string][]string)
		}
		indexEntry := func(entry localmedia.Entry) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			rel := entry.DiskRelPath
			if rel == "" {
				rel = entry.RelPath
			}
			diskRel := filepath.FromSlash(rel)
			if filepath.IsLocal(diskRel) {
				info, err := os.Lstat(filepath.Join(p.diskRoot, diskRel))
				if err == nil && scan.IsLink(info.Mode()) {
					p.indexLink(rel)
				}
			}
			return p.observeErr
		}
		if p.visitKnown != nil {
			if err := p.visitKnown(indexEntry); err != nil {
				p.observeErr = err
			}
		} else if entries != nil {
			for _, entry := range entries {
				if err := indexEntry(entry); err != nil {
					return nil
				}
			}
		} else if !managedLookup {
			p.indexRootLinks(ctx)
		}
		if managedLookup && ctx.Err() == nil {
			// New direct children can exist before their first catalogue row.
			f, err := os.Open(p.root)
			if err == nil {
				defer f.Close()
				for {
					children, err := f.ReadDir(128)
					for _, child := range children {
						if ctx.Err() != nil {
							return nil
						}
						if scan.IsLink(child.Type()) {
							p.indexLink(child.Name())
						}
					}
					if errors.Is(err, io.EOF) || err != nil {
						break
					}
				}
			}
		}
	}
	if (p.aliases == nil && len(p.byTarget) == 0) || ctx.Err() != nil || p.observeErr != nil {
		return nil
	}
	p.observe(filepath.Dir(name))
	target, err := p.links.Resolve(name)
	if err != nil {
		return nil
	}
	if p.aliases != nil {
		aliases, err := p.aliases(target)
		if err != nil {
			p.observeErr = err
		}
		return aliases
	}
	return p.byTarget[target]
}

func (p *localArrScanPaths) indexRootLinks(ctx context.Context) {
	_ = filepath.WalkDir(p.root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !scan.IsLink(d.Type()) {
			return nil
		}
		rel, ok := canonicalFolderRel(p.root, path)
		if !ok || rel == "" {
			return nil
		}
		p.indexLink(rel)
		return nil
	})
}

func (p *localArrScanPaths) indexLink(rel string) {
	name := filepath.Join(p.diskRoot, filepath.FromSlash(rel))
	p.observeCommon(filepath.Dir(name))
	target, err := p.links.Resolve(name)
	if target != "" {
		p.observeCommon(filepath.Dir(target))
	}
	if err != nil {
		return
	}
	if rel, err := localmedia.NormalizeRelPath(rel); err == nil {
		if p.addAlias != nil {
			if p.observeErr == nil {
				p.observeErr = p.addAlias(target, rel)
			}
		} else if !slices.Contains(p.byTarget[target], rel) {
			p.byTarget[target] = append(p.byTarget[target], rel)
		}
	}
}

func newLocalArrScanPaths(root string, linkPaths scan.LinkPaths) *localArrScanPaths {
	root = filepath.Clean(root)
	paths := &localArrScanPaths{
		diskRoot: root,
		folders:  make(map[string]localArrScanFolder),
		links:    scan.NewLinkResolver([]string{root}, linkPaths),
	}
	paths.root = paths.folder(root).path
	return paths
}

func (p *localArrScanPaths) folder(dir string) localArrScanFolder {
	p.observe(dir)
	folder, ok := p.folders[dir]
	if !ok {
		folder.path, folder.resolved = resolveArrFolder(dir)
		if len(p.folders) >= 256 {
			clear(p.folders)
		}
		p.folders[dir] = folder
	}
	if folder.path != dir {
		p.observe(folder.path)
	}
	return folder
}

func (p *localArrScanPaths) relative(path string) (string, bool) {
	return p.relativeForScan(path, nil)
}

func (p *localArrScanPaths) relativeForScan(path string, skipLink func(string, string, error)) (string, bool) {
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if !filepath.IsAbs(path) || dir == path {
		return canonicalFolderRel(p.root, p.folder(path).path)
	}

	folder := p.folder(dir)
	leaf := filepath.Base(path)
	canonical := filepath.Join(folder.path, leaf)
	if folder.resolved {
		// Keep file links under the name the scanner indexed.
		info, err := os.Lstat(canonical)
		if err == nil {
			if scan.IsLink(info.Mode()) {
				target, err := p.links.ResolveForScan(path)
				if target != "" {
					p.observe(filepath.Dir(target))
				}
				var st os.FileInfo
				if err == nil {
					st, err = os.Stat(target)
				}
				if err != nil {
					if skipLink != nil {
						// Use the canonical library name when more than one Arr
						// mapping names the same link through directory aliases.
						if rel, ok := canonicalFolderRel(p.root, canonical); ok {
							rel = filepath.Join(filepath.Dir(rel), localArrLeafName(canonical))
							if rel, errNormalize := localmedia.NormalizeRelPath(filepath.ToSlash(rel)); errNormalize == nil {
								skipLink(rel, target, err)
							}
						}
					}
					return "", false
				}
				if st.IsDir() {
					return canonicalFolderRel(p.root, target)
				}
				if _, ok := canonicalFolderRel(p.diskRoot, path); ok {
					return canonicalFolderRel(p.diskRoot, filepath.Join(filepath.Dir(path), localArrLeafName(canonical)))
				}
				if rel, ok := canonicalFolderRel(p.root, filepath.Join(folder.path, localArrLeafName(canonical))); ok {
					return rel, true
				}
				return canonicalFolderRel(p.root, target)
			}
			canonical = filepath.Join(folder.path, localArrLeafName(canonical))
		}
	}
	// If the leaf is missing or inaccessible, the old walk falls back to
	// the canonical parent and appends the original leaf.
	return canonicalFolderRel(p.root, canonical)
}
