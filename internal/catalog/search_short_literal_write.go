package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
)

const shortLiteralBatch = 256

type shortLiteralIndex struct {
	kind                     int
	source, id, fields       string
	pending, pendingKey, fts string
}

var shortLiteralTitle = shortLiteralIndex{
	kind: 0, source: "catalog_titles", id: "key", fields: "title,original_title",
	pending: "catalog_title_short_pending", pendingKey: "id", fts: "catalog_title_short_fts",
}

var shortLiteralAlt = shortLiteralIndex{
	kind: 1, source: "catalog_alt_titles", id: "rowid", fields: "title",
	pending: "catalog_alt_short_pending", pendingKey: "key", fts: "catalog_alt_short_fts",
}

func (index shortLiteralIndex) pendingSelect() string {
	return "SELECT p.id," + index.fields + " FROM " + index.pending +
		" p LEFT JOIN " + index.source + " t ON t." + index.id + "=p.id"
}

// indexKeys drains only the pending rows for the titles this transaction
// wrote. The trigger and the replacement FTS entry commit together.
func (index shortLiteralIndex) indexKeys(ctx context.Context, tx *sql.Tx, keys ...any) error {
	if len(keys) == 0 {
		return nil
	}
	_, _, err := index.writeRows(ctx, tx, true, index.pendingSelect()+
		" WHERE p."+index.pendingKey+" IN ("+placeholders(len(keys))+") ORDER BY p.id", keys...)
	return err
}

// writeRows writes FTS documents and can consume invalidations, including
// tombstones whose FTS entries the source trigger already removed. Read and
// write in the same transaction so a concurrent raw write cannot lose invalidation.
func (index shortLiteralIndex) writeRows(ctx context.Context, tx *sql.Tx, drainPending bool, query string, args ...any) (int, int64, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var ids, values []any
	var lastID int64
	columns := 2
	if index.kind == shortLiteralTitle.kind {
		columns = 3
	}
	for rows.Next() {
		var title, original sql.NullString
		dest := []any{&lastID, &title}
		if columns == 3 {
			dest = append(dest, &original)
		}
		if err := rows.Scan(dest...); err != nil {
			return 0, 0, err
		}
		ids = append(ids, lastID)
		if title.Valid {
			values = append(values, lastID, literalSearchKey(title.String))
			if columns == 3 {
				values = append(values, literalSearchKey(original.String))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, 0, err
	}
	for start := 0; start < len(values); start += shortLiteralBatch * columns {
		part := values[start:min(start+shortLiteralBatch*columns, len(values))]
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO "+index.fts+
			"(rowid,"+index.fields+") VALUES "+valueRows(len(part)/columns, columns), part...); err != nil {
			return 0, 0, err
		}
	}
	if drainPending {
		for start := 0; start < len(ids); start += shortLiteralBatch {
			part := ids[start:min(start+shortLiteralBatch, len(ids))]
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+index.pending+
				" WHERE id IN ("+placeholders(len(part))+")", part...); err != nil {
				return 0, 0, err
			}
		}
	}
	return len(ids), lastID, nil
}

func (index shortLiteralIndex) writePage(ctx context.Context, tx *sql.Tx, nextID int64, drainPending bool) (int, int64, error) {
	// Limit source rows before checking the FTS index, including rows
	// indexed during the old bootstrap.
	columns := "page.id"
	for _, column := range strings.Split(index.fields, ",") {
		columns += ",CASE WHEN f.rowid IS NULL THEN page." + column + " END"
	}
	query := "WITH page AS MATERIALIZED (SELECT " + index.id + " AS id," + index.fields + " FROM " + index.source +
		" WHERE " + index.id + ">=? ORDER BY " + index.id + " LIMIT ?) " +
		"SELECT " + columns + " FROM page LEFT JOIN " + index.fts + " f ON f.rowid=page.id ORDER BY page.id"
	return index.writeRows(ctx, tx, drainPending, query, nextID, shortLiteralBatch)
}

// Each transaction advances the source key cursor or consumes a keyed
// page of invalidations. Reading existing documents keeps resume idempotent.
func migrateShortLiteralPage(ctx context.Context, tx *sql.Tx) (string, bool, error) {
	for _, index := range []shortLiteralIndex{shortLiteralTitle, shortLiteralAlt} {
		var nextID sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT (SELECT next_id FROM catalog_short_bootstrap WHERE kind=?)", index.kind).Scan(&nextID); err != nil {
			return "", false, err
		}
		if nextID.Valid {
			n, last, err := index.writePage(ctx, tx, nextID.Int64, true)
			if err != nil {
				return "", false, err
			}
			if n < shortLiteralBatch || last == math.MaxInt64 {
				_, err = tx.ExecContext(ctx, "DELETE FROM catalog_short_bootstrap WHERE kind=?", index.kind)
			} else {
				_, err = tx.ExecContext(ctx, "UPDATE catalog_short_bootstrap SET next_id=? WHERE kind=?", last+1, index.kind)
			}
			return fmt.Sprintf("index:%d:%d", index.kind, nextID.Int64), false, err
		}
		n, last, err := index.writeRows(ctx, tx, true, index.pendingSelect()+" ORDER BY p.id LIMIT ?", shortLiteralBatch)
		if err != nil || n > 0 {
			return fmt.Sprintf("pending:%d:%d", index.kind, last), false, err
		}
	}
	return "", true, nil
}

func restoreShortLiteralIndex(ctx context.Context, tx *sql.Tx) error {
	for _, index := range []shortLiteralIndex{shortLiteralTitle, shortLiteralAlt} {
		for nextID := int64(math.MinInt64); ; {
			n, last, err := index.writePage(ctx, tx, nextID, false)
			if err != nil {
				return err
			}
			if n < shortLiteralBatch || last == math.MaxInt64 {
				break
			}
			nextID = last + 1
		}
	}
	return nil
}
