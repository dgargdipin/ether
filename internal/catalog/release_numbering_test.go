package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type splitOrderSource struct {
	core.MetadataSource
}

func (splitOrderSource) ID() core.MetadataSourceID { return core.MetadataTVDB }
func (splitOrderSource) Configured() bool          { return true }
func (splitOrderSource) Capabilities() core.MetadataCaps {
	return core.MetadataCaps{Shows: true, EpisodeOrders: []string{core.OrderAired, core.OrderDVD}}
}
func (splitOrderSource) Seasons(_ context.Context, _ core.ProviderRef, order core.EpisodeOrder) ([]core.SeasonSummary, error) {
	if order.Kind == core.OrderDVD {
		return []core.SeasonSummary{
			{Season: 1, Title: "Season 1", EpisodeCount: 12},
			{Season: 2, Title: "Season 2", EpisodeCount: 12},
		}, nil
	}
	return []core.SeasonSummary{{Season: 1, Title: "Season 1", EpisodeCount: 24}}, nil
}
func (splitOrderSource) Episodes(_ context.Context, _ core.ProviderRef, order core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	makeEp := func(n, s, e int) core.EpisodeDetail {
		return core.EpisodeDetail{
			Ref:     core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprintf("tvdb-%d", n), Type: core.TypeEpisode},
			IDs:     core.IDs{TMDB: int64(8000 + n), TVDB: int64(500 + n)},
			Season:  s,
			Episode: e,
			Title:   fmt.Sprintf("Episode %d", n),
			AirDate: time.Date(2014, 10, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, n*7).Format(time.DateOnly),
		}
	}
	var out []core.EpisodeDetail
	if order.Kind == core.OrderDVD {
		start := 1
		if season == 2 {
			start = 13
		}
		for i := range 12 {
			out = append(out, makeEp(start+i, season, i+1))
		}
		return out, nil
	}
	for i := range 24 {
		out = append(out, makeEp(i+1, 1, i+1))
	}
	return out, nil
}

func TestLocalReleaseSeasonSplitRequiresMatchingOrderKind(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := metadataDate("2026-01-01")
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	c.MetadataSources().Register(splitOrderSource{})

	show := core.ShowKey(88)
	if err := c.UpsertDetailedTitle(ctx, core.Title{
		Key:      show,
		Type:     core.TypeShow,
		IDs:      core.IDs{TMDB: 88, TVDB: 880},
		Title:    "Split Order Show",
		Released: metadataDate("2014-10-01"),
	}); err != nil {
		t.Fatal(err)
	}
	// Seed TMDB aired as 2 seasons of 12 episodes so mirrored layouts match.
	for i := range 24 {
		s, e := 1, i+1
		if i >= 12 {
			s, e = 2, i-11
		}
		if err := c.UpsertDetailedTitle(ctx, core.Title{
			Key:      core.EpisodeKey(88, s, e),
			Type:     core.TypeEpisode,
			IDs:      core.IDs{TMDB: int64(8001 + i)},
			ShowKey:  show,
			ShowIDs:  core.IDs{TMDB: 88, TVDB: 880},
			Season:   s,
			Episode:  e,
			Title:    fmt.Sprintf("Episode %d", i+1),
			Released: time.Date(2014, 10, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, (i+1)*7),
		}); err != nil {
			t.Fatal(err)
		}
	}

	tvdbAired := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	tvdbDVD := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	if err := c.SetEpisodeOrder(ctx, show, tvdbDVD); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HydrateEpisodeLayout(ctx, show); err != nil {
		t.Fatal(err)
	}
	if err := c.SetEpisodeOrder(ctx, show, tvdbAired); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HydrateEpisodeLayout(ctx, show); err != nil {
		t.Fatal(err)
	}

	// Matching TVDB aired request gets the split (S01E21 -> S02E09).
	airedReq := core.SearchRequest{
		Type:          core.TypeEpisode,
		ArrTitleKey:   show,
		EpisodeSource: core.MetadataTVDB,
		EpisodeOrder:  tvdbAired,
		Season:        1,
		Episode:       21,
	}
	split, err := c.LocalReleaseSeasonSplit(ctx, airedReq)
	if err != nil || split.Season != 2 || split.Offset != 12 || split.Length != 12 {
		t.Fatalf("matching TVDB aired split = %+v, err=%v; want S02 offset=12 len=12", split, err)
	}

	// A request for TVDB DVD (same Source, different Kind) must not receive
	// TVDB aired's split layout.
	dvdReq := airedReq
	dvdReq.EpisodeOrder = tvdbDVD
	wrongSplit, err := c.LocalReleaseSeasonSplit(ctx, dvdReq)
	if err != nil || wrongSplit.Season != 0 {
		t.Fatalf("mismatched TVDB DVD split = %+v, err=%v; want empty split", wrongSplit, err)
	}
}
