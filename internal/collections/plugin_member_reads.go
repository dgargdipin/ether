package collections

import (
	"context"

	"github.com/braedonsaunders/ether/internal/store"
)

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
