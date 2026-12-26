package vault

import (
	"context"
	"slices"
	"strings"
)

// HealthReset forgets the health of the records a release names, for the
// owner's explicit Unblock.
type HealthReset interface {
	// ResetReleaseHealth sets every live record named by releaseID to
	// unknown health, with no health time and no scope, so the next Play
	// checks it afresh from its stored bytes. It matches aliases under any
	// indexer and the record key named by a vault- ID, and returns the keys
	// it changed. Removed, evicted and rejected records, records already
	// reset, aliases, payloads and use counts are left alone. An episode ID
	// without a stored alias names nothing, even when its pack is stored.
	ResetReleaseHealth(ctx context.Context, releaseID string) ([]Key, error)
}

// resetReleaseHealthSQL is one statement, so no check can land between
// choosing the records and resetting them.
const resetReleaseHealthSQL = `UPDATE vault_releases SET health=?,health_at=0,outcome_scope=''
	WHERE dead=0 AND (health<>? OR outcome_scope<>'' OR health_at<>0)
	AND (`

func (v *library) ResetReleaseHealth(ctx context.Context, releaseID string) ([]Key, error) {
	if releaseID == "" {
		return nil, nil
	}
	match := `key IN (SELECT key FROM vault_aliases WHERE release_id=?)`
	args := []any{HealthUnknown, HealthUnknown, releaseID}
	if key, ok := strings.CutPrefix(releaseID, "vault-"); ok {
		match += ` OR key=?`
		args = append(args, key)
	}
	rows, err := v.DB.QueryContext(ctx, resetReleaseHealthSQL+match+`) RETURNING key`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []Key
	for rows.Next() {
		var k Key
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, k := range keys {
		v.healthChanged(ctx, k, HealthUnknown)
	}
	slices.Sort(keys)
	return keys, nil
}
