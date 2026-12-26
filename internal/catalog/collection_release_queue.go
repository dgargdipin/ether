package catalog

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/store"
)

// On SQLite the collection release triggers only queue the collections a
// write changed (collections_release_spec_pending). Their projections are
// refreshed once each, for the whole write, just before it commits
// (store.SQLiteCommitWork), so no other connection reads a member write
// without its projection.

// sqliteCollectionReleaseSession gives a connection its own copy of the
// collections its writes queue, as sqliteRatingQueueSession does.
const sqliteCollectionReleaseSession = `
CREATE TEMP TABLE IF NOT EXISTS collections_release_spec_queued (spec_id INTEGER PRIMARY KEY);
CREATE TEMP TRIGGER IF NOT EXISTS collections_release_spec_pending_insert AFTER INSERT ON main.collections_release_spec_pending BEGIN
 INSERT INTO collections_release_spec_queued(spec_id) VALUES(NEW.spec_id) ON CONFLICT DO NOTHING;
END;
CREATE TEMP TRIGGER IF NOT EXISTS collections_release_spec_pending_update AFTER UPDATE ON main.collections_release_spec_pending BEGIN
 INSERT INTO collections_release_spec_queued(spec_id) VALUES(NEW.spec_id) ON CONFLICT DO NOTHING;
END;
`

const (
	sqliteCollectionReleaseInstalled = `SELECT EXISTS(
 SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='collections_release_spec_pending')`
	sqliteCollectionReleasePending    = `SELECT EXISTS(SELECT 1 FROM temp.collections_release_spec_queued)`
	sqliteCollectionReleasePendingAny = `SELECT EXISTS(SELECT 1 FROM main.collections_release_spec_pending)`

	sqliteCollectionReleaseQueued     = `SELECT spec_id FROM temp.collections_release_spec_queued`
	sqliteCollectionReleaseQueuedDone = `DELETE FROM main.collections_release_spec_pending WHERE spec_id IN (` + sqliteCollectionReleaseQueued + `)`
	sqliteCollectionReleaseSelfDone   = `DELETE FROM temp.collections_release_spec_queued`

	// A repair takes collections that a connection without the session
	// left queued, a bounded batch at a time.
	sqliteCollectionReleaseLeftover     = `SELECT spec_id FROM main.collections_release_spec_pending ORDER BY spec_id LIMIT 256`
	sqliteCollectionReleaseLeftoverDone = `DELETE FROM main.collections_release_spec_pending WHERE spec_id IN (` + sqliteCollectionReleaseLeftover + `)`
)

// collectionReleaseScope is how far the scope projection
// (collection_scope_counts.go) is installed: not at all, without the aired
// column, or with it.
type collectionReleaseScope int

const (
	collectionReleaseScopeNone collectionReleaseScope = iota
	collectionReleaseScopePlain
	collectionReleaseScopeAired
)

// sqliteCollectionReleaseScopeProbe reads the installed scope in one row.
const sqliteCollectionReleaseScopeProbe = `SELECT
 EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='collections_scope_projection'),
 EXISTS(SELECT 1 FROM pragma_table_info('collections_scope_projection','main') WHERE name='aired_show_at')`

// collectionReleaseSpecRefreshes are the statements that recompute the
// projections of the collections predicate selects, once per collection:
// the release rows, then the scope rows read from them.
func collectionReleaseSpecRefreshes(predicate string, scope collectionReleaseScope) []string {
	out := []string{collectionReleaseRefresh(predicate)}
	if scope != collectionReleaseScopeNone {
		out = append(out, collectionScopeRefresh(predicate, scope == collectionReleaseScopeAired))
	}
	return out
}

var (
	sqliteCollectionReleaseRefreshQueued   [3][]string
	sqliteCollectionReleaseRefreshLeftover [3][]string
)

func init() {
	for scope := collectionReleaseScopeNone; scope <= collectionReleaseScopeAired; scope++ {
		sqliteCollectionReleaseRefreshQueued[scope] = collectionReleaseSpecRefreshes("id IN ("+sqliteCollectionReleaseQueued+")", scope)
		sqliteCollectionReleaseRefreshLeftover[scope] = collectionReleaseSpecRefreshes("id IN ("+sqliteCollectionReleaseLeftover+")", scope)
	}
}

func registerSQLiteCollectionReleaseQueue() {
	store.RegisterSQLiteCommitWork(store.SQLiteCommitWork{
		Name:    "collection release projection",
		Setup:   installSQLiteCollectionReleaseSession,
		Tables:  []string{"collections_members", "catalog_titles", "catalog_home_release"},
		Pending: sqliteCollectionReleasePending,
		Run:     drainSQLiteCollectionReleaseQueue,
		Orphans: sqliteCollectionReleasePendingAny,
		Repair:  repairSQLiteCollectionReleaseBatch,
	})
}

func installSQLiteCollectionReleaseSession(ctx context.Context, session store.SQLiteSession) (bool, error) {
	ready, err := session.QueryBoolContext(ctx, sqliteCollectionReleaseInstalled)
	if err != nil || !ready {
		return ready, err
	}
	err = session.ExecContext(ctx, sqliteCollectionReleaseSession)
	return err == nil, err
}

// drainSQLiteCollectionReleaseQueue refreshes each collection this
// connection's write queued once, and takes them off both queues. The
// refresh writes only the projection, which queues nothing.
func drainSQLiteCollectionReleaseQueue(ctx context.Context, conn store.SQLiteWorkConn) error {
	var installed [2]int64
	if _, err := conn.Ints(ctx, sqliteCollectionReleaseScopeProbe, installed[:]); err != nil {
		return err
	}
	scope := collectionReleaseScopeNone
	if installed[0] != 0 {
		scope = collectionReleaseScopePlain + collectionReleaseScope(installed[1])
	}
	for _, statement := range append(append([]string(nil), sqliteCollectionReleaseRefreshQueued[scope]...),
		sqliteCollectionReleaseQueuedDone, sqliteCollectionReleaseSelfDone) {
		if _, err := conn.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// repairSQLiteCollectionReleaseBatch refreshes collections that another
// program, or a connection opened before the queue existed, left queued.
func repairSQLiteCollectionReleaseBatch(ctx context.Context, tx *sql.Tx) (bool, error) {
	var installed [2]bool
	if err := tx.QueryRowContext(ctx, sqliteCollectionReleaseScopeProbe).Scan(&installed[0], &installed[1]); err != nil {
		return false, err
	}
	scope := collectionReleaseScopeNone
	switch {
	case installed[1]:
		scope = collectionReleaseScopeAired
	case installed[0]:
		scope = collectionReleaseScopePlain
	}
	for _, statement := range append(append([]string(nil), sqliteCollectionReleaseRefreshLeftover[scope]...), sqliteCollectionReleaseLeftoverDone) {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return false, err
		}
	}
	var pending bool
	err := tx.QueryRowContext(ctx, sqliteCollectionReleasePendingAny).Scan(&pending)
	return !pending, err
}
