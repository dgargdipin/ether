package app

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// One-time import from the retired Local folders plugin (0.4). The
// plugin kept its folders as folder grants and its manual matches
// in plugin KV ("match:[root, top]" -> {"tmdbId", "type"}). On the
// first local-files start after upgrade, readable granted folders
// become Local folders roots and manual matches become folder-level
// overrides (local_imported_matches), then the plugin is disabled.
// Old unmatched lists and automatic matches stay in the retired plugin.
// The first native scan identifies those files from current evidence.
// Already-imported folders are recorded individually so a later start
// never recreates a root the owner deleted, while a temporarily
// offline folder (e.g. an unmounted NAS during upgrade) is retried on
// a later start once readable rather than permanently lost.

const localFoldersPluginImport = "local-folders-plugin"

// RetiredLocalFoldersPlugins lists the first-party Local folders
// plugin ids retired in 0.4.
var RetiredLocalFoldersPlugins = []string{"tv.ether.examples.local-folders", "community.local.folders"}

type pluginFolderGrants struct {
	Folders []string `json:"folders"`
	Revoked []string `json:"revoked"`
}

type pluginManualMatch struct {
	TMDB int64  `json:"tmdbId"`
	Type string `json:"type"`
}

type importedRootTarget struct {
	rootID int64
	prefix string // relative path under rootID when reusing a covering ancestor root
}

func (a *App) importLocalFoldersPlugin(ctx context.Context) {
	svc := a.localMediaService()
	if svc == nil || a.db == nil || a.libraries == nil {
		return
	}
	done, err := svc.ImportDone(ctx, localFoldersPluginImport)
	if err != nil || done {
		return
	}
	pendingOffline := false
	for _, id := range RetiredLocalFoldersPlugins {
		hasOffline, err := a.importRetiredPlugin(ctx, svc, id)
		if err != nil {
			if a.log != nil {
				a.log.Warn("could not import the old Local folders plugin", "plugin", id, "err", err)
			}
			return // leave the import unmarked so the next start retries
		}
		if hasOffline {
			pendingOffline = true
		}
	}
	if pendingOffline {
		// At least one granted folder was offline on this boot. Leave the
		// top-level marker unset so a later start imports it once mounted;
		// folders already imported carry per-folder markers and will not repeat.
		return
	}
	if err := svc.MarkImportDone(ctx, localFoldersPluginImport); err != nil && a.log != nil {
		a.log.Warn("could not record the Local folders plugin import", "err", err)
	}
}

func retiredPluginFolderMarker(pluginID, cleanFolder string) string {
	return localFoldersPluginImport + ":" + pluginID + ":" + cleanFolder
}

func (a *App) importRetiredPlugin(ctx context.Context, svc *localmedia.Service, pluginID string) (bool, error) {
	var installed int
	err := a.db.QueryRowContext(ctx, `SELECT 1 FROM plugins_installed WHERE id=?`, pluginID).Scan(&installed)
	if err != nil {
		return false, nil // not installed (or plugins not set up): nothing to import
	}
	folders, err := a.retiredPluginFolders(ctx, pluginID)
	if err != nil {
		return false, err
	}
	// Shortest clean paths first so a parent folder becomes a root before
	// any nested child folder, avoiding duplicate nested roots.
	sort.Slice(folders, func(i, j int) bool {
		ci, cj := filepath.Clean(folders[i]), filepath.Clean(folders[j])
		if len(ci) != len(cj) {
			return len(ci) < len(cj)
		}
		return ci < cj
	})
	rootByPath := map[string]importedRootTarget{}
	var importedMarkers []string
	hasOffline := false
	for _, folder := range folders {
		if !filepath.IsAbs(folder) {
			continue
		}
		clean := filepath.Clean(folder)
		marker := retiredPluginFolderMarker(pluginID, clean)
		if already, err := svc.ImportDone(ctx, marker); err == nil && already {
			continue
		}
		if !readableDir(folder) {
			hasOffline = true
			continue
		}
		target, ok, err := a.ensureImportedRoot(ctx, svc, folder)
		if err != nil {
			return hasOffline, err
		}
		if ok {
			rootByPath[clean] = target
		}
		importedMarkers = append(importedMarkers, marker)
	}
	if len(rootByPath) > 0 {
		if err := a.importRetiredPluginMatches(ctx, svc, pluginID, rootByPath); err != nil {
			return hasOffline, err
		}
	}
	for _, marker := range importedMarkers {
		if err := svc.MarkImportDone(ctx, marker); err != nil {
			return hasOffline, err
		}
	}
	if mgr := a.pluginManager(); mgr != nil {
		if err := mgr.SetEnabled(ctx, pluginID, false); err != nil && a.log != nil {
			a.log.Warn("could not turn off the old Local folders plugin", "plugin", pluginID, "err", err)
		}
	} else if err := plugins.DisableRetiredPlugin(ctx, a.db, a.clusterNode(), pluginID); err != nil {
		return hasOffline, err
	}
	if a.log != nil && (len(rootByPath) > 0 || hasOffline) {
		a.log.Info("imported the old Local folders plugin", "plugin", pluginID, "folders", len(rootByPath), "offline", hasOffline)
	}
	return hasOffline, nil
}

// retiredPluginFolders reads the plugin's active folder grants. If the
// owner revoked folder access or cleared all granted folders, nothing is
// imported. It falls back to the plugin's last scanned roots only when no
// grants row exists.
func (a *App) retiredPluginFolders(ctx context.Context, pluginID string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(list []string) {
		for _, f := range list {
			f = strings.TrimSpace(f)
			if f != "" && !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	var grants string
	hasGrantRow := false
	if err := a.db.QueryRowContext(ctx, `SELECT grants FROM plugins_grants WHERE plugin=?`, pluginID).Scan(&grants); err == nil {
		hasGrantRow = true
		var g pluginFolderGrants
		if json.Unmarshal([]byte(grants), &g) == nil {
			if slices.Contains(g.Revoked, "folders") {
				return nil, nil
			}
			add(g.Folders)
		}
	}
	if !hasGrantRow {
		var scanned []byte
		if err := a.db.QueryRowContext(ctx, `SELECT value FROM plugins_kv WHERE plugin=? AND kkey='scanned'`, pluginID).Scan(&scanned); err == nil {
			var roots []string
			if json.Unmarshal(scanned, &roots) == nil {
				add(roots)
			}
		}
	}
	return out, nil
}

func (a *App) importRetiredPluginMatches(ctx context.Context, svc *localmedia.Service, pluginID string, rootByPath map[string]importedRootTarget) error {
	rows, err := a.db.QueryContext(ctx, `SELECT kkey, value FROM plugins_kv WHERE plugin=? AND kkey LIKE 'match:%'`, pluginID)
	if err != nil {
		return nil // no KV table yet: no matches to import
	}
	defer func() { _ = rows.Close() }()
	type kvRow struct {
		key   string
		value []byte
	}
	var stored []kvRow
	for rows.Next() {
		var r kvRow
		if err := rows.Scan(&r.key, &r.value); err != nil {
			return err
		}
		stored = append(stored, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range stored {
		var pair []string
		if json.Unmarshal([]byte(strings.TrimPrefix(r.key, "match:")), &pair) != nil || len(pair) != 2 {
			continue
		}
		target, ok := rootByPath[filepath.Clean(pair[0])]
		if !ok {
			continue // the folder itself was not readable, so its matches cannot land yet
		}
		var mm pluginManualMatch
		if json.Unmarshal(r.value, &mm) != nil || mm.TMDB <= 0 {
			continue
		}
		kind := "movie"
		if mm.Type == "series" {
			kind = "episode"
		} else if mm.Type != "movie" {
			continue
		}
		dir := pair[1]
		if target.prefix != "" {
			dir = path.Join(target.prefix, dir)
		}
		if err := svc.ImportMatch(ctx, localmedia.ImportedMatch{RootID: target.rootID, Dir: dir, TMDB: mm.TMDB, Kind: kind}); err != nil {
			return fmt.Errorf("import manual match for %s: %w", dir, err)
		}
	}
	return nil
}

// ensureImportedRoot returns the local root (and relative prefix if
// reusing a covering ancestor root) for one imported folder, or adds
// it to the "Local folders" library. It never creates a nested root
// inside or above an existing root.
func (a *App) ensureImportedRoot(ctx context.Context, svc *localmedia.Service, folder string) (importedRootTarget, bool, error) {
	a.localRootMu.Lock()
	defer a.localRootMu.Unlock()

	roots, err := svc.ListRoots(ctx, 0)
	if err != nil {
		return importedRootTarget{}, false, err
	}
	for _, r := range roots {
		if rel, ok := folderRel(r.Path, folder); ok {
			return importedRootTarget{rootID: r.ID, prefix: rel}, true, nil
		}
	}
	for _, r := range roots {
		if folderCovers(folder, r.Path) {
			if a.log != nil {
				a.log.Warn("skipping imported folder that encloses an existing local root", "folder", folder, "existing", r.Path)
			}
			return importedRootTarget{}, false, nil
		}
	}
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return importedRootTarget{}, false, err
	}
	var libID core.LibraryID
	for _, lib := range libs {
		if lib.Source == core.LibraryLocalFolders && lib.Name == "Local folders" {
			libID = lib.ID
			break
		}
	}
	if libID == 0 {
		lib, err := a.libraries.CreateLocalFolders(ctx, "Local folders", core.Presentations{}, libraries.WithoutClientPresentations())
		if err != nil {
			return importedRootTarget{}, false, err
		}
		libID = lib.ID
	}
	root, err := svc.CreateRoot(ctx, libID, folder)
	if err != nil {
		return importedRootTarget{}, false, err
	}
	if runner := a.localRunner(); runner != nil {
		runner.AddRoot(localmedia.RootRef{ID: fmt.Sprint(root.ID), Path: root.Path})
		runner.KickScan(fmt.Sprint(root.ID))
	}
	return importedRootTarget{rootID: root.ID}, true, nil
}
