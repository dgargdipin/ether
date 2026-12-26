package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

var pluginShelfWrite func(context.Context, *sql.Tx, Dialect, []core.RatingKey) error
var pluginShelfMark func(context.Context, *sql.Tx, Dialect, []core.RatingKey) error

func RegisterPluginShelfWrite(mark, write func(context.Context, *sql.Tx, Dialect, []core.RatingKey) error) {
	pluginShelfMark, pluginShelfWrite = mark, write
}

// MaintainPluginShelves refreshes projections of the changed title keys in
// the same transaction as their owner annotations or collection membership.
func MaintainPluginShelves(ctx context.Context, tx *sql.Tx, d Dialect, keys ...core.RatingKey) error {
	if pluginShelfWrite == nil {
		return nil
	}
	return pluginShelfWrite(ctx, tx, d, keys)
}

// StagePluginShelfChanges lets viewer lifecycle hooks collect all affected
// libraries before taking their library locks in a single ordered pass.
func StagePluginShelfChanges(ctx context.Context, tx *sql.Tx, d Dialect, keys []core.RatingKey) error {
	if pluginShelfMark == nil {
		return nil
	}
	return pluginShelfMark(ctx, tx, d, keys)
}

func LockPluginShelfViewers(ctx context.Context, tx *sql.Tx, d Dialect, viewers ...int64) error {
	if pluginShelfWrite == nil || d != Postgres {
		return nil
	}
	slices.Sort(viewers)
	for _, viewer := range slices.Compact(viewers) {
		if err := LockKey(ctx, d, tx, fmt.Sprintf("plugin-shelf-viewer:%d", viewer)); err != nil {
			return err
		}
	}
	return nil
}

var pluginCollectionImport func(context.Context, *sql.Tx, Dialect, int64, []core.RatingKey) error

func RegisterPluginCollectionImport(fn func(context.Context, *sql.Tx, Dialect, int64, []core.RatingKey) error) {
	pluginCollectionImport = fn
}

// StageImportedPluginCollection updates the provider's stored collection
// entries before the import transaction publishes its membership.
func StageImportedPluginCollection(ctx context.Context, tx *sql.Tx, d Dialect, id int64, keys []core.RatingKey) error {
	if pluginCollectionImport == nil {
		return nil
	}
	return pluginCollectionImport(ctx, tx, d, id, keys)
}
