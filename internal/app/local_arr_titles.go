package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/localmedia/scan"
	"github.com/braedonsaunders/ether/internal/store"
)

// Narrow a parent mapping to the subtree actually being scanned. An approved
// mount pair can also supply paths via local links.
func (a *App) localArrRootMappings(ctx context.Context, root string, row config.ArrIntegration, links scan.LinkPaths) ([]ArrPathMapping, []string) {
	var mappings []ArrPathMapping
	var prefixes []string
	for _, m := range a.arrPathMappings(ctx, row) {
		local := filepath.Clean(m.EtherRoot)
		rel, child := canonicalFolderRel(local, root)
		_, parent := canonicalFolderRel(root, local)
		if !child && !parent {
			local, resolvedRoot := canonicalFolder(local), canonicalFolder(root)
			rel, child = canonicalFolderRel(local, resolvedRoot)
			_, parent = canonicalFolderRel(resolvedRoot, local)
		}
		if !child && !parent {
			continue
		}
		mappings = append(mappings, m)
		prefix := m.ArrRoot
		if child && rel != "" {
			prefix = strings.TrimSuffix(prefix, "/") + "/" + rel
		}
		prefixes = append(prefixes, prefix)
	}
	if len(mappings) != 0 && links.Translate != nil {
		for _, pair := range row.MountPairs {
			if slices.Contains(links.Mounts, pair.EtherPath) {
				prefixes = append(prefixes, pair.ArrPath)
			}
		}
	}
	return mappings, prefixes
}

func (a *App) visitLocalArrTitles(ctx context.Context, source, url string, prefixes []string, start func(string, int64, int64) (bool, error), visit func(int64, string) error) error {
	dialect := store.DialectOf(a.db)
	folder := catalog.ArrTitleFolderSQL(dialect)
	if dialect == store.Postgres {
		folder += ` COLLATE "C"`
	}
	// Legacy records can have only file paths. Their translated paths still
	// have to pass the same root check as any other title.
	conditions := []string{folder + " IS NULL", folder + "=''"}
	var scope []any
	seen := map[string]bool{}
	for _, prefix := range prefixes {
		prefix = strings.ToLower(normalizeArrPath(prefix))
		base := strings.TrimSuffix(prefix, "/")
		conditions = append(conditions, "("+folder+">=? AND "+folder+"<?)")
		// Slash (0x2f) immediately precedes '0' (0x30) in binary order.
		scope = append(scope, base+"/", base+"0")
		// The local root can start inside a series folder, e.g. at a season.
		for p := prefix; p != "" && p != "/" && !seen[p]; {
			seen[p] = true
			conditions = append(conditions, folder+"=?")
			scope = append(scope, p)
			i := strings.LastIndexByte(p, '/')
			if i <= 0 {
				break
			}
			p = p[:i]
		}
	}
	type title struct {
		id, key, revision int64
	}
	const batchSize = 16
	var after int64 = -1
	for {
		batch, err := func() ([]title, error) {
			args := append([]any{source, url, after}, scope...)
			rows, err := a.db.QueryContext(ctx, `SELECT arr_id,key,COALESCE((SELECT revision FROM arr_scan_title_revisions r
					WHERE r.source_id=arr_titles.source_id AND r.arr_id=arr_titles.arr_id),0)
				FROM arr_titles
				WHERE source_id=? AND arr_url=? AND arr_id>? AND (`+strings.Join(conditions, " OR ")+`)
				ORDER BY arr_id LIMIT 16`, args...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			batch := make([]title, 0, batchSize)
			for rows.Next() {
				var t title
				if err := rows.Scan(&t.id, &t.key, &t.revision); err != nil {
					return nil, err
				}
				batch = append(batch, t)
			}
			return batch, rows.Err()
		}()
		if err != nil {
			return err
		}
		for _, t := range batch {
			after = t.id
			if start != nil {
				reused, err := start(source, t.id, t.revision)
				if err != nil {
					return err
				}
				if reused {
					continue
				}
			}
			var data string
			err := a.db.QueryRowContext(ctx, `SELECT data FROM arr_titles WHERE source_id=? AND arr_id=? AND arr_url=?`, source, t.id, url).Scan(&data)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if err := visit(t.key, data); err != nil {
				return err
			}
		}
		if len(batch) < batchSize {
			return nil
		}
	}
}

func (a *App) buildLocalArrIndex(ctx context.Context, root localmedia.Root, skipLink func(string, string, error), writer localmedia.ArrScanWriter) error {
	return a.visitLocalArrFiles(ctx, root, nil, false, skipLink, writer, func(rel string, mapped localArrMapped) error {
		for dir := filepath.Dir(filepath.Join(root.Path, filepath.FromSlash(mapped.Source.Path))); ; dir = filepath.Dir(dir) {
			if _, inside := canonicalFolderRel(root.Path, dir); !inside {
				break
			}
			if err := writer.ObserveDir(filepath.Join(dir, ".etherignore")); err != nil {
				return err
			}
			if err := writer.ObserveDir(filepath.Join(dir, ".plexignore")); err != nil {
				return err
			}
			if dir == root.Path {
				break
			}
		}
		payload, err := json.Marshal(mapped)
		if err != nil {
			return err
		}
		return writer.Add(rel, localmedia.ArrScanRow{
			IndexedFile: scan.IndexedFile{
				IndexKey:      localArrIndexKey(mapped.Connection, mapped.URL, mapped.Source.ID),
				IndexRevision: fmt.Sprintf("%x", sha256.Sum256(payload)),
				IndexedSize:   mapped.Source.Size, PreviousPath: mapped.PreviousPath, DiskRelPath: mapped.Source.Path,
			},
			Payload: payload,
		})
	})
}

func localArrIndexedMedia(payload []byte, media bool) (identify.ArrInfo, error) {
	var mapped localArrMapped
	if err := json.Unmarshal(payload, &mapped); err != nil {
		return identify.ArrInfo{}, err
	}
	if media {
		return mapped.full(), nil
	}
	return mapped.Identity, nil
}

// Hash only connections that can contribute files to this root. The revision
// rows are maintained with the snapshots, so a poll needn't read their JSON.
func (a *App) localArrRevision(ctx context.Context, root localmedia.Root) (localmedia.ArrRevision, error) {
	if a.cfg == nil || a.db == nil {
		return localmedia.ArrRevision{}, nil
	}
	links := a.localLinkPaths(ctx, root.Path)
	if svc := a.localMediaService(); svc != nil {
		links = svc.RootLinkPaths(ctx, root)
	}
	hash := sha256.New()
	encode := json.NewEncoder(hash)
	snapshots := sha256.New()
	encodeSnapshots := json.NewEncoder(snapshots)
	_ = encode.Encode(root.Path)
	_ = encode.Encode(links.Mounts)
	found := false
	for _, row := range a.cfg.Read().ArrIntegrations {
		if row.Disabled {
			continue
		}
		mappings, prefixes := a.localArrRootMappings(ctx, root.Path, row, links)
		if len(prefixes) == 0 {
			continue
		}
		found = true
		source := core.CatalogueSourceStorageKey(core.ArrCatalogueSourcePrefix + row.ID)
		var revision int64
		err := a.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT revision FROM arr_scan_revisions WHERE source_id=?),0)`, source).Scan(&revision)
		if err != nil {
			return localmedia.ArrRevision{}, err
		}
		_ = encode.Encode([]string{row.ID, row.Kind, row.URL})
		_ = encode.Encode(row.MountPairs)
		_ = encode.Encode(mappings)
		_ = encodeSnapshots.Encode(revision)
	}
	if !found {
		return localmedia.ArrRevision{}, nil
	}
	return localmedia.ArrRevision{Mappings: fmt.Sprintf("%x", hash.Sum(nil)), Snapshot: fmt.Sprintf("%x", snapshots.Sum(nil))}, nil
}
