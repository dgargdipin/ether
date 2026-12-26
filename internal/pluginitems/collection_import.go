package pluginitems

import (
	"context"
	"database/sql"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterPluginCollectionImport(stageImportedCollection)
}

func stageImportedCollection(ctx context.Context, tx *sql.Tx, d store.Dialect, id int64, keys []core.RatingKey) error {
	var seqs []int64
	for _, key := range keys {
		parent := key
		if k, _, part := key.PluginPart(); part {
			parent = k
		} else if k, _, chapter := key.PluginChapter(); chapter {
			parent = k
		}
		if seq := parent.PluginSeq(); seq != 0 {
			seqs = append(seqs, seq)
		}
	}
	if len(seqs) == 0 {
		var stored bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM plugin_collection_items WHERE collection_id=?)", id).Scan(&stored); err != nil || !stored {
			return err
		}
		return stageCollectionPicksTx(ctx, tx, d, id, nil)
	}
	set, binds := numberSet(d == store.Postgres, seqs)
	rows, err := tx.QueryContext(ctx, `SELECT seq,item_ref,0,'',0 FROM plugin_items WHERE seq IN (`+set+`)
		UNION ALL SELECT seq,item_ref,1,name,part_index+1 FROM plugin_item_parts WHERE seq IN (`+set+`)`, binds, binds)
	if err != nil {
		return err
	}
	byKey := make(map[core.RatingKey]core.CollectionItemPick)
	for rows.Next() {
		var seq int64
		var part int
		var pick core.CollectionItemPick
		if err := rows.Scan(&seq, &pick.Ref, &part, &pick.Title, &pick.Index); err != nil {
			rows.Close()
			return err
		}
		key := core.PluginKey(seq)
		if part != 0 {
			pick.Part = key
		}
		byKey[key] = pick
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var picks []core.CollectionItemPick
	for _, key := range keys {
		if pick, ok := byKey[key]; ok {
			picks = append(picks, pick)
			continue
		}
		parent, index, part := key.PluginPart()
		if !part {
			parent, index, part = key.PluginChapter()
		}
		if base, ok := byKey[parent]; part && ok {
			picks = append(picks, core.CollectionItemPick{Ref: base.Ref, Part: key, Index: index + 1})
		}
	}
	return stageCollectionPicksTx(ctx, tx, d, id, picks)
}
