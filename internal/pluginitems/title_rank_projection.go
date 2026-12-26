package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Numeric facet upgrades and collection rating keys occupy versions 61–71.
const titleRankProjectionVersion = 72

const titleRankProjectionBackfill = "pluginitems_title_rank_projection_backfill"

func init() {
	// The columns are added before the server listens and filled after it,
	// in chunks of items. Until then the title union and stored search read
	// plugin libraries through their item-by-item fallbacks.
	store.Register("pluginitems", titleRankProjectionVersion, "SELECT 1;")
	store.RegisterSQLiteApply("pluginitems", titleRankProjectionVersion, addTitleRankProjection(store.SQLite))
	store.RegisterPostgresApply("pluginitems", titleRankProjectionVersion, addTitleRankProjection(store.Postgres))
	store.RegisterBackfill(titleRankProjectionBackfill, "pluginitems", titleRankProjectionVersion,
		titleRankProjectionChunk(store.SQLite), titleRankProjectionChunk(store.Postgres))
	const index = "pluginitems_viewer_rating_index"
	store.Register(index, 1, "CREATE INDEX IF NOT EXISTS plugin_items_viewer_rating ON plugin_items(library_id, rating_level) WHERE rating_level>0;")
	store.RegisterAfterVersion(index, 1, "pluginitems", titleRankProjectionVersion)
}

// TitleProjectionReady says every stored item carries its browse projection.
func (s *Service) TitleProjectionReady(ctx context.Context) bool {
	ready, err := s.catalogueApplied(ctx, titleRankProjectionBackfill, 1)
	return err == nil && ready
}

func titleRankProjectionChunk(d store.Dialect) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		var after int64
		if cursor != "" {
			var err error
			if after, err = strconv.ParseInt(cursor, 10, 64); err != nil {
				return "", false, err
			}
		}
		last, read, err := projectTitleRankBatch(ctx, tx, d, after, store.ChunkRows(ctx, 500))
		if err != nil || !read {
			return cursor, true, err
		}
		return strconv.FormatInt(last, 10), false, nil
	}
}

func titleRankProjection(item core.KindItem) (displayLevel, ratingKind, index, disc int) {
	index, _ = extractIndexAndDisplay(item)
	rating := ItemContentRating(item.Fields)
	parsed := contentrating.Parse(rating)
	switch {
	case rating == "" || contentrating.IsNotRated(rating):
		ratingKind = 0
	case parsed.Country == "US":
		ratingKind = 1
	default:
		ratingKind = 2
	}
	return int(parsed.Level), ratingKind, index, max(1, extractDiscNumber(item))
}

func addTitleRankProjection(d store.Dialect) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		columns := []struct{ name, declaration string }{
			{"browse_display_level", "INTEGER NOT NULL DEFAULT 0"},
			{"browse_rating_kind", "INTEGER NOT NULL DEFAULT 0"},
			{"browse_item_index", "BIGINT NOT NULL DEFAULT 0"},
			{"browse_disc", "BIGINT NOT NULL DEFAULT 1"},
		}
		for _, col := range columns {
			if hasColumnTx(ctx, tx, d, "plugin_items", col.name) {
				continue
			}
			if _, err := tx.ExecContext(ctx, "ALTER TABLE plugin_items ADD COLUMN "+col.name+" "+col.declaration); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, store.BackfillPending(titleRankProjectionBackfill))
		return err
	}
}

// populateTitleRankProjection projects every item in one transaction.
func populateTitleRankProjection(ctx context.Context, tx *sql.Tx, d store.Dialect) error {
	var after int64
	for {
		last, read, err := projectTitleRankBatch(ctx, tx, d, after, 500)
		if err != nil || !read {
			return err
		}
		after = last
	}
}

// projectTitleRankBatch projects at most limit items after seq after. It
// reports the last seq read, and whether it read any.
func projectTitleRankBatch(ctx context.Context, tx *sql.Tx, d store.Dialect, after int64, limit int) (int64, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq, idx, fields, hints, browse_display_level, browse_rating_kind, browse_item_index, browse_disc
		FROM plugin_items WHERE seq>? ORDER BY seq LIMIT ?`, after, limit)
	if err != nil {
		return 0, false, err
	}
	type row struct {
		seq                      int64
		disc, level, kind, index int
	}
	var batch []row
	read := 0
	for rows.Next() {
		read++
		var old row
		var item core.KindItem
		var fields, hints string
		if err := rows.Scan(&old.seq, &item.Index, &fields, &hints, &old.level, &old.kind, &old.index, &old.disc); err != nil {
			rows.Close()
			return 0, false, err
		}
		_ = json.Unmarshal([]byte(fields), &item.Fields)
		item.Hints = json.RawMessage(hints)
		next := row{seq: old.seq}
		next.level, next.kind, next.index, next.disc = titleRankProjection(item)
		if next != old {
			batch = append(batch, next)
		}
		after = old.seq
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, false, err
	}
	if d == store.Postgres && len(batch) != 0 {
		var query strings.Builder
		query.WriteString(`UPDATE plugin_items AS p
SET browse_display_level=v.level,browse_rating_kind=v.kind,browse_item_index=v.idx,browse_disc=v.disc
FROM (VALUES `)
		args := make([]any, 0, 5*len(batch))
		for _, r := range batch {
			if len(args) != 0 {
				query.WriteByte(',')
			}
			query.WriteString("(CAST(? AS BIGINT),CAST(? AS INTEGER),CAST(? AS INTEGER),CAST(? AS BIGINT),CAST(? AS BIGINT))")
			args = append(args, r.seq, r.level, r.kind, r.index, r.disc)
		}
		query.WriteString(") AS v(seq,level,kind,idx,disc) WHERE p.seq=v.seq")
		if _, err := tx.ExecContext(ctx, query.String(), args...); err != nil {
			return 0, false, err
		}
	} else {
		for _, r := range batch {
			if _, err := tx.ExecContext(ctx, "UPDATE plugin_items SET browse_display_level=?,browse_rating_kind=?,browse_item_index=?,browse_disc=? WHERE seq=?", r.level, r.kind, r.index, r.disc, r.seq); err != nil {
				return 0, false, err
			}
		}
	}
	return after, read > 0, nil
}
