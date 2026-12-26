package availability

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

const followShow = "Small Town Test"

// followFixture is a weekly show under the playable gate with one TV feed:
// E01 aired a week ago, E02 airs tomorrow, E03 in eight days.
type followFixture struct {
	t         *testing.T
	ctx       context.Context
	db        *sql.DB
	cfg       config.Config
	cat       *catalog.Catalog
	res       *resolver.Service
	now       time.Time
	season    core.RatingKey
	e2, e3    core.Title
	feed      core.ReleaseFeed
	svc       *Service
	searchFn  func(context.Context, core.SearchRequest) ([]core.Release, error)
	verifyFn  func(context.Context, core.Title, core.Release) error
	mu        sync.Mutex
	posted    bool
	live      int // searches that could send indexer requests
	cached    int // searches restricted to cached answers
	searchLog []string
}

func newFollowFixture(t *testing.T, feedID string) *followFixture {
	t.Helper()
	x := &followFixture{t: t, ctx: context.Background(), db: store.OpenTest(t), now: time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)}
	x.cfg = config.Defaults(t.TempDir())
	x.cfg.Availability.Monitor = true
	x.cfg.Availability.Verify = false
	x.cfg.Availability.Debrid = false
	x.cfg.Availability.ShowMode = config.ModePlayable
	x.cfg.Usenet.Providers = []config.UsenetProvider{{Enabled: true, Host: "fake"}}
	var err error
	x.cat, err = catalog.New(x.db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	x.res = resolver.New(nil, nil, nil, x.cfg, resolver.Options{})
	t.Cleanup(func() { _ = x.res.Close() })
	const tmdb = 500
	showKey := core.ShowKey(tmdb)
	x.season = core.SeasonKey(tmdb, 1)
	episode := func(n int, released time.Time) core.Title {
		return core.Title{
			Key: core.EpisodeKey(tmdb, 1, n), Type: core.TypeEpisode, ShowKey: showKey, ShowTitle: followShow,
			ShowYear: 2026, Season: 1, Episode: n, Title: "Episode", Year: 2026, Language: "en", Released: released,
		}
	}
	x.e2, x.e3 = episode(2, x.now.Add(24*time.Hour)), episode(3, x.now.Add(8*24*time.Hour))
	for _, title := range []core.Title{
		{Key: showKey, Type: core.TypeShow, IDs: core.IDs{TMDB: tmdb, TVDB: 81189}, Title: followShow, Year: 2026, Language: "en", Released: x.now.Add(-14 * 24 * time.Hour)},
		{Key: x.season, Type: core.TypeSeason, ShowKey: showKey, ShowTitle: followShow, Season: 1, Title: "Season 1", Year: 2026, Language: "en", Released: x.now.Add(-14 * 24 * time.Hour)},
		episode(1, x.now.Add(-7*24*time.Hour)), x.e2, x.e3,
	} {
		if err := x.cat.UpsertTitle(x.ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	x.feed = core.ReleaseFeed{ID: feedID, Name: "NZB", Generation: "one", Protocol: core.ProtocolUsenet, Supported: true, DailyLimit: 1000}
	x.searchFn = func(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
		x.mu.Lock()
		defer x.mu.Unlock()
		if core.CachedIndexerSearch(ctx) {
			x.cached++
			return nil, core.ErrForegroundOnly
		}
		x.live++
		x.searchLog = append(x.searchLog, x.now.Format(time.RFC3339))
		if !x.posted || req.Title != followShow {
			return nil, nil
		}
		return []core.Release{{ID: "stt-e02", Name: "Small.Town.Test.S01E02.1080p.WEB-DL.x264", Protocol: core.ProtocolUsenet, Indexer: "NZB", Size: 2 << 30}}, nil
	}
	return x
}

func (x *followFixture) start() {
	x.t.Helper()
	verify := x.verifyFn
	if verify == nil {
		verify = func(_ context.Context, ep core.Title, r core.Release) error {
			if ep.Key == x.e2.Key && r.ID == "stt-e02" {
				return nil
			}
			return core.ErrArticleMissing
		}
	}
	svc, err := New(Deps{
		DB: x.db, Config: func() config.Config { return x.cfg }, Feeds: &fakeFeeds{sources: []core.ReleaseFeed{x.feed}}, Catalog: x.cat,
		Validator: followValidator{Service: x.res, verify: verify},
		// The same adapter the server wraps its indexer search in.
		Search: IndexerSearch(func(ctx context.Context, req core.SearchRequest) ([]core.Release, error) { return x.searchFn(ctx, req) }),
		Now:    func() time.Time { return x.now },
	})
	if err != nil {
		x.t.Fatal(err)
	}
	x.svc = svc
	x.t.Cleanup(svc.Close)
}

type followValidator struct {
	*resolver.Service
	verify func(context.Context, core.Title, core.Release) error
}

func (v followValidator) VerifyFeedCandidate(ctx context.Context, title *core.Title, release core.Release) error {
	return v.verify(ctx, *title, release)
}

func (x *followFixture) counts() (live, cached int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.live, x.cached
}

func (x *followFixture) nextAt() int64 {
	x.t.Helper()
	var next int64
	if err := x.db.QueryRowContext(x.ctx, `SELECT next_at FROM availability_season_reveal WHERE season_key=?`, int64(x.season)).Scan(&next); err != nil {
		x.t.Fatal(err)
	}
	return next
}

func (x *followFixture) gateOpen(ep core.Title) bool {
	x.t.Helper()
	var n int
	if err := x.db.QueryRowContext(x.ctx, `SELECT COUNT(*) FROM availability_gate WHERE rating_key=? AND closed=0`, int64(ep.Key)).Scan(&n); err != nil {
		x.t.Fatal(err)
	}
	return n > 0
}

// open is a viewer opening the season.
func (x *followFixture) open() {
	x.svc.RevealSeason(x.ctx, x.season)
	x.svc.bg.Wait()
}

// pass is one wake of the leader's follow timer.
func (x *followFixture) pass() time.Time { return x.svc.seasonRevisitPass(x.ctx) }

// An episode of a season a viewer is following airs and is posted, but no
// release feed lists it. Nobody opens the show. The follow timer, armed at
// the air time, searches live and the gate opens. Nothing polls in between.
func TestFollowedSeasonFindsAiredHiddenEpisode(t *testing.T) {
	x := newFollowFixture(t, "feed")
	x.start()

	// With no followed season there is nothing to wait for: no timer.
	if next := x.pass(); !next.IsZero() {
		t.Fatalf("idle follow timer armed for %v", next)
	}

	// The viewer opens the season the day before E02 airs. The viewer's
	// reveal reuses cached answers only.
	x.open()
	if live, cached := x.counts(); live != 0 || cached == 0 {
		t.Fatalf("viewer reveal: live=%d cached=%d, want only cached", live, cached)
	}
	if got, want := x.nextAt(), x.e2.Released.Unix(); got != want {
		t.Fatalf("next look at %v, want E02's air time %v", time.Unix(got, 0).UTC(), x.e2.Released)
	}

	// Before the air time a wake (another season's reveal, say) runs nothing.
	x.now = x.now.Add(12 * time.Hour)
	if next := x.pass(); !next.Equal(x.e2.Released) {
		t.Fatalf("timer armed for %v, want %v", next, x.e2.Released)
	}
	if live, _ := x.counts(); live != 0 {
		t.Fatal("searched before the episode aired")
	}

	// E02 airs and nothing is posted yet: one live search, then the
	// season's 6 h cooldown.
	x.now = x.e2.Released
	next := x.pass()
	if live, _ := x.counts(); live != 1 {
		t.Fatalf("live searches at air time = %d, want 1", live)
	}
	if x.gateOpen(x.e2) {
		t.Fatal("E02 revealed before any release existed")
	}
	if want := x.now.Add(seasonRevealCooldown); !next.Equal(want) {
		t.Fatalf("next look at %v, want after the cooldown %v", next, want)
	}

	// Within the cooldown nothing runs.
	x.now = x.now.Add(seasonRevealCooldown - time.Minute)
	x.pass()
	if live, _ := x.counts(); live != 1 {
		t.Fatal("searched within the season cooldown")
	}

	// The release is posted; the next look finds and verifies it.
	x.mu.Lock()
	x.posted = true
	x.mu.Unlock()
	x.now = x.now.Add(time.Minute)
	next = x.pass()
	if live, _ := x.counts(); live != 2 {
		t.Fatalf("live searches = %d, want 2", live)
	}
	if !x.gateOpen(x.e2) {
		t.Fatal("aired episode with a verified release is still hidden")
	}
	// Only E03 is left to wait for: the next look is its air time.
	if !next.Equal(x.e3.Released) {
		t.Fatalf("next look at %v, want E03's air time %v", next, x.e3.Released)
	}
}

// When the feeds open the episode first, the look sends nothing.
func TestFollowedSeasonSkipsOpenGate(t *testing.T) {
	x := newFollowFixture(t, "feed")
	x.start()
	x.open()
	x.now = x.e2.Released.Add(time.Hour)
	if err := x.svc.openGate(x.ctx, x.svc.currentGatePolicy(), x.e2.Key, x.feed.ID, x.now.Unix()); err != nil {
		t.Fatal(err)
	}
	if next := x.pass(); !next.Equal(x.e3.Released) {
		t.Fatalf("next look at %v, want E03's air time", next)
	}
	if live, _ := x.counts(); live != 0 {
		t.Fatal("searched for an episode the feed already opened")
	}
}

// An episode that is never posted is looked for on the cooldown ladder and
// then left alone 4 days after it aired.
func TestFollowedSeasonStopsAfterWindow(t *testing.T) {
	x := newFollowFixture(t, "feed")
	x.start()
	x.open()
	last := time.Time{}
	for range 40 {
		next := x.pass()
		if next.IsZero() || !next.Before(x.e3.Released) {
			break
		}
		x.now = next
		last = next
	}
	live, _ := x.counts()
	if max := int(seasonRevisitWindow/seasonRevealCooldown) + 1; live == 0 || live > max {
		t.Fatalf("live searches = %d, want 1..%d", live, max)
	}
	if last.After(x.e2.Released.Add(seasonRevisitWindow)) {
		t.Fatalf("looked at %v, more than %v after E02 aired", last, seasonRevisitWindow)
	}
	for i := 1; i < len(x.searchLog); i++ {
		a, _ := time.Parse(time.RFC3339, x.searchLog[i-1])
		b, _ := time.Parse(time.RFC3339, x.searchLog[i])
		if b.Sub(a) < seasonRevealCooldown {
			t.Fatalf("searches %v and %v closer than the cooldown", a, b)
		}
	}
	if next := x.nextAt(); next != x.e3.Released.Unix() {
		t.Fatalf("after the window the next look is %v, want E03's air time", time.Unix(next, 0).UTC())
	}

	// The next episode can trigger a season search. A result for the old
	// episode must not spend another verification after its window.
	x.mu.Lock()
	x.posted = true
	x.mu.Unlock()
	x.now = x.e3.Released
	x.pass()
	if after, _ := x.counts(); after != live+1 || x.gateOpen(x.e2) {
		t.Fatalf("later episode: live searches %d (want %d), expired E02 visible=%v", after, live+1, x.gateOpen(x.e2))
	}
}

// The server-wide 20 searches an hour holds a due look until a slot frees.
func TestFollowedSeasonRespectsHourlyCap(t *testing.T) {
	x := newFollowFixture(t, "feed")
	x.start()
	x.open()
	x.now = x.e2.Released
	for i := range seasonRevealHourlyMax {
		if _, err := x.db.ExecContext(x.ctx, `INSERT INTO availability_season_reveal(season_key,checked_at) VALUES(?,?)`,
			int64(core.SeasonKey(int64(900+i), 1)), x.now.Add(-30*time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	next := x.pass()
	if live, _ := x.counts(); live != 0 {
		t.Fatal("searched past the hourly cap")
	}
	if want := x.now.Add(30 * time.Minute); !next.Equal(want) {
		t.Fatalf("next look at %v, want when the hourly cap frees %v", next, want)
	}
	x.now = next
	x.pass()
	if live, _ := x.counts(); live != 1 {
		t.Fatalf("live searches after the cap freed = %d, want 1", live)
	}
}

func TestSeasonRevealSlotIsSharedAcrossServices(t *testing.T) {
	x := newFollowFixture(t, "feed")
	x.start()
	other := &Service{db: x.db}
	var wg sync.WaitGroup
	claims := make(chan bool, seasonRevealHourlyMax+4)
	for i := range cap(claims) {
		svc := x.svc
		if i%2 == 1 {
			svc = other
		}
		wg.Go(func() {
			ok, _ := svc.claimStoredSeasonRevealSlot(x.ctx, core.SeasonKey(int64(900+i), 1), x.now)
			claims <- ok
		})
	}
	wg.Wait()
	close(claims)
	count := 0
	for ok := range claims {
		if ok {
			count++
		}
	}
	if count != seasonRevealHourlyMax {
		t.Fatalf("two services claimed %d slots, want %d", count, seasonRevealHourlyMax)
	}
}

// A season stops being followed 30 days after a viewer last opened it.
func TestFollowLapses(t *testing.T) {
	x := newFollowFixture(t, "feed")
	x.start()
	x.open()
	if _, err := x.db.ExecContext(x.ctx, `UPDATE availability_season_reveal SET engaged_at=?`, x.now.Add(-seasonFollowWindow).Unix()); err != nil {
		t.Fatal(err)
	}
	x.now = x.e2.Released
	if next := x.pass(); !next.IsZero() {
		t.Fatalf("a lapsed follow still scheduled a look at %v", next)
	}
	if live, _ := x.counts(); live != 0 {
		t.Fatalf("live searches after the follow lapsed = %d, want 0", live)
	}
}

// The look goes through the server's real search adapter and a real
// Newznab client: it sends exactly one live request, charged to that
// indexer's daily background allowance. A viewer's reveal sends none, and
// an allowance with no room left sends none.
func TestFollowedSeasonLiveSearchSpendsIndexerAllowance(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	posted := false
	caps, err := os.ReadFile("../newznab/testdata/caps.xml")
	if err != nil {
		t.Fatal(err)
	}
	tv, err := os.ReadFile("../newznab/testdata/tv.xml")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("t")
		if r.URL.Path == "/nzb" {
			kind = "grab"
		}
		mu.Lock()
		hits[kind]++
		hasRelease := posted
		mu.Unlock()
		switch {
		case kind == "caps":
			fmt.Fprint(w, string(caps))
		case kind == "grab":
			fmt.Fprint(w, `<?xml version="1.0"?><nzb><file/></nzb>`)
		case hasRelease:
			fmt.Fprint(w, strings.NewReplacer("Boundary.Bay.S01E01", "Small.Town.Test.S01E02", "{{BASE}}", "http://"+r.Host).Replace(string(tv)))
		default:
			fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel></channel></rss>`)
		}
	}))
	defer server.Close()
	searchHits := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for k, v := range hits {
			if k != "caps" && k != "grab" {
				n += v
			}
		}
		return n
	}
	x := newFollowFixture(t, "idx1")
	client := newznab.New(config.Indexer{ID: "idx1", Name: "NZB", URL: server.URL, APIKey: "secret", Enabled: true, DailyLimit: 1000}, nil, newznab.Options{Now: func() time.Time { return x.now }})
	x.searchFn = client.Search
	x.verifyFn = func(ctx context.Context, _ core.Title, r core.Release) error {
		_, err := client.FetchNZB(ctx, r)
		return err
	}
	x.start()
	used := func() int64 {
		var n int64
		_ = x.db.QueryRowContext(x.ctx, `SELECT COALESCE(SUM(used),0) FROM availability_budget WHERE resource=?`, indexerBucket("idx1")).Scan(&n)
		return n
	}

	x.open()
	if n := searchHits(); n != 0 {
		t.Fatalf("viewer reveal sent %d indexer requests", n)
	}

	x.now = x.e2.Released
	x.pass()
	if n := searchHits(); n != 1 {
		t.Fatalf("followed season sent %d search requests, want 1: %v", n, hits)
	}
	if u := used(); u < 1 || u > 2 {
		t.Fatalf("indexer allowance charged %d, want the search (and at most its caps read)", u)
	}

	// Spend everything except the head polls: a look may not use that room.
	before := searchHits()
	x.now = x.now.Add(seasonRevealCooldown)
	day := x.now.UTC().Format("2006-01-02")
	budgets := x.svc.budgets()
	headRoom, err := x.svc.headPollsLeft(x.ctx, budgets, []core.ReleaseFeed{x.feed})
	if err != nil || headRoom <= 0 {
		t.Fatalf("head poll reserve = %d, err %v", headRoom, err)
	}
	limit := int64(budgets.IndexerAllowance(x.feed.DailyLimit))
	if _, err := x.db.ExecContext(x.ctx, `UPDATE availability_budget SET used=? WHERE resource=? AND day=?`, limit-headRoom, indexerBucket("idx1"), day); err != nil {
		t.Fatal(err)
	}
	x.pass()
	if n := searchHits(); n != before {
		t.Fatalf("a spent allowance still sent %d requests", n-before)
	}
	if !strings.Contains(fmt.Sprint(hits), "tvsearch") {
		t.Fatalf("the season search was not a TV search: %v", hits)
	}

	// Once the allowance resets, an uncached NZB can pass verification.
	mu.Lock()
	posted = true
	mu.Unlock()
	x.now = x.now.Add(seasonRevealCooldown)
	x.pass()
	if !x.gateOpen(x.e2) || hits["grab"] != 1 || searchHits() != before+1 {
		t.Fatalf("fresh NZB did not open the gate with one search and one grab: %v", hits)
	}
	var checks int
	if err := x.db.QueryRowContext(x.ctx, `SELECT used FROM availability_budget WHERE resource='checks'`).Scan(&checks); err != nil || checks != 1 {
		t.Fatalf("verification checks charged = %d, want 1: %v", checks, err)
	}
}

// Seasons searched before follows were stored count as followed from that
// search, with a look due after its cooldown; older ones are left alone.
func TestFollowBackfillPagesThroughSearchedSeasons(t *testing.T) {
	db := store.OpenTest(t)
	ctx := context.Background()
	now := time.Now()
	recent, old := core.SeasonKey(10, 1), core.SeasonKey(11, 1)
	if _, err := db.ExecContext(ctx, `INSERT INTO availability_season_reveal(season_key,checked_at) VALUES(?,?),(?,?)`,
		int64(recent), now.Add(-time.Hour).Unix(), int64(old), now.Add(-seasonFollowWindow-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	cursor := ""
	for range 10 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		next, done, err := followSearchedSeasons(ctx, tx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		cursor = next
	}
	read := func(key core.RatingKey) (engaged, next int64) {
		if err := db.QueryRowContext(ctx, `SELECT engaged_at,next_at FROM availability_season_reveal WHERE season_key=?`, int64(key)).Scan(&engaged, &next); err != nil {
			t.Fatal(err)
		}
		return engaged, next
	}
	if engaged, next := read(recent); engaged != now.Add(-time.Hour).Unix() || next != now.Add(-time.Hour+seasonRevealCooldown).Unix() {
		t.Fatalf("recent season engaged=%d next=%d", engaged, next)
	}
	if engaged, next := read(old); engaged != 0 || next != 0 {
		t.Fatalf("lapsed season engaged=%d next=%d", engaged, next)
	}
}
