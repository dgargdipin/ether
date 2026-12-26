package pluginitems

import (
	"context"
	"database/sql"
	"math/rand/v2"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("pluginitems", 57, `
CREATE TABLE IF NOT EXISTS plugin_catalogue_schema_revision (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	revision BIGINT NOT NULL
);
INSERT INTO plugin_catalogue_schema_revision (id, revision) VALUES (1, 0) ON CONFLICT(id) DO NOTHING;
`)
	store.RegisterLocalTable("plugin_catalogue_schema_revision")
}

// Data identifies committed item, index and declaration changes. Schema
// changes only when a kind declaration or registration changes.
type catalogueRevision struct {
	data, schema uint64
}

type catalogueSnapshot struct {
	service  *Service
	tx       *sql.Tx
	revision catalogueRevision
	applied  sync.Map // migrationReceipt -> bool, valid for this read transaction only
}

type migrationReceipt struct {
	component string
	version   int
}

// A snapshot can hold the only SQLite connection. Read migration receipts
// through that transaction so a projection and its readiness always agree.
// Both positive and negative results are stable for the life of this snapshot.
func (s *Service) catalogueApplied(ctx context.Context, component string, version int) (bool, error) {
	snapshot := s.snapshot(ctx)
	if snapshot == nil {
		return store.Applied(ctx, s.db, component, version)
	}
	key := migrationReceipt{component, version}
	if ready, ok := snapshot.applied.Load(key); ok {
		return ready.(bool), nil
	}
	var ready bool
	err := snapshot.tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`, component, version).Scan(&ready)
	if err != nil {
		return false, err
	}
	snapshot.applied.Store(key, ready)
	return ready, nil
}

type catalogueSnapshotKey struct{}

func (s *Service) snapshot(ctx context.Context) *catalogueSnapshot {
	snapshot, _ := ctx.Value(catalogueSnapshotKey{}).(*catalogueSnapshot)
	if snapshot != nil && snapshot.service == s {
		return snapshot
	}
	return nil
}

func (s *Service) catalogueReader(ctx context.Context) queryer {
	if snapshot := s.snapshot(ctx); snapshot != nil {
		return snapshot.tx
	}
	return store.CatalogueReader(ctx, s.db)
}

const catalogueRevisionRows = ` FROM plugin_catalogue_revision d CROSS JOIN plugin_catalogue_schema_revision s WHERE d.id = 1 AND s.id = 1`

func readCatalogueRevision(ctx context.Context, q queryer) (catalogueRevision, error) {
	var rev catalogueRevision
	err := q.QueryRowContext(ctx, `SELECT d.revision, s.revision`+catalogueRevisionRows).Scan(&rev.data, &rev.schema)
	return rev, err
}

func (s *Service) catalogueRevision(ctx context.Context) (catalogueRevision, error) {
	if snapshot := s.snapshot(ctx); snapshot != nil {
		return snapshot.revision, nil
	}
	return readCatalogueRevision(ctx, s.catalogueReader(ctx))
}

func (s *Service) beginCatalogueRead(ctx context.Context) (context.Context, func(), error) {
	return s.beginCatalogueReadWithGenreReceipt(ctx, false)
}

func (s *Service) beginCatalogueReadWithGenreReceipt(ctx context.Context, includeGenreReceipt bool) (context.Context, func(), error) {
	if s.snapshot(ctx) != nil {
		return ctx, func() {}, nil
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if store.DialectOf(s.db) == store.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := store.CatalogueReader(ctx, s.db).BeginTx(ctx, opts)
	if err != nil {
		return ctx, nil, err
	}
	snapshot := &catalogueSnapshot{service: s, tx: tx}
	if includeGenreReceipt {
		// A shelf batch checks the genre projection when building its
		// visibility predicates. Read the receipt with the revision.
		var ready bool
		err = tx.QueryRowContext(ctx, `SELECT d.revision, s.revision,
			EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`+catalogueRevisionRows,
			titleGenreBackfill, 1).Scan(&snapshot.revision.data, &snapshot.revision.schema, &ready)
		if err == nil {
			snapshot.applied.Store(migrationReceipt{titleGenreBackfill, 1}, ready)
		}
	} else {
		snapshot.revision, err = readCatalogueRevision(ctx, tx)
	}
	if err != nil {
		_ = tx.Rollback()
		return ctx, nil, err
	}
	return context.WithValue(ctx, catalogueSnapshotKey{}, snapshot), func() { _ = tx.Rollback() }, nil
}

// CommittedCatalogueRevision supplies the committed data identity for external
// page caches. Reads made within a page use the same identity as its queries.
func (s *Service) CommittedCatalogueRevision(ctx context.Context) (uint64, bool) {
	rev, err := s.catalogueRevision(ctx)
	return rev.data, err == nil
}

func advanceCatalogueRevision(ctx context.Context, tx *sql.Tx, schemaChanged bool) error {
	// Fresh identities prevent cache reuse after restoring an earlier image.
	rev := rand.Int64()
	const upsertData = `INSERT INTO plugin_catalogue_revision (id, revision) VALUES (1, ?)
ON CONFLICT(id) DO UPDATE SET revision = excluded.revision`
	if _, err := tx.ExecContext(ctx, upsertData, rev); err != nil {
		return err
	}
	if schemaChanged {
		_, err := tx.ExecContext(ctx, `INSERT INTO plugin_catalogue_schema_revision (id, revision) VALUES (1, ?)
ON CONFLICT(id) DO UPDATE SET revision = excluded.revision`, rev)
		return err
	}
	return nil
}

func (s *Service) commitCatalogueWrite(ctx context.Context, tx *sql.Tx) error {
	deferred, err := commitCatalogueMarks(ctx, tx, store.DialectOf(s.db), false)
	if err != nil {
		return err
	}
	// A write that marked more items than one transaction should carry
	// leaves them to online work.
	s.submitShelfWork(deferred...)
	return nil
}

func commitCatalogueChange(ctx context.Context, tx *sql.Tx, d store.Dialect, schemaChanged bool) error {
	_, err := commitCatalogueMarks(ctx, tx, d, schemaChanged)
	return err
}

// commitCatalogueMarks brings the shelf index up to date with the items the
// transaction changed, publishes the new revision and commits. It returns
// the libraries whose marks it left for online work.
func commitCatalogueMarks(ctx context.Context, tx *sql.Tx, d store.Dialect, schemaChanged bool) ([]core.LibraryID, error) {
	deferred, err := maintainShelfMarks(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	if err := advanceCatalogueRevision(ctx, tx, schemaChanged); err != nil {
		return nil, err
	}
	return deferred, tx.Commit()
}
