package partids

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/store"
)

// Source is one table whose rows name releases to publish.
type Source struct {
	// Table is read in the order of Order, its primary key.
	Table, Order string
	// Key and Release are the rating key and release ID a row r names;
	// Where keeps the rows that name one.
	Key, Release, Where string
}

// publishRows is the most source rows one chunk reads.
const publishRows = 2000

// RegisterPublishBackfill publishes the releases sources name, after the
// server listens and in chunks, as the backfill component of the migration
// parent/version. That migration's script ends with
// store.BackfillPending(component). Until a chunk reaches a release, the
// release has no stored Part, as before the migration: Plex readers number
// it as they did then, and it is published when it is next resolved.
func RegisterPublishBackfill(component, parent string, version int, sources []Source) {
	chunk := func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		var at struct {
			Source int    `json:"source"`
			Key    string `json:"key,omitempty"`
		}
		if cursor != "" {
			if err := json.Unmarshal([]byte(cursor), &at); err != nil {
				return "", false, err
			}
		}
		source := sources[at.Source]
		r, err := store.NextKeyRange(ctx, tx, source.Table, "r", source.Order, at.Key, publishRows)
		if err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO plex_release_parts(rating_key,release_id) SELECT "+source.Key+","+source.Release+
			" FROM "+source.Table+" r WHERE ("+source.Where+") AND "+r.Where+" ON CONFLICT(rating_key,release_id) DO NOTHING", r.Args...); err != nil {
			return "", false, err
		}
		at.Key = r.Next
		if r.Last {
			if at.Source++; at.Source == len(sources) {
				return "", true, nil
			}
			at.Key = ""
		}
		next, err := json.Marshal(at)
		return string(next), false, err
	}
	store.RegisterBackfill(component, parent, version, chunk, chunk)
}
