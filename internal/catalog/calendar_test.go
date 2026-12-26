package catalog_test

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func day(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }

func TestScheduledShowsReadsTheMirrorWindow(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	c, err := catalog.New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	show := core.Title{Key: core.ShowKey(900), Type: core.TypeShow, Title: "Night Desk", Released: day(1).AddDate(-2, 0, 0), ContentRating: "TV-MA", PosterPath: "/show.jpg", BackdropPath: "/art.jpg", Status: "Returning Series"}
	other := core.Title{Key: core.ShowKey(901), Type: core.TypeShow, Title: "Not followed", Released: show.Released}
	rows := []core.Title{show, other,
		{Key: core.SeasonKey(900, 2), Type: core.TypeSeason, ShowKey: show.Key, Season: 2, Released: day(3)},
		{Key: core.SeasonKey(900, 3), Type: core.TypeSeason, ShowKey: show.Key, Season: 3, Released: day(20), Title: "Season 3"},
		{Key: core.SeasonKey(901, 4), Type: core.TypeSeason, ShowKey: other.Key, Season: 4, Released: day(21)},
	}
	for i, d := range []time.Time{day(3), day(10), day(17)} {
		rows = append(rows, core.Title{Key: core.EpisodeKey(900, 2, i+1), Type: core.TypeEpisode, ShowKey: show.Key, ShowTitle: show.Title, Season: 2, Episode: i + 1, Title: fmt.Sprintf("Part %d", i+1), Released: d, PosterPath: "/still.jpg"})
	}
	rows = append(rows,
		core.Title{Key: core.EpisodeKey(900, 2, 4), Type: core.TypeEpisode, ShowKey: show.Key, Season: 2, Episode: 4, Released: day(28)}, // outside the window
		core.Title{Key: core.EpisodeKey(900, 0, 1), Type: core.TypeEpisode, ShowKey: show.Key, Season: 0, Episode: 1, Released: day(5)},  // specials are skipped
		core.Title{Key: core.EpisodeKey(901, 1, 1), Type: core.TypeEpisode, ShowKey: other.Key, Season: 1, Episode: 1, Released: day(5)},
	)
	for _, r := range rows {
		if err := c.UpsertTitle(ctx, r, r.Type == core.TypeShow); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.ScheduledShows(ctx, []core.RatingKey{show.Key}, day(1), day(25), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("episodes: %+v", got)
	}
	for i, e := range got {
		if e.Title.Episode != i+1 || e.Title.ContentRating != "TV-MA" || e.ShowPoster != "/show.jpg" || e.Title.BackdropPath != "/art.jpg" || e.SeasonEpisodes != 4 {
			t.Fatalf("episode %d: %+v", i, e)
		}
	}
	if !got[0].Playable || !got[1].Playable || got[2].Playable {
		t.Fatalf("playable: %v %v %v", got[0].Playable, got[1].Playable, got[2].Playable)
	}
	if lim, err := c.ScheduledShows(ctx, []core.RatingKey{show.Key}, day(1), day(25), 2); err != nil || len(lim) != 2 {
		t.Fatalf("limit: %d %v", len(lim), err)
	}

	prem, err := c.ScheduledPremieres(ctx, []core.RatingKey{show.Key}, day(1), day(25))
	if err != nil || len(prem) != 1 || prem[0].Title.Season != 3 || prem[0].Title.ShowTitle != "Night Desk" || prem[0].ShowPoster != "/show.jpg" {
		t.Fatalf("premieres (season 2 has episodes, season 3 none): %+v %v", prem, err)
	}
}

func TestScheduledMoviesAndPopularReleases(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	c, err := catalog.New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	movies := []core.Title{
		{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Out now", Released: day(2), Popularity: 40},
		{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Soon", Released: day(20), Popularity: 90},
		{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Adult", Released: day(4), Popularity: 99, Adult: true},
		{Key: core.MovieKey(4), Type: core.TypeMovie, Title: "Long ago", Released: day(1).AddDate(-1, 0, 0), Popularity: 80},
		{Key: core.MovieKey(5), Type: core.TypeMovie, Title: "Unrated", Released: day(6)},
	}
	for _, m := range movies {
		if err := c.UpsertTitle(ctx, m, true); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.ScheduledMovies(ctx, []core.RatingKey{core.MovieKey(1), core.MovieKey(3), core.MovieKey(4), core.MovieKey(5)}, day(1), day(30))
	if err != nil || len(got) != 2 {
		t.Fatalf("by key: %+v %v", got, err)
	}
	pop, err := c.PopularScheduledMovies(ctx, day(1), day(30), 10)
	if err != nil || len(pop) != 2 || pop[0].Title.Key != core.MovieKey(2) || pop[1].Title.Key != core.MovieKey(1) {
		t.Fatalf("popular: %+v %v", pop, err)
	}
	if !pop[1].Playable || pop[0].Playable {
		t.Fatalf("playable: %+v", pop)
	}
}

type scheduleSource struct {
	catalog.TMDB
	status  string
	lastAir string
	seasons map[int]string // season -> premiere date
	shows   int
	fetched []int
}

func (f *scheduleSource) TVDetails(ctx context.Context, id int64) (*tmdb.TVDetails, error) {
	f.shows++
	d := &tmdb.TVDetails{TVShow: tmdb.TVShow{ID: id, Name: "Followed", FirstAirDate: "2024-01-01"}, Status: f.status, LastAirDate: f.lastAir}
	for n := 1; n <= len(f.seasons); n++ {
		d.Seasons = append(d.Seasons, tmdb.SeasonSummary{ID: int64(n), SeasonNumber: n, EpisodeCount: 2, AirDate: f.seasons[n]})
	}
	return d, nil
}
func (f *scheduleSource) TVDetailsFresh(ctx context.Context, id int64) (*tmdb.TVDetails, error) {
	return f.TVDetails(ctx, id)
}
func (f *scheduleSource) SeasonDetails(ctx context.Context, id int64, season int) (*tmdb.SeasonDetails, error) {
	f.fetched = append(f.fetched, season)
	premiere := tmdb.ParseDate(f.seasons[season])
	d := &tmdb.SeasonDetails{ID: int64(season), SeasonNumber: season, AirDate: f.seasons[season]}
	for e := 1; e <= 2; e++ {
		d.Episodes = append(d.Episodes, tmdb.Episode{ID: int64(season*100 + e), EpisodeNumber: e, SeasonNumber: season, Name: fmt.Sprintf("E%d", e), AirDate: premiere.AddDate(0, 0, 7*(e-1)).Format(time.DateOnly)})
	}
	return d, nil
}

func TestRefreshScheduleMirrorsCurrentAndAnnouncedSeasons(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	f := &scheduleSource{status: "Returning Series", seasons: map[int]string{1: "2025-03-01", 2: "2026-11-01", 3: "2027-02-01"}}
	c, err := catalog.New(store.OpenTest(t), f, config.Catalog{RefreshInterval: config.Duration(24 * time.Hour)}, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	show := core.ShowKey(700)
	next, err := c.RefreshSchedule(ctx, show)
	if err != nil {
		t.Fatal(err)
	}
	// A returning series' newest season is due again in an hour.
	if want := now.Add(time.Hour); !next.Equal(want) {
		t.Fatalf("next check %v, want %v", next, want)
	}
	// Season 3 is announced but has not premiered, so season 2 is the one airing.
	if fmt.Sprint(f.fetched) != "[3 2]" {
		t.Fatalf("fetched seasons %v", f.fetched)
	}
	got, err := c.ScheduledShows(ctx, []core.RatingKey{show}, day(1), day(30), 0)
	if err != nil || len(got) != 2 || got[0].Title.Season != 2 {
		t.Fatalf("scheduled: %+v %v", got, err)
	}
	// Within the hour nothing is refetched.
	shows, seasons := f.shows, len(f.fetched)
	now = now.Add(30 * time.Minute)
	if _, err := c.RefreshSchedule(ctx, show); err != nil {
		t.Fatal(err)
	}
	if f.shows != shows || len(f.fetched) != seasons {
		t.Fatalf("fresh refresh fetched: shows %d→%d seasons %d→%d", shows, f.shows, seasons, len(f.fetched))
	}
	if _, err := c.RefreshSchedule(ctx, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshScheduleLeavesSettledShowsAlone(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	f := &scheduleSource{status: "Ended", lastAir: "2026-01-01", seasons: map[int]string{1: "2025-12-01"}}
	c, err := catalog.New(store.OpenTest(t), f, config.Catalog{}, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.RefreshSchedule(ctx, core.ShowKey(701)); err != nil {
		t.Fatal(err)
	}
	if len(f.fetched) != 0 {
		t.Fatalf("ended show's seasons fetched: %v", f.fetched)
	}
}

func TestGenresOfReadsStoredNonAdultGenres(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	c, err := catalog.New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	titles := []core.Title{
		{Key: core.ShowKey(800), Type: core.TypeShow, Title: "Drama Show", Released: day(1), Genres: []string{"Drama", "Sci-Fi"}},
		{Key: core.MovieKey(801), Type: core.TypeMovie, Title: "Adult Film", Released: day(2), Adult: true, Genres: []string{"Drama"}},
	}
	for _, tt := range titles {
		if err := c.UpsertTitle(ctx, tt, true); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.GenresOf(ctx, []core.RatingKey{core.ShowKey(800), core.MovieKey(801)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[core.ShowKey(800)]) != 2 {
		t.Fatalf("show genres = %v, want 2 genres", got[core.ShowKey(800)])
	}
	if len(got[core.MovieKey(801)]) != 0 {
		t.Fatalf("adult genres leaked: %v", got[core.MovieKey(801)])
	}
}

func TestCalendarQueryPlansUseRangeIndexes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	c, err := catalog.New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 400; i++ {
		if err := c.UpsertTitle(ctx, core.Title{
			Key: core.MovieKey(i), Type: core.TypeMovie, Title: fmt.Sprintf("M%d", i),
			Released: day(1).AddDate(0, 0, int(i%365)-180), Popularity: float64(1000 - i),
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	for sh := int64(900); sh < 940; sh++ {
		show := core.Title{Key: core.ShowKey(sh), Type: core.TypeShow, Title: fmt.Sprintf("S%d", sh), Released: day(1).AddDate(-2, 0, 0)}
		if err := c.UpsertTitle(ctx, show, true); err != nil {
			t.Fatal(err)
		}
		for ep := 1; ep <= 25; ep++ {
			if err := c.UpsertTitle(ctx, core.Title{
				Key: core.EpisodeKey(sh, 1, ep), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: ep,
				Title: fmt.Sprintf("E%d", ep), Released: day(1).AddDate(0, 0, ep-10),
			}, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	isPostgres := store.DialectOf(db) == store.Postgres
	check := func(name, q string, args ...any) string {
		explain := "EXPLAIN QUERY PLAN "
		if isPostgres {
			explain = "EXPLAIN "
		}
		rows, err := db.QueryContext(ctx, explain+q, args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer rows.Close()
		var out strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			dest := []any{&id, &parent, &notused, &detail}
			if isPostgres {
				dest = []any{&detail}
			}
			if err := rows.Scan(dest...); err != nil {
				t.Fatal(err)
			}
			out.WriteString(detail)
			out.WriteByte('\n')
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	// A series' own episodes bound this seek; their dates are in the index.
	epPlan := check("episodes",
		`SELECT key FROM catalog_titles WHERE type='episode' AND release_known=1 AND season>0 AND adult=0 AND show_key IN (?) AND released_ts>=? AND released_ts<? ORDER BY released_ts, key LIMIT ?`,
		int64(core.ShowKey(900)), day(1).Unix(), day(30).Unix(), 500)
	// Several merged indexes can serve each query. Inspect the actual
	// seek bounds so a scan or a seek on the show alone still fails.
	episodeSeek := sqliteCalendarReleaseRange(epPlan, "show_key=? AND season>?")
	if isPostgres {
		episodeSeek = postgresCalendarReleaseRange(epPlan, "show_key =")
	}
	if !episodeSeek {
		t.Fatalf("ScheduledShows did not seek episodes by show and date: %s", epPlan)
	}
	request, stats := store.WithQueryStats(ctx)
	func() {
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		if movies, err := c.PopularScheduledMovies(request, day(1), day(30), 168); err != nil || len(movies) == 0 {
			t.Fatalf("PopularScheduledMovies: %d movies, %v", len(movies), err)
		}
	}()
	for _, statement := range stats.Statements() {
		if strings.HasPrefix(statement.SQL, "WITH page") {
			if plan := check("popular_movies", statement.SQL, statement.Args[0]...); !sqliteCalendarReleaseRange(plan, "released_ts>? AND released_ts<?") &&
				!postgresCalendarReleaseRange(plan, "released_ts >=") {
				t.Fatalf("PopularScheduledMovies did not seek its dates: %s", plan)
			}
		}
	}

	request, stats = store.WithQueryStats(ctx)
	keys := []core.RatingKey{core.MovieKey(1), core.EpisodeKey(900, 1, 1)}
	err = func() error {
		store.CaptureStatementArgs(true)
		defer store.CaptureStatementArgs(false)
		_, err := c.ArrLibraryDownloadedMany(request, keys)
		return err
	}()
	if err != nil {
		t.Fatal(err)
	}
	statements := stats.Statements()
	if len(statements) != 1 {
		t.Fatalf("visibility used %d statements, want 1", len(statements))
	}
	statement := statements[0]
	if statement.Count != 1 || len(statement.Args) != 1 {
		t.Fatalf("visibility used %d executions and captured %d argument sets, want one each", statement.Count, len(statement.Args))
	}
	visibilityPlan := check("calendar source visibility", statement.SQL, statement.Args[0]...)
	if isPostgres {
		if strings.Contains(visibilityPlan, "Seq Scan on catalog_titles t") || !strings.Contains(visibilityPlan, "Index Cond: (key =") {
			t.Fatalf("Calendar visibility did not seek title keys:\n%s", visibilityPlan)
		}
	} else if !strings.Contains(visibilityPlan, "SEARCH t USING INTEGER PRIMARY KEY (rowid=?)") {
		t.Fatalf("Calendar visibility did not seek title keys:\n%s", visibilityPlan)
	}
}

func sqliteCalendarReleaseRange(plan, bounds string) bool {
	for step := range strings.SplitSeq(plan, "\n") {
		if strings.HasPrefix(step, "SEARCH catalog_titles USING ") && strings.Contains(step, bounds) {
			return true
		}
	}
	return false
}

// PostgreSQL can use any index that applies the release bounds. A bitmap
// heap scan may recheck them, so inspect the index node's own condition.
func postgresCalendarReleaseRange(plan, prefixBound string) bool {
	if strings.Contains(plan, "Seq Scan on catalog_titles") {
		return false
	}
	lines := strings.Split(plan, "\n")
	for i, line := range lines[:len(lines)-1] {
		node := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "->"))
		if !strings.HasPrefix(node, "Index Scan ") && !strings.HasPrefix(node, "Index Only Scan ") &&
			!strings.HasPrefix(node, "Bitmap Index Scan ") {
			continue
		}
		cond := strings.TrimSpace(lines[i+1])
		if strings.HasPrefix(cond, "Index Cond: ") && strings.Contains(cond, prefixBound) && strings.Contains(cond, "released_ts >=") && strings.Contains(cond, "released_ts <") {
			return true
		}
	}
	return false
}

func TestClientCalendarWindowUsesHomeReleasesAndSeasonPlaceholders(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := catalog.New(db, nil, config.Catalog{}, slog.New(slog.DiscardHandler), catalog.WithNow(func() time.Time { return day(10) }))
	if err != nil {
		t.Fatal(err)
	}
	show, film := core.ShowKey(478), core.MovieKey(479)
	episode := core.EpisodeKey(478, 1, 1)
	first, second := core.SeasonKey(478, 1), core.SeasonKey(478, 2)
	for _, row := range []core.Title{
		{Key: film, Type: core.TypeMovie, Released: day(1), Title: "First home release"},
		{Key: show, Type: core.TypeShow, Released: day(1), Title: "Series", PosterPath: "/poster.jpg"},
		{Key: first, Type: core.TypeSeason, Released: day(12), ShowKey: show, Season: 1},
		{Key: second, Type: core.TypeSeason, Released: day(15), ShowKey: show, Season: 2},
		{Key: episode, Type: core.TypeEpisode, Released: day(12), ShowKey: show, ParentKey: first, Season: 1, Episode: 1, Title: "Pilot"},
	} {
		if err := c.UpsertTitle(ctx, row, row.Type == core.TypeShow || row.Type == core.TypeMovie); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts) VALUES(?,1,?)`, film, day(14).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',4,?)`, film, day(14).Unix()); err != nil {
		t.Fatal(err)
	}
	got, err := c.CalendarWindow(ctx, day(11), day(16), 20, false, nil)
	if err != nil || len(got) != 3 {
		t.Fatalf("date window: %+v, %v", got, err)
	}
	if got[0].Title.Key != episode || got[0].ShowPoster != "/poster.jpg" || got[2].Title.Key != second ||
		got[1].Title.Key != film || !got[1].Title.HomeReleased.Equal(day(14)) || got[1].ReleaseKind != "digital" {
		t.Fatalf("wrong calendar projection: %+v", got)
	}
}
