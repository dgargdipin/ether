package availability

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestPageReadsTheSpendRowAndAWideSpendCannotPassIt(t *testing.T) {
	x := setup(t)
	// 20:30 in a UTC-4 zone is 00:30 the next UTC day. The page must use that
	// UTC day, the same key spend() writes, and must not add other days or meters.
	x.now = time.Date(2026, 10, 31, 20, 30, 0, 0, time.FixedZone("EDT", -4*3600))
	ctx := t.Context()
	if _, err := x.s.db.ExecContext(ctx, `INSERT INTO availability_budget(day,resource,used,ceiling) VALUES('2026-10-31','feedRequests',428,400)`); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.db.ExecContext(ctx, `INSERT INTO availability_budget(day,resource,used,ceiling) VALUES('2026-11-01','checkRequests',50,100)`); err != nil {
		t.Fatal(err)
	}
	if err := x.s.spend(ctx, "feedRequests", 5, 400); err != nil {
		t.Fatal(err)
	}
	if err := x.s.spend(ctx, "feedRequests", 400, 400); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatal("a multi-page spend was admitted past the allowance")
	}
	st, err := x.s.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Day != "2026-11-01" || st.Usage["feedRequests"] != 5 || st.Usage["checkRequests"] != 50 || st.OverAllowance {
		t.Fatalf("page counter = day %s usage %v over %v", st.Day, st.Usage, st.OverAllowance)
	}
}

func TestLoweredAllowanceExplainsOverTheCap(t *testing.T) {
	x := setup(t)
	x.c.Availability.Effort = "custom"
	x.c.Availability.FeedRequests = 500
	for i := 0; i < 428; i++ {
		if err := x.s.spend(t.Context(), "feedRequests", 1, 500); err != nil {
			t.Fatal(err)
		}
	}
	x.c.Availability.FeedRequests = 400
	if err := x.s.spend(t.Context(), "feedRequests", 1, 400); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatal("new requests were admitted after the allowance was lowered")
	}
	st, err := x.s.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Usage["feedRequests"] != 428 || st.EffectiveFeedRequests != 400 || !st.OverAllowance || st.Ceilings["feedRequests"] != 500 {
		t.Fatalf("status %+v", st)
	}
}

func TestLegacyDefaultsScaleAndCapsStayProtected(t *testing.T) {
	base := config.DefaultAvailability()
	if !base.LegacyDefaultBudgets() {
		t.Fatal("shipped defaults should scale")
	}
	four := base.Resolved([]config.IndexerCap{{}, {}, {}, {}})
	if four.Effort != "normal" || four.FeedRequests != 400 || four.PollMinutes != 30 || four.MaxPages != 8 {
		t.Fatalf("four unlimited: %+v", four)
	}
	capped := base.Resolved([]config.IndexerCap{{DailyLimit: 100}})
	if capped.FeedRequests != 10 {
		t.Fatalf("capped usable = %d, want 10", capped.FeedRequests)
	}
	custom := base
	custom.FeedRequests = 50
	if got := custom.Resolved(fourIndexers()); got.FeedRequests != 50 || got.Effort != "custom" {
		t.Fatalf("custom was rewritten: %+v", got)
	}
	gentle := base
	gentle.Effort = "gentle"
	if got := gentle.Resolved(fourIndexers()); got.FeedRequests != 200 || got.PollMinutes != 60 {
		t.Fatalf("gentle: %+v", got)
	}
}

func fourIndexers() []config.IndexerCap { return []config.IndexerCap{{}, {}, {}, {}} }

func TestFourUnlimitedIndexersFinishCatchup(t *testing.T) {
	x := setup(t)
	x.c.Availability.Verify = false
	x.c.Availability.CatchUp = true
	x.now = time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	sources := make([]core.ReleaseFeed, 4)
	for i := range sources {
		sources[i] = core.ReleaseFeed{ID: fmt.Sprintf("ix%d", i), Name: fmt.Sprintf("Indexer %d", i), Generation: "one", Supported: true}
	}
	items := feedItems(0, 450)
	for i := range items {
		if i < 400 {
			items[i].PubDate = x.now.Add(-time.Duration(i) * time.Hour)
		} else {
			items[i].PubDate = x.now.Add(-70 * 24 * time.Hour)
		}
		items[i].Name = "Unrelated"
	}
	f := &movingFeed{sources: sources, items: items}
	x.s.d.Feeds = f
	for i := 0; i < 30; i++ {
		if err := x.s.Cycle(t.Context()); err != nil {
			t.Fatal(err)
		}
		x.now = x.now.Add(time.Minute)
	}
	if len(f.offsets) < 8 {
		t.Fatalf("catch-up never walked: %v", f.offsets)
	}
	for _, src := range sources {
		c, err := x.s.checkpoint(t.Context(), src)
		if err != nil || c.target != "" {
			t.Fatalf("%s still catching up %+v %v", src.ID, c, err)
		}
	}
}

type probeCatalog struct {
	*fakeCatalog
	homes map[core.RatingKey]time.Time
}

func (c probeCatalog) RecentMovies(context.Context, time.Time) ([]core.Title, error) {
	out := make([]core.Title, 0, len(c.titles))
	for _, t := range c.titles {
		out = append(out, t)
	}
	return out, nil
}
func (c probeCatalog) HomeReleases(context.Context, []core.RatingKey) (map[core.RatingKey]time.Time, error) {
	if c.homes == nil {
		return map[core.RatingKey]time.Time{}, nil
	}
	return c.homes, nil
}

type namedValidator struct{ reasons map[string]string }

func (v namedValidator) FeedCandidate(_ context.Context, _ *core.Title, r core.Release) (core.Release, string, error) {
	if reason := v.reasons[r.Name]; reason != "" {
		return r, reason, nil
	}
	return r, "", nil
}
func (v namedValidator) VerifyFeedCandidate(context.Context, *core.Title, core.Release) error {
	return nil
}

func TestPlayableDiscoveryFindsLaterReleaseThroughFeed(t *testing.T) {
	x := setup(t)
	x.c.Availability.Verify = false
	x.c.Availability.CatchUp = true
	title := x.cat.titles[core.MovieKey(1)]
	title.IDs.IMDB = "tt0000001"
	title.Popularity = 80
	x.cat.titles[title.Key] = title
	cat := probeCatalog{fakeCatalog: x.cat, homes: map[core.RatingKey]time.Time{title.Key: x.now}}
	x.s.d.Catalog = cat
	items := feedItems(0, 300)
	for i := range items {
		items[i].Name = "Unrelated"
	}
	feed := &movingFeed{sources: x.f.sources, items: items}
	x.s.d.Feeds = feed
	x.s.d.Validator = namedValidator{reasons: map[string]string{"Film.CAM.XviD": "cam"}}
	feed.items[0] = core.Release{ID: "cam", Name: "Film.CAM.XviD", Indexer: "Fake"}
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		t.Fatal("feed discovery searched for a title")
		return nil, nil
	}
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 0 {
		t.Fatal("a cam release or an unfinished feed unlocked the movie")
	}
	ex, err := x.s.Explain(t.Context(), title.Key)
	if err != nil || ex.Code != "waiting" {
		t.Fatalf("explain %+v %v", ex, err)
	}
	x.now = x.now.Add(7 * time.Hour)
	feed.items = append([]core.Release{{ID: "web", Name: title.Title, Indexer: "Fake"}}, feed.items...)
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 1 {
		t.Fatal("playable release stayed hidden")
	}
	ex, err = x.s.Explain(t.Context(), title.Key)
	if err != nil || ex.Code != "playable" {
		t.Fatalf("explain %+v %v", ex, err)
	}
	x.c.Quality.Default = "another-profile"
	x.now = x.now.Add(24 * time.Hour)
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestDigitalDateIsWeakEvidenceOnlyWhenEnabled(t *testing.T) {
	x := setup(t)
	x.c.Availability.CatchUp = false
	title := x.cat.titles[core.MovieKey(1)]
	cat := probeCatalog{fakeCatalog: x.cat, homes: map[core.RatingKey]time.Time{title.Key: x.now.Add(-time.Hour)}}
	x.s.d.Catalog = cat
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 0 {
		t.Fatal("digital date counted while the option is off")
	}
	x.c.Availability.DigitalDateEvidence = true
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 1 {
		t.Fatal("passed digital date did not show the movie")
	}
	cat.homes[title.Key] = time.Time{}
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 0 {
		t.Fatal("theatrical-only movie was shown from a date")
	}
	ex, err := x.s.Explain(t.Context(), title.Key)
	if err != nil || ex.Code != "waiting" {
		t.Fatalf("explain %+v %v", ex, err)
	}
}

func TestSummaryCountsReadyAndWaiting(t *testing.T) {
	x := setup(t)
	x.c.Availability.Verify = false
	ready := x.cat.titles[core.MovieKey(1)]
	waiting := ready
	waiting.Key = core.MovieKey(2)
	waiting.Title = "Waiting"
	x.cat.titles[waiting.Key] = waiting
	x.s.d.Catalog = probeCatalog{fakeCatalog: x.cat, homes: map[core.RatingKey]time.Time{ready.Key: x.now.Add(-time.Hour)}}
	x.f.pages = [][]core.Release{{x.release("web")}}
	if err := x.s.Cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	sum, err := x.s.Summary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if sum.Ready != 1 || sum.Waiting != 1 || sum.LastChecked == 0 {
		t.Fatalf("summary %+v", sum)
	}
}

// Digital discovery applies the catalogue's rule (#1693): an older movie
// without a known home date is admitted by cinema age, and a known date
// still decides when there is one.
func TestDigitalModeAdmitsOlderMoviesWithoutHomeDate(t *testing.T) {
	x := setup(t)
	title := x.cat.titles[core.MovieKey(1)]
	title.Released = x.now.AddDate(-2, 0, 0)
	cat := probeCatalog{fakeCatalog: x.cat, homes: map[core.RatingKey]time.Time{}}
	x.s.d.Catalog = cat
	x.c.Availability.Mode = config.ModeDigital
	x.c.Availability.ApplyMode()
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 1 {
		t.Fatal("older movie without a home date hidden")
	}
	recent := title
	recent.Released = x.now.AddDate(0, 0, -30)
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{recent}); len(got) != 0 {
		t.Fatal("recent movie without a home date admitted")
	}
	cat.homes[title.Key] = x.now.Add(time.Hour)
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 0 {
		t.Fatal("future home date admitted")
	}
	cat.homes[title.Key] = x.now
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 1 {
		t.Fatal("passed home date hidden")
	}
	x.c.Availability.Mode = config.ModeImmediate
	x.c.Availability.ApplyMode()
	cat.homes[title.Key] = time.Time{}
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(t.Context(), []core.Title{title}); len(got) != 1 {
		t.Fatal("immediate mode gated")
	}
}

func TestHomeReleaseOffsetMovesDigitalWindowWithoutUngatingPlayable(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	c, err := catalog.New(x.s.db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	x.s.d.Catalog = c

	// Odyssey: in cinemas 10 days ago, digital release 21 days from now.
	odyssey := core.Title{
		Key: core.MovieKey(101), Type: core.TypeMovie, Title: "Odyssey",
		Released:           x.now.Add(-10 * 24 * time.Hour),
		HomeReleaseChecked: true, HomeReleased: x.now.Add(21 * 24 * time.Hour),
		Popularity: 80, VoteCount: 400,
	}
	// Settled: in cinemas 30 days ago, digital release 7 days ago.
	settled := core.Title{
		Key: core.MovieKey(102), Type: core.TypeMovie, Title: "Settled",
		Released:           x.now.Add(-30 * 24 * time.Hour),
		HomeReleaseChecked: true, HomeReleased: x.now.Add(-7 * 24 * time.Hour),
		Popularity: 80, VoteCount: 400,
	}
	for _, m := range []core.Title{odyssey, settled} {
		if err := c.UpsertTitle(ctx, m, true); err != nil {
			t.Fatal(err)
		}
		if _, err := x.s.db.Exec(`INSERT INTO catalog_home_release(key,checked,earliest_ts) VALUES(?,1,?)`, m.Key, m.HomeReleased.Unix()); err != nil {
			t.Fatal(err)
		}
	}

	// Owner rule: in ModePlayable, a negative offset NEVER ungates new movies without playable evidence.
	x.c.Availability.Mode = config.ModePlayable
	x.c.Availability.HomeReleaseOffsetDays = -30
	x.c.Availability.ApplyMode()
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(ctx, []core.Title{odyssey, settled}); len(got) != 0 {
		t.Fatalf("playable mode ungated movies via homeReleaseOffsetDays: %+v", got)
	}
	pf, err := x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if page, err := c.Browse(ctx, core.BrowseQuery{Filter: pf, Limit: 10}); err != nil || page.Total != 0 {
		t.Fatalf("playable mode SQL paging ungated movies: %+v %v", page, err)
	}

	// ModeDigital with offset 0: only Settled is visible.
	x.c.Availability.Mode = config.ModeDigital
	x.c.Availability.HomeReleaseOffsetDays = 0
	x.c.Availability.ApplyMode()
	c.UpdateConfig(config.Catalog{ReleaseMode: config.ModeDigital, HomeReleaseOffsetDays: 0})
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(ctx, []core.Title{odyssey, settled}); len(got) != 1 || got[0].Key != settled.Key {
		t.Fatalf("digital offset 0 FilterDiscovery: %+v", got)
	}
	pf, err = x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if page, err := c.Browse(ctx, core.BrowseQuery{Filter: pf, Limit: 10}); err != nil || page.Total != 1 || page.Items[0].Key != settled.Key {
		t.Fatalf("digital offset 0 Browse: %+v %v", page, err)
	}

	// ModeDigital with offset -21: Odyssey becomes visible in both FilterDiscovery and Plex SQL paging.
	x.c.Availability.HomeReleaseOffsetDays = -21
	c.UpdateConfig(config.Catalog{ReleaseMode: config.ModeDigital, HomeReleaseOffsetDays: -21})
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(ctx, []core.Title{odyssey, settled}); len(got) != 2 {
		t.Fatalf("digital offset -21 FilterDiscovery: %+v", got)
	}
	if ex, err := x.s.Explain(ctx, odyssey.Key); err != nil || ex.Code != "digital" {
		t.Fatalf("digital offset -21 Explain: %+v %v", ex, err)
	}
	pf, err = x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if page, err := c.Browse(ctx, core.BrowseQuery{Filter: pf, Limit: 10}); err != nil || page.Total != 2 {
		t.Fatalf("digital offset -21 Browse: %+v %v", page, err)
	}

	// ModeDigital with positive offset +14: Settled (digital 7d ago) is delayed until +7d from now.
	x.c.Availability.HomeReleaseOffsetDays = 14
	c.UpdateConfig(config.Catalog{ReleaseMode: config.ModeDigital, HomeReleaseOffsetDays: 14})
	x.s.clearVisibility()
	if got := x.s.FilterDiscovery(ctx, []core.Title{odyssey, settled}); len(got) != 0 {
		t.Fatalf("digital offset +14 FilterDiscovery: %+v", got)
	}
	pf, err = x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if page, err := c.Browse(ctx, core.BrowseQuery{Filter: pf, Limit: 10}); err != nil || page.Total != 0 {
		t.Fatalf("digital offset +14 Browse: %+v %v", page, err)
	}
}

func TestPlayableMovieRequestedSourcesOpenGateWithoutHomeDate(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	title := x.cat.titles[core.MovieKey(1)]
	title.HomeReleaseChecked = true
	x.cat.titles[title.Key] = title
	if got := x.s.FilterDiscovery(ctx, []core.Title{title}); len(got) != 0 {
		t.Fatal("movie visible before source evidence")
	}
	r := x.release("requested")
	x.s.RecordSearch(ctx, &title, []core.Release{r})
	if got := x.s.FilterDiscovery(ctx, []core.Title{title}); len(got) != 0 {
		t.Fatal("unverified search listing opened the playable gate")
	}
	x.s.Observe(ctx, &title, r)
	if got := x.s.FilterDiscovery(ctx, []core.Title{title}); len(got) != 1 {
		t.Fatal("movie hidden after a verified source passed the playable gate")
	}
	if ex, err := x.s.Explain(ctx, title.Key); err != nil || ex.Code != "playable" {
		t.Fatalf("explain = %+v, %v", ex, err)
	}
}
