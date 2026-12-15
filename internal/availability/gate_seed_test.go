package availability

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type gateSeedValidator struct {
	fakeValidator
	check func(context.Context, *core.Title) (string, error)
}

func (v gateSeedValidator) FeedCandidate(ctx context.Context, title *core.Title, r core.Release) (core.Release, string, error) {
	reason, err := v.check(ctx, title)
	return r, reason, err
}

func TestGateSeedPublishesAndResumesWithoutHidingRetainedEvidence(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	cfg := config.Defaults(t.TempDir())
	cfg.Availability.Mode = config.ModePlayable
	cfg.Usenet.Providers = []config.UsenetProvider{{Enabled: true, Host: "fixture"}}
	c, err := catalog.New(db, nil, cfg.Catalog, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	last := core.MovieKey(gateSeedBatch + 1)
	for i := int64(1); i <= gateSeedBatch+1; i++ {
		key := core.MovieKey(i)
		title := core.Title{Key: key, Type: core.TypeMovie, Title: fmt.Sprintf("Movie %03d", i), Released: now.Add(-time.Hour)}
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO availability_releases
 (id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,state)
 VALUES (?,?,'probe','','{"ID":"test","Name":"Test","Protocol":"usenet"}','','','usenet',?,?,'verified')`, key.String(), key, now.Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	newService := func(check func(context.Context, *core.Title) (string, error)) *Service {
		t.Helper()
		s, err := New(Deps{DB: db, Config: func() config.Config { return cfg }, Feeds: &fakeFeeds{sources: []core.ReleaseFeed{{ID: "feed", Supported: true}}},
			Catalog: c, Validator: &gateSeedValidator{check: check}, Now: func() time.Time { return now }, Async: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
	started := make(chan struct{})
	s := newService(func(ctx context.Context, title *core.Title) (string, error) {
		if title.Key == last && ctx.Value(offRequestKey{}) != nil {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		}
		if title.Key == last {
			return "quality", nil
		}
		return "", nil
	})
	browse := func(s *Service, want int) {
		t.Helper()
		f, err := s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
		if err != nil {
			t.Fatal(err)
		}
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortTitle, Limit: 2})
		if err != nil || page.Total != want {
			t.Fatalf("browse total=%d want=%d error=%v", page.Total, want, err)
		}
	}
	browse(s, gateSeedBatch+1)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if !s.isGateOpen(ctx, s.currentGatePolicy(), core.MovieKey(1)) ||
		s.isGateOpen(ctx, s.currentGatePolicy(), last) {
		t.Fatal("expected the committed first batch and an unfinished last batch")
	}
	browse(s, gateSeedBatch+1)
	lastTitle, err := c.CachedTitle(ctx, last)
	if err != nil || len(s.FilterDiscovery(ctx, []core.Title{*lastTitle})) != 1 {
		t.Fatal("detail did not provisionally admit retained evidence")
	}
	s.Close()

	resumed := newService(func(_ context.Context, title *core.Title) (string, error) {
		if title.Key != last {
			t.Errorf("completed batch was evaluated again for key %v", title.Key)
		}
		return "quality", nil
	})
	resumed.requestGateSeed(resumed.discoverySnapshot())
	resumed.bg.Wait()
	browse(resumed, gateSeedBatch)
	if len(resumed.FilterDiscovery(ctx, []core.Title{*lastTitle})) != 0 {
		t.Fatal("detail retained provisional admission after seeding completed")
	}
}

func TestGateUpgradeCarriesOldAdmissionsWithoutGrabs(t *testing.T) {
	x := setup(t)
	t.Cleanup(x.s.Close)
	ctx := t.Context()
	x.c.Availability.Monitor = false
	x.c.Availability.Verify = true
	x.c.Availability.MovieMode = config.ModePlayable

	c, err := catalog.New(x.s.db, nil, x.c.Catalog, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	x.s.d.Catalog = c

	// Reproduce the configuration before the upgrade installed the default
	// chapters ranking preference, which does not change which copies qualify.
	x.c.Quality.FormatDefaults = 0
	for _, profile := range x.c.Quality.Profiles {
		delete(profile.CustomFormatScores, core.FormatChapters)
	}
	oldPolicy := x.s.currentGatePolicy()
	movies := []core.Title{x.cat.titles[core.MovieKey(1)], {
		Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Earlier admission", Released: x.now.Add(-time.Hour),
	}}
	for i, movie := range movies {
		if err := c.UpsertTitle(ctx, movie, true); err != nil {
			t.Fatal(err)
		}
		policy := oldPolicy
		if i == 1 {
			// A server already upgraded to 0.4.0 can have an admission only
			// under an even older policy, absent from the immediately prior one.
			policy = "pre-0.4.0"
		}
		if err := x.s.openGate(ctx, policy, movie.Key, x.f.sources[0].ID, x.now.Unix()); err != nil {
			t.Fatal(err)
		}
		release := x.release(fmt.Sprint(i))
		release.Name = movie.Title
		if err := x.s.remember(ctx, x.f.sources[0], movie, release, x.s.policy()); err != nil {
			t.Fatal(err)
		}
	}

	x.c.Quality.FormatDefaults = 1
	for i := range x.c.Quality.Profiles {
		profile := &x.c.Quality.Profiles[i]
		if profile.CustomFormatScores == nil {
			profile.CustomFormatScores = make(map[string]int)
		}
		profile.CustomFormatScores[core.FormatChapters] = core.ChaptersScore
	}
	newPolicy := x.s.currentGatePolicy()
	if newPolicy == oldPolicy {
		t.Fatal("adding the default preference did not change the policy hash")
	}
	assertVisible := func() {
		t.Helper()
		f, err := x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
		if err != nil {
			t.Fatal(err)
		}
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: f, Sort: core.SortTitle, Limit: 10})
		if err != nil || page.Total != len(movies) {
			t.Fatalf("browse total=%d want=%d error=%v", page.Total, len(movies), err)
		}
		if got := x.s.FilterDiscovery(ctx, movies); len(got) != len(movies) {
			t.Fatalf("detail returned %d of %d carried admissions", len(got), len(movies))
		}
	}
	assertVisible()
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	assertVisible()
	for _, movie := range movies {
		if x.s.isGateOpen(ctx, newPolicy, movie.Key) {
			t.Fatalf("carried title %v was marked freshly verified", movie.Key)
		}
	}
	if grabs := x.s.used(ctx, "grabs"); grabs != 0 || x.v.calls != 0 {
		t.Fatalf("upgrade spent %d grabs and ran %d remote checks", grabs, x.v.calls)
	}
}
