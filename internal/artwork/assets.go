package artwork

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// AssetFolder rejects symlink traversal, including ancestors of a chosen folder.
func AssetFolder(path string) (string, error) {
	path, _, err := assetFolderInfo(path)
	return path, err
}

func assetFolderInfo(path string) (string, os.FileInfo, error) {
	if !filepath.IsAbs(path) {
		return "", nil, fmt.Errorf("choose an absolute folder")
	}
	path = filepath.Clean(path)
	var folder os.FileInfo
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return "", nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", nil, fmt.Errorf("choose a folder without symbolic links")
		}
		if folder == nil {
			folder = info
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return path, folder, nil
}

// LocalAssets keeps a request-memoized index of the owner asset folder.
// For a known title folder, the few candidate files are checked directly so
// changes inside that folder do not require a root rescan.
type LocalAssets struct {
	scan    sync.Mutex // serializes listing reads, never held by a lookup
	listing atomic.Pointer[assetListing]
}

type assetListing struct {
	root    string
	modTime time.Time
	files   map[string]struct{} // "<tmdb id>.jpg" usable regular files
	folders map[string]struct{} // real title folders, never symbolic links
}

const maxAssetBytes = 20 << 20

var assetExtensions = []string{".jpg", ".png", ".webp"}

// Path returns the asset poster for t, or "" when the folder has none.
func (a *LocalAssets) Path(ctx context.Context, folder string, t *core.Title) string {
	return a.PathFor(ctx, folder, t, nil, "poster")
}

// PathFor finds Kometa-style assets under the owner asset folder. Episodes
// and seasons use their show's folder and their canonical aired numbering.
func (a *LocalAssets) PathFor(ctx context.Context, folder string, t, show *core.Title, kind string) string {
	if folder == "" || t == nil {
		return ""
	}
	l, err := reqmemo.Do(ctx, "artwork:assets:"+folder, func() (*assetListing, error) {
		return a.current(folder)
	})
	if err != nil || l == nil {
		return ""
	}
	parent := t
	season, episode := t.Season, t.Episode
	// TMDB child keys retain the aired coordinates when the caller has
	// projected a different episode order for display.
	if !t.Key.Allocated() && (t.Key.Kind() == core.KindSeason || t.Key.Kind() == core.KindEpisode) {
		season, episode = t.Key.Season(), t.Key.Episode()
	}
	var names []string
	switch t.Type {
	case core.TypeMovie, core.TypeShow:
		switch kind {
		case "poster":
			id := t.IDs.TMDB
			if id == 0 && !t.Key.Allocated() && (t.Key.Kind() == core.KindMovie || t.Key.Kind() == core.KindShow) {
				id = t.Key.TMDB()
			}
			if id > 0 {
				for _, extension := range assetExtensions {
					name := strconv.FormatInt(id, 10) + extension
					if _, ok := l.files[name]; ok {
						return filepath.Join(l.root, name)
					}
				}
			}
			names = []string{"poster"}
		case "backdrop":
			names = []string{"background", "backdrop"}
		case "logo":
			names = []string{"logo"}
		}
	case core.TypeSeason:
		if show == nil || season < 0 {
			return ""
		}
		parent = show
		prefix := fmt.Sprintf("Season%02d", season)
		if kind == "poster" {
			names = []string{prefix}
		} else if kind == "backdrop" {
			names = []string{prefix + "_background", prefix + "_backdrop"}
		}
	case core.TypeEpisode:
		if show == nil || season < 0 || episode < 1 || kind != "still" {
			return ""
		}
		parent = show
		names = []string{fmt.Sprintf("S%02dE%02d", season, episode)}
	default:
		if t.Key.Kind() != core.KindCollection && t.Key.Kind() != core.KindSmart {
			return ""
		}
		switch kind {
		case "poster":
			names = []string{"poster"}
		case "backdrop":
			names = []string{"background", "backdrop"}
		case "logo":
			names = []string{"logo"}
		}
	}
	var folders []string
	folders = append(folders, fmt.Sprintf("%s (%d)", parent.Title, parent.Year))
	folders = append(folders, parent.Title)
	for _, title := range folders {
		if title == "" || strings.ContainsAny(title, `/\`) || title == ".." || title == "." {
			continue
		}
		if _, ok := l.folders[title]; !ok {
			continue
		}
		dir := filepath.Join(l.root, title)
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			continue
		}
		for _, name := range names {
			for _, extension := range assetExtensions {
				p := filepath.Join(dir, name+extension)
				if st, err := os.Lstat(p); err == nil && usableAsset(st) {
					return p
				}
			}
		}
	}
	return ""
}

func usableAsset(st os.FileInfo) bool {
	return st.Mode().IsRegular() && st.Size() > 0 && st.Size() <= maxAssetBytes
}

// current validates the folder and returns its listing, reading the folder
// again only when its modification time differs from the kept listing's.
func (a *LocalAssets) current(folder string) (*assetListing, error) {
	root, info, err := assetFolderInfo(folder)
	if err != nil {
		return nil, err
	}
	if l := a.listing.Load(); l != nil && l.root == root && l.modTime.Equal(info.ModTime()) {
		return l, nil
	}
	a.scan.Lock()
	defer a.scan.Unlock()
	if l := a.listing.Load(); l != nil && l.root == root && l.modTime.Equal(info.ModTime()) {
		return l, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	l := &assetListing{root: root, modTime: info.ModTime(), files: map[string]struct{}{}, folders: map[string]struct{}{}}
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case entry.IsDir() && entry.Type()&os.ModeSymlink == 0:
			l.folders[name] = struct{}{}
		case entry.Type().IsRegular() && slices.Contains(assetExtensions, filepath.Ext(name)):
			if st, err := entry.Info(); err == nil && usableAsset(st) {
				l.files[name] = struct{}{}
			}
		}
	}
	// A change while the folder was being read may carry the same time as
	// the one read before it. Keep such a listing for this request only.
	if after, err := os.Lstat(root); err == nil && after.ModTime().Equal(info.ModTime()) {
		a.listing.Store(l)
	}
	return l, nil
}
