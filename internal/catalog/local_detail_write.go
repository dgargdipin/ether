package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A cold page stores its minimum provider payload in one short transaction.
// Reuse the ordinary upsert's column/rating precedence contract, but bind many
// rows per statement and batch facet/credit maintenance instead of upsertOne's
// per-title side work. The background enrichment path still uses small chunks.
func (c *Catalog) writeLocalPage(ctx context.Context, items []upsertItem, warmSnapshots bool) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(ctx, detailWriteBudget)
	defer cancel()
	now := c.now().Unix()
	postgres := store.DialectOf(c.db) == store.Postgres
	keys := make([]core.RatingKey, len(items))
	for i, item := range items {
		keys[i] = item.t.Key
	}
	membership, args := c.keyMembership("catalog_titles.key", false, keys)
	// Each SQLite episode trigger normally rescans the season and its show.
	// A cold season fill can update those projections once before committing.
	bulkSeason := !postgres && !warmSnapshots && len(items) > 128
	if bulkSeason {
		season := items[0].t
		bulkSeason = season.Type == core.TypeSeason && season.ShowKey != 0
		for _, item := range items[1:] {
			if item.t.Type != core.TypeEpisode || item.t.ShowKey != season.ShowKey || item.t.Season != season.Season {
				bulkSeason = false
				break
			}
		}
	}
	var showSort string
	var fresh []int64
	if bulkSeason {
		// Rebuilding only this season and show is safe only if the keys
		// already present belong to the same scope.
		stored, sameScope, err := localSeasonStoredKeys(ctx, tx, membership, args, items[0].t)
		if err != nil {
			return err
		}
		bulkSeason = sameScope
		if bulkSeason && c.ftsFold {
			for _, key := range keys {
				if !stored[key] {
					fresh = append(fresh, int64(key))
					stored[key] = true
				}
			}
		}
	}
	if bulkSeason {
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+sqliteBulkSeasonGuard+" (id) VALUES (1)"); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT sort_title FROM catalog_titles WHERE key=? AND type='show'),'')",
			items[0].t.ShowKey).Scan(&showSort); err != nil {
			return err
		}
	}
	fold := len(fresh) >= ftsFoldMin
	if fold {
		if err := beginBulk(ctx, tx); err != nil {
			return err
		}
	}
	template := titleUpsertSQLWithShowSort(postgres, bulkSeason)
	begin := strings.Index(template, "\nVALUES ")
	end := strings.Index(template, "\nON CONFLICT")
	if begin < 0 || end <= begin {
		return fmt.Errorf("catalog: malformed titleUpsertSQL")
	}
	columns := strings.Count(template[begin:end], "?")
	type group struct {
		rows []preparedTitleUpsert
		tail []any
	}
	groups := map[string]*group{}
	joins := &joinBatch{personFold: c.personFold && bulkSeason, bulk: fold, postgres: postgres}
	region := c.config().Region
	for _, item := range items {
		o := item.o
		o.region = region
		o.postgres = postgres
		row, e := prepareTitleUpsert(item.t, o, now)
		if e != nil {
			return e
		}
		if bulkSeason {
			sortTitle := ""
			if row.t.Type == core.TypeEpisode {
				sortTitle = showSort
			}
			row.args = slices.Insert(row.args, columns-1, any(sortTitle))
		}
		key := fmt.Sprint(row.args[columns:])
		g := groups[key]
		if g == nil {
			g = &group{tail: row.args[columns:]}
			groups[key] = g
		}
		g.rows = append(g.rows, row)
		if e := joins.add(ctx, tx, row.t, now, nil); e != nil {
			return e
		}
	}
	for _, g := range groups {
		// ~45 parameters per row: 500 stays below both engines' bind limits.
		for start := 0; start < len(g.rows); start += 500 {
			part := g.rows[start:min(start+500, len(g.rows))]
			if err := writeLocalTitleBatch(ctx, tx, template[:begin], template[end:], bulkSeason, columns, part, g.tail); err != nil {
				return err
			}
		}
	}
	if err := joins.flush(ctx, tx, now); err != nil {
		return err
	}
	if fold {
		if err := foldTitleSearch(ctx, tx, fresh); err != nil {
			return err
		}
		if err := endBulk(ctx, tx); err != nil {
			return err
		}
	}
	for _, item := range items {
		if item.t.Type == core.TypeShow {
			if err := updateReleaseNames(ctx, tx, int64(item.t.Key), item.t.Type); err != nil {
				return err
			}
		}
	}
	released := map[core.RatingKey]time.Time{}
	rows, err := tx.QueryContext(ctx, `UPDATE catalog_titles SET released_ts=(SELECT earliest_ts FROM catalog_episode_release WHERE key=catalog_titles.key),release_epoch=CASE WHEN (SELECT earliest_ts FROM catalog_episode_release WHERE key=catalog_titles.key)=0 THEN 1 ELSE 0 END,browsable=1 WHERE `+membership+` AND EXISTS(SELECT 1 FROM catalog_episode_release e WHERE e.key=catalog_titles.key AND (catalog_titles.release_known=0 OR e.earliest_ts<catalog_titles.released_ts)) RETURNING key,released_ts`, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var key, at int64
		if err := rows.Scan(&key, &at); err != nil {
			rows.Close()
			return err
		}
		released[core.RatingKey(key)] = time.Unix(at, 0)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if bulkSeason {
		season := items[0].t
		added, premiere := sqliteSeasonSortDates(sqliteProjectionNow)
		if _, err := tx.ExecContext(ctx, "UPDATE catalog_titles SET season_added_ts="+added+
			",season_premiere_ts="+premiere+" WHERE type='season' AND show_key=? AND season=?", season.ShowKey, season.Season); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE catalog_titles SET show_added_ts="+sqliteShowAddedDate(sqliteProjectionNow)+
			" WHERE type='show' AND key=?", season.ShowKey); err != nil {
			return err
		}
		if err := c.refreshLocalSeasonEpisodeCounts(ctx, tx, season.ShowKey); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+sqliteBulkSeasonGuard+" WHERE id=1"); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	gen := c.writeGen.Add(1)
	if !warmSnapshots {
		// A season mirror contains only season and episode rows. The
		// requesting page hydrates the episodes it actually returns.
		return nil
	}
	titles := make([]core.Title, len(items))
	for i, item := range items {
		prepared, _ := prepareTitleUpsert(item.t, item.o, now)
		titles[i] = prepared.t
		if effective, ok := released[item.t.Key]; ok {
			titles[i].Released = effective
		}
	}
	c.noteSearchWrites(ctx, titles)
	// Own the freshly stored payload rather than reading it all back on the
	// same cold request. Parent numbering and date-added facts remain exact.
	if err := c.hydrateShows(ctx, titles); err != nil {
		return err
	}
	if err := c.applyHydratedAdded(ctx, titles); err != nil {
		return err
	}
	if c.writeGen.Load() == gen {
		c.cacheMu.Lock()
		for i, item := range items {
			var detailAt time.Time
			if item.o.detail {
				detailAt = time.Unix(now, 0)
			}
			delete(c.titleCache, item.t.Key)
			c.putSnapshotLocked(item.t.Key, gen, c.minuteBucket(), storedTitle{t: cloneTitle(titles[i]), detail: item.o.detail, detailAt: detailAt, fetchedAt: time.Unix(now, 0), browsable: item.o.browsable || !released[item.t.Key].IsZero(), metaKnown: true})
		}
		c.cacheMu.Unlock()
	}
	return nil
}

func writeLocalTitleBatch(ctx context.Context, tx *sql.Tx, prefix, suffix string, bulkSeason bool, columns int, rows []preparedTitleUpsert, tail []any) error {
	if bulkSeason && len(rows) > 1 {
		if query, args, ok := compactLocalTitleBatch(columns, rows); ok {
			_, err := tx.ExecContext(ctx, prefix+query+suffix, append(args, tail...)...)
			return err
		}
	}
	args := make([]any, 0, len(rows)*columns+len(tail))
	for _, row := range rows {
		args = append(args, row.args[:columns]...)
	}
	args = append(args, tail...)
	_, err := tx.ExecContext(ctx, prefix+"\nVALUES "+valueRows(len(rows), columns)+suffix, args...)
	return err
}

// A season's episode rows share most fields. Bind those values once and
// encode only the varying fields. SQLite's JSON array lookup walks earlier
// fields, so short arrays also cut the cost of each extraction.
func compactLocalTitleBatch(columns int, rows []preparedTitleUpsert) (string, []any, bool) {
	fields := make([]string, columns)
	var shared []any
	var varying []int
	for col := range columns {
		first := rows[0].args[col]
		same := true
		for _, row := range rows[1:] {
			if row.args[col] != first {
				same = false
				break
			}
		}
		if same {
			fields[col] = "?"
			shared = append(shared, first)
		} else {
			fields[col] = fmt.Sprintf("value ->> %d", len(varying))
			varying = append(varying, col)
		}
	}
	values := make([][]any, len(rows))
	flat := make([]any, len(rows)*len(varying))
	for i, row := range rows {
		part := flat[i*len(varying) : (i+1)*len(varying)]
		for j, col := range varying {
			part[j] = row.args[col]
		}
		values[i] = part
	}
	payload, err := json.Marshal(values)
	if err != nil {
		return "", nil, false
	}
	query := "\nSELECT " + strings.Join(fields, ",") + " FROM jsonb_each(?) WHERE true ORDER BY key"
	return query, append(shared, string(payload)), true
}

func localSeasonStoredKeys(ctx context.Context, tx *sql.Tx, membership string, args []any, season core.Title) (map[core.RatingKey]bool, bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT key,type,show_key,season FROM catalog_titles WHERE "+membership, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	stored := make(map[core.RatingKey]bool)
	for rows.Next() {
		var key, show core.RatingKey
		var kind core.MediaType
		var number int
		if err := rows.Scan(&key, &kind, &show, &number); err != nil {
			return nil, false, err
		}
		if show != season.ShowKey || number != season.Season ||
			(key == season.Key && kind != core.TypeSeason) || (key != season.Key && kind != core.TypeEpisode) {
			return nil, false, nil
		}
		stored[key] = true
	}
	return stored, true, rows.Err()
}

func (c *Catalog) refreshLocalSeasonEpisodeCounts(ctx context.Context, tx *sql.Tx, show core.RatingKey) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM catalog_show_episode_ratings WHERE show_key=?", show); err != nil {
		return err
	}
	from := "catalog_titles e" + c.indexedBy("catalog_titles_show")
	if _, err := tx.ExecContext(ctx, insertEpisodeRatingsHistogram(from, " AND e.show_key=?"), show); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO catalog_show_episodes(show_key,known)
 SELECT ?,COALESCE(SUM(known),0) FROM catalog_show_episode_ratings WHERE show_key=?
 ON CONFLICT(show_key) DO UPDATE SET known=excluded.known`, show, show)
	return err
}
