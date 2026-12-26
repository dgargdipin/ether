package vault

import (
	"context"
	"database/sql"
)

// RejectedForget forgets the vault's rejected verdict on content, for the
// owner's explicit Unblock.
type RejectedForget interface {
	// ForgetRejected removes every rejected record an alias with release id
	// releaseID names (under any indexer), with all of that record's
	// aliases, and returns what it removed. The record is keyed by the
	// upload's article ids, so the verdict goes for every release of that
	// content: the same upload listed by another indexer, reached through a
	// pack or a shared link. Live, removed and quota-evicted records, and
	// every other alias, are left alone.
	ForgetRejected(ctx context.Context, releaseID string) ([]ForgottenRecord, error)
}

// ForgottenRecord is a rejected record ForgetRejected removed, with the
// aliases that named it.
type ForgottenRecord struct {
	Key     Key
	Aliases []Alias
}

func (v *library) ForgetRejected(ctx context.Context, releaseID string) ([]ForgottenRecord, error) {
	if releaseID == "" {
		return nil, nil
	}
	var out []ForgottenRecord
	err := v.write(ctx, func(tx *sql.Tx) error {
		out = nil
		keys, err := forgetKeys(ctx, tx, releaseID)
		if err != nil {
			return err
		}
		for _, k := range keys {
			f := ForgottenRecord{Key: k}
			rows, err := tx.QueryContext(ctx, `SELECT indexer_id,release_id FROM vault_aliases WHERE key=? ORDER BY indexer_id,release_id`, k)
			if err != nil {
				return err
			}
			for rows.Next() {
				var a Alias
				if err = rows.Scan(&a.Indexer, &a.ID); err != nil {
					rows.Close()
					return err
				}
				f.Aliases = append(f.Aliases, a)
			}
			rows.Close()
			if err = rows.Err(); err != nil {
				return err
			}
			// As the rejected bound removes a record: its aliases, then the
			// row. Its frame is left to compaction, its search entry to the
			// deletion triggers; the download ledger is not the vault's.
			if _, err = tx.ExecContext(ctx, `DELETE FROM vault_aliases WHERE key=?`, k); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM vault_releases WHERE key=? AND `+rejectedRowsWhere, k); err != nil {
				return err
			}
			out = append(out, f)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) > 0 {
		v.DropCache()
	}
	return out, nil
}

// forgetKeys lists, inside the write, the rejected records an alias with
// release id releaseID names.
func forgetKeys(ctx context.Context, tx *sql.Tx, releaseID string) ([]Key, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT a.key FROM vault_aliases a JOIN vault_releases r ON r.key=a.key
		WHERE a.release_id=? AND r.`+rejectedRowsWhere+` ORDER BY a.key`, releaseID)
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
	return keys, rows.Err()
}
