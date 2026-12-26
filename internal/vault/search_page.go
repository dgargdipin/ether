package vault

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ReadVersionSourcePage keeps the indexed binding lookup for each distinct
// scope while reading all the page's descriptors in bounded statements.
func (v *library) ReadVersionSourcePage(ctx context.Context, requests []core.SearchRequest) (VersionSourcePage, error) {
	gen := v.searchProbeGen.Load()
	entries := make(map[vaultSearchScope][]Entry, len(requests))
	scopes := make([]vaultSearchScope, 0, len(requests))
	for _, req := range requests {
		scope := vaultSearchScopeFor(req)
		if _, seen := entries[scope]; !seen {
			entries[scope] = nil
			scopes = append(scopes, scope)
		}
	}
	for chunk := range store.Chunks(scopes, 64) {
		if err := v.readVersionSourceChunk(ctx, chunk, entries); err != nil {
			return nil, err
		}
	}
	return func(req core.SearchRequest) ([]Entry, bool) {
		// The page lives only as long as its originating request, even if a
		// detail refresh briefly borrows it. Local mutations supersede it.
		if ctx.Err() != nil || v.searchProbeGen.Load() != gen {
			return nil, false
		}
		rows, ok := entries[vaultSearchScopeFor(req)]
		return rows, ok
	}, nil
}

func (v *library) readVersionSourceChunk(ctx context.Context, scopes []vaultSearchScope, entries map[vaultSearchScope][]Entry) error {
	parts := make([]string, 0, len(scopes))
	var args []any
	for i, scope := range scopes {
		where, matchArgs := scope.predicate()
		parts = append(parts, "SELECT "+columns+", "+strconv.Itoa(i)+" AS input_index FROM vault_releases WHERE dead=0 AND kind='usenet' AND health=? AND "+where)
		args = append(args, HealthOK)
		args = append(args, matchArgs...)
	}
	rows, err := v.DB.QueryContext(ctx, strings.Join(parts, " UNION ALL ")+" ORDER BY input_index,last_used DESC,key", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		row, err := scanEntry(rows, &i)
		if err != nil {
			return err
		}
		scope := scopes[i]
		entries[scope] = append(entries[scope], row)
	}
	return rows.Err()
}
