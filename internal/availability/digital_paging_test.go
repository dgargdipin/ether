package availability

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestDigitalPagingFilterAndWindowBounds(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	c, err := catalog.New(x.s.db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	x.s.d.Catalog = c
	x.c.Availability.Mode = config.ModeDigital
	x.c.Availability.ApplyMode()
	for i := int64(1); i <= 30; i++ {
		title := core.Title{Key: core.MovieKey(i), Type: core.TypeMovie, Title: fmt.Sprintf("%03d", i), Released: x.now.Add(-24 * time.Hour)}
		if err := c.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
		if i > 1 {
			if _, err := x.s.db.Exec(`INSERT INTO catalog_home_release(key,checked,earliest_ts) VALUES(?,1,?)`, title.Key, x.now.Add(-time.Hour).Unix()); err != nil {
				t.Fatal(err)
			}
		}
	}
	pf, err := x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if !pf.DigitalDiscovery || !pf.DigitalDateEvidence || pf.MovieGateCutoff != 0 || pf.ShowGateCutoff != 0 || pf.EpisodeGateCutoff != 0 {
		t.Fatalf("unexpected digital PagingFilter: %+v", pf)
	}
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: pf, Sort: core.SortTitle, Limit: 10})
	if err != nil || page.Total != 29 || page.Items[0].Key != core.MovieKey(2) {
		t.Fatalf("digital browse: %+v %v", page, err)
	}
}

func TestDigitalWindowUsesHomeDate(t *testing.T) {
	now := time.Now()
	cfg := config.Availability{Mode: config.ModeDigital, MovieEvidenceDays: 90}
	title := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Released: now.AddDate(-5, 0, 0)}
	for _, tc := range []struct {
		date time.Time
		want bool
	}{{time.Time{}, true}, {now.Add(time.Hour), true}, {now.Add(-89 * 24 * time.Hour), true}, {now.Add(-90 * 24 * time.Hour), false}} {
		title.HomeReleased = tc.date
		if got := evidenceWindow(title, now, cfg); got != tc.want {
			t.Fatalf("home date %v: %v", tc.date, got)
		}
	}
}

func TestOlderMoviesInCatalogueDigitalAndPlayableModes(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	x.c.Availability.Mode = config.ModeDigital
	x.c.Availability.MovieEvidenceDays = 3650
	x.c.Availability.ApplyMode()
	x.c.Catalog.ReleaseMode = config.ModeDigital
	c, err := catalog.New(x.s.db, nil, x.c.Catalog, nil, catalog.WithNow(func() time.Time { return x.now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	x.s.d.Catalog = c

	classic := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Classic", Released: x.now.AddDate(-2, 0, 0)}
	scheduled := classic
	scheduled.Key, scheduled.Title = core.MovieKey(2), "Scheduled Home Release"
	for _, movie := range []core.Title{classic, scheduled} {
		if err := c.UpsertTitle(ctx, movie, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := x.s.db.ExecContext(ctx, `INSERT INTO catalog_home_release(key,checked,earliest_ts) VALUES(?,1,?)`, scheduled.Key, x.now.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	// The input summaries omit home dates, even for the scheduled movie.
	if got := x.s.FilterDiscovery(ctx, []core.Title{classic, scheduled}); len(got) != 1 || got[0].Key != classic.Key {
		t.Fatalf("digital discovery: %+v", got)
	}
	if got, err := x.s.Explain(ctx, classic.Key); err != nil || got.Code != "outside" {
		t.Fatalf("classic explanation: %+v, %v", got, err)
	}
	if got, err := x.s.Explain(ctx, scheduled.Key); err != nil || got.Code != "home_release_wait" {
		t.Fatalf("scheduled explanation: %+v, %v", got, err)
	}

	x.c.Availability.Mode = config.ModePlayable
	x.c.Availability.ApplyMode()
	x.c.Catalog.ReleaseMode = config.ModePlayable
	c.UpdateConfig(x.c.Catalog)
	if got := x.s.FilterDiscovery(ctx, []core.Title{classic, scheduled}); len(got) != 2 {
		t.Fatalf("playable discovery: %+v", got)
	}
	if got, err := x.s.Explain(ctx, scheduled.Key); err != nil || got.Code != "outside" {
		t.Fatalf("older playable-mode explanation: %+v, %v", got, err)
	}
}

func TestPagingFilterPopulatesStickyGateFields(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	mf, err := x.s.PagingFilter(ctx, core.Filter{Type: core.TypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if mf.GatePolicy == "" || mf.MovieGateCutoff == 0 || mf.ShowGateCutoff == 0 || mf.EpisodeGateCutoff == 0 {
		t.Fatalf("movie PagingFilter: %+v", mf)
	}
	sf, err := x.s.PagingFilter(ctx, core.Filter{Type: core.TypeShow})
	if err != nil {
		t.Fatal(err)
	}
	x.c.Availability.MovieMode = config.ModeImmediate
	x.c.Availability.ShowMode = config.ModePlayable
	sf, err = x.s.PagingFilter(ctx, core.Filter{Type: core.TypeShow})
	if err != nil {
		t.Fatal(err)
	}
	if sf.GatePolicy == "" || sf.ShowGateCutoff == 0 || sf.EpisodeGateCutoff == 0 || sf.MovieGateCutoff != 0 {
		t.Fatalf("show PagingFilter: %+v", sf)
	}
	x.c.Availability.MovieMode = config.ModePlayable
	x.c.Availability.ShowMode = config.ModeImmediate
	mixed, err := x.s.PagingFilter(ctx, core.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if mixed.MovieGateCutoff == 0 || mixed.ShowGateCutoff != 0 || mixed.EpisodeGateCutoff != 0 {
		t.Fatalf("per-type mixed PagingFilter: %+v", mixed)
	}
}
