package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ImportTitlesTx is the collections-owned writer for a reviewed import. It
// takes a time, not a number, so the caller cannot pick the wrong unit. The
// caller commits its migration bookkeeping in the same transaction. Imported
// lists retain stable IDs and can never replace built-ins or another viewer's.
func ImportTitlesTx(ctx context.Context, tx *sql.Tx, id, userID int64, name string, keys []core.RatingKey, at time.Time) (int64, error) {
	if userID <= 0 || name == "" {
		return 0, errors.New("invalid imported collection")
	}
	now := at.Unix() // collections_specs stamps are unix seconds
	if id == 0 {
		var err error
		if id, err = nextSpecID(ctx, tx); err != nil {
			return 0, err
		}
	} else {
		var owner int64
		var builtin bool
		if err := tx.QueryRowContext(ctx, `SELECT owner_user_id,builtin FROM collections_specs WHERE id=?`, id).Scan(&owner, &builtin); err != nil {
			return 0, err
		}
		if builtin || owner != userID {
			return 0, core.ErrUnauthorized
		}
	}
	ks := []string{}
	var memberKeys []core.RatingKey
	seen := make(map[core.RatingKey]struct{}, len(keys))
	for _, k := range keys {
		if !k.Valid() {
			return 0, errors.New("invalid collection item")
		}
		ks = append(ks, k.String())
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			memberKeys = append(memberKeys, k)
		}
	}
	sp := core.CollectionSpec{Name: name, MediaType: "mixed", Sources: []core.CollectionSource{{Kind: "titles", Keys: ks}}, Match: "all", Sort: "source", Refresh: "live", OwnerUserID: userID, BrowseInApps: true}
	raw, err := json.Marshal(sp)
	if err != nil {
		return 0, err
	}
	hash := buildHash(sp, memberKeys, nil)
	args := append([]any{id, userID, now, now, now, len(memberKeys), hash, now}, specDocumentArgs(string(raw))...)
	if _, err := tx.ExecContext(ctx, `INSERT INTO collections_specs(id,owner_user_id,created_at,updated_at,last_built_at,item_count,build_hash,changed_at,spec_json,browse_group,browse_rank,browse_type,browse_mode) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET spec_json=excluded.spec_json,browse_group=excluded.browse_group,browse_rank=excluded.browse_rank,browse_type=excluded.browse_type,browse_mode=excluded.browse_mode,updated_at=excluded.updated_at,last_built_at=excluded.last_built_at,item_count=excluded.item_count,build_hash=excluded.build_hash,changed_at=excluded.changed_at`, args...); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM collections_members WHERE spec_id=?`, id); err != nil {
		return 0, err
	}
	if len(memberKeys) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(?,?,?,1)`)
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		for i, k := range memberKeys {
			if _, err := stmt.ExecContext(ctx, id, i, int64(k)); err != nil {
				return 0, err
			}
		}
	}
	return id, nil
}
