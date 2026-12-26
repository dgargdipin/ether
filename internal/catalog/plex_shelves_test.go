package catalog

import (
	"context"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
)

func TestPlexShelfDeepPageAndCount(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	now := time.Now().UTC().Truncate(time.Second)
	c.SetNow(func() time.Time { return now })
	for i := 0; i < 500; i++ {
		title := core.Title{Key: core.MovieKey(int64(1000 + i)), Type: core.TypeMovie, Title: "Shelf", Released: now.Add(-time.Duration(i+1) * time.Hour)}
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		count := 0
		if i < 230 {
			count = 1
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_offset_ns,view_count,last_viewed_at,updated_at) VALUES(?,?,?,?,?,?)`, 1, int64(title.Key), time.Minute.Nanoseconds(), count, now.Add(-time.Duration(i)*time.Second).UnixNano(), now.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	recent, err := c.RecentPage(ctx, core.BrowseQuery{Filter: core.Filter{KnownAddedDate: true}, Offset: 220, Limit: 7}, []core.MediaType{core.TypeMovie})
	if err != nil || recent.Total != 500 || len(recent.Items) != 7 || recent.Items[0].Key != core.MovieKey(1220) {
		t.Fatalf("recent deep page %+v %v", recent, err)
	}
	// Watched movies with stale offsets must be excluded before counting and paging.
	deck, err := c.PlexOnDeckPage(ctx, 1, 220, 7, core.Filter{}, false)
	if err != nil || deck.Total != 270 || len(deck.Items) != 7 || deck.Items[0].Key != core.MovieKey(1450) {
		t.Fatalf("onDeck deep page %+v %v", deck, err)
	}
	for i, item := range deck.Items {
		if item.Key != core.MovieKey(int64(1450+i)) {
			t.Fatalf("onDeck page order: item %d is %v", i, item.Key)
		}
	}
	// Past the end no row carries the total.
	deck, err = c.PlexOnDeckPage(ctx, 1, 300, 7, core.Filter{}, false)
	if err != nil || deck.Total != 270 || len(deck.Items) != 0 {
		t.Fatalf("onDeck past the end %+v %v", deck, err)
	}
	unwatched := true
	recent, err = c.RecentPage(ctx, core.BrowseQuery{Filter: core.Filter{KnownAddedDate: true, Group: &core.FilterGroup{Unwatched: &unwatched, UserID: 1}}, Offset: 0, Limit: 3}, []core.MediaType{core.TypeMovie})
	if err != nil || recent.Total != 270 || len(recent.Items) != 3 || recent.Items[0].Key != core.MovieKey(1230) {
		t.Fatalf("filter before page %+v %v", recent, err)
	}
	deck, err = c.PlexOnDeckPage(ctx, 2, 0, 7, core.Filter{}, false)
	if err != nil || deck.Total != 0 || len(deck.Items) != 0 {
		t.Fatal("viewer leak", deck, err)
	}
}

func TestPlexOnDeckCurrentShowAnchorAndHide(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	now := time.Now().UTC().Truncate(time.Second)
	c.SetNow(func() time.Time { return now })
	show := core.ShowKey(700)
	title := core.Title{Key: show, Type: core.TypeShow, Title: "Show", Released: now.Add(-time.Hour)}
	if err := c.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		ep := core.Title{Key: core.EpisodeKey(700, 1, i), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: i, Title: "Episode", Released: now.Add(-time.Hour)}
		if err := c.UpsertTitle(ctx, ep, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, i := range []int{4, 1} {
		at := now
		if i == 4 {
			at = now.Add(-time.Minute)
		}
		if _, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count,last_viewed_at) VALUES(?,?,1,?)`, 1, int64(core.EpisodeKey(700, 1, i)), at.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	page, err := c.PlexOnDeckPage(ctx, 1, 0, 10, core.Filter{}, false)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != core.EpisodeKey(700, 1, 2) {
		t.Fatalf("show anchor %+v %v", page, err)
	}
	visible := core.Filter{ExcludeKeys: []core.RatingKey{core.EpisodeKey(700, 1, 2)}}
	page, err = c.PlexOnDeckPage(ctx, 1, 0, 10, visible, false)
	if err != nil || page.Total != 1 || len(page.Items) != 1 || page.Items[0].Key != core.EpisodeKey(700, 1, 3) {
		t.Fatal("blocked next episode was not skipped", page, err)
	}
	visible.ExcludeKeys = []core.RatingKey{core.EpisodeKey(700, 1, 1), core.EpisodeKey(700, 1, 4)}
	page, err = c.PlexOnDeckPage(ctx, 1, 0, 10, visible, false)
	if err != nil || page.Total != 0 {
		t.Fatal("blocked episode established watch anchor", page, err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO state_continue_hidden(user_id,item_key) VALUES(1,?)`, int64(show)); err != nil {
		t.Fatal(err)
	}
	page, err = c.PlexOnDeckPage(ctx, 1, 0, 10, core.Filter{}, false)
	if err != nil || page.Total != 0 {
		t.Fatal("hidden show", page, err)
	}
}

// The On Deck window dates a show by its latest view of any episode, keeps
// a later season's premiere that aired inside the window, and drops the
// rest of what was last watched before it.
func TestPlexOnDeckWindow(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	now := time.Now().UTC().Truncate(time.Second)
	c.SetNow(func() time.Time { return now })
	since := now.Add(-16 * 7 * 24 * time.Hour)
	old := since.Add(-24 * time.Hour)
	upsert := func(title core.Title) {
		t.Helper()
		if err := c.UpsertTitle(ctx, title, title.Type != core.TypeEpisode); err != nil {
			t.Fatal(err)
		}
	}
	watch := func(key core.RatingKey, offset time.Duration, count int, at time.Time) {
		t.Helper()
		if _, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_offset_ns,view_count,last_viewed_at) VALUES(1,?,?,?,?)`, int64(key), offset.Nanoseconds(), count, at.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	// 801: an old in-progress episode, but another episode watched today.
	// 802: last watched before the window, next up is S1E3 (out).
	// 803: last watched before the window, next up is a fresh S2E1 (in).
	// 804: as 803, but the S2 premiere aired before the window (out).
	for id := int64(801); id <= 804; id++ {
		upsert(core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Show", Released: old.Add(-time.Hour * 24 * 400)})
	}
	ep := func(show int64, season, episode int, aired time.Time) core.RatingKey {
		key := core.EpisodeKey(show, season, episode)
		upsert(core.Title{Key: key, Type: core.TypeEpisode, ShowKey: core.ShowKey(show), Season: season, Episode: episode, Title: "Episode", Released: aired})
		return key
	}
	aired := old.Add(-time.Hour * 24 * 300)
	watch(ep(801, 1, 1, aired), time.Minute, 0, old)
	watch(ep(801, 1, 2, aired), 0, 1, now)
	ep(801, 1, 3, aired)
	watch(ep(802, 1, 2, aired), 0, 1, old)
	ep(802, 1, 3, aired)
	watch(ep(803, 1, 2, aired), 0, 1, old)
	ep(803, 2, 1, now.Add(-time.Hour))
	watch(ep(804, 1, 2, aired), 0, 1, old)
	ep(804, 2, 1, old)
	// Movies: one watched inside the window, one before it.
	upsert(core.Title{Key: core.MovieKey(901), Type: core.TypeMovie, Title: "In", Released: aired})
	upsert(core.Title{Key: core.MovieKey(902), Type: core.TypeMovie, Title: "Out", Released: aired})
	watch(core.MovieKey(901), time.Minute, 0, now)
	watch(core.MovieKey(902), time.Minute, 0, old)

	all, err := c.PlexOnDeckPage(ctx, 1, 0, 50, core.Filter{}, false)
	if err != nil || all.Total != 6 {
		t.Fatalf("unwindowed deck %+v %v", all, err)
	}
	page, err := c.OnDeckPageSince(ctx, 1, 0, 50, core.Filter{}, false, since)
	if err != nil {
		t.Fatal(err)
	}
	got := map[core.RatingKey]bool{}
	for _, item := range page.Items {
		got[item.Key] = true
	}
	want := []core.RatingKey{core.EpisodeKey(801, 1, 1), core.EpisodeKey(803, 2, 1), core.MovieKey(901)}
	if page.Total != len(want) || len(page.Items) != len(want) {
		t.Fatalf("windowed deck %v (total %d), want %v", page.Items, page.Total, want)
	}
	for _, key := range want {
		if !got[key] {
			t.Fatalf("windowed deck %v lacks %v", page.Items, key)
		}
	}
}

func TestPlexOnDeckActiveWatchParity(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	t.Cleanup(c.Close)
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return start })
	now := start
	s := state.New(c.db, state.Options{Now: func() time.Time { return now }})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { must(s.Close(context.Background())) })

	const viewer, other = 1, 2
	since := start.Add(-16 * 7 * 24 * time.Hour)
	old := since.Add(-time.Hour)
	show := core.ShowKey(700)
	e1, e2, e3, e4 := core.EpisodeKey(700, 1, 1), core.EpisodeKey(700, 1, 2), core.EpisodeKey(700, 1, 3), core.EpisodeKey(700, 1, 4)
	m1, m2, m3 := core.MovieKey(801), core.MovieKey(802), core.MovieKey(803)
	must(c.UpsertTitle(ctx, core.Title{Key: show, Type: core.TypeShow, Title: "Show", Released: old}, true))
	for i, key := range []core.RatingKey{e1, e2, e3, e4} {
		must(c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: i + 1, Title: "Episode", Released: old}, false))
	}
	for _, key := range []core.RatingKey{m1, m2, m3} {
		must(c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: "Movie", Released: old}, true))
	}
	watch := func(uid int64, key core.RatingKey, offset time.Duration, count int, viewed, updated time.Time) {
		t.Helper()
		_, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_offset_ns,duration_ns,view_count,last_viewed_at,updated_at)
			VALUES(?,?,?,?,?,?,?)`, uid, key, offset.Nanoseconds(), (100 * time.Minute).Nanoseconds(), count, viewed.UnixNano(), updated.UnixNano())
		must(err)
	}
	watch(viewer, e1, 20*time.Minute, 0, old, start)
	watch(viewer, e2, 30*time.Minute, 0, old, old)
	watch(viewer, e3, 0, 1, since, since)
	watch(viewer, m1, 20*time.Minute, 0, since, since)
	watch(viewer, m2, 20*time.Minute, 0, since, start)
	watch(viewer, m3, 90*time.Minute, 0, start, start)
	watch(other, e4, 0, 1, start, start)
	watch(other, m1, 20*time.Minute, 0, start, start)

	type deckRow struct {
		key             core.RatingKey
		viewed, updated time.Time
	}
	check := func(uid int64, f core.Filter, window time.Time, offset, size, total int, want ...deckRow) {
		t.Helper()
		page, err := c.OnDeckPageSince(ctx, uid, offset, size, f, false, window)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != total || len(page.Items) != len(want) || len(page.Anchors) != len(want) {
			t.Fatalf("viewer %d offset %d: total %d, items %v, anchors %v, want total %d and %v", uid, offset, page.Total, page.Items, page.Anchors, total, want)
		}
		for i, w := range want {
			key := page.Items[i].Key
			a := page.Anchors[key]
			if key != w.key || a.Key != w.key || !a.LastViewedAt.Equal(w.viewed) || !a.UpdatedAt.Equal(w.updated) {
				t.Fatalf("viewer %d row %d: key %v, anchor %+v, want %+v", uid, offset+i, key, a, w)
			}
		}
	}
	all := core.Filter{}
	firstMovie, secondMovie := deckRow{m1, since, since}, deckRow{m2, since, start}
	firstResume := deckRow{e1, old, start}
	// A completion at the cutoff keeps both older resumes eligible, and
	// updated_at breaks their tie. The outer deck breaks its tie by key.
	check(viewer, all, since, 0, 10, 3, firstMovie, secondMovie, firstResume)
	check(viewer, all, since, 2, 1, 3, firstResume)
	check(viewer, all, since, 3, 1, 3)
	check(other, all, since, 0, 10, 1, deckRow{m1, start, start})
	blocked := core.Filter{ExcludeKeys: []core.RatingKey{e3}}
	check(viewer, blocked, since, 0, 10, 2, firstMovie, secondMovie)
	check(viewer, blocked, time.Time{}, 0, 10, 3, firstMovie, secondMovie, firstResume)

	// Rating changes the update clock without changing playback recency.
	// Once both resume clocks match, the higher episode key wins.
	must(s.Rate(ctx, viewer, e2, 8))
	secondResume := deckRow{e2, old, start}
	check(viewer, all, since, 0, 10, 3, firstMovie, secondMovie, secondResume)
	must(s.HideContinue(ctx, viewer, e2))
	check(viewer, all, since, 0, 10, 2, firstMovie, secondMovie)
	must(s.RestoreContinue(ctx, viewer, e2))
	check(viewer, all, since, 0, 10, 3, firstMovie, secondMovie, secondResume)

	now = start.Add(time.Hour)
	completed := now
	must(s.ScrobbleMany(ctx, viewer, []core.RatingKey{e1, e2}))
	now = now.Add(time.Hour)
	must(s.Rate(ctx, viewer, e1, 7))
	// Completed episode ties ignore updated_at. The next episode keeps
	// the winning anchor's clocks and is unwatched for this viewer.
	check(viewer, all, since, 0, 10, 3, deckRow{e4, completed, completed}, firstMovie, secondMovie)
	check(viewer, core.Filter{ExcludeKeys: []core.RatingKey{e4}}, since, 0, 10, 2, firstMovie, secondMovie)
	must(s.UnscrobbleMany(ctx, viewer, []core.RatingKey{e1, e2, e3}))
	check(viewer, all, since, 0, 10, 2, firstMovie, secondMovie)
	history, err := s.History(ctx, viewer, time.Time{}, 10)
	must(err)
	if len(history) != 2 || !history[0].Completed || !history[1].Completed {
		t.Fatalf("unscrobbling changed completion history: %+v", history)
	}
	now = now.Add(time.Hour)
	must(s.Progress(ctx, viewer, e2, 20*time.Minute, 100*time.Minute, "paused"))
	check(viewer, all, since, 0, 10, 3, deckRow{e2, now, now}, firstMovie, secondMovie)
}

// The windowed deck reads only the candidates the window can admit; it must
// answer exactly the whole-history deck with the window applied to it: a
// movie or show kept when its latest view of any row is inside the window
// or undated, or when its deck row is a later season's premiere aired
// inside it.
func TestPlexOnDeckWindowMatchesWholeHistory(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	now := time.Now().UTC().Truncate(time.Second)
	c.SetNow(func() time.Time { return now })
	since := now.Add(-16 * 7 * 24 * time.Hour)
	rnd := rand.New(rand.NewPCG(7, 36))
	var titles []upsertItem
	var watchArgs []any
	addTitle := func(title core.Title, browsable bool) {
		titles = append(titles, upsertItem{t: title, o: upsertOpts{browsable: browsable}})
	}
	when := func() int64 {
		switch rnd.IntN(5) {
		case 0:
			return 0 // undated (an import)
		case 1, 2:
			return since.Add(time.Duration(rnd.Int64N(int64(now.Sub(since))))).UnixNano()
		default:
			return since.Add(-time.Duration(rnd.Int64N(int64(400 * 24 * time.Hour)))).UnixNano()
		}
	}
	watch := func(key core.RatingKey) {
		offset, count := int64(0), 1
		if rnd.IntN(4) == 0 {
			offset, count = time.Minute.Nanoseconds()*int64(1+rnd.IntN(30)), 0
		}
		watchArgs = append(watchArgs, int64(key), offset, count, when())
	}
	aired := since.Add(-500 * 24 * time.Hour)
	for show := int64(1); show <= 60; show++ {
		addTitle(core.Title{Key: core.ShowKey(show), Type: core.TypeShow, Title: "Show", Released: aired}, true)
		seasons := 1 + rnd.IntN(3)
		for season := 1; season <= seasons; season++ {
			released := aired
			if season > 1 && rnd.IntN(2) == 0 {
				released = now.Add(-time.Duration(rnd.Int64N(int64(30 * 24 * time.Hour)))) // a fresh season
			}
			for ep := 1; ep <= 4; ep++ {
				key := core.EpisodeKey(show, season, ep)
				addTitle(core.Title{Key: key, Type: core.TypeEpisode, ShowKey: core.ShowKey(show), Season: season, Episode: ep, Title: "Episode", Released: released}, false)
				if season == 1 && rnd.IntN(2) == 0 {
					watch(key)
				}
			}
		}
	}
	for movie := int64(1); movie <= 80; movie++ {
		key := core.MovieKey(1000 + movie)
		addTitle(core.Title{Key: key, Type: core.TypeMovie, Title: "Movie", Released: aired}, true)
		if rnd.IntN(2) == 0 {
			watch(key)
		}
	}
	if err := c.upsertSummaryChunks(ctx, titles); err != nil {
		t.Fatal(err)
	}
	const watchColumns = 4
	const watchBatchRows = 200 // Keep each insert below SQLite's 999-bind limit.
	for args := range slices.Chunk(watchArgs, watchBatchRows*watchColumns) {
		values := strings.TrimSuffix(strings.Repeat("(1,?,?,?,?),", len(args)/watchColumns), ",")
		if _, err := c.db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_offset_ns,view_count,last_viewed_at) VALUES`+values, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO state_continue_hidden(user_id,item_key) VALUES(1,?)`, int64(core.ShowKey(3))); err != nil {
		t.Fatal(err)
	}
	latest := map[core.RatingKey]int64{}
	rows, err := c.db.QueryContext(ctx, `SELECT rating_key,last_viewed_at FROM state_watch WHERE user_id=1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k core.RatingKey
		var at int64
		if err := rows.Scan(&k, &at); err != nil {
			t.Fatal(err)
		}
		entity := k
		if k.Kind() == core.KindEpisode {
			entity = core.ShowKey(k.TMDB())
		}
		latest[entity] = max(latest[entity], at)
	}
	rows.Close()
	whole, err := c.PlexOnDeckPage(ctx, 1, 0, 1000, core.Filter{}, false)
	if err != nil {
		t.Fatal(err)
	}
	var want []core.RatingKey
	for _, item := range whole.Items {
		entity := item.Key
		if item.Type == core.TypeEpisode {
			entity = core.ShowKey(item.Key.TMDB())
		}
		premiere := item.Type == core.TypeEpisode && item.Episode == 1 && item.Season > 1 && !item.Released.Before(since)
		if at := latest[entity]; at >= since.UnixNano() || at <= 0 || premiere {
			want = append(want, item.Key)
		}
	}
	got, err := c.OnDeckPageSince(ctx, 1, 0, 1000, core.Filter{}, false, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) < 10 || len(want) == len(whole.Items) {
		t.Fatalf("fixture too weak: %d of %d deck rows in the window", len(want), len(whole.Items))
	}
	if got.Total != len(want) || len(got.Items) != len(want) {
		t.Fatalf("windowed deck has %d rows (total %d), want %d", len(got.Items), got.Total, len(want))
	}
	for i := range want {
		if got.Items[i].Key != want[i] {
			t.Fatalf("row %d: %v, want %v", i, got.Items[i].Key, want[i])
		}
	}
}
