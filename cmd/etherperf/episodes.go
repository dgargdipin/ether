package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime/pprof"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/episodeorder"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// The fixture has a specials preference and no group IDs, so it never needs
// metadata from an external provider.
type offlineEpisodeGroups struct{ episodeorder.Source }

// runEpisodes measures the shared browse path on an offline SQLite fixture.
func runEpisodes(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("episodes", flag.ExitOnError)
	profile := f.String("cpuprofile", "", "write a CPU profile to this file")
	dir := f.String("data", "", "SQLite fixture directory")
	seed := f.Bool("seed", false, "generate the fixture in a new directory")
	repeat := f.Int("repeat", 1, "repetitions per listing")
	_ = f.Parse(args)
	if *dir == "" || *repeat < 1 {
		return fmt.Errorf("episodes requires -data DIR and a positive -repeat")
	}
	if *seed {
		if err := os.Mkdir(*dir, 0o700); err != nil {
			return err
		}
	}
	db, err := store.Open(ctx, *dir)
	if err != nil {
		return err
	}
	defer db.Close()
	if *seed {
		scale := perfharness.Scale{Movies: 27600, Shows: 38000, EpisodeShows: 30000, SeasonsPerShow: 1, EpisodesPerSeason: 4, HistoryPerViewer: 500, InProgressPerViewer: 40}
		if err := perfharness.Generate(ctx, db, scale, time.Now()); err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO episodeorder_preferences(user_id,show_key,group_id,specials) SELECT 0,key,'','hidden' FROM catalog_titles WHERE type='show' LIMIT 1"); err != nil {
			return err
		}
	}
	cat, err := catalog.New(db, nil, config.Catalog{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		return err
	}
	v := &core.User{ID: 1, IsOwner: true}
	order := episodeorder.New(db, offlineEpisodeGroups{}, cat)
	parent := func(typ core.MediaType) (int, bool) {
		if typ == core.TypeMovie {
			return 1, true
		}
		return 2, true
	}
	svc, err := experience.NewService(experience.ServiceDeps{
		Protocol:   "jellyfin",
		Active:     func(context.Context, int64) (*core.User, error) { return v, nil },
		Libraries:  []experience.Library{{ID: 1, Type: core.TypeMovie}, {ID: 2, Type: core.TypeShow}},
		Visibility: experience.Visibility{GetTitle: cat.CachedGet, SectionFor: parent},
		State:      state.New(db, state.Options{}), Rows: &experience.RowsService{},
		Search: experience.Search{Catalog: func(context.Context, string, []core.MediaType, int) ([]core.Title, error) { return nil, nil }},
		Get:    order.Get, Children: order.Children, Grandchildren: order.Grandchildren,
		Browse: cat.Browse, ParentTitles: cat.ResolveShowParents,
		PageExclusions: func(context.Context, *core.User, core.MediaType) experience.LibraryPageExclusions {
			return experience.LibraryPageExclusions{AvailabilityInSQL: true}
		},
		StoredEpisodes: experience.StoredEpisodeDeps{
			Page: cat.StoredEpisodesByKey, Count: cat.CountStoredEpisodes, Unranked: cat.EpisodesUnranked, Customized: order.Customized, HiddenSpecials: order.HiddenSpecials,
		},
	})
	if err != nil {
		return err
	}
	if *profile != "" {
		file, err := os.Create(*profile)
		if err != nil {
			return err
		}
		defer file.Close()
		if err := pprof.StartCPUProfile(file); err != nil {
			return err
		}
		defer pprof.StopCPUProfile()
	}
	played, unplayed := true, false
	episodes := []core.MediaType{core.TypeEpisode}
	var sampleEpisode core.RatingKey
	if err := db.QueryRowContext(ctx, `SELECT key FROM catalog_titles WHERE type='episode' LIMIT 1`).Scan(&sampleEpisode); err != nil {
		return err
	}
	for _, scenario := range []struct {
		parent core.RatingKey
		view   string
		query  frontend.ItemQuery
	}{
		{query: frontend.ItemQuery{MediaBrowserTypes: true, Types: episodes, Limit: 1}},
		{query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1}},
		{query: frontend.ItemQuery{Types: []core.MediaType{core.TypeMovie, core.TypeEpisode}, Recursive: true, Limit: 1}},
		{query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1, Sort: core.SortPlayed, Desc: true, Watched: &played}},
		{query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1, Sort: core.SortTitle}},
		{query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1, Sort: core.SortAdded, Desc: true}},
		{query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1, Sort: core.SortReleased}},
		{query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1, Sort: core.SortTitle, Watched: &unplayed}},
		{query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1, Sort: core.SortPlayed, Desc: true, Resumable: true}},
		{view: "2", query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1, Offset: 10000, Sort: core.SortTitle}},
		{parent: sampleEpisode.Parent().Parent(), query: frontend.ItemQuery{Types: episodes, Recursive: true, Limit: 1, Sort: core.SortAdded, Desc: true}},
		{parent: sampleEpisode.Parent(), query: frontend.ItemQuery{Types: episodes, Limit: 1, Sort: core.SortReleased}},
	} {
		q := scenario.query
		for range *repeat {
			request, stats := store.WithQueryStats(core.WithPublishedAvailability(svc.NoProviderWait(ctx)))
			start := time.Now()
			var page core.Page
			if scenario.parent != 0 {
				page, err = svc.Children(request, v, core.Device{}, scenario.parent, q)
			} else {
				page, err = svc.LibraryItems(request, v, core.Device{}, scenario.view, q)
			}
			if err != nil {
				return err
			}
			filter := ""
			switch {
			case q.Resumable:
				filter = "resumable"
			case q.Watched != nil && *q.Watched:
				filter = "played"
			case q.Watched != nil:
				filter = "unplayed"
			}
			fmt.Printf("types=%v recursive=%v sort=%s filter=%s view=%q parent=%d offset=%d limit=%d rows=%d total=%d elapsed=%s sql_queries=%d sql_rows=%d db_time=%s\n", q.Types, q.Recursive, q.Sort, filter, scenario.view, scenario.parent, q.Offset, q.Limit, len(page.Items), page.Total, time.Since(start), stats.Queries(), stats.Rows(), stats.DBTime())
		}
	}
	return nil
}
