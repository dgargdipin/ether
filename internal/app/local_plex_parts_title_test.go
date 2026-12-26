package app

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// TestLocalPlexPartsFollowCatalogueTitles checks the catalog_titles trigger
// against local_file_plex_targets, the view that defines the pairs: titles
// stored after their files publish exactly the view's pairs on both
// engines (PostgreSQL runs its own per-type body), whichever of a show and
// its episodes arrives first, and an ID added later publishes too.
func TestLocalPlexPartsFollowCatalogueTitles(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	type file struct {
		id                   int64
		state, kind          string
		titleKey, tmdb, tvdb int64
		imdb                 string
		episodes             [][2]int
	}
	files := []file{
		{id: 1, state: "matched", kind: "movie", titleKey: int64(core.MovieKey(1))},
		{id: 2, state: "matched", kind: "movie", tmdb: 2},
		{id: 3, state: "matched", kind: "movie", imdb: "tt3"},
		{id: 4, state: "matched", kind: "movie", tvdb: 4},
		{id: 5, state: "matched", kind: "movie", imdb: "tt5"}, // the movie gets this IMDb ID later
		{id: 6, state: "personal", kind: "movie", titleKey: int64(core.MovieKey(1))},
		{id: 7, state: "matched", kind: "episode", tmdb: 10, episodes: [][2]int{{1, 1}, {1, 2}}},
		{id: 8, state: "matched", kind: "episode", titleKey: int64(core.ShowKey(11)), episodes: [][2]int{{2, 1}}},
		{id: 9, state: "matched", kind: "episode", imdb: "tt12", episodes: [][2]int{{1, 1}}},
		{id: 10, state: "matched", kind: "episode", tvdb: 13, episodes: [][2]int{{1, 3}}},
		{id: 11, state: "matched", kind: "episode", tmdb: 1, episodes: [][2]int{{1, 1}}}, // a show ID that is also a movie's
	}
	for _, f := range files {
		exec(`INSERT INTO local_files(id,root_id,relpath,kind,match_state,match_kind,title_key,tmdb,imdb,tvdb,created_at,updated_at) VALUES(?,1,?,1,?,?,?,?,?,?,1,1)`,
			f.id, "f"+string(rune('a'+f.id)), f.state, f.kind, f.titleKey, f.tmdb, f.imdb, f.tvdb)
		for _, e := range f.episodes {
			exec(`INSERT INTO local_file_episodes(file_id,season,episode) VALUES(?,?,?)`, f.id, e[0], e[1])
		}
		exec(`INSERT INTO local_file_plex_releases(file_id,release_id) VALUES(?,?)`, f.id, "r"+string(rune('a'+f.id)))
	}
	title := func(key core.RatingKey, typ string, tmdb int64, imdb string, tvdb int64, show core.RatingKey, season, episode int) {
		t.Helper()
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,imdb,tvdb,show_key,season,episode,title) VALUES(?,?,?,?,?,?,?,?,'x')`,
			int64(key), typ, tmdb, imdb, tvdb, int64(show), season, episode)
	}
	// Movies, one per identity.
	title(core.MovieKey(1), "movie", 1, "", 0, 0, 0, 0)
	title(core.MovieKey(2), "movie", 2, "", 0, 0, 0, 0)
	title(core.MovieKey(3), "movie", 3, "tt3", 0, 0, 0, 0)
	title(core.MovieKey(4), "movie", 4, "", 4, 0, 0, 0)
	title(core.MovieKey(5), "movie", 5, "", 0, 0, 0, 0)
	// Show 10: the show first, then its episodes.
	title(core.ShowKey(10), "show", 10, "", 0, 0, 0, 0)
	title(core.EpisodeKey(10, 1, 1), "episode", 0, "", 0, core.ShowKey(10), 1, 1)
	title(core.EpisodeKey(10, 1, 2), "episode", 0, "", 0, core.ShowKey(10), 1, 2)
	title(core.EpisodeKey(10, 1, 3), "episode", 0, "", 0, core.ShowKey(10), 1, 3)
	// Show 11: its episode first, then the show.
	title(core.EpisodeKey(11, 2, 1), "episode", 0, "", 0, core.ShowKey(11), 2, 1)
	title(core.ShowKey(11), "show", 11, "", 0, 0, 0, 0)
	// Shows 12 and 13 match by IMDb and TVDB; show 1 shares movie 1's TMDB ID.
	title(core.ShowKey(12), "show", 12, "tt12", 0, 0, 0, 0)
	title(core.EpisodeKey(12, 1, 1), "episode", 0, "", 0, core.ShowKey(12), 1, 1)
	title(core.EpisodeKey(13, 1, 3), "episode", 0, "", 0, core.ShowKey(13), 1, 3)
	title(core.ShowKey(13), "show", 13, "", 13, 0, 0, 0)
	title(core.ShowKey(1), "show", 1, "", 0, 0, 0, 0)
	title(core.EpisodeKey(1, 1, 1), "episode", 0, "", 0, core.ShowKey(1), 1, 1)
	// An IMDb ID that arrives with a later refresh.
	exec(`UPDATE catalog_titles SET imdb='tt5' WHERE key=?`, int64(core.MovieKey(5)))

	pairs := func(q string) map[[2]string]bool {
		t.Helper()
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[[2]string]bool{}
		for rows.Next() {
			var key, release string
			if err := rows.Scan(&key, &release); err != nil {
				t.Fatal(err)
			}
			out[[2]string{key, release}] = true
		}
		return out
	}
	want := pairs(`SELECT CAST(t.rating_key AS TEXT), r.release_id FROM local_file_plex_targets t JOIN local_file_plex_releases r ON r.file_id=t.file_id`)
	got := pairs(`SELECT CAST(rating_key AS TEXT), release_id FROM plex_release_parts WHERE release_id IN (SELECT release_id FROM local_file_plex_releases)`)
	if len(want) != 11 {
		t.Fatalf("fixture: the view names %d pairs, want 11: %v", len(want), want)
	}
	for p := range want {
		if !got[p] {
			t.Errorf("pair %v not published", p)
		}
	}
	for p := range got {
		if !want[p] {
			t.Errorf("pair %v published but not in the view", p)
		}
	}
}
