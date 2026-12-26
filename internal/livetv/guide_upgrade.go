package livetv

import (
	"context"
	"database/sql"
	"errors"
)

// guideUpgradePage is how many programmes one chunk of a guide migration
// reads while it holds the writer.
const guideUpgradePage = 500

// guideUpgradePageEnd returns the rowid that ends the next page of
// programmes after a rowid. more is false when the page is the last one,
// which then has no end.
//
// A migration pages the guide this way once every programme written from
// then on is recorded as it is written, by a trigger or by the guide import
// that writes it. The pages only have to reach the programmes from before,
// and such a programme keeps its rowid for as long as it exists. Nothing
// assigns a rowid, and VACUUM keeps the rowids of a table that has an index,
// which the primary key gives this one.
func guideUpgradePageEnd(ctx context.Context, tx *sql.Tx, after int64) (last int64, more bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT rowid FROM livetv_programmes WHERE rowid>? ORDER BY rowid LIMIT 1 OFFSET ?`,
		after, guideUpgradePage-1).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return after, false, nil
	}
	return last, err == nil, err
}
