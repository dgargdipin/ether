package core

import "context"

type collectionRowPresentedMoviesKey struct{}

// WithCollectionRowPresentedMovies lets a frontend include its movie
// presentations in the Movies scope of a generated row.
func WithCollectionRowPresentedMovies(ctx context.Context, keys map[RatingKey]bool) context.Context {
	return context.WithValue(ctx, collectionRowPresentedMoviesKey{}, keys)
}

func CollectionRowPresentedMovies(ctx context.Context) map[RatingKey]bool {
	keys, _ := ctx.Value(collectionRowPresentedMoviesKey{}).(map[RatingKey]bool)
	return keys
}

// RowKeyScope accepts titles in source order. A zero limit keeps all matches.
type RowKeyScope struct {
	Limit int
	Match func(context.Context, []RatingKey) (map[RatingKey]bool, error)
}

// RowKeySelection contains the ordered union and each scope's ordered matches.
// Exhausted means the walk reached the end of the source.
type RowKeySelection struct {
	Keys      []RatingKey
	Scopes    [][]RatingKey
	Exhausted bool
}

// WalkRowKeys checks membership in batches and stops once all quotas are filled.
func WalkRowKeys(ctx context.Context, keys []RatingKey, scopes []RowKeyScope) (RowKeySelection, error) {
	out := RowKeySelection{Scopes: make([][]RatingKey, len(scopes))}
	seen := make(map[RatingKey]bool)
	batch := make([]RatingKey, 0, 200)
	for start := 0; start < len(keys); start += cap(batch) {
		if err := ctx.Err(); err != nil {
			return RowKeySelection{}, err
		}
		batch = batch[:0]
		for _, key := range keys[start:min(start+cap(batch), len(keys))] {
			if !seen[key] {
				seen[key] = true
				batch = append(batch, key)
			}
		}
		if len(batch) == 0 {
			continue
		}
		matches := make([]map[RatingKey]bool, len(scopes))
		for i, scope := range scopes {
			if scope.Limit > 0 && len(out.Scopes[i]) >= scope.Limit {
				continue
			}
			found, err := scope.Match(ctx, batch)
			if err != nil {
				return RowKeySelection{}, err
			}
			matches[i] = found
		}
		for _, key := range batch {
			selected := false
			for i, scope := range scopes {
				if matches[i][key] && (scope.Limit == 0 || len(out.Scopes[i]) < scope.Limit) {
					out.Scopes[i] = append(out.Scopes[i], key)
					selected = true
				}
			}
			if selected {
				out.Keys = append(out.Keys, key)
			}
		}
		full := true
		for i, scope := range scopes {
			if scope.Limit == 0 || len(out.Scopes[i]) < scope.Limit {
				full = false
				break
			}
		}
		if full {
			out.Exhausted = start+cap(batch) >= len(keys)
			return out, nil
		}
	}
	out.Exhausted = true
	return out, nil
}

// CollectionRowScopes lets a Home placement select its library windows before
// the collection service loads title metadata. The selector receives only
// viewer-visible keys in the collection's effective order.
type CollectionRowScopes struct {
	CacheKey       string
	IncludeDefault bool
	Libraries      []LibraryID
	Select         func(context.Context, []RatingKey, int) (RowKeySelection, error)
}

type collectionRowScopesKey struct{}

func WithCollectionRowScopes(ctx context.Context, scopes CollectionRowScopes) context.Context {
	return context.WithValue(ctx, collectionRowScopesKey{}, scopes)
}

func CollectionRowScopesFrom(ctx context.Context) (CollectionRowScopes, bool) {
	scopes, ok := ctx.Value(collectionRowScopesKey{}).(CollectionRowScopes)
	return scopes, ok
}

// ScopedCollectionItems holds hydrated titles in source order and the
// selected window for each requested library, including empty windows.
type ScopedCollectionItems struct {
	Titles    []Title
	Libraries map[LibraryID][]RatingKey
}
