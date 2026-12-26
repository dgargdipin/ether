package collections

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// cappedBrowseModeComponent moves collections whose only serving-time rule
// is an authored member cap into the indexed browse mode. Pages read both
// modes correctly, so the move needs no reader gate.
const cappedBrowseModeComponent = "collections_capped_browse_mode"

func init() {
	store.Register(cappedBrowseModeComponent, 1, "")
	store.RegisterAfter(cappedBrowseModeComponent, "collections")
	store.RegisterSQLiteChunks(cappedBrowseModeComponent, 1, backfillCappedBrowseMode)
	store.RegisterPostgresChunks(cappedBrowseModeComponent, 1, backfillCappedBrowseMode)
}

// witnessedCollectionSpec is a plain spec apart from its authored member
// cap. The cap keeps the first visible members in stored order, so a member
// witness still proves the collection is listed and the cap bounds its count.
func witnessedCollectionSpec(sp core.CollectionSpec) bool {
	sp.Limit = 0
	return plainCollectionSpec(sp)
}

// witnessedPersistedMembers is plainPersistedMembers for witnessed specs.
func witnessedPersistedMembers(row *specRow) bool {
	return !row.lastBuilt.IsZero() && row.buildHash != "" && witnessedCollectionSpec(row.spec)
}

func backfillCappedBrowseMode(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	const page = 256
	var after int64
	if cursor != "" {
		var err error
		if after, err = strconv.ParseInt(cursor, 10, 64); err != nil {
			return cursor, false, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,spec_json FROM collections_specs WHERE id>? AND browse_mode=2 ORDER BY id LIMIT ?`, after, page)
	if err != nil {
		return cursor, false, err
	}
	type change struct {
		id   int64
		mode int
	}
	var changes []change
	n := 0
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return cursor, false, err
		}
		n, after = n+1, id
		if mode, _ := specBrowseArgs(raw)[4].(int); mode != 2 {
			changes = append(changes, change{id, mode})
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return cursor, false, err
	}
	for _, c := range changes {
		if _, err := tx.ExecContext(ctx, `UPDATE collections_specs SET browse_mode=? WHERE id=? AND browse_mode=2`, c.mode, c.id); err != nil {
			return cursor, false, err
		}
	}
	return strconv.FormatInt(after, 10), n < page, nil
}
