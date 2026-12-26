package app

import (
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHomePlaylistCardsSummariesAndSectionFilters(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := state.New(db, state.Options{})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	movie, show, track, part := core.MovieKey(1), core.ShowKey(1), core.PluginKey(1), core.PluginKey(2)
	exec(`INSERT INTO catalog_titles(key,type,runtime_sec) VALUES (?,'movie',90),(?,'show',0)`, movie, show)
	exec(`INSERT INTO plugin_items(item_ref,seq,plugin_id,kind_key,library_id,external_id,level,title,sort_title,added_at,updated_at,seen_at)
		VALUES ('pk:audio:books:1',1,'audio','books',701,'1','track','Track','Track',1,1,1)`)
	exec(`INSERT INTO plugin_item_parts(item_ref,part_index,seq,duration_sec) VALUES ('pk:audio:books:1',0,2,2)`)
	exec(`INSERT INTO plugin_item_fields(item_ref,field,v_int) VALUES ('pk:audio:books:1','runtime',5)`)
	exec(`INSERT INTO state_playlists(id,user_id,title,updated_at,added_at,smart,smart_uri) VALUES
		(1,1,'Viewed mix',100,99,0,''), (2,1,'Audio',60,50,0,''), (3,1,'Legacy',55,0,0,''),
		(4,1,'Empty',48,48,0,''), (5,1,'Smart',48,48,1,'server://source/library/sections/1/all'),
		(6,2,'Private',110,110,0,'')`)
	exec(`INSERT INTO state_playlist_items(playlist_id,position,rating_key) VALUES
		(1,0,?),(1,1,?),(1,2,?),(2,0,?),(2,1,?),(3,0,?),(6,0,?)`, movie, movie, track, track, part, show, movie)
	// A watch row sets recency even with no completed views. Another viewer's
	// watch row must neither suppress nor reorder a playlist's own addition.
	exec(`INSERT INTO state_watch(user_id,rating_key,last_viewed_at) VALUES (1,?,45),(2,?,999)`, core.PlaylistKey(1), core.PlaylistKey(2))

	summaries := map[int64]struct {
		count    int
		duration int64
		audio    bool
	}{1: {3, 185000, false}, 2: {2, 7000, true}, 3: {1, 0, false}}
	for _, tt := range []struct {
		name    string
		section int
		library core.LibraryID
		media   core.MediaType
		filter  []any
		limit   int
		want    []int64
	}{
		{name: "global", limit: 10, want: []int64{3, 2, 5, 4, 1}},
		{name: "limited", limit: 3, want: []int64{3, 2, 5}},
		{name: "movies", section: 1, media: core.TypeMovie, limit: 10, want: []int64{5, 4, 1}},
		{name: "shows", section: 2, media: core.TypeShow, limit: 10, want: []int64{3, 4}},
		{name: "plugin library", section: 701, library: 701, limit: 10, want: []int64{2, 4, 1}},
		{name: "restricted match", section: 1, media: core.TypeMovie, filter: []any{movie}, limit: 10, want: []int64{5, 4, 1}},
		{name: "restricted exclusion", section: 1, media: core.TypeMovie, filter: []any{core.MovieKey(2)}, limit: 10, want: []int64{5, 4}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var predicate string
			if len(tt.filter) != 0 {
				predicate = "t.key=?"
			}
			cards, err := s.HomePlaylistCards(t.Context(), 1, tt.section, tt.library, tt.media, predicate, tt.filter, tt.limit)
			if err != nil {
				t.Fatal(err)
			}
			var ids []int64
			for _, card := range cards {
				id := card.Playlist.Key.TMDB()
				ids = append(ids, id)
				if card.Playlist.UserID != 1 || card.Playlist.GUID == "" {
					t.Fatalf("playlist owner or GUID missing: %+v", card.Playlist)
				}
				want := summaries[id]
				if card.Count != want.count || card.Duration != want.duration || card.Audio != want.audio {
					t.Fatalf("playlist %d summary = (%d, %d, %t), want %+v", id, card.Count, card.Duration, card.Audio, want)
				}
			}
			if !slices.Equal(ids, tt.want) {
				t.Fatalf("playlist IDs = %v, want %v", ids, tt.want)
			}
		})
	}
}

func TestHomePlaylistCardsPostgresBoundsMembershipRead(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	db := store.OpenTest(t)
	s := state.New(db, state.Options{})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	movie := core.MovieKey(1)
	exec(`INSERT INTO catalog_titles(key,type,runtime_sec) VALUES (?,'movie',90)`, movie)
	exec(`INSERT INTO state_playlists(id,user_id,title,updated_at) VALUES
		(1,1,'On the page',100), (2,1,'Off the page',1), (3,2,'Other viewer',100)`)
	exec(`INSERT INTO state_playlist_items(playlist_id,position,rating_key) VALUES (1,0,?),(1,1,?)`, movie, movie)
	store.CaptureStatementArgs(true)
	t.Cleanup(func() { store.CaptureStatementArgs(false) })
	measure := func(requireMembershipSeek bool) (scanRows, readSteps int64) {
		t.Helper()
		exec(`ANALYZE state_playlist_items`)
		measured, stats := store.WithQueryStats(ctx)
		cards, err := s.HomePlaylistCards(measured, 1, 0, 0, "", "", nil, 1)
		if err != nil || len(cards) != 1 || cards[0].Playlist.Key != core.PlaylistKey(1) || cards[0].Count != 2 || cards[0].Duration != 180000 {
			t.Fatalf("playlist cards = %+v, err = %v", cards, err)
		}
		statements := stats.Statements()
		if len(statements) != 1 || statements[0].Count != 1 {
			t.Fatalf("expected a single summary statement, got %+v", statements)
		}
		if requireMembershipSeek {
			plan, err := sweepPostgresPlan(ctx, db, statements[0].SQL)
			if err != nil {
				t.Fatal(err)
			}
			if count := homePlaylistMemberSeeks(t, plan); count != 1 {
				t.Fatalf("summary used %d member seeks, want 1", count)
			}
		}
		work, err := newRouteSweepPlans(db).measure(ctx, statements)
		if err != nil {
			t.Fatal(err)
		}
		return work.ScanRows, work.ReadSteps
	}
	smallScan, smallSteps := measure(false)
	// Grow only membership outside the requested page, including another
	// playlist belonging to the same viewer.
	exec(`INSERT INTO state_playlist_items(playlist_id,position,rating_key)
		SELECT p.id,seq.pos,? FROM state_playlists p CROSS JOIN generate_series(1,16384) AS seq(pos)
		WHERE p.id IN (2,3)`, movie)
	largeScan, largeSteps := measure(true)
	t.Logf("all-plan estimated scan rows %d -> %d, actual read steps %d -> %d", smallScan, largeScan, smallSteps, largeSteps)
	if largeSteps > smallSteps+32 {
		t.Fatalf("off-page members increased actual read steps %d -> %d", smallSteps, largeSteps)
	}
}

var homePlaylistMemberKey = regexp.MustCompile(`\bplaylist_id = p(?:_[0-9]+)?\.id\b`)

func homePlaylistMemberSeeks(t *testing.T, node sweepPostgresNode) int {
	t.Helper()
	seeks := 0
	if node.Relation == "state_playlist_items" {
		keyed := (node.Type == "Index Scan" || node.Type == "Index Only Scan") &&
			homePlaylistMemberKey.MatchString(node.IndexCond)
		if node.Type == "Bitmap Heap Scan" && homePlaylistMemberKey.MatchString(node.Recheck) && len(node.Children) == 1 {
			child := node.Children[0]
			keyed = child.Type == "Bitmap Index Scan" && homePlaylistMemberKey.MatchString(child.IndexCond)
		}
		if !keyed {
			t.Fatalf("expected keyed playlist member lookup, got %s, condition %q, recheck %q", node.Type, node.IndexCond, node.Recheck)
		}
		seeks++
	}
	for _, child := range node.Children {
		seeks += homePlaylistMemberSeeks(t, child)
	}
	return seeks
}
