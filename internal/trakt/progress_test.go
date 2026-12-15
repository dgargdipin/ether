package trakt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

type progressTestCatalog struct {
	episode bool
	movie99 bool
}

func (c *progressTestCatalog) MaterializeEpisodeSeason(_ context.Context, key core.RatingKey) {
	c.episode = key == core.SeasonKey(42, 1)
}

func (*progressTestCatalog) MaterializeEpisodeIDs(context.Context, core.RatingKey) {}

func (c *progressTestCatalog) KeysByProviderID(_ context.Context, provider, id string, types []core.MediaType) ([]core.RatingKey, error) {
	n, _ := strconv.ParseInt(id, 10, 64)
	if provider == "tmdb" && types[0] == core.TypeMovie && (n > 0 && n < 10 || n == 99 && c.movie99) {
		return []core.RatingKey{core.MovieKey(n)}, nil
	}
	if provider == "tmdb" && types[0] == core.TypeShow && n == 42 {
		return []core.RatingKey{core.ShowKey(n)}, nil
	}
	if provider == "tmdb" && types[0] == core.TypeEpisode && n == 99 && c.episode {
		return []core.RatingKey{core.EpisodeKey(42, 1, 2)}, nil
	}
	return nil, nil
}

func (*progressTestCatalog) StoredTitle(_ context.Context, key core.RatingKey) (*core.Title, error) {
	switch key.Kind() {
	case core.KindShow:
		return &core.Title{Key: key, Type: core.TypeShow, IDs: core.IDs{TMDB: key.TMDB()}}, nil
	case core.KindEpisode:
		return &core.Title{Key: key, Type: core.TypeEpisode, IDs: core.IDs{TMDB: 99}}, nil
	}
	return &core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: key.TMDB()}, Runtime: 100 * time.Minute}, nil
}

func TestTraktProgressImport(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Date(2026, 2, 3, 4, 0, 0, 0, time.UTC)
	now := start
	old := start.Add(-time.Hour)
	st := state.New(db, state.Options{Now: func() time.Time { return now }})
	var phase atomic.Int32
	movie := func(id, tmdb int64, at time.Time, playback bool, progress float64) progressItem {
		item := progressItem{ID: id, Movie: traktTitle{Title: "Film", IDs: traktIDs{Trakt: tmdb + 1000, TMDB: tmdb}}}
		if playback {
			item.Paused, item.Progress = at, progress
		} else {
			item.Watched = at
		}
		return item
	}
	first := movie(11, 1, start.Add(10*time.Second), false, 0)
	episode := progressItem{ID: 31, Watched: old, Show: traktTitle{IDs: traktIDs{TMDB: 42}}}
	episode.Episode.IDs = traktIDs{Trakt: 101, TMDB: 99}
	episode.Episode.Season, episode.Episode.Number = 1, 2
	older := movie(10, 2, old, false, 0)
	newest := movie(12, 3, start.Add(2*time.Minute), false, 0)
	backdated := movie(13, 8, old.Add(-time.Minute), false, 0)
	// Repeat plays span three pages without growing the local catalogue.
	longHistory := []progressItem{newest}
	for i := range 2 * progressPageSize {
		longHistory = append(longHistory, movie(int64(100+i), 1, start.Add(110*time.Second-time.Duration(i)*time.Millisecond), false, 0))
	}
	longHistory = append(longHistory, movie(1000, 9, start.Add(time.Minute), false, 0))
	editedHistory := append([]progressItem{movie(1001, 3, start.Add(90*time.Minute), false, 0)}, longHistory[:len(longHistory)-1]...)
	editedHistory = append(editedHistory, backdated)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respond := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		p := phase.Load()
		switch r.URL.Path {
		case "/sync/last_activities":
			watched, paused := start.Add(time.Minute), start.Add(time.Minute)
			if p >= 2 {
				watched = start.Add(3 * time.Minute)
			}
			if p == 5 {
				watched = start.Add(85 * time.Minute)
			} else if p > 5 {
				watched = start.Add(95 * time.Minute)
			}
			respond(progressActivities{Movies: activityTimes{Watched: watched, Paused: paused}, Episodes: activityTimes{Watched: start}})
		case "/sync/history/episodes":
			if p != 0 && p != 1 {
				t.Errorf("unexpected episode history read in phase %d", p)
			}
			respond([]progressItem{episode})
		case "/sync/history/movies":
			switch {
			case p == 0:
				w.Header().Set("X-Pagination-Item-Count", "2")
				respond([]progressItem{first, older})
			case p == 1:
				respond([]progressItem{first})
			case p == 2 && r.URL.Query().Get("page") == "1":
				w.Header().Set("X-Pagination-Item-Count", "3")
				w.Header().Set("X-Pagination-Page-Count", "2")
				respond([]progressItem{newest, first})
			case p == 2 && r.URL.Query().Get("page") == "2":
				// The net count and old head alone suggest a pure append.
				w.Header().Set("X-Pagination-Item-Count", "3")
				w.Header().Set("X-Pagination-Page-Count", "2")
				respond([]progressItem{backdated})
			case p >= 5:
				items := longHistory
				if p > 5 {
					items = editedHistory
				}
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				offset := (page - 1) * progressPageSize
				if page < 1 || offset >= len(items) || p == 6 && page > 2 {
					t.Errorf("unexpected history page %d in phase %d", page, p)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("X-Pagination-Item-Count", strconv.Itoa(len(items)))
				w.Header().Set("X-Pagination-Page-Count", strconv.Itoa((len(items)+progressPageSize-1)/progressPageSize))
				respond(items[offset:min(offset+progressPageSize, len(items))])
			default:
				t.Errorf("history read outside its changed prefix in phase %d", p)
				w.WriteHeader(http.StatusBadRequest)
			}
		case "/sync/playback/movies":
			switch p {
			case 0:
				respond([]progressItem{
					movie(21, 4, start.Add(10*time.Second), true, 40),
					movie(22, 5, old, true, 20),
					movie(23, 6, old, true, 50),
					movie(24, 99, old, true, 50),
					movie(25, 7, old, true, 50),
				})
			case 3, 7:
				respond([]progressItem{})
			default:
				t.Errorf("untouched playback fetched in phase %d", p)
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("unexpected Trakt route %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	catalog := &progressTestCatalog{}
	c := New(Options{Config: config.Trakt{Enabled: true, ClientID: "fixture"}, DB: db,
		State: st, ProgressCatalog: catalog, BaseURL: server.URL,
		Now: func() time.Time { return now },
		PlaybackActivity: func(context.Context, int64) map[core.RatingKey]time.Time {
			return map[core.RatingKey]time.Time{core.MovieKey(7): start}
		},
	})
	defer c.Close()
	if err := c.saveTokens(ctx, Tokens{UserID: 1, AccessToken: "fixture"}); err != nil {
		t.Fatal(err)
	}
	tokens, _, err := c.Tokens(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Scrobble(ctx, 1, core.MovieKey(1)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{4, 5} {
		if err := st.Progress(ctx, 1, core.MovieKey(id), 30*time.Minute, 100*time.Minute, "paused"); err != nil {
			t.Fatal(err)
		}
	}
	// A delayed stop for a previous position must not replace the newer
	// local resume, even when Trakt timestamps the stop later than Ether.
	c.recordProgressEcho(ctx, 1, core.MovieKey(4), tokens.linkID, true, 40)
	unsub := c.SubscribeTo(st)
	status := func(id int64) core.WatchStatus {
		t.Helper()
		got, err := st.Get(ctx, 1, core.MovieKey(id))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	check := func(p int32) {
		t.Helper()
		phase.Store(p)
		now = start.Add(time.Duration(p+1) * 10 * time.Minute)
		if p >= 3 {
			now = start.Add(time.Duration(p-2)*10*time.Minute + time.Hour)
		}
		if p == 7 {
			now = start.Add(150 * time.Minute)
		}
		if err := c.checkProgress(ctx, 1, p == 1); err != nil {
			t.Fatal(err)
		}
	}
	check(0)
	if !status(1).LastViewedAt.Equal(start) || status(4).ViewOffset != 30*time.Minute || status(5).ViewOffset != 30*time.Minute || status(7).ViewOffset != 0 {
		t.Fatal("local watch, scrobble echo or newer local playback was overwritten")
	}
	if status(2).ViewCount == 0 || status(6).ViewOffset != 50*time.Minute {
		t.Fatal("remote watch or resume was not imported")
	}
	syncStatus, err := c.progressStatus(ctx, 1)
	if err != nil || syncStatus.UnmatchedCount != 1 {
		t.Fatalf("unmatched status: %+v, %v", syncStatus, err)
	}
	watchedEpisode, err := st.Get(ctx, 1, core.EpisodeKey(42, 1, 2))
	if err != nil || watchedEpisode.ViewCount == 0 {
		t.Fatalf("episode was not materialized and imported in one check: %+v, %v", watchedEpisode, err)
	}
	catalog.movie99 = true
	check(1)
	if status(2).ViewCount != 0 {
		t.Fatal("manual check missed a deletion with unchanged history activity")
	}
	if status(99).ViewOffset != 50*time.Minute {
		t.Fatal("unchanged playback was not matched again")
	}
	check(2)
	if status(3).ViewCount == 0 || status(8).ViewCount == 0 || status(2).ViewCount != 0 {
		t.Fatal("history reconciliation missed the new head, older deletion, or backdated addition")
	}
	unsub()
	if err := st.Progress(ctx, 1, core.MovieKey(5), 45*time.Minute, 100*time.Minute, "paused"); err != nil {
		t.Fatal(err)
	}
	defer c.SubscribeTo(st)()
	check(3)
	check(4) // Same paused_at. The successful hourly read must not repeat yet.
	if status(5).ViewOffset != 45*time.Minute {
		t.Fatal("a disappeared playback entry erased local activity since the previous snapshot")
	}
	if status(6).ViewOffset != 0 {
		t.Fatal("hourly playback reconciliation missed a removal with unchanged paused_at")
	}
	check(5)
	check(6)
	if status(9).ViewCount == 0 {
		t.Fatal("the bounded overlap should defer evaluation of an older play to the audit")
	}
	check(7)
	if status(9).ViewCount != 0 {
		t.Fatal("the audit missed a deletion beyond an otherwise matching overlap")
	}
	if len(c.queue) != 0 || importQueueCount(t, c) != 0 {
		t.Fatal("imported account changes were queued for upload")
	}
}

func TestProgressSnapshotItemCount(t *testing.T) {
	const actual, stale, pages = 10494, 10480, 42
	watched := time.Date(2026, 2, 3, 4, 0, 0, 0, time.UTC)
	items := make([]progressItem, actual)
	for i := range items {
		items[i] = progressItem{ID: int64(actual - i), Watched: watched, Paused: watched}
		items[i].Episode.IDs.Trakt = 1 // Repeated plays of the same episode still count separately.
	}
	items[actual-1].Episode.IDs.Trakt = 2
	// The first page's stale count and the previous head would permit an
	// append if the overlap on page two validated against that stale count.
	prior := historyCursor{head: items[1].ID, total: stale - 1, overlapDigest: historyDigest(items[1:1+historyOverlap], "episodes")}
	for _, tc := range []struct {
		name          string
		playback      bool
		first         int
		second        int
		reportedPages int
		breakAt       int
		batch         []progressItem
		wantErr       bool
	}{
		{name: "stale first and final counts", first: stale, second: actual, reportedPages: pages},
		{name: "stale middle count", first: actual, second: stale, reportedPages: pages},
		// Trakt can report more plays than the listing returns. The completed
		// scan is authoritative, so this must import rather than fail forever.
		{name: "inflated history count", first: stale, second: actual + 1, reportedPages: pages},
		{name: "history count matches first full page", first: progressPageSize, second: actual},
		{name: "reported last history page is full", first: stale, second: actual, reportedPages: pages - 1},
		{name: "duplicate play", first: stale, second: actual, reportedPages: pages, breakAt: 2, batch: items[:progressPageSize], wantErr: true},
		{name: "empty intermediate page", first: stale, second: actual, reportedPages: pages, breakAt: 2, batch: []progressItem{}, wantErr: true},
		{name: "playback count changes", playback: true, first: stale, second: actual, reportedPages: pages, wantErr: true},
		{name: "playback final count mismatch", playback: true, first: 2, reportedPages: 1, breakAt: 1, batch: items[:1], wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := store.OpenMemory(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			section := progressSection{media: "episodes", playback: tc.playback}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if r.URL.Path != "/sync/"+section.path() || r.URL.Query().Get("limit") != strconv.Itoa(progressPageSize) || page < 1 || page > pages {
					t.Errorf("unexpected Trakt request %s", r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				count := tc.first
				if page == 2 {
					count = tc.second
				}
				w.Header().Set("X-Pagination-Item-Count", strconv.Itoa(count))
				if tc.reportedPages > 0 {
					w.Header().Set("X-Pagination-Page-Count", strconv.Itoa(tc.reportedPages))
				}
				offset := (page - 1) * progressPageSize
				batch := items[offset:min(offset+progressPageSize, actual)]
				if page == tc.breakAt {
					batch = tc.batch
				}
				if err := json.NewEncoder(w).Encode(batch); err != nil {
					t.Errorf("encode page %d: %v", page, err)
				}
			}))
			defer server.Close()
			c := New(Options{Config: config.Trakt{Enabled: true, ClientID: "fixture"}, DB: db, BaseURL: server.URL})
			defer c.Close()
			if err := c.saveTokens(ctx, Tokens{UserID: 1, AccessToken: "fixture"}); err != nil {
				t.Fatal(err)
			}
			tokens, _, err := c.Tokens(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			imp := progressImport{client: c, userID: 1, link: tokens.linkID}
			got, err := imp.fetchSection(ctx, section, prior, false)
			if tc.wantErr {
				if err == nil || err.Error() != "trakt: progress snapshot changed during pagination" {
					t.Fatalf("expected inconsistent snapshot error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !got.full || got.total != actual || got.items[2].ID != items[actual-1].ID {
				t.Fatalf("expected a complete %d-play snapshot including the final episode, got full=%v total=%d final play=%d", actual, got.full, got.total, got.items[2].ID)
			}
		})
	}
}
