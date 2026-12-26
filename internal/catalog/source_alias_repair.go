package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("catalog", 98, `
CREATE INDEX catalog_identity_alias_canonical ON catalog_identity_alias(canonical_key,old_key);
CREATE TABLE catalog_alias_repair (id INTEGER PRIMARY KEY, last_key BIGINT NOT NULL);
INSERT INTO catalog_alias_repair(id,last_key) VALUES (1,0);`)
}

const packedCatalogTitle = `tmdb_id>0 AND (type='movie' AND key=1000000000000000+tmdb_id OR type='show' AND key=2000000000000000+tmdb_id)`

func packedWriteKeys(titles []core.Title) []core.RatingKey {
	var keys []core.RatingKey
	for _, t := range titles {
		if t.IDs.TMDB > 0 && !t.Key.Allocated() && t.Key.Kind() == sourceTitleKind(t.Type) && t.Key == packedTitleKey(t.Type, t.IDs.TMDB) {
			keys = append(keys, t.Key)
		}
	}
	return keys
}

type sourceAliasWrite struct {
	old, next core.Title
	after     func()
}

type sourceAliasPair struct{ old, next core.RatingKey }

var errAliasLockScopeChanged = errors.New("catalog: alias candidates changed the title lock scope")

// Packed writes discover aliases from the final stored IDs. When they find
// a new candidate, roll back before locking any alias rows and retry with
// both the upsert keys and every candidate locked together before writing.
type sourceAliasLocks map[core.RatingKey]struct{}

// Use a stable view on a replay so a candidate whose title row was absent
// at lock time cannot become an unlocked title write later in that attempt.
func beginAliasLockSnapshot(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ`)
	return err
}

func (l *sourceAliasLocks) include(pairs []sourceAliasPair) bool {
	if len(pairs) == 0 {
		return false
	}
	if *l == nil {
		*l = make(sourceAliasLocks)
	}
	before := len(*l)
	for _, pair := range pairs {
		(*l)[pair.old] = struct{}{}
		(*l)[pair.next] = struct{}{}
	}
	return len(*l) != before
}

func (l sourceAliasLocks) appendKeys(keys []int64) []int64 {
	for key := range l {
		keys = append(keys, int64(key))
	}
	return keys
}

// planned is nil only for the dedicated repair transaction, which finds and
// locks its complete set of candidates before its first write.
func (c *Catalog) reconcilePackedWrites(ctx context.Context, tx *sql.Tx, keys []core.RatingKey, planned *sourceAliasLocks) ([]sourceAliasWrite, error) {
	postgres := store.DialectOf(c.db) == store.Postgres
	var pairs []sourceAliasPair
	var writes []sourceAliasWrite
	for batch := range slices.Chunk(keys, 500) {
		found, err := findPackedAliasPairs(ctx, tx, batch)
		if err != nil {
			return nil, err
		}
		if postgres {
			pairs = append(pairs, found...)
		} else {
			reconciled, err := c.reconcilePackedPairs(ctx, tx, found)
			if err != nil {
				return nil, err
			}
			writes = append(writes, reconciled...)
		}
	}
	if !postgres {
		return writes, nil
	}
	if planned == nil {
		var locks sourceAliasLocks
		locks.include(pairs)
		if _, err := store.LockCatalogueTitles(ctx, tx, locks.appendKeys(nil), nil, nil); err != nil {
			return nil, err
		}
	} else if planned.include(pairs) {
		return nil, errAliasLockScopeChanged
	}
	return c.reconcilePackedPairs(ctx, tx, pairs)
}

func (c *Catalog) reconcilePackedPairs(ctx context.Context, tx *sql.Tx, pairs []sourceAliasPair) ([]sourceAliasWrite, error) {
	var writes []sourceAliasWrite
	for _, pair := range pairs {
		write, err := c.reconcilePackedPair(ctx, tx, pair.old, pair.next)
		if err != nil {
			return nil, err
		}
		if write.old.Key != 0 {
			writes = append(writes, write)
		}
	}
	return writes, nil
}

func findPackedAliasPairs(ctx context.Context, tx *sql.Tx, keys []core.RatingKey) ([]sourceAliasPair, error) {
	args := make([]any, len(keys))
	for i, key := range keys {
		args[i] = int64(key)
	}
	// Each leg probes an existing external-ID index. Include reservations made
	// by source summaries that have no catalog_titles row yet.
	rows, err := tx.QueryContext(ctx, `WITH canon AS (
		SELECT key,type,tmdb_id,imdb,tvdb,CASE type WHEN 'movie' THEN 1 ELSE 2 END AS kind
		FROM catalog_titles WHERE key IN (`+placeholders(len(keys))+`) AND adult=0 AND manual_type='' AND `+packedCatalogTitle+`
	), matches AS (
		SELECT o.key AS old_key,c.key AS canonical_key FROM canon c JOIN catalog_titles o ON o.imdb=c.imdb AND o.type=c.type WHERE c.imdb<>''
		UNION
		SELECT o.key,c.key FROM canon c JOIN catalog_titles o ON o.tvdb=c.tvdb AND o.type=c.type WHERE c.tvdb>0
		UNION
		SELECT o.key,c.key FROM canon c JOIN catalog_titles o ON o.tmdb_id=c.tmdb_id AND o.type=c.type
		UNION
		SELECT i.key,c.key FROM canon c JOIN catalog_identity i ON i.kind=c.kind AND i.provider='@imdb' AND i.provider_id=LOWER(c.imdb) WHERE c.imdb<>''
		UNION
		SELECT i.key,c.key FROM canon c JOIN catalog_identity i ON i.kind=c.kind AND i.provider IN ('@tvdb','tvdb') AND i.provider_id=CAST(c.tvdb AS TEXT) WHERE c.tvdb>0
	)
	SELECT m.old_key,m.canonical_key FROM matches m JOIN canon c ON c.key=m.canonical_key
	WHERE m.old_key>c.kind*1000000000000000+900000000000000
	AND m.old_key<c.kind*1000000000000000+900000250000000
	AND NOT EXISTS (SELECT 1 FROM catalog_identity_alias a WHERE a.old_key=m.old_key)
	ORDER BY m.canonical_key,m.old_key`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pairs []sourceAliasPair
	for rows.Next() {
		var p sourceAliasPair
		if err := rows.Scan(&p.old, &p.next); err != nil {
			return nil, err
		}
		pairs = append(pairs, p)
	}
	return pairs, rows.Err()
}

func (c *Catalog) reconcilePackedPair(ctx context.Context, tx *sql.Tx, from, to core.RatingKey) (sourceAliasWrite, error) {
	var skip sourceAliasWrite
	if _, manual, err := lockTitleRow(ctx, tx, from, false); err != nil || manual != "" {
		return skip, err
	}
	if key, err := sourceAliasKey(ctx, tx, from); err != nil || key != from {
		return skip, err
	}
	next, err := scanTitle(tx.QueryRowContext(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key=? AND adult=0 AND manual_type='' AND `+packedCatalogTitle, to))
	if errors.Is(err, sql.ErrNoRows) {
		return skip, nil
	}
	if err != nil {
		return skip, err
	}
	old, err := scanTitle(tx.QueryRowContext(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE key=?`, from))
	if errors.Is(err, sql.ErrNoRows) {
		old = &storedTitle{t: core.Title{Key: from, Type: next.t.Type}}
	} else if err != nil {
		return skip, err
	}
	if old.t.Type != next.t.Type || !matchIdentity(old.t.IDs, next.t.IDs).compatible() {
		return skip, nil
	}
	// A stored TMDB ID disambiguates shared IMDb/TVDB IDs. Otherwise skip an
	// ambiguous match even when the competing title is outside this batch.
	if old.t.IDs.TMDB == 0 {
		var ambiguous bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM catalog_titles WHERE key<>? AND type=? AND manual_type='' AND `+packedCatalogTitle+`
			AND ((imdb<>'' AND imdb=?) OR (tvdb>0 AND tvdb=?)))`,
			to, next.t.Type, next.t.IDs.IMDB, next.t.IDs.TVDB).Scan(&ambiguous)
		if err != nil || ambiguous {
			return skip, err
		}
	}
	ranges := []core.TitleKeyRange{{First: int64(from), Last: int64(from), Delta: int64(to - from)}}
	if next.t.Type == core.TypeShow {
		oldLayout, err := storedAliasLayout(ctx, tx, from)
		if err != nil {
			return skip, err
		}
		nextLayout, err := storedAliasLayout(ctx, tx, to)
		if err != nil {
			return skip, err
		}
		ranges = appendEpisodeMatchRanges(ranges, oldLayout, nextLayout)
	}
	after, err := c.linkSourceAlias(ctx, tx, &old.t, &next.t, ranges)
	return sourceAliasWrite{old.t, next.t, after}, err
}

// Use the committed identity coordinates visible to this transaction. An
// unmatched allocated child keeps its key and follows the canonical parent.
func storedAliasLayout(ctx context.Context, tx *sql.Tx, show core.RatingKey) (EpisodeLayout, error) {
	layout := EpisodeLayout{Seasons: make(map[int]core.RatingKey)}
	rows, err := tx.QueryContext(ctx, `SELECT key,type,season,episode,tmdb_id,imdb,tvdb FROM catalog_titles
	WHERE show_key=? AND type IN ('season','episode') AND `+searchWithoutAlias("catalog_titles.key")+` ORDER BY season,episode,key`, show)
	if err != nil {
		return layout, err
	}
	defer rows.Close()
	for rows.Next() {
		var ep EpisodeCoordinate
		var typ core.MediaType
		if err := rows.Scan(&ep.Key, &typ, &ep.Season, &ep.Episode, &ep.IDs.TMDB, &ep.IDs.IMDB, &ep.IDs.TVDB); err != nil {
			return layout, err
		}
		if typ == core.TypeSeason {
			layout.Seasons[ep.Season] = ep.Key
		} else {
			layout.Episodes = append(layout.Episodes, ep)
		}
	}
	return layout, rows.Err()
}

func (c *Catalog) publishSourceAliases(ctx context.Context, writes []sourceAliasWrite, titles []core.Title) {
	for _, write := range writes {
		titles = append(titles, write.old, write.next)
	}
	c.noteSearchWrites(ctx, titles)
	for _, write := range writes {
		if write.after != nil {
			write.after()
		}
	}
}

// RepairSourceAliases resumes the migration-96 backfill. Each transaction
// advances the cursor with its alias and binding writes, so retries are safe.
// Clean stretches of the catalogue are read without a write transaction.
func (c *Catalog) RepairSourceAliases(ctx context.Context) error {
	ctx = store.WithSQLiteBackgroundWriter(ctx)
	// Keep the SQLite writer available between batches of binding moves.
	const batchSize = 100
	var cursor core.RatingKey
	if err := c.db.QueryRowContext(ctx, `SELECT last_key FROM catalog_alias_repair WHERE id=1`).Scan(&cursor); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("catalog alias repair: %w", err)
	}
	for {
		// Batches with nothing to repair, nearly all of them, are passed
		// over reading only: the cursor is written with the next repair, or
		// when the walk ends.
		clean, err := c.cleanAliasBatches(ctx, cursor, batchSize)
		if err != nil {
			return fmt.Errorf("catalog alias repair: %w", err)
		}
		var writes []sourceAliasWrite
		done := false
		var opts *sql.TxOptions
		if store.DialectOf(c.db) == store.Postgres {
			opts = &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
		}
		err = c.runWriteChunkWithOptions(ctx, opts, func(ctx context.Context, tx *sql.Tx) error {
			if err := store.LockKey(ctx, store.DialectOf(c.db), tx, "catalog-alias-repair"); err != nil {
				return err
			}
			var last core.RatingKey
			err := tx.QueryRowContext(ctx, `SELECT last_key FROM catalog_alias_repair WHERE id=1`).Scan(&last)
			if errors.Is(err, sql.ErrNoRows) {
				done = true
				return nil
			}
			if err != nil {
				return err
			}
			// Start after the batches just read clean, unless the stored
			// cursor is already past them.
			last = max(last, clean)
			rows, err := tx.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE key>? AND `+packedCatalogTitle+` ORDER BY key LIMIT ?`, last, batchSize)
			if err != nil {
				return err
			}
			var keys []core.RatingKey
			for rows.Next() {
				if err := rows.Scan(&last); err != nil {
					rows.Close()
					return err
				}
				keys = append(keys, last)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			writes, err = c.reconcilePackedWrites(ctx, tx, keys, nil)
			if err != nil {
				return err
			}
			done = len(keys) < batchSize
			if done {
				_, err = tx.ExecContext(ctx, `DELETE FROM catalog_alias_repair WHERE id=1`)
			} else {
				_, err = tx.ExecContext(ctx, `UPDATE catalog_alias_repair SET last_key=? WHERE id=1`, last)
			}
			cursor = last
			return err
		})
		if err != nil {
			return fmt.Errorf("catalog alias repair: %w", err)
		}
		if len(writes) > 0 {
			c.writeGen.Add(1)
			c.publishSourceAliases(ctx, writes, nil)
		}
		if done {
			return nil
		}
	}
}

// cleanAliasBatches walks the packed titles after from in read-only batches
// while they have no alias to repair, and returns the last key of the last
// clean batch (from when the first has work). A batch is read in its own
// short transaction so the walk never pins the WAL.
func (c *Catalog) cleanAliasBatches(ctx context.Context, from core.RatingKey, batchSize int) (core.RatingKey, error) {
	for ctx.Err() == nil {
		next, clean, err := c.cleanAliasBatch(ctx, from, batchSize)
		if err != nil || !clean {
			return from, err
		}
		if next == from {
			return from, nil // the end: the write chunk finishes the walk
		}
		from = next
	}
	return from, ctx.Err()
}

func (c *Catalog) cleanAliasBatch(ctx context.Context, from core.RatingKey, batchSize int) (core.RatingKey, bool, error) {
	tx, err := c.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return from, false, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE key>? AND `+packedCatalogTitle+` ORDER BY key LIMIT ?`, from, batchSize)
	if err != nil {
		return from, false, err
	}
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return from, false, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(keys) == 0 {
		return from, err == nil, err
	}
	for batch := range slices.Chunk(keys, 500) {
		pairs, err := findPackedAliasPairs(ctx, tx, batch)
		if err != nil || len(pairs) > 0 {
			return from, false, err
		}
	}
	if len(keys) < batchSize {
		// The last batch: leave it to the write chunk, which ends the walk.
		return from, false, nil
	}
	return keys[len(keys)-1], true, nil
}
