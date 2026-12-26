package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/store"
)

// SharedPluginGrantMemberExists returns the SQL EXISTS predicate and bind
// argument testing whether a collection-backed library grant (collectionID)
// shares the plugin member (memberAlias) or one of its ancestors (itemAlias).
func (s *Service) SharedPluginGrantMemberExists(collectionID int64, itemAlias, memberAlias string) (string, any) {
	return `EXISTS (
					WITH RECURSIVE parents(ref,parent,depth) AS (
					 SELECT ` + itemAlias + `.item_ref,` + itemAlias + `.parent_ref,0
					 UNION ALL SELECT item.item_ref,item.parent_ref,parents.depth+1
					 FROM parents JOIN plugin_items item ON item.item_ref=parents.parent
					 WHERE parents.depth<5 AND item.library_id=` + itemAlias + `.library_id
					)
					SELECT 1 FROM collections_plugin_members gm
					WHERE gm.spec_id=? AND gm.shared=1 AND gm.plugin_id=` + itemAlias + `.plugin_id AND gm.kind_key=` + itemAlias + `.kind_key
					AND (gm.token=` + memberAlias + `.token OR gm.token IN (SELECT ref FROM parents)))`, collectionID
}

// MatchSharedPluginTokens seeks each requested token in the covering scope
// index. It does not walk the collection's other members.
func (s *Service) MatchSharedPluginTokens(ctx context.Context, id int64, plugin, kind string, tokens []string) (map[string]bool, error) {
	out := make(map[string]bool)
	for chunk := range store.Chunks(tokens, 400) {
		args := []any{id, plugin, kind}
		for _, token := range chunk {
			args = append(args, token)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT token FROM collections_plugin_members
			WHERE spec_id=? AND plugin_id=? AND kind_key=? AND shared=1 AND token IN (`+store.Placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var token string
			if err := rows.Scan(&token); err != nil {
				rows.Close()
				return nil, err
			}
			out[token] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
