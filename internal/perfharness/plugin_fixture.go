package perfharness

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
)

// pluginFixtureLibraryID is the seeded plugin library's id. It is far above
// the builtin ids 1 and 2 and below the MediaBrowser personal-view bit, so it
// is a normal library everywhere.
const pluginFixtureLibraryID = 100

const (
	pluginFixturePluginID = "community.example.perf"
	pluginFixtureKindKey  = "clip"
	pluginFixtureLengths  = 4000
)

// pluginFixtureDecl is the installed declaration for the seeded kind: one
// flat, playable level, browsable by title and year with a genre facet, so
// the console's plugin-library browser exercises the indexed paths.
func pluginFixtureDecl() plugins.MediaKindMeta {
	decl := plugins.MediaKindMeta{
		Key:     pluginFixtureKindKey,
		Label:   "Clips",
		Library: plugins.KindLibraryDecl{Name: "Field Clips"},
		Levels:  []plugins.KindLevel{{Key: "clip", Label: "Clip", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "genre", Type: "string", Label: "Genre", Indexed: true},
			{Key: "length", Type: "int", Label: "Length", Indexed: true},
		},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title", "year", "rating", "released"}, Facets: []string{"length", "genre"}, Search: true},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	decl.Present.Plex = &core.PlexPresentation{Base: "movie"}
	decl.Present.MediaBrowser = &core.MediaBrowserPresentation{CollectionType: "movies"}
	decl.Present.Stremio = &core.StremioPresentation{Type: "movie"}
	return decl
}

// PublishPluginShelfFixture makes the existing plugin fixture visible to
// frontends during the scaling gate, without a plugin process or sync call.
func PublishPluginShelfFixture(ctx context.Context, catalog *adapters.KindCatalog, root string) (core.Library, error) {
	return catalog.RegisterHostKind(ctx, adapters.HostKind{
		PluginID: pluginFixturePluginID,
		Kind:     pluginFixtureDecl(),
		Root:     func() string { return root },
		Resolve: func(context.Context, core.KindItem) ([]core.PlayableSource, error) {
			return nil, core.ErrSourceUnavailable
		},
	})
}

// fixtureShelfRating is clip i's certification and the enforcement level the
// item store derives from it. The eligible band sits at the far end of the
// Added and Title rows.
func fixtureShelfRating(i, size int) (string, int) {
	certification := "R"
	if i >= size-max(1, size/125) {
		certification = "PG"
	}
	return certification, int(contentrating.EnforceLevelOf(certification))
}

func fixtureShelfStudio(i int) string {
	if i%5 == 0 {
		return "Fixture restricted cut"
	}
	return "Fixture original cut"
}

// seedPluginLibrary writes one plugin library with n flat, playable items and
// its maintained tally. It mirrors the rows pluginitems.UpsertKind and the
// pull sync would write. Use the same bounded batches as catalogue fixtures
// so a million items never have to commit one multi-gigabyte WAL transaction.
func seedPluginLibrary(ctx context.Context, db *sql.DB, n int, live, postgresStaging bool) (err error) {
	if n <= 0 {
		return nil
	}
	declJSON, err := json.Marshal(pluginFixtureDecl())
	if err != nil {
		return err
	}
	presentJSON, err := json.Marshal(pluginFixtureDecl().Present)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := int64(1700000000)
	if _, err := tx.ExecContext(ctx, `
INSERT INTO libraries(id, key, name, source, media_type, plugin_id, kind_key, present, sort, hidden, created_at, updated_at)
VALUES(?, ?, 'Field Clips', 'plugin', '', ?, ?, ?, ?, 0, ?, ?)`,
		pluginFixtureLibraryID, "pk-"+pluginFixturePluginID+"-"+pluginFixtureKindKey,
		pluginFixturePluginID, pluginFixtureKindKey, string(presentJSON),
		pluginFixtureLibraryID, now, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO libraries_seq(id, next) VALUES(1, ?)
ON CONFLICT(id) DO UPDATE SET next = MAX(next, ?)`,
		pluginFixtureLibraryID+1, pluginFixtureLibraryID+1); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_kinds(plugin_id, kind_key, library_id, decl, decl_hash, schema_version)
VALUES(?, ?, ?, ?, ?, 1)`,
		pluginFixturePluginID, pluginFixtureKindKey, pluginFixtureLibraryID, string(declJSON), pluginFixtureDecl().DeclHash()); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	if !live {
		// Build ordered menu and browse indexes over the completed source set
		// instead of maintaining each one on every synthetic insert.
		var reindexItems, resume func() error
		reindexItems, err = setAsideIndexes(ctx, db, "plugin_items")
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, reindexItems()) }()
		// Keep every other plugin trigger active. The numeric projection
		// and its secondary indexes can be built after the source load.
		resume, err = suspendMatchingTriggers(ctx, db, "name", []string{
			"plugin_facet_number_item_insert", "plugin_facet_number_field_insert",
		})
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, resume()) }()
		if !postgresStaging {
			var reindex func() error
			reindex, err = setAsideIndexes(ctx, db, "plugin_facet_number_member", "plugin_facet_number_count")
			if err != nil {
				return err
			}
			defer func() { err = errors.Join(err, reindex()) }()
		}
	}

	g := &generator{ctx: ctx, db: db}
	defer func() {
		if g.tx != nil {
			_ = g.tx.Rollback()
		}
	}()
	const columns = `item_ref, seq, plugin_id, kind_key, library_id, external_id,
		level, title, sort_title, year, rating, playable, added_at, updated_at, seen_at, released, fields, rating_level, track_order`

	titles := []string{"Field Clip", "Harbour Clip", "Signal Clip", "Winter Clip", "Glass Clip", "Echo Clip", "Stone Clip", "Iron Clip", "Paper Clip", "Ocean Clip"}
	genres := []string{"Adventure", "Comedy", "Documentary", "Drama", "History", "Mystery", "Science Fiction", "Thriller"}
	trackOrder := pluginitems.TrackOrderKey(core.KindItem{}, "")
	// The newest items carry the numeric length facet. Their stored fields
	// hold it too, so the declared index agrees with the field rows below.
	lengthFrom := max(0, n-pluginFixtureLengths)
	for i := 0; i < n; i++ {
		seq := int64(i + 1)
		extID := fmt.Sprintf("clip-%07d", i)
		ref := string(core.NewItemRef(pluginFixturePluginID, pluginFixtureKindKey, extID))
		title := fmt.Sprintf("%s %07d", titles[i%len(titles)], i)
		sortTitle := fmt.Sprintf("%s %07d", titles[i%len(titles)], i)
		year := 1970 + (i % 55)
		rating := float64((i % 100)) / 10
		released := now - int64(i%365)*86400
		if i < n/2 || i >= n-max(1, n/125) && i%2 == 0 {
			released = 0
		}
		certification, ratingLevel := fixtureShelfRating(i, n)
		if err := g.insert("plugin_items", columns, ref, seq, pluginFixturePluginID, pluginFixtureKindKey, pluginFixtureLibraryID, extID,
			"clip", title, sortTitle, year, rating, 1, now, now, now, released, fixtureClipFields(genres[i%len(genres)], certification, fixtureShelfStudio(i), i, lengthFrom), ratingLevel, trackOrder); err != nil {
			return fmt.Errorf("seed plugin item %d: %w", i, err)
		}
	}
	if err := g.flush(); err != nil {
		return err
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var buckets strings.Builder
	buckets.WriteString("CASE ((seq-1)%8)")
	for i, genre := range genres {
		fmt.Fprintf(&buckets, " WHEN %d THEN '%s'", i, genre)
	}
	buckets.WriteString(" END")
	genre := buckets.String()
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_item_fields(item_ref,field,v_text,v_fold)
		SELECT item_ref,'genre',`+genre+`,lower(`+genre+`) FROM plugin_items WHERE library_id=?`, pluginFixtureLibraryID); err != nil {
		return fmt.Errorf("seed plugin shelf facets: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_item_fields(item_ref,field,v_int)
		SELECT item_ref,'length',seq%125+1 FROM plugin_items WHERE library_id=? AND seq>?`,
		pluginFixtureLibraryID, lengthFrom); err != nil {
		return fmt.Errorf("seed plugin numeric facet: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag)
		SELECT ?+seq,'featured clips' FROM plugin_items WHERE library_id=? AND seq>?
		ON CONFLICT DO NOTHING`, core.PluginKeyOffset, pluginFixtureLibraryID, n-max(1, n/125)); err != nil {
		return fmt.Errorf("seed plugin share labels: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_item_field_tally(library_id,level,field,v_text,v_lower,v_fold,cnt,rep_ref)
SELECT i.library_id,levels.level,f.field,f.v_text,lower(f.v_text),lower(f.v_text),COUNT(*),MIN(i.item_ref)
FROM plugin_item_fields f JOIN plugin_items i ON i.item_ref=f.item_ref
CROSS JOIN (SELECT 'clip' AS level UNION ALL SELECT '') levels
WHERE i.library_id=?
GROUP BY i.library_id,levels.level,f.field,f.v_text
ON CONFLICT DO NOTHING`, pluginFixtureLibraryID); err != nil {
		return fmt.Errorf("seed plugin shelf facet tallies: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_item_art(item_ref,role,url,width,height)
		SELECT item_ref,'poster','https://fixture.invalid/field-clip.jpg',400,600 FROM plugin_items WHERE library_id=?`, pluginFixtureLibraryID); err != nil {
		return fmt.Errorf("seed plugin shelf artwork: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plugin_items_seq SET next = ? WHERE id = 1`, n+1); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO plugin_item_tally(library_id, level, n) VALUES(?, 'clip', ?)
ON CONFLICT(library_id, level) DO UPDATE SET n = excluded.n`,
		pluginFixtureLibraryID, n); err != nil {
		return err
	}
	if !live && !postgresStaging {
		if err := pluginitems.BackfillFixtureNumericFacets(ctx, tx, pluginFixtureLibraryID); err != nil {
			return fmt.Errorf("build plugin numeric facets: %w", err)
		}
	}

	return tx.Commit()
}

// fixtureClipFields is the stored fields document of clip i, which the item
// store reads its rating level and indexed fields from. The newest items,
// from lengthFrom on, also carry the length the field rows index.
func fixtureClipFields(genre, certification, studio string, i, lengthFrom int) string {
	if i >= lengthFrom {
		return fmt.Sprintf(`{"contentRating":%q,"genre":%q,"length":%d,"studio":%q}`, certification, genre, (i+1)%125+1, studio)
	}
	return fmt.Sprintf(`{"contentRating":%q,"genre":%q,"studio":%q}`, certification, genre, studio)
}

// CheckPluginShelfFixture checks source fields as well as their index before
// registering the host kind. A stale declaration can trigger a reindex that
// erases lengths present only in plugin_item_fields. The engine-local facet
// counts do not exist yet in a SQLite staging file for PostgreSQL.
func CheckPluginShelfFixture(ctx context.Context, db store.Querier, n int) error {
	if n == 0 {
		return nil
	}
	var hash, cursor string
	var version int64
	err := db.QueryRowContext(ctx, `SELECT decl_hash,fts_version,reindex_after_ref FROM plugin_kinds
		WHERE library_id=? AND plugin_id=? AND kind_key=?`, pluginFixtureLibraryID, pluginFixturePluginID, pluginFixtureKindKey).Scan(&hash, &version, &cursor)
	if err != nil {
		return fmt.Errorf("plugin fixture declaration: %w", err)
	}
	if hash != pluginFixtureDecl().DeclHash() || version < 1 || cursor != "" {
		return fmt.Errorf("stale plugin fixture declaration or unfinished search index (hash %q, version %d, cursor %q), regenerate the fixture", hash, version, cursor)
	}

	// Only the newest clips have lengths. Bound the check to that window
	// even on the million-item fixture. Ordering catches missing and
	// duplicate field rows without relying on aggregate counts.
	after := max(0, n-pluginFixtureLengths)
	rows, err := db.QueryContext(ctx, `SELECT i.seq,i.fields,i.rating_level,f.v_int
		FROM plugin_items i LEFT JOIN plugin_item_fields f ON f.item_ref=i.item_ref AND f.field='length'
		WHERE i.library_id=? AND i.seq>? AND i.seq<=? ORDER BY i.seq`, pluginFixtureLibraryID, after, n)
	if err != nil {
		return err
	}
	defer rows.Close()
	next := after + 1
	for rows.Next() {
		var seq, level int
		var raw string
		var indexed sql.NullInt64
		if err := rows.Scan(&seq, &raw, &level, &indexed); err != nil {
			return err
		}
		if seq != next {
			return fmt.Errorf("plugin fixture length row for clip %d, want clip %d", seq, next)
		}
		var fields struct {
			Length        int    `json:"length"`
			ContentRating string `json:"contentRating"`
		}
		if err := json.Unmarshal([]byte(raw), &fields); err != nil {
			return fmt.Errorf("plugin fixture clip %d: %w", seq, err)
		}
		if want := seq%125 + 1; fields.Length != want || !indexed.Valid || indexed.Int64 != int64(want) {
			return fmt.Errorf("plugin fixture clip %d needs length %d in both stored and indexed fields", seq, want)
		}
		if rating, want := fixtureShelfRating(seq-1, n); fields.ContentRating != rating || level != want {
			return fmt.Errorf("plugin fixture clip %d needs contentRating %q and level %d", seq, rating, want)
		}
		next++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if next != n+1 {
		return fmt.Errorf("plugin fixture missing clip %d of %d", next, n)
	}
	return nil
}
