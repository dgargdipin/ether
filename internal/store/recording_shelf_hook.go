package store

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
)

var recordingShelfWrite func(context.Context, *sql.Tx, Dialect, int64, map[int64][]core.RatingKey) error

// RegisterRecordingShelfWrite lets the plugin catalogue maintain derived
// shelf membership inside the transaction that owns recording preferences.
func RegisterRecordingShelfWrite(fn func(context.Context, *sql.Tx, Dialect, int64, map[int64][]core.RatingKey) error) {
	recordingShelfWrite = fn
}

func MaintainRecordingShelves(ctx context.Context, tx *sql.Tx, dialect Dialect, viewer, library int64, changed []core.RatingKey) error {
	return MaintainRecordingShelfLibraries(ctx, tx, dialect, viewer, map[int64][]core.RatingKey{library: changed})
}

// MaintainRecordingShelfLibraries updates all affected libraries in the
// preference transaction using a single consistent lock order.
func MaintainRecordingShelfLibraries(ctx context.Context, tx *sql.Tx, dialect Dialect, viewer int64, changed map[int64][]core.RatingKey) error {
	if recordingShelfWrite == nil || len(changed) == 0 {
		return nil
	}
	return recordingShelfWrite(ctx, tx, dialect, viewer, changed)
}
