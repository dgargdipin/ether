package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

type manualFileBrowser struct {
	mu    sync.Mutex
	pages map[string]*manualFileScan
}

type manualFileScan struct {
	plugin, root, path string
	dir                *os.File
	fs                 *os.Root
	lastRead           time.Time
	coverageWarning    sync.Once
}

func (s *manualFileScan) close() {
	_ = s.dir.Close()
	_ = s.fs.Close()
}

func (b *manualFileBrowser) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for token, page := range b.pages {
		page.close()
		delete(b.pages, token)
	}
}

func (a *App) ManualFolders(ctx context.Context) ([]core.ManualFolder, error) {
	result := []core.ManualFolder{}
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return result, nil
	}
	mgr := a.pluginsRT.mgr
	records, err := mgr.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, rec := range records {
		if !rec.Enabled || rec.Manifest.RuntimeKind() != "hosted" || rec.Manifest.Ether.Permissions.Folders != "read" {
			continue
		}
		roots, err := mgr.HostFor(rec.ID).FoldersRoots(ctx)
		if err != nil {
			continue
		}
		for _, root := range roots {
			result = append(result, core.ManualFolder{Plugin: rec.ID, Name: rec.Name, Root: root})
		}
	}
	return result, nil
}

// ManualFiles reads one fixed-size batch from an explicitly opened folder.
// The cursor owns an open directory handle, so later pages never rescan the
// prefix. Handles are capped and expired on use or closed during shutdown.
func (a *App) ManualFiles(ctx context.Context, plugin, root, path, cursor string) (core.ManualFilePage, error) {
	if a.pluginsRT == nil || a.pluginsRT.mgr == nil {
		return core.ManualFilePage{}, core.ErrUnsupported
	}
	rec, err := a.pluginsRT.mgr.Get(ctx, plugin)
	if err != nil || !rec.Enabled || a.streamSources() == nil {
		return core.ManualFilePage{}, core.ErrNotFound
	}
	roots, err := a.pluginsRT.mgr.HostFor(plugin).FoldersRoots(ctx)
	if err != nil || !slices.Contains(roots, root) {
		return core.ManualFilePage{}, core.ErrNotFound
	}
	if path == "" {
		path = "."
	}
	if !filepath.IsLocal(path) {
		return core.ManualFilePage{}, core.ErrUnsupported
	}
	page, entries, cursor, err := a.manualFileBrowser.read(plugin, root, path, cursor)
	if err != nil {
		return core.ManualFilePage{}, err
	}
	manifest := rec.Manifest.Ether
	var covered map[string]bool
	if len(entries) != 0 && manifest != nil && manifest.Contributes.Source != nil && manifest.Contributes.Source.FileCoverage {
		paths := make([]string, 0, len(entries))
		for _, entry := range entries {
			paths = append(paths, filepath.ToSlash(filepath.Join(path, entry.Name())))
		}
		covered, err = manualFileCoverage(ctx, a.pluginsRT.mgr.Call, plugin, root, paths)
		if err != nil && ctx.Err() == nil {
			page.coverageWarning.Do(func() {
				a.log.Warn("Manual file coverage check failed", "plugin", plugin, "err", err)
			})
		}
	}
	out := core.ManualFilePage{Items: []core.ManualFile{}, Next: cursor}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return core.ManualFilePage{}, err
		}
		path := filepath.Join(path, entry.Name())
		if covered[filepath.ToSlash(path)] {
			continue
		}
		item := core.ManualFile{Name: entry.Name(), Path: path, Directory: entry.IsDir()}
		if !item.Directory {
			switch strings.ToLower(filepath.Ext(path)) {
			case ".mkv", ".mp4", ".mov", ".avi", ".webm", ".ts", ".m4v", ".mpg", ".mpeg", ".wmv":
			default:
				continue
			}
			raw := filepath.Join(root, path)
			resolved, err := a.streamSources().NormalizeManualSource(ctx, core.ManualTitleSource{Plugin: plugin, Kind: "file", Ref: raw})
			if err != nil {
				continue
			}
			matched, err := a.catalog.HasManualSource(ctx, resolved)
			if err != nil {
				return core.ManualFilePage{}, err
			}
			if matched {
				continue
			}
			item.Source = &resolved
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (b *manualFileBrowser) read(plugin, root, path, cursor string) (*manualFileScan, []os.DirEntry, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	for key, page := range b.pages {
		if now.Sub(page.lastRead) > 2*time.Minute {
			page.close()
			delete(b.pages, key)
		}
	}
	page := b.pages[cursor]
	if cursor != "" {
		if page == nil || page.plugin != plugin || page.root != root || page.path != path {
			return nil, nil, "", core.ErrNotFound
		}
	} else {
		if len(b.pages) >= 8 {
			var oldest string
			for key, candidate := range b.pages {
				if oldest == "" || candidate.lastRead.Before(b.pages[oldest].lastRead) {
					oldest = key
				}
			}
			b.pages[oldest].close()
			delete(b.pages, oldest)
		}
		var random [16]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, nil, "", err
		}
		cursor = hex.EncodeToString(random[:])
		fs, err := os.OpenRoot(root)
		if err != nil {
			return nil, nil, "", core.ErrNotFound
		}
		info, err := fs.Stat(path)
		if err != nil || !info.IsDir() {
			fs.Close()
			return nil, nil, "", core.ErrNotFound
		}
		dir, err := fs.Open(path)
		if err != nil {
			fs.Close()
			return nil, nil, "", core.ErrNotFound
		}
		if b.pages == nil {
			b.pages = map[string]*manualFileScan{}
		}
		page = &manualFileScan{plugin: plugin, root: root, path: path, dir: dir, fs: fs}
		b.pages[cursor] = page
	}
	page.lastRead = now
	entries, err := page.dir.ReadDir(32)
	if err != nil {
		page.close()
		delete(b.pages, cursor)
		if !errors.Is(err, io.EOF) {
			return nil, nil, "", core.ErrNotFound
		}
		cursor = ""
	}
	return page, entries, cursor, nil
}

func manualFileCoverage(ctx context.Context, call func(context.Context, string, plugins.Request) (plugins.Response, error), plugin, root string, paths []string) (map[string]bool, error) {
	body, err := json.Marshal(plugins.FileCoverageRequest{Root: root, Paths: paths})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	resp, err := call(ctx, plugin, plugins.Request{
		Method: http.MethodPost, Path: "/ether/source/file-coverage",
		ContentType: "application/json", Body: body,
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return nil, fmt.Errorf("plugin returned HTTP %d", resp.Status)
	}
	var result plugins.FileCoverageResponse
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, err
	}
	covered := make(map[string]bool, len(paths))
	for _, path := range result.Covered {
		if slices.Contains(paths, path) {
			covered[path] = true
		}
	}
	return covered, nil
}
