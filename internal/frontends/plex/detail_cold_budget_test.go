package plex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type coldDetailProvider struct {
	catalog.TMDB
	release          chan struct{}
	started          *atomic.Int64
	firstFill        chan struct{}
	lastSeasonCalls  atomic.Int64
	priorSeasonCalls atomic.Int64
	trackedSeasons   [2]int
	shows            atomic.Int64
	mu               sync.Mutex
	seasons          map[int]int
	seasonCount      int
	backgroundSize   int
	seasonDate       string
	staleCounts      bool
	showErr          error
	showStarted      chan struct{}
	showRelease      chan struct{}
	seasonErr        error
	missingSpecials  bool
}

func (p *coldDetailProvider) episodeCount(season int) int {
	if p.backgroundSize > 0 && season != p.trackedSeasons[0] && season != p.trackedSeasons[1] {
		return p.backgroundSize
	}
	return 40
}

func (p *coldDetailProvider) TVDetails(ctx context.Context, id int64) (*tmdb.TVDetails, error) {
	if p.shows.Add(1) == 1 && p.showStarted != nil {
		close(p.showStarted)
	}
	if p.showRelease != nil {
		select {
		case <-p.showRelease:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if p.showErr != nil {
		return nil, p.showErr
	}
	d := &tmdb.TVDetails{TVShow: tmdb.TVShow{ID: id, Name: "Cold Show", FirstAirDate: "2000-01-01"}, NumberOfSeasons: p.seasonCount, Status: "Ended"}
	if p.missingSpecials {
		d.Seasons = append(d.Seasons, tmdb.SeasonSummary{SeasonNumber: 0, Name: "Specials", EpisodeCount: 1})
	}
	seasonDate := p.seasonDate
	if seasonDate == "" {
		seasonDate = "2000-01-01"
	}
	for n := 1; n <= p.seasonCount; n++ {
		count := p.episodeCount(n)
		d.NumberOfEpisodes += count
		if p.staleCounts && n <= 2 {
			count += 3 - 2*n
		}
		d.Seasons = append(d.Seasons, tmdb.SeasonSummary{SeasonNumber: n, Name: fmt.Sprint("Season ", n), AirDate: seasonDate, EpisodeCount: count})
	}
	return d, nil
}
func (p *coldDetailProvider) SeasonDetails(ctx context.Context, id int64, n int) (*tmdb.SeasonDetails, error) {
	if n == p.trackedSeasons[0] {
		p.lastSeasonCalls.Add(1)
	}
	if n == p.trackedSeasons[1] {
		p.priorSeasonCalls.Add(1)
	}
	if p.started != nil && p.started.Add(1) == 1 {
		close(p.firstFill)
	}
	if n != p.trackedSeasons[0] && n != p.trackedSeasons[1] {
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.mu.Lock()
	p.seasons[n]++
	p.mu.Unlock()
	if n == 0 && p.missingSpecials {
		return nil, core.ErrNotFound
	}
	if p.seasonErr != nil {
		return nil, p.seasonErr
	}
	d := &tmdb.SeasonDetails{SeasonNumber: n, Name: fmt.Sprint("Season ", n), AirDate: "2000-01-01"}
	for e := 1; e <= p.episodeCount(n); e++ {
		date := "2000-01-01"
		if p.staleCounts && n == 1 {
			switch e {
			case 39:
				date = ""
			case 40:
				date = "2120-01-01"
			}
		}
		d.Episodes = append(d.Episodes, tmdb.Episode{SeasonNumber: n, EpisodeNumber: e, Name: fmt.Sprint("Episode ", e), AirDate: date, ShowID: id})
	}
	return d, nil
}

func TestColdDetailFamilyBudget(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		local        bool
	}{
		{name: "local=false"},
		{name: "local=true", local: true},
		{name: "children", suffix: "/children"},
		{name: "local=false/grandchildren", suffix: "/grandchildren"},
		{name: "local=true/grandchildren", suffix: "/grandchildren", local: true},
		{name: "local=false/allLeaves", suffix: "/allLeaves"},
		{name: "local=true/allLeaves", suffix: "/allLeaves", local: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suffix, local := tc.suffix, tc.local
			db := store.OpenTest(t)
			explicitLeaves := suffix == "/grandchildren" || suffix == "/allLeaves"
			seasonList := suffix == "/children"
			seasonCount := 30
			if explicitLeaves {
				seasonCount = 2
			}
			p := &coldDetailProvider{release: make(chan struct{}), seasons: map[int]int{}, seasonCount: seasonCount, staleCounts: seasonList}
			c, err := catalog.New(db, p, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return fixedNow }))
			if err != nil {
				t.Fatal(err)
			}
			if local && !explicitLeaves && !seasonList {
				p.trackedSeasons = [2]int{30, 29}
				// This case checks admission and deduplication across 30 season
				// jobs. Only the two explicitly opened seasons need full payloads.
				// The season-list case exercises all 1,200 episodes for counts.
				p.backgroundSize = 1
			}
			t.Cleanup(c.Close)
			release := sync.OnceFunc(func() { close(p.release) })
			if explicitLeaves {
				release()
			}
			show := core.ShowKey(7331)
			watch := state.New(db, state.Options{})
			fixtureFor := func(local bool) *fixture {
				f := newFixture(func(d *testServerDeps) {
					d.Catalog = c
					d.State = watch
					d.DB = db
					d.DisableEnrichment = true
					d.Recommender = nil
					d.HomeCache = &testHomeCache{NoProviderWait: func(ctx context.Context) context.Context {
						if local {
							return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
						}
						return ctx
					}}
				})
				t.Cleanup(func() { f.srv.Close() })
				return f
			}
			f := fixtureFor(local)
			expectProvisional := seasonList
			request := func(f *fixture, route string) *store.QueryStats {
				ctx, stats := store.WithQueryStats(reqmemo.With(context.Background()))
				r := httptest.NewRequest("GET", route, nil).WithContext(ctx)
				r.Header.Set("X-Plex-Token", ownerToken)
				r.Header.Set("Accept", "application/json")
				w := httptest.NewRecorder()
				f.srv.ServeHTTP(w, r)
				if w.Code != 200 {
					t.Fatalf("%s: status=%d %s", route, w.Code, w.Body)
				}
				if seasonList {
					if stats.Writes() != 0 {
						t.Fatalf("season list made %d writes", stats.Writes())
					}
					var result struct {
						MediaContainer struct {
							pageContainer
							Nocache bool `json:"nocache"`
						}
					}
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
						t.Fatal(err)
					}
					if got := len(result.MediaContainer.Metadata); got != seasonCount {
						t.Fatalf("season list has %d seasons, want %d", got, seasonCount)
					}
					if noStore := w.Header().Get("Cache-Control") == "no-store"; noStore != expectProvisional || !result.MediaContainer.Nocache {
						t.Fatalf("provisional=%t: cache-control=%q nocache=%t", expectProvisional, w.Header().Get("Cache-Control"), result.MediaContainer.Nocache)
					}
					for _, season := range result.MediaContainer.Metadata {
						want := 40
						switch season.RatingKey {
						case core.SeasonKey(7331, 1).String():
							want = 38
							if expectProvisional {
								want = 41
							}
						case core.SeasonKey(7331, 2).String():
							if expectProvisional {
								want = 39
							}
						}
						wantLeaves(t, season.RatingKey, season, want, 0)
					}
					if len(result.MediaContainer.Directory) != 1 {
						t.Fatalf("expected an All episodes entry, got %+v", result.MediaContainer.Directory)
					}
					want := seasonCount*40 - 2
					if expectProvisional {
						want = seasonCount * 40
					}
					wantLeaves(t, "All episodes", result.MediaContainer.Directory[0], want, 0)
				}
				if explicitLeaves {
					var result struct {
						MediaContainer struct{ Size int }
					}
					if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.MediaContainer.Size != seasonCount*40 {
						t.Fatalf("%s: first response has %d episodes, decode error %v", route, result.MediaContainer.Size, err)
					}
				}
				return stats
			}
			path := "/library/metadata/" + show.String() + suffix
			if seasonList {
				// Both policies render the provisional summaries while the same
				// provider fill is held, then render its completed mirror.
				localFixture := fixtureFor(true)
				request(f, path)
				request(localFixture, path)
				release()
				c.WaitRefreshes()
				expectProvisional = false
				request(f, path)
				request(localFixture, path)
				c.WaitRefreshes()
				if p.shows.Load() != 1 {
					t.Fatalf("show fetched %d times", p.shows.Load())
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				if len(p.seasons) != seasonCount {
					t.Fatalf("mirrored %d seasons, want %d", len(p.seasons), seasonCount)
				}
				for season, calls := range p.seasons {
					if calls != 1 {
						t.Errorf("season %d fetched %d times", season, calls)
					}
				}
				return
			}
			call := func(route string) *store.QueryStats { return request(f, route) }
			call(path)
			if !local || explicitLeaves {
				return
			}
			if p.shows.Load() != 1 || p.lastSeasonCalls.Load() != 0 || p.priorSeasonCalls.Load() != 0 {
				t.Fatalf("cold show provider calls=%d, last season calls=%d, prior season calls=%d", p.shows.Load(), p.lastSeasonCalls.Load(), p.priorSeasonCalls.Load())
			}
			// The first response already published the show. Repeat opens
			// reuse it while the provider still holds background seasons.
			var opened sync.WaitGroup
			for range 4 {
				opened.Add(1)
				go func() {
					defer opened.Done()
					stats := call(path)
					if stats.Writes() != 0 {
						t.Errorf("concurrent repeat: writes=%d", stats.Writes())
					}
				}()
			}
			opened.Wait()
			repeat := call(path)
			if p.shows.Load() != 1 || repeat.Writes() != 0 {
				t.Fatalf("repeat view: show calls=%d writes=%d", p.shows.Load(), repeat.Writes())
			}
			// Season 30 has priority while background seasons 1–6 are held.
			seasonPath := "/library/metadata/" + core.SeasonKey(7331, 30).String() + "/children"
			_ = call(seasonPath)
			if p.lastSeasonCalls.Load() != 1 {
				t.Fatalf("cold season calls=%d", p.lastSeasonCalls.Load())
			}
			again := call(seasonPath)
			if p.lastSeasonCalls.Load() != 1 || again.Writes() != 0 {
				t.Fatalf("stored season calls=%d writes=%d", p.lastSeasonCalls.Load(), again.Writes())
			}
			episodePath := "/library/metadata/" + core.EpisodeKey(7331, 29, 1).String()
			_ = call(episodePath)
			if p.priorSeasonCalls.Load() != 1 {
				t.Fatalf("cold episode calls=%d", p.priorSeasonCalls.Load())
			}
			episode := call(episodePath)
			if p.priorSeasonCalls.Load() != 1 || episode.Writes() != 0 {
				t.Fatalf("repeat episode calls=%d writes=%d", p.priorSeasonCalls.Load(), episode.Writes())
			}
			release()
			c.WaitRefreshes()
			finished := call(seasonPath)
			if p.lastSeasonCalls.Load() != 1 || finished.Writes() != 0 {
				t.Fatalf("finished season calls=%d writes=%d", p.lastSeasonCalls.Load(), finished.Writes())
			}
			if p.shows.Load() != 1 {
				t.Fatalf("show job fetched show %d times", p.shows.Load())
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			for n, calls := range p.seasons {
				if calls != 1 {
					t.Errorf("season %d fetched %d times", n, calls)
				}
			}
			if len(p.seasons) != 30 {
				t.Errorf("background filled %d seasons", len(p.seasons))
			}
		})
	}
}

// Children serves season summaries while episode fills are still queued.
func TestColdShowChildrenKeepsStartedFills(t *testing.T) {
	const seasonCount = 8
	p := &coldDetailProvider{
		release:     make(chan struct{}),
		started:     &atomic.Int64{},
		firstFill:   make(chan struct{}),
		seasons:     map[int]int{},
		seasonCount: seasonCount,
	}
	db := store.OpenTest(t)
	c, err := catalog.New(db, p, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	show := core.ShowKey(7331)
	// Publish the show and summaries before holding the season payloads.
	if _, err := c.Get(core.WithColdDetail(t.Context(), show), show); err != nil {
		t.Fatal(err)
	}
	f := newFixture(func(d *testServerDeps) {
		d.Catalog = c
		d.State = state.New(db, state.Options{})
		d.DB = db
		d.DisableEnrichment = true
		d.Recommender = nil
	})
	release := sync.OnceFunc(func() { close(p.release) })
	t.Cleanup(func() { f.srv.Close() })
	call := func(ctx context.Context) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/library/metadata/"+show.String()+"/children", nil)
		r.Header.Set("X-Plex-Token", ownerToken)
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		f.srv.ServeHTTP(w, r)
		return w
	}

	first := call(t.Context())
	fillCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	select {
	case <-p.firstFill:
	case <-fillCtx.Done():
		t.Fatal("background fill did not begin")
	}
	if first.Code != http.StatusOK || first.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("slow season fill responded %d, want 200 no-store: %s", first.Code, first.Body)
	}
	var result struct{ MediaContainer pageContainer }
	if err := json.Unmarshal(first.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if got := len(result.MediaContainer.Metadata); got != seasonCount {
		t.Fatalf("first response listed %d seasons, want all %d stored summaries", got, seasonCount)
	}
	if got := p.started.Load(); got == 0 || got >= seasonCount {
		t.Fatalf("started %d of %d fills before the deadline, want some still queued", got, seasonCount)
	}

	release()
	c.WaitRefreshes()
	if got := p.started.Load(); got != seasonCount {
		t.Fatalf("background filled %d of %d seasons before retry", got, seasonCount)
	}
	next := call(t.Context())
	if next.Code != http.StatusOK {
		t.Fatalf("retry responded %d: %s", next.Code, next.Body)
	}
	result.MediaContainer = pageContainer{}
	if err := json.Unmarshal(next.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if got := len(result.MediaContainer.Metadata); got != seasonCount {
		t.Fatalf("retry listed %d seasons, want %d", got, seasonCount)
	}
	for _, season := range result.MediaContainer.Metadata {
		wantLeaves(t, season.RatingKey, season, 40, 0)
	}
	if got := len(result.MediaContainer.Directory); got != 1 {
		t.Fatalf("retry listed %d directories, want All episodes", got)
	}
	wantLeaves(t, "All episodes", result.MediaContainer.Directory[0], seasonCount*40, 0)
	if got := p.started.Load(); got != seasonCount {
		t.Fatalf("retry started %d more season fills", got-seasonCount)
	}
}

func TestColdShowChildrenListsSeasonAfterUndatedSpecialsNotFound(t *testing.T) {
	release := make(chan struct{})
	close(release)
	p := &coldDetailProvider{
		release: release, seasons: map[int]int{}, seasonCount: 1, missingSpecials: true,
	}
	db := store.OpenTest(t)
	c, err := catalog.New(db, p, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	f := newFixture(func(d *testServerDeps) {
		d.Catalog = c
		d.State = state.New(db, state.Options{})
		d.DB = db
		d.DisableEnrichment = true
		d.Recommender = nil
	})
	t.Cleanup(func() { f.srv.Close() })
	show := core.ShowKey(7331)
	first := coldShowRequest(t.Context(), f.srv, show, "/children")
	if first.Code != http.StatusOK {
		t.Fatalf("first request status=%d, want 200: %s", first.Code, first.Body)
	}
	c.WaitRefreshes()

	w := coldShowRequest(t.Context(), f.srv, show, "/children")
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200: %s", w.Code, w.Body)
	}
	var result struct{ MediaContainer pageContainer }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	seasons := result.MediaContainer.Metadata
	if len(seasons) != 1 || seasons[0].RatingKey != core.SeasonKey(7331, 1).String() {
		t.Fatalf("expected season 1 only: %s", w.Body)
	}
	wantLeaves(t, seasons[0].RatingKey, seasons[0], 40, 0)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seasons[0] != 1 || p.seasons[1] != 1 {
		t.Fatalf("expected one provider call per season, got %v", p.seasons)
	}
}

func TestColdShowPublicationFailureKeepsStoredSummary(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"provider unavailable", errors.New("provider unavailable"), http.StatusServiceUnavailable},
		{"provider not found", core.ErrNotFound, http.StatusNotFound},
	} {
		for _, stored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stored=%t", tc.name, stored), func(t *testing.T) {
				p := &coldDetailProvider{showErr: tc.err}
				f, _, show := coldShowFixture(t, p, stored)
				want := tc.code
				if stored {
					want = http.StatusOK
				}
				for _, suffix := range []string{"/children", "", "/allLeaves"} {
					w := coldShowRequest(t.Context(), f.srv, show, suffix)
					if stored && suffix == "/allLeaves" {
						mc := readPendingDetailResponse(t, w).MediaContainer
						if mc.Size != 0 || len(mc.Metadata) != 0 || len(mc.Directory) != 0 {
							t.Fatalf("expected an empty pending episode list, got %s", w.Body)
						}
						continue
					}
					if stored && suffix == "" {
						assertColdMetadata(t, w, []core.RatingKey{show}, []string{"Listed show"})
					}
					if w.Code != want {
						t.Fatalf("%s: status=%d, want %d: %s", suffix, w.Code, want, w.Body)
					}
					if want == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
						t.Fatalf("%s: missing Retry-After", suffix)
					}
				}
				if p.shows.Load() != 1 {
					t.Fatalf("provider called %d times during the miss cooldown", p.shows.Load())
				}
			})
		}
	}
}

func TestColdShowSummaryServesWhilePublicationIsInFlight(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("stored=%t", stored), func(t *testing.T) {
			p := &coldDetailProvider{showStarted: make(chan struct{}), showRelease: make(chan struct{})}
			f, c, show := coldShowFixture(t, p, stored)
			startCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				coldShowRequest(startCtx, f.srv, show, "/children")
			}()
			defer func() {
				close(p.showRelease)
				<-finished
			}()
			select {
			case <-p.showStarted:
			case <-startCtx.Done():
				t.Fatal("show publication did not start")
			}

			season := core.SeasonKey(show.TMDB(), 1)
			first, second := core.EpisodeKey(show.TMDB(), 1, 1), core.EpisodeKey(show.TMDB(), 1, 2)
			if stored {
				released := fixedNow.Add(-24 * time.Hour)
				for _, title := range []core.Title{
					{Key: season, ShowKey: show, ParentKey: show, Type: core.TypeSeason, Season: 1, Title: "Stored season", SeasonTitle: "Stored season", Released: released, ChildCount: 2},
					{Key: second, ShowKey: show, ParentKey: season, Type: core.TypeEpisode, Season: 1, Episode: 2, Title: "Second episode", Released: released},
					{Key: first, ShowKey: show, ParentKey: season, Type: core.TypeEpisode, Season: 1, Episode: 1, Title: "First episode", Released: released},
				} {
					if err := c.UpsertDetailedTitle(t.Context(), title); err != nil {
						t.Fatal(err)
					}
				}
			}

			// Use the router directly so this request's zero publication
			// allowance expires while the provider remains held at the gate.
			ctx := core.WithColdPublicationWait(t.Context(), 0)
			for _, suffix := range []string{"/children", "", "/allLeaves"} {
				w := coldShowRequest(ctx, f.srv.router, show, suffix)
				if !stored {
					mc := readPendingDetailResponse(t, w).MediaContainer
					if mc.Size != 0 || len(mc.Metadata) != 0 || len(mc.Directory) != 0 {
						t.Fatalf("%s: expected an empty pending container, got %s", suffix, w.Body)
					}
					continue
				}
				switch suffix {
				case "/children":
					readPendingDetailResponse(t, w)
					assertColdMetadata(t, w, []core.RatingKey{season}, []string{"Stored season"})
				case "":
					assertColdMetadata(t, w, []core.RatingKey{show}, []string{"Listed show"})
				case "/allLeaves":
					assertColdMetadata(t, w, []core.RatingKey{first, second}, []string{"First episode", "Second episode"})
				}
			}
			if p.shows.Load() != 1 {
				t.Fatalf("show fetched %d times while publication was in flight", p.shows.Load())
			}
		})
	}
}

func TestColdAllLeavesServesPublishedShowAfterSeasonFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"provider unavailable", errors.New("provider unavailable"), http.StatusServiceUnavailable},
		{"provider not found", core.ErrNotFound, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			close(release)
			p := &coldDetailProvider{release: release, seasonCount: 1, seasonErr: tc.err, seasons: map[int]int{}}
			f, c, show := coldShowFixture(t, p, true)
			for range 2 {
				w := coldShowRequest(t.Context(), f.srv, show, "/allLeaves")
				if w.Code != tc.code {
					t.Fatalf("status=%d, want %d: %s", w.Code, tc.code, w.Body)
				}
				if tc.code == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
					t.Fatal("missing Retry-After")
				}
				if tc.code == http.StatusServiceUnavailable {
					mc := readPendingDetailStatus(t, w, http.StatusServiceUnavailable).MediaContainer
					if mc.Size != 0 || len(mc.Metadata) != 0 || len(mc.Directory) != 0 {
						t.Fatalf("expected an empty pending container, got %s", w.Body)
					}
				}
				c.WaitRefreshes()
			}
			assertColdMetadata(t, coldShowRequest(t.Context(), f.srv, show, ""), []core.RatingKey{show}, []string{"Cold Show"})
			c.WaitRefreshes()
			if p.shows.Load() != 1 {
				t.Fatalf("show fetched %d times during the miss cooldown", p.shows.Load())
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.seasons[1] != 1 {
				t.Fatalf("season fetched %d times during the miss cooldown", p.seasons[1])
			}
		})
	}
}

func TestColdShowOpenThenAllLeavesWaitsForEpisodes(t *testing.T) {
	p := &coldDetailProvider{
		release: make(chan struct{}), seasonCount: 1, seasons: map[int]int{},
		started: &atomic.Int64{}, firstFill: make(chan struct{}),
	}
	f, c, show := coldShowFixture(t, p, false)
	release := sync.OnceFunc(func() { close(p.release) })
	defer release()

	assertColdMetadata(t, coldShowRequest(t.Context(), f.srv, show, ""), []core.RatingKey{show}, []string{"Cold Show"})
	fillCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	select {
	case <-p.firstFill:
	case <-fillCtx.Done():
		t.Fatal("cold show open did not start background season publication")
	}
	ctx := core.WithColdPublicationWait(t.Context(), 0)
	pending := coldShowRequest(ctx, f.srv.router, show, "/allLeaves")
	mc := readPendingDetailResponse(t, pending).MediaContainer
	if mc.Size != 0 || len(mc.Metadata) != 0 {
		t.Fatalf("expected an empty pending container, got %s", pending.Body)
	}

	release()
	leaves := coldShowRequest(t.Context(), f.srv, show, "/allLeaves")
	if leaves.Code != http.StatusOK {
		t.Fatalf("episode publication status=%d: %s", leaves.Code, leaves.Body)
	}
	var response struct{ MediaContainer pageContainer }
	if err := json.Unmarshal(leaves.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.MediaContainer.Size != 40 || len(response.MediaContainer.Metadata) != 40 ||
		response.MediaContainer.Metadata[0].RatingKey != core.EpisodeKey(show.TMDB(), 1, 1).String() {
		t.Fatalf("expected the published episodes, got %s", leaves.Body)
	}
	c.WaitRefreshes()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.shows.Load() != 1 || p.seasons[1] != 1 {
		t.Fatalf("expected one show and one season fetch, got %d and %d", p.shows.Load(), p.seasons[1])
	}
}

func TestColdShowWithOnlyFutureSeasonsReusesSuccessfulFetch(t *testing.T) {
	p := &coldDetailProvider{seasonCount: 1, seasonDate: "2120-01-01", seasons: map[int]int{}}
	f, c, show := coldShowFixture(t, p, false)
	for range 3 {
		w := coldShowRequest(t.Context(), f.srv, show, "/children")
		assertColdMetadata(t, w, nil, nil)
		c.WaitRefreshes()
	}
	leaves := coldShowRequest(t.Context(), f.srv, show, "/allLeaves")
	assertColdMetadata(t, leaves, nil, nil)
	var response pendingDetailResponse
	if err := json.Unmarshal(leaves.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if leaves.Header().Get("Cache-Control") == "no-store" || response.MediaContainer.Nocache {
		t.Fatalf("upcoming show returned an uncacheable list: %s", leaves.Body)
	}
	if p.shows.Load() != 1 {
		t.Fatalf("show fetched %d times with a fresh snapshot and no listable seasons", p.shows.Load())
	}
}

func assertColdMetadata(t *testing.T, w *httptest.ResponseRecorder, keys []core.RatingKey, titles []string) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200: %s", w.Code, w.Body)
	}
	var response pendingDetailResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	got := response.MediaContainer.Metadata
	if len(got) != len(keys) {
		t.Fatalf("got %d metadata rows, want %d: %s", len(got), len(keys), w.Body)
	}
	for i, key := range keys {
		if got[i].RatingKey != key.String() || got[i].Title != titles[i] {
			t.Fatalf("metadata row %d = %+v, want key %s and title %q", i, got[i], key, titles[i])
		}
	}
}

func coldShowFixture(t *testing.T, p *coldDetailProvider, stored bool) (*fixture, *catalog.Catalog, core.RatingKey) {
	t.Helper()
	db := store.OpenTest(t)
	c, err := catalog.New(db, p, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	show := core.ShowKey(7331)
	if stored {
		if err := c.UpsertTitle(t.Context(), core.Title{
			Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 7331}, Title: "Listed show",
			Released: fixedNow.Add(-24 * time.Hour),
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	f := newFixture(func(d *testServerDeps) {
		d.Catalog = c
		d.State = state.New(db, state.Options{})
		d.DB = db
		d.DisableEnrichment = true
		d.Recommender = nil
		d.HomeCache = &testHomeCache{NoProviderWait: func(ctx context.Context) context.Context {
			return core.WithLocalResponse(catalog.WithReadWaitBudget(ctx, 0))
		}}
	})
	t.Cleanup(func() { f.srv.Close() })
	return f, c, show
}

func coldShowRequest(ctx context.Context, handler http.Handler, show core.RatingKey, suffix string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/library/metadata/"+show.String()+suffix, nil)
	r.Header.Set("X-Plex-Token", ownerToken)
	r.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

type saturatedOrderCatalog struct {
	*fakeCatalog
}

func (*saturatedOrderCatalog) Grandchildren(context.Context, core.RatingKey) ([]core.Title, error) {
	return nil, core.ErrNotAvailable
}

func TestColdOrderedChildrenReturnsRetryWhenSeasonQueueIsFull(t *testing.T) {
	f := newFixture(func(d *testServerDeps) {
		c := d.Catalog.(*fakeCatalog)
		season := c.titles[bbS1.Key]
		season.SeasonSummaryOnly = true
		season.SeasonSummaryEpisodeCount = 7
		c.titles[season.Key] = season
		d.Catalog = &saturatedOrderCatalog{fakeCatalog: c}
	})
	t.Cleanup(func() { f.srv.Close() })
	for _, suffix := range []string{"/children", "/children?unwatched=1"} {
		w := coldShowRequest(t.Context(), f.srv, breakingBad.Key, suffix)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: status=%d, headers=%v, body=%s", suffix, w.Code, w.Header(), w.Body)
		}
	}
}

func TestColdAllLeavesDoesNotCachePartiallyPublishedShow(t *testing.T) {
	p := &coldDetailProvider{release: make(chan struct{}), seasonCount: 2, seasons: map[int]int{}}
	f, c, show := coldShowFixture(t, p, false)
	// Keep the provider held through shutdown. This case checks the partial
	// mirror, so releasing it in cleanup would enqueue an unused full fill.

	ctx := t.Context()
	firstSeason := core.SeasonKey(show.TMDB(), 1)
	secondSeason := core.SeasonKey(show.TMDB(), 2)
	firstEpisode := core.EpisodeKey(show.TMDB(), 1, 1)
	released := fixedNow.Add(-24 * time.Hour)
	for _, title := range []core.Title{
		{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: show.TMDB()}, Title: "Two seasons", Released: released, ChildCount: 2},
		{Key: firstSeason, ShowKey: show, ParentKey: show, Type: core.TypeSeason, Season: 1, Title: "Season 1", Released: released, ChildCount: 1},
		{Key: firstEpisode, ShowKey: show, ParentKey: firstSeason, Type: core.TypeEpisode, Season: 1, Episode: 1, Title: "First episode", Released: released},
	} {
		if err := c.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.UpsertTitle(ctx, core.Title{
		Key: secondSeason, ShowKey: show, ParentKey: show, Type: core.TypeSeason, Season: 2, Title: "Season 2", Released: released, ChildCount: 40,
	}, true); err != nil {
		t.Fatal(err)
	}

	ctx = core.WithColdPublicationWait(ctx, 0)
	leaves := coldShowRequest(ctx, f.srv.router, show, "/allLeaves")
	readPendingDetailResponse(t, leaves)
	assertColdMetadata(t, leaves, []core.RatingKey{firstEpisode}, []string{"First episode"})

	strict := core.WithCompleteEpisodeList(core.WithColdDetail(catalog.WithReadWaitBudget(ctx, 0), show), show)
	if _, err := c.Grandchildren(strict, show); !errors.Is(err, core.ErrDetailPending) || !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("complete episode read returned %v while season 2 was pending", err)
	}
}

func TestColdAllLeavesReturnsNotFoundForMissingShow(t *testing.T) {
	p := &coldDetailProvider{showErr: core.ErrNotFound}
	f, _, show := coldShowFixture(t, p, false)
	w := coldShowRequest(t.Context(), f.srv, show, "/allLeaves")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404: %s", w.Code, w.Body)
	}
}

func TestWarmAllLeavesCachesShowWithMissingUndatedSpecials(t *testing.T) {
	release := make(chan struct{})
	close(release)
	p := &coldDetailProvider{release: release, seasonCount: 1, missingSpecials: true, seasons: map[int]int{}}
	f, c, show := coldShowFixture(t, p, false)
	first := coldShowRequest(t.Context(), f.srv, show, "/children")
	if first.Code != http.StatusOK {
		t.Fatalf("initial children status=%d: %s", first.Code, first.Body)
	}
	c.WaitRefreshes()

	for _, now := range []time.Time{fixedNow, fixedNow.Add(2 * time.Minute)} {
		c.SetNow(func() time.Time { return now })
		leaves := coldShowRequest(t.Context(), f.srv, show, "/allLeaves")
		var response pendingDetailResponse
		if err := json.Unmarshal(leaves.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if leaves.Code != http.StatusOK || leaves.Header().Get("Cache-Control") == "no-store" ||
			response.MediaContainer.Nocache || len(response.MediaContainer.Metadata) != 40 {
			t.Fatalf("expected a cacheable list of 40 episodes, got %d: %s", leaves.Code, leaves.Body)
		}
		ctx := core.WithCompleteEpisodeList(t.Context(), show)
		if episodes, err := c.Grandchildren(ctx, show); err != nil || len(episodes) != 40 {
			t.Fatalf("complete episode read returned %d episodes, %v", len(episodes), err)
		}
		c.WaitRefreshes()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seasons[0] != 1 {
		t.Fatalf("expected one Specials lookup, got %d", p.seasons[0])
	}
}
