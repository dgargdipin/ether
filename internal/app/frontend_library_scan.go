package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/store"
)

const mediaScanPathLimit = 256

type mediaScanQueue struct {
	mu            sync.Mutex
	targetRunning bool
	fullRunning   bool
	fullPending   bool
	paths         map[string]struct{}
}

// QueueScan coalesces work across both MediaBrowser listeners. Full scans
// and notifications run independently, with the scanner serializing jobs
// that touch the same root.
func (a *App) QueueScan(full bool, paths []string) bool {
	q := &a.mediaScan
	q.mu.Lock()
	defer q.mu.Unlock()
	if full {
		if !q.fullRunning {
			if !a.background.Start(a.runFullMediaScans) {
				return false
			}
			q.fullRunning = true
		}
		q.fullPending = true
		return true
	}
	if q.paths == nil {
		q.paths = make(map[string]struct{})
	}
	add := make(map[string]struct{})
	for _, path := range paths {
		if _, pending := q.paths[path]; !pending && absoluteMediaPath(path) {
			add[path] = struct{}{}
		}
	}
	if len(add)+len(q.paths) > mediaScanPathLimit {
		return false
	}
	if !q.targetRunning {
		if !a.background.Start(a.runTargetedMediaScans) {
			return false
		}
		q.targetRunning = true
	}
	for path := range add {
		q.paths[path] = struct{}{}
	}
	return true
}

func (a *App) runTargetedMediaScans(parent context.Context) {
	q := &a.mediaScan
	for {
		q.mu.Lock()
		if parent.Err() != nil || len(q.paths) == 0 {
			q.targetRunning = false
			q.mu.Unlock()
			return
		}
		pending := q.paths
		q.paths = nil
		q.mu.Unlock()

		paths := make([]string, 0, len(pending))
		for path := range pending {
			paths = append(paths, path)
		}
		slices.Sort(paths)
		ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
		a.scanUpdatedMedia(ctx, paths)
		cancel()
	}
}

func (a *App) runFullMediaScans(ctx context.Context) {
	q := &a.mediaScan
	for {
		q.mu.Lock()
		if ctx.Err() != nil || !q.fullPending {
			q.fullRunning = false
			q.mu.Unlock()
			return
		}
		q.fullPending = false
		q.mu.Unlock()

		a.scanMediaLibraries(ctx)
	}
}

func (a *App) scanMediaLibraries(ctx context.Context) {
	if a.db != nil {
		for source := range a.activeArrSources() {
			a.logMediaScanError(ctx, a.queueCatalogueSync(ctx, source))
		}
	}
	if runner, svc := a.localRunner(), a.localMediaService(); runner != nil && svc != nil {
		roots, err := svc.ListRoots(ctx, 0)
		a.logMediaScanError(ctx, err)
		for _, root := range roots {
			if ctx.Err() != nil {
				return
			}
			_, err := runner.ScanRoot(ctx, strconv.FormatInt(root.ID, 10))
			a.logMediaScanError(ctx, err)
		}
	}
}

func (a *App) scanUpdatedMedia(ctx context.Context, paths []string) {
	if a.db == nil {
		return
	}
	localPaths := slices.Clone(paths)
	sources := a.activeArrSources()
	for source, row := range sources {
		mappings := a.arrPathMappings(ctx, row)
		for _, raw := range paths {
			if local := mappedMediaPath(mappings, raw); local != "" {
				localPaths = append(localPaths, local)
			}
		}
		// Update only the Arr item whose stored title folder was named (or
		// contains the named file). This also serves unmapped Arr libraries.
		ids, err := a.updatedArrIDs(ctx, source, row.URL, mappings, paths)
		a.logMediaScanError(ctx, err)
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			itemCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
			item, err := collections.ReadArrItem(itemCtx, row, id)
			if err == nil || collections.ArrNotFound(err) {
				err = a.refreshArrItem(itemCtx, row, id, item, nil)
			}
			cancel()
			a.logMediaScanError(ctx, err)
		}
	}
	if runner, svc := a.localRunner(), a.localMediaService(); runner != nil && svc != nil {
		roots, err := svc.ListRoots(ctx, 0)
		if err != nil {
			a.logMediaScanError(ctx, err)
			return
		}
		targets, err := a.mediaScanTargets(ctx, roots, localPaths)
		a.logMediaScanError(ctx, err)
		for _, target := range targets {
			if ctx.Err() != nil {
				return
			}
			_, err := runner.Rescan(ctx, strconv.FormatInt(target.root, 10), target.rel)
			a.logMediaScanError(ctx, err)
		}
	}
}

func (a *App) updatedArrIDs(ctx context.Context, source, url string, mappings []ArrPathMapping, paths []string) ([]int, error) {
	// Look up the notified path and its ancestors. A notification naming a
	// file can match its title folder, while a sibling or prefix cannot.
	folders := make(map[string]struct{})
	addAncestors := func(raw string) {
		for folder := normalizeArrPath(raw); folder != "" && folder != "/"; {
			folders[folder] = struct{}{}
			slash := strings.LastIndexByte(folder, '/')
			if slash <= 0 {
				break
			}
			folder = folder[:slash]
		}
	}
	for _, raw := range paths {
		addAncestors(raw)
		for _, m := range mappings {
			if sameArrPath(m.EtherRoot, raw) {
				addAncestors(m.ArrRoot)
			} else if rel, ok := relativeArrPath(m.EtherRoot, raw); ok {
				addAncestors(strings.TrimSuffix(normalizeArrPath(m.ArrRoot), "/") + "/" + rel)
			}
		}
	}
	candidates := make([]string, 0, len(folders))
	for folder := range folders {
		candidates = append(candidates, folder)
	}
	dialect := store.DialectOf(a.db)
	pathExpr := catalog.ArrTitlePathSQL(dialect)
	keyExpr := catalog.ArrTitleFolderSQL(dialect)
	seen := make(map[int]bool)
	var ids []int
	for batch := range slices.Chunk(candidates, 200) {
		args := make([]any, 0, len(batch)+2)
		args = append(args, source, url)
		for _, folder := range batch {
			args = append(args, folder)
		}
		keys := strings.TrimSuffix(strings.Repeat("LOWER(CAST(? AS TEXT)),", len(batch)), ",")
		rows, err := a.db.QueryContext(ctx, `SELECT arr_id,`+pathExpr+` FROM arr_titles
			WHERE source_id=? AND arr_url=? AND `+keyExpr+` IN (`+keys+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int
			var folder string
			if err := rows.Scan(&id, &folder); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if seen[id] || !absoluteMediaPath(folder) {
				continue
			}
			local := mappedMediaPath(mappings, folder)
			for _, raw := range paths {
				if mediaFolderContains(folder, raw) || local != "" && mediaFolderContains(local, raw) {
					seen[id] = true
					ids = append(ids, id)
					break
				}
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func mediaFolderContains(folder, raw string) bool {
	_, child := relativeArrPath(folder, raw)
	return child || sameArrPath(folder, raw)
}

type mediaScanTarget struct {
	root int64
	rel  string
}

func (a *App) mediaScanTargets(ctx context.Context, roots []localmedia.Root, paths []string) ([]mediaScanTarget, error) {
	rootPaths := make(map[int64]string, len(roots))
	for _, root := range roots {
		rootPaths[root.ID] = canonicalFolder(root.Path)
	}
	targets := map[mediaScanTarget]struct{}{}
	missing := map[mediaScanTarget]struct{}{}
	for _, raw := range paths {
		if !filepath.IsAbs(raw) {
			continue
		}
		abs := canonicalFolder(raw)
		var candidates []mediaScanTarget
		var rootLen int
		for id, root := range rootPaths {
			if rel, ok := canonicalFolderRel(root, abs); ok && len(root) >= rootLen {
				if len(root) > rootLen {
					candidates = candidates[:0]
					rootLen = len(root)
				}
				candidates = append(candidates, mediaScanTarget{id, rel})
			}
		}
		if len(candidates) == 0 {
			continue
		}
		fi, err := os.Stat(abs)
		for _, candidate := range candidates {
			switch {
			case candidate.rel == "" || err == nil && fi.IsDir():
				targets[candidate] = struct{}{}
			case os.IsNotExist(err):
				missing[candidate] = struct{}{}
			case err == nil:
				targets[candidate.parent()] = struct{}{}
			}
		}
	}
	// Distinguish deleted directories from removed files in batches. An
	// untouched sibling directory must stay outside the requested scan.
	var absent []mediaScanTarget
	for target := range missing {
		absent = append(absent, target)
	}
	for batch := range slices.Chunk(absent, 200) {
		known, err := a.knownMediaDirs(ctx, batch)
		if err != nil {
			return nil, err
		}
		for _, target := range batch {
			if !known[target] {
				target = target.parent()
			}
			targets[target] = struct{}{}
		}
	}
	result := make([]mediaScanTarget, 0, len(targets))
	for target := range targets {
		result = append(result, target)
	}
	return result, nil
}

func (t mediaScanTarget) parent() mediaScanTarget {
	t.rel = filepath.ToSlash(filepath.Dir(filepath.FromSlash(t.rel)))
	if t.rel == "." {
		t.rel = ""
	}
	return t
}

func (a *App) knownMediaDirs(ctx context.Context, targets []mediaScanTarget) (map[mediaScanTarget]bool, error) {
	args := make([]any, 0, len(targets)*2)
	for _, target := range targets {
		args = append(args, target.root, target.rel)
	}
	values := strings.TrimSuffix(strings.Repeat("(CAST(? AS BIGINT),CAST(? AS TEXT)),", len(targets)), ",")
	rows, err := a.db.QueryContext(ctx, `WITH requested(root_id,relpath) AS (VALUES `+values+`)
		SELECT d.root_id,d.relpath FROM requested r JOIN local_dirs d ON d.root_id=r.root_id AND d.relpath=r.relpath`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := make(map[mediaScanTarget]bool)
	for rows.Next() {
		var t mediaScanTarget
		if err := rows.Scan(&t.root, &t.rel); err != nil {
			return nil, err
		}
		known[t] = true
	}
	return known, rows.Err()
}

func (a *App) logMediaScanError(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil && a.log != nil {
		a.log.Warn("MediaBrowser library scan failed", "err", err)
	}
}
