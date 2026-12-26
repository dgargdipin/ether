package plex

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexAvailabilityStatementsAcrossCreditsAndHubs(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return fixedNow }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	const personName = "Faye Creditfixture"
	person := core.Person{TMDB: 80001, Name: personName}
	unavailable := core.ShowKey(80001)
	f := newFixture(func(d *testServerDeps) {
		d.DisableEnrichment = true
		d.FilterAvailable = func(ctx context.Context, titles []frontend.Title) []frontend.Title {
			var keys []core.RatingKey
			for _, title := range titles {
				if title.Key != unavailable {
					keys = append(keys, title.Key)
				}
			}
			visible, err := cat.PublishedDiscoveryShows(ctx, keys, core.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			var out []frontend.Title
			for _, title := range titles {
				if visible[title.Key] {
					out = append(out, title)
				}
			}
			return out
		}
	})
	t.Cleanup(func() { _ = f.srv.Close() })
	pr := &Request{User: &ownerUser}
	var hubs []frontend.Hub
	for _, size := range []int{2, 24} {
		for len(hubs) < size {
			id := 80001 + int64(len(hubs))
			title := core.Title{Key: core.ShowKey(id), IDs: core.IDs{TMDB: id}, Type: core.TypeShow,
				Title: fmt.Sprintf("Credit Series %d", id), Released: fixedNow.AddDate(-4, 0, 0), Cast: []core.Person{person}}
			if err := cat.UpsertDetailedTitle(ctx, title); err != nil {
				t.Fatal(err)
			}
			f.catalog.titles[title.Key] = title
			hubs = append(hubs, frontend.Hub{ID: fmt.Sprintf("test.%d", id), Type: core.TypeShow, Items: []frontend.Title{title}})
		}
		t.Run(fmt.Sprintf("credits_%d", size), func(t *testing.T) {
			ctx, stats := store.WithQueryStats(reqmemo.With(ctx))
			found := f.srv.searchPeople(ctx, pr, personName, 0, 30, true)
			titles := found.titles[core.TypeShow]
			if len(titles) != size-1 {
				t.Fatalf("found %d reasoned titles, want %d", len(titles), size-1)
			}
			for _, title := range titles {
				if title.title.Key == unavailable {
					t.Fatal("unavailable credit leaked into search")
				}
			}
			assertOneAvailabilityStatement(t, stats)
		})
		t.Run(fmt.Sprintf("hubs_%d", size), func(t *testing.T) {
			ctx, stats := store.WithQueryStats(reqmemo.With(ctx))
			painted := f.srv.renderHubs(ctx, pr, hubs, hubCtx{})
			if len(painted) != size {
				t.Fatalf("painted %d hubs, want %d", len(painted), size)
			}
			for i, hub := range painted {
				if i == 0 {
					if len(hub.Metadata) != 0 {
						t.Fatal("unavailable show leaked into its hub")
					}
				} else if len(hub.Metadata) != 1 || hub.Metadata[0].RatingKey != hubs[i].Items[0].Key.String() {
					t.Fatalf("hub %d changed membership: %+v", i, hub.Metadata)
				}
			}
			assertOneAvailabilityStatement(t, stats)
		})
	}
}

func assertOneAvailabilityStatement(t *testing.T, stats *store.QueryStats) {
	t.Helper()
	var statements int64
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "/* published discovery shows */") {
			statements += stmt.Count
		}
	}
	if statements != 1 {
		t.Fatalf("got %d availability statements, want 1", statements)
	}
}
