package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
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
	if id != 0 {
		// Lock the owned target through the replacement so a concurrent delete
		// cannot make the upsert reuse a deleted ID.
		res, err := tx.ExecContext(ctx, `UPDATE collections_specs SET updated_at=? WHERE id=? AND owner_user_id=? AND builtin=0`, now, id, userID)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		if n == 0 {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM collections_specs WHERE id=?)`, id).Scan(&exists); err != nil {
				return 0, err
			}
			if exists {
				return 0, core.ErrUnauthorized
			}
			id = 0
		}
	}
	if id == 0 {
		var err error
		if id, err = nextSpecID(ctx, tx); err != nil {
			return 0, err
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
	sp := core.CollectionSpec{Name: name, MediaType: MediaMixed, ContentScope: scopeForType(MediaMixed), Sources: []core.CollectionSource{{Kind: "titles", Keys: ks}}, Match: "all", Sort: "source", Refresh: "live", OwnerUserID: userID, BrowseInApps: true}
	raw, err := json.Marshal(sp)
	if err != nil {
		return 0, err
	}
	hash := buildHash(sp, memberKeys, nil)
	args := append([]any{id, userID, now, now, now, len(memberKeys), hash, now, store.BoolInt(plainMembers(memberKeys, nil))}, specDocumentArgs(string(raw))...)
	if _, err := tx.ExecContext(ctx, `INSERT INTO collections_specs(id,owner_user_id,created_at,updated_at,last_built_at,item_count,build_hash,changed_at,members_plain,spec_json,browse_group,browse_rank,browse_type,browse_mode,card_name_folded) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET spec_json=excluded.spec_json,browse_group=excluded.browse_group,browse_rank=excluded.browse_rank,browse_type=excluded.browse_type,browse_mode=excluded.browse_mode,card_name_folded=excluded.card_name_folded,updated_at=excluded.updated_at,last_built_at=excluded.last_built_at,item_count=excluded.item_count,build_hash=excluded.build_hash,changed_at=excluded.changed_at,members_plain=excluded.members_plain`, args...); err != nil {
		return 0, err
	}
	prior, err := readPluginShelfMembers(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if err := clearMembersTx(ctx, tx, id); err != nil {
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
	d, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return 0, err
	}
	if err := store.StageImportedPluginCollection(ctx, tx, d, id, memberKeys); err != nil {
		return 0, err
	}
	changed := changedPluginShelfMembers(prior, memberKeys, nil)
	if err := store.MaintainPluginShelves(ctx, tx, d, changed...); err != nil {
		return 0, err
	}
	return id, nil
}
