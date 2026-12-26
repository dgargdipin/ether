package catalog

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/partids"
	"github.com/braedonsaunders/ether/internal/store"
)

func (c *Catalog) ManualSource(ctx context.Context, key core.RatingKey) (core.ManualTitleSource, error) {
	var source core.ManualTitleSource
	err := c.db.QueryRowContext(ctx, `SELECT plugin,kind,ref FROM catalog_manual_sources WHERE key=?`, key).Scan(&source.Plugin, &source.Kind, &source.Ref)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return source, err
}

func (c *Catalog) HasManualSource(ctx context.Context, source core.ManualTitleSource) (bool, error) {
	var found int
	err := c.db.QueryRowContext(ctx, `SELECT 1 FROM catalog_manual_sources WHERE plugin=? AND kind=? AND ref=?`, source.Plugin, source.Kind, source.Ref).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// AttachManualSources binds normalized source references in one transaction.
func (c *Catalog) AttachManualSources(ctx context.Context, bindings map[core.RatingKey]core.ManualTitleSource) error {
	if len(bindings) == 0 {
		return nil
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	keys := slices.Sorted(maps.Keys(bindings))
	if store.DialectOf(c.db) == store.Postgres {
		if err := lockTitleBatchShows(ctx, tx, keys); err != nil {
			return err
		}
	}
	for _, key := range keys {
		if err := attachManualSource(ctx, tx, key, bindings[key]); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	c.CatalogueSourcesChanged()
	return nil
}

func attachManualSource(ctx context.Context, tx *sql.Tx, key core.RatingKey, source core.ManualTitleSource) error {
	res, err := tx.ExecContext(ctx, `INSERT INTO catalog_manual_sources(key,plugin,kind,ref) SELECT key,?,?,? FROM catalog_titles WHERE key=? ON CONFLICT DO NOTHING`, source.Plugin, source.Kind, source.Ref, key)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.ErrUnsupported
	}
	if err := partids.Publish(ctx, tx, key, []string{partids.AttachedReleaseID(source)}); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET attached_source=1 WHERE key=?`, key)
	return err
}
