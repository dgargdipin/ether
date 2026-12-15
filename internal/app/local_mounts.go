package app

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
)

type connectionMount struct {
	config.ArrMountPair
	libraries []ArrPathMapping
}

// localLinkPaths applies a connection's mount settings to the Local folders
// roots that cover its library folders, including existing or imported roots.
func (a *App) localLinkPaths(ctx context.Context, root string) scan.LinkPaths {
	if a.cfg == nil {
		return scan.LinkPaths{}
	}
	var mounts []connectionMount
	for _, row := range a.cfg.Read().ArrIntegrations {
		if row.Disabled || len(row.MountPairs) == 0 {
			continue
		}
		var libraries []ArrPathMapping
		for _, m := range a.arrPathMappings(ctx, row) {
			if folderCovers(root, m.EtherRoot) || folderCovers(m.EtherRoot, root) {
				libraries = append(libraries, m)
			}
		}
		if len(libraries) == 0 {
			continue
		}
		for _, pair := range row.MountPairs {
			mounts = append(mounts, connectionMount{pair, libraries})
		}
	}
	return mountLinkPaths(mounts)
}

func mountLinkPaths(mounts []connectionMount) scan.LinkPaths {
	var paths scan.LinkPaths
	if len(mounts) == 0 {
		return paths
	}
	for _, mount := range mounts {
		paths.Mounts = append(paths.Mounts, mount.EtherPath)
	}
	// Prefer a more specific mount when connection mappings overlap.
	slices.SortStableFunc(mounts, func(a, b connectionMount) int {
		return len(normalizeArrPath(b.ArrPath)) - len(normalizeArrPath(a.ArrPath))
	})
	paths.Translate = func(link, target string) (string, bool) {
		for _, mount := range mounts {
			for _, library := range mount.libraries {
				if mapped, ok := translateMountLink(library, mount.ArrPath, mount.EtherPath, link, target); ok {
					return mapped, true
				}
			}
		}
		return "", false
	}
	return paths
}

func translateMountLink(library ArrPathMapping, arrMount, etherMount, link, target string) (string, bool) {
	rel, err := filepath.Rel(library.EtherRoot, link)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	raw := slashArrPath(target)
	arrTarget := raw
	if !strings.HasPrefix(raw, "/") && !arrDrivePath(raw) {
		base := normalizeArrPath(library.ArrRoot)
		arrTarget = path.Join(base, path.Dir(filepath.ToSlash(rel)), raw)
		if strings.HasPrefix(base, "//") && !strings.HasPrefix(arrTarget, "//") {
			arrTarget = "/" + arrTarget
		}
	}
	if sameArrPath(arrMount, arrTarget) {
		return etherMount, true
	}
	if suffix, ok := relativeArrPath(arrMount, arrTarget); ok {
		return filepath.Join(etherMount, filepath.FromSlash(suffix)), true
	}
	return "", false
}
