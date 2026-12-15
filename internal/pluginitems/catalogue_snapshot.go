package pluginitems

import (
	"context"
	"database/sql"
	"math/rand/v2"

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

func readCatalogueRevision(ctx context.Context, q queryer) (catalogueRevision, error) {
	var rev catalogueRevision
	err := q.QueryRowContext(ctx, `SELECT d.revision, s.revision FROM plugin_catalogue_revision d CROSS JOIN plugin_catalogue_schema_revision s WHERE d.id = 1 AND s.id = 1`).Scan(&rev.data, &rev.schema)
	return rev, err
}

func (s *Service) catalogueRevision(ctx context.Context) (catalogueRevision, error) {
	if snapshot := s.snapshot(ctx); snapshot != nil {
		return snapshot.revision, nil
	}
	return readCatalogueRevision(ctx, s.catalogueReader(ctx))
}

func (s *Service) beginCatalogueRead(ctx context.Context) (context.Context, func(), error) {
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
	rev, err := readCatalogueRevision(ctx, tx)
	if err != nil {
		_ = tx.Rollback()
		return ctx, nil, err
	}
	return context.WithValue(ctx, catalogueSnapshotKey{}, &catalogueSnapshot{s, tx, rev}), func() { _ = tx.Rollback() }, nil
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
	return commitCatalogueChange(ctx, tx, false)
}

func commitCatalogueChange(ctx context.Context, tx *sql.Tx, schemaChanged bool) error {
	if err := advanceCatalogueRevision(ctx, tx, schemaChanged); err != nil {
		return err
	}
	return tx.Commit()
}
