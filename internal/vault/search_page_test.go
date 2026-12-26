package vault

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestVersionSourcePageMatchesScalarSearch(t *testing.T) {
	v, db := openRejectedTest(t)
	ctx := t.Context()
	show := core.ShowKey(101)
	episode := core.SearchRequest{Type: core.TypeEpisode, Title: "Shared Name", ArrTitleKey: show,
		IDs: core.IDs{TMDB: 101}, Year: 2020, Season: 1, Episode: 2}
	movie := core.SearchRequest{Type: core.TypeMovie, Title: "Shared Name", ArrTitleKey: core.MovieKey(101),
		IDs: core.IDs{TMDB: 101}, Year: 2020}
	for _, row := range []struct {
		key        Key
		kind       Kind
		typ        core.MediaType
		binding    core.RatingKey
		tmdb       int64
		season, ep int
		lastUsed   int
		health     Health
		dead       int
	}{
		{"exact", KindUsenet, core.TypeShow, show, 101, 1, 2, 5, HealthOK, 0},
		{"member", KindUsenet, core.TypeShow, show, 101, 1, 0, 5, HealthOK, 0},
		{"alias", KindUsenet, "", 0, 0, 1, 1, 7, HealthOK, 0},
		{"wrong-show", KindUsenet, core.TypeShow, core.ShowKey(102), 101, 1, 2, 8, HealthOK, 0},
		{"wrong-id", KindUsenet, core.TypeShow, 0, 102, 1, 2, 8, HealthOK, 0},
		{"other-episode", KindUsenet, core.TypeShow, show, 101, 1, 3, 8, HealthOK, 0},
		{"unknown", KindUsenet, core.TypeShow, show, 101, 1, 2, 8, HealthUnknown, 0},
		{"dead", KindUsenet, core.TypeShow, show, 101, 1, 2, 8, HealthOK, 1},
		{"torrent", KindTorrent, core.TypeShow, show, 101, 1, 2, 8, HealthOK, 0},
		{pluginNZBKeyPrefix + "hidden", KindUsenet, core.TypeShow, show, 101, 1, 2, 8, HealthOK, 0},
		{"movie", KindUsenet, core.TypeMovie, movie.ArrTitleKey, 101, 0, 0, 4, HealthOK, 0},
	} {
		_, err := db.ExecContext(ctx, `INSERT INTO vault_releases
			(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info,catalog_key,title_type,health,dead)
			VALUES (?,?,'Shared Name','shared name',?,2020,?,?,1,1,'',0,0,0,'[]','test',1,?,0,'','{}',?,?,?,?)`,
			row.key, row.kind, row.tmdb, row.season, row.ep, row.lastUsed, row.binding, row.typ, row.health, row.dead)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO vault_members(key,member,season,episode,size) VALUES ('member',0,1,2,1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO vault_member_episodes(key,member,season,episode) VALUES ('alias',0,1,2)"); err != nil {
		t.Fatal(err)
	}

	requests := []core.SearchRequest{episode, movie, episode}
	for i := range 64 {
		requests = append(requests, core.SearchRequest{ArrTitleKey: core.MovieKey(int64(1000 + i))})
	}
	want := [][]Key{{"alias", "exact", "member"}, {"movie"}, {"alias", "exact", "member"}}
	pageCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pageCtx, stats := store.WithQueryStats(pageCtx)
	lookup, err := v.ReadVersionSourcePage(pageCtx, requests)
	if err != nil {
		t.Fatal(err)
	}
	for i, req := range requests {
		entries, covered := lookup(req)
		scalar, err := v.Search(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		scalar = slices.DeleteFunc(scalar, func(e Entry) bool { return e.Kind != KindUsenet || e.Health != HealthOK })
		if !covered || !slices.EqualFunc(entries, scalar, func(a, b Entry) bool { return reflect.DeepEqual(a, b) }) {
			t.Fatalf("scope %d covered=%v, page=%+v, scalar=%+v", i, covered, entries, scalar)
		}
		var keys []Key
		for _, entry := range entries {
			keys = append(keys, entry.Key)
		}
		if (i < len(want) && !slices.Equal(keys, want[i])) || (i >= len(want) && len(keys) != 0) {
			t.Fatalf("scope %d returned unexpected keys %v", i, keys)
		}
	}
	if stats.Queries() != 2 {
		t.Fatalf("66 distinct scopes used %d statements, want 2", stats.Queries())
	}
	uncovered := episode
	uncovered.Episode++
	if _, found := lookup(uncovered); found {
		t.Fatal("an uncovered episode was reported as prepared")
	}
	if err := v.MarkHealth(ctx, "exact", HealthFailed); err != nil {
		t.Fatal(err)
	}
	if _, found := lookup(episode); found {
		t.Fatal("vault mutation did not invalidate the page")
	}
	current, err := v.ReadVersionSourcePage(pageCtx, []core.SearchRequest{episode})
	if err != nil {
		t.Fatal(err)
	}
	entries, covered := current(episode)
	if !covered || slices.ContainsFunc(entries, func(e Entry) bool { return e.Key == "exact" }) {
		t.Fatalf("new page did not pick up health change: %+v", entries)
	}
	cancel()
	if _, found := current(episode); found {
		t.Fatal("vault page survived the originating request")
	}
}
