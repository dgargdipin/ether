package pluginitems

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ShelfArtwork reads just the artwork and its projection fields for visible
// titles. Neither the item document nor its fields are loaded a second time.
func (s *Service) ShelfArtwork(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.KindItem, error) {
	var seqs []int64
	seen := make(map[int64]bool, len(keys))
	for _, key := range keys {
		if seq := key.PluginSeq(); seq > 0 && !seen[seq] {
			seen[seq] = true
			seqs = append(seqs, seq)
		}
	}
	items := make(map[core.RatingKey]core.KindItem, len(seqs))
	if len(seqs) == 0 {
		return items, nil
	}
	pg := store.DialectOf(s.db) == store.Postgres
	set, arg := numberSet(pg, seqs)
	query := "WITH wanted(seq) AS (" + set + `) SELECT i.seq,i.item_ref,i.level,a.role,a.url,a.width,a.height,a.blob_ref,a.revision
		FROM wanted CROSS JOIN plugin_items i ON i.seq=wanted.seq
		CROSS JOIN plugin_item_art a ON a.item_ref=i.item_ref
		ORDER BY i.seq,a.role`
	if pg {
		query = "WITH wanted(seq) AS (" + set + `) SELECT i.seq,i.item_ref,i.level,a.role,a.url,a.width,a.height,a.blob_ref,a.revision
			FROM wanted
			CROSS JOIN LATERAL (SELECT seq,item_ref,level FROM plugin_items WHERE seq=wanted.seq LIMIT 1) i
			CROSS JOIN LATERAL (SELECT role,url,width,height,blob_ref,revision FROM plugin_item_art WHERE item_ref=i.item_ref OFFSET 0) a
			ORDER BY i.seq,a.role`
	}
	rows, err := s.catalogueReader(ctx).QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		var ref, level string
		var art core.KindArtRef
		if err := rows.Scan(&seq, &ref, &level, &art.Role, &art.URL, &art.Width, &art.Height, &art.BlobRef, &art.Revision); err != nil {
			return nil, err
		}
		key := core.PluginKey(seq)
		item := items[key]
		item.Ref, item.Level = core.ItemRef(ref), level
		item.Art = append(item.Art, art)
		items[key] = item
	}
	return items, rows.Err()
}
