package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestMatchLibraryPeopleUsesIndexedMembership(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE IF NOT EXISTS collections_members (
		spec_id INTEGER NOT NULL, pos INTEGER NOT NULL, key INTEGER NOT NULL,
		shared INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(spec_id, pos))`)
	in, out, show := core.MovieKey(101), core.MovieKey(102), core.ShowKey(103)
	for _, row := range []struct {
		key       core.RatingKey
		mediaType core.MediaType
		id        int64
		name      string
	}{
		{in, core.TypeMovie, 11, "Inside Person"},
		{out, core.TypeMovie, 12, "Outside Person"},
		{show, core.TypeShow, 13, "Series Person"},
	} {
		exec(`INSERT INTO catalog_titles(key,tmdb_id,type,title,sort_title,browsable,released_ts) VALUES (?,?,?,'Title','title',1,1)`, row.key, row.key.TMDB(), row.mediaType)
		exec(`INSERT INTO catalog_credits(key,person_tmdb,name) VALUES (?,?,?)`, row.key, row.id, row.name)
	}
	exec(`INSERT INTO collections_members(spec_id,pos,key) VALUES (42,0,?)`, in)
	for _, tc := range []struct {
		name   string
		filter core.Filter
		terms  []string
		want   []int64
	}{
		{"catalogue", core.Filter{Type: core.TypeMovie}, nil, []int64{11, 12}},
		{"fixed", core.Filter{Type: core.TypeMovie, CollectionMembers: 42}, nil, []int64{11}},
		{"fixed-name", core.Filter{Type: core.TypeMovie, CollectionMembers: 42}, []string{"inside"}, []int64{11}},
		{"fixed-outside-name", core.Filter{Type: core.TypeMovie, CollectionMembers: 42}, []string{"outside"}, nil},
		{"fixed-empty", core.Filter{Type: core.TypeMovie, CollectionMembers: 43}, nil, nil},
		{"catalogue-outside-type", core.Filter{Type: core.TypeMovie}, []string{"series"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := c.MatchLibraryPeople(ctx, tc.filter, tc.terms, 20)
			if err != nil || len(got) != len(tc.want) {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want)
			}
			for i, want := range tc.want {
				if got[i].PersonID != want {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}
