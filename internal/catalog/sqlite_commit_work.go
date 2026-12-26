package catalog

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	// The rating copies come first: they write catalog_titles, and a title
	// write can queue search keys.
	store.RegisterSQLiteCommitWork(store.SQLiteCommitWork{
		Name:    "catalogue rating copies",
		Setup:   installSQLiteRatingQueueSession,
		Tables:  []string{"catalog_titles"},
		Pending: sqliteRatingQueuePending,
		Run:     drainSQLiteRatingQueue,
		Orphans: sqliteRatingPendingAny,
		Repair:  repairSQLiteRatingQueueBatch,
	})
	store.RegisterSQLiteCommitWork(store.SQLiteCommitWork{
		Name:  "stored search index",
		Setup: installSQLiteStoredLexiconSession,
		// catalog_collections names a franchise through its triggers.
		Tables:  []string{"catalog_titles", "catalog_alt_titles", "catalog_franchises", "catalog_collections", "catalog_identity_alias"},
		Pending: sqliteSearchQueuePending,
		Run:     drainSQLiteSearchQueue,
		Orphans: sqliteSearchPendingAny,
		Repair:  repairSQLiteStoredLexiconBatch,
	})
}

// sqliteTxWork runs queued work on a transaction the caller commits: a
// repair of keys that another program or connection left queued.
type sqliteTxWork struct{ tx *sql.Tx }

func sqliteWorkArgs(args []int64) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		out[i] = arg
	}
	return out
}

func (w sqliteTxWork) Exec(ctx context.Context, query string, args ...int64) (int64, error) {
	result, err := w.tx.ExecContext(ctx, query, sqliteWorkArgs(args)...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (w sqliteTxWork) Ints(ctx context.Context, query string, dest []int64, args ...int64) (bool, error) {
	columns := make([]any, len(dest))
	for i := range dest {
		columns[i] = &dest[i]
	}
	err := w.tx.QueryRowContext(ctx, query, sqliteWorkArgs(args)...).Scan(columns...)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
