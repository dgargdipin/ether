package safety

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A shelf can hold a title from before it got a genre or keyword the viewer's
// parental controls block. The stored facts decide.
func TestBlockedGenresAndKeywordsAreJudgedAsStored(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS catalog_genres (key BIGINT NOT NULL, genre TEXT NOT NULL, PRIMARY KEY(key, genre))`,
		`CREATE TABLE IF NOT EXISTS catalog_keywords (key BIGINT NOT NULL, keyword TEXT NOT NULL, PRIMARY KEY(key, keyword))`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, 7, Policy{BlockedGenres: []string{"Horror"}, BlockedKeywords: []string{"Gore"}}); err != nil {
		t.Fatal(err)
	}
	child, other := &core.User{ID: 7}, &core.User{ID: 8}
	titles := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Genres: []string{"Comedy"}},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Genres: []string{"Comedy"}},
		{Key: core.MovieKey(3), Type: core.TypeMovie},
		{Key: core.EpisodeKey(4, 1, 1), ShowKey: core.ShowKey(4), Type: core.TypeEpisode},
	}
	allowed := func(u *core.User) (out [4]bool) {
		prepared := s.PrepareTitlePolicy(ctx, u, titles)
		if s.PrepareTitlePolicy(prepared, u, titles) != prepared {
			t.Error("the same titles were read twice")
		}
		for i := range titles {
			out[i] = s.PolicyAllowedContext(prepared, u, &titles[i])
		}
		return out
	}
	if got := allowed(child); got != [4]bool{true, true, true, true} {
		t.Fatalf("before the change: %v", got)
	}
	for _, change := range []struct {
		query string
		key   core.RatingKey
	}{
		{`INSERT INTO catalog_genres(key,genre) VALUES(?, ' horror')`, core.MovieKey(1)},
		{`INSERT INTO catalog_keywords(key,keyword) VALUES(?, 'gore')`, core.MovieKey(3)},
		{`INSERT INTO catalog_genres(key,genre) VALUES(?, 'Horror')`, core.ShowKey(4)},
	} {
		if _, err := db.ExecContext(ctx, change.query, int64(change.key)); err != nil {
			t.Fatal(err)
		}
	}
	if got := allowed(child); got != [4]bool{false, true, false, false} {
		t.Errorf("a viewer with blocked genres and keywords sees %v", got)
	}
	if got := allowed(other); got != [4]bool{true, true, true, true} {
		t.Errorf("a viewer without them sees %v", got)
	}
}
