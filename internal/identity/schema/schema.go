package schema

import (
	"context"
	"database/sql"
	"strconv"

	"github.com/braedonsaunders/ether/internal/store"
)

// LegacyCreatedAt is the creation time of an account from before creation
// times were recorded: its earliest known event, or 0. It reads the
// identity links and tokens of the auth_users row it appears in.
const LegacyCreatedAt = `COALESCE((SELECT MIN(event_time) FROM (
 SELECT verified_at AS event_time FROM identity_links WHERE viewer_id=auth_users.id AND verified_at>0
 UNION ALL SELECT created_at AS event_time FROM auth_tokens WHERE user_id=auth_users.id AND created_at>0
 UNION ALL SELECT auth_users.last_seen_at AS event_time WHERE auth_users.last_seen_at>0) AS known_times),0)`

// LegacyCreatedComponent and LegacyCreatedVersion name the migration that
// stores LegacyCreatedAt on every account. Until it is applied, a reader of
// created_at derives it for an account that has none. It is a component of
// its own because its fill runs after the server listens: on PostgreSQL a
// chunked migration moves every component registered after its own out of
// the upgrade's transaction, and viewer_policy is registered after
// identity_links.
const (
	LegacyCreatedComponent = "auth_legacy_created"
	LegacyCreatedVersion   = 1
)

// legacyCreatedBatch is how many accounts one chunk of the fill reads.
const legacyCreatedBatch = 500

func init() {
	store.RegisterAfter("identity_links", "auth")
	store.Register("identity_links", 1, `
CREATE TABLE identity_links (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 viewer_id INTEGER NOT NULL REFERENCES auth_users(id) ON DELETE CASCADE,
 provider TEXT NOT NULL,
 subject TEXT NOT NULL,
 display TEXT NOT NULL DEFAULT '',
 verified_at INTEGER NOT NULL DEFAULT 0,
 password_hash TEXT NOT NULL DEFAULT '',
 UNIQUE(provider, subject)
);
CREATE INDEX identity_links_viewer ON identity_links(viewer_id);
`)
	store.Register("identity_links", 2, `CREATE INDEX identity_links_local_viewer ON identity_links(viewer_id) WHERE provider='local';`)
	// An account from before creation times were recorded takes its
	// earliest known event once, so reading a viewer never derives it. The
	// fill runs in chunks after the server listens; until it is applied,
	// readers derive the time for an account still without one, and a
	// last-seen write stores it. Nothing is registered after it.
	store.RegisterAfter(LegacyCreatedComponent, "auth", "identity_links")
	store.Register(LegacyCreatedComponent, LegacyCreatedVersion, "")
	store.RegisterSQLiteChunks(LegacyCreatedComponent, LegacyCreatedVersion, fillLegacyCreated)
	store.RegisterPostgresChunks(LegacyCreatedComponent, LegacyCreatedVersion, fillLegacyCreated)
}

// fillLegacyCreated stores LegacyCreatedAt on the next page of accounts by
// id. Its first chunk, before the server listens, installs nothing.
func fillLegacyCreated(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == "" {
		return "0", false, nil
	}
	after, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return cursor, false, err
	}
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM (SELECT id FROM auth_users WHERE id>? ORDER BY id LIMIT ?) page`,
		after, legacyCreatedBatch).Scan(&last); err != nil {
		return cursor, false, err
	}
	if !last.Valid {
		return cursor, true, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE auth_users SET created_at=`+LegacyCreatedAt+`
WHERE id>? AND id<=? AND created_at<=0`, after, last.Int64); err != nil {
		return cursor, false, err
	}
	return strconv.FormatInt(last.Int64, 10), false, nil
}
