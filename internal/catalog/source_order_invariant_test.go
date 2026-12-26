package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

type layoutSource struct {
	core.MetadataSource
}

func (layoutSource) ID() core.MetadataSourceID { return core.MetadataTVDB }
func (layoutSource) Configured() bool          { return true }
func (layoutSource) Capabilities() core.MetadataCaps {
	return core.MetadataCaps{Shows: true, EpisodeOrders: []string{core.OrderAired, core.OrderDVD}}
}
func (layoutSource) Seasons(_ context.Context, _ core.ProviderRef, order core.EpisodeOrder) ([]core.SeasonSummary, error) {
	n := 2025
	if order.Kind == core.OrderDVD {
		n = 1
	}
	return []core.SeasonSummary{{Season: n, Title: "Season", EpisodeCount: -1}}, nil
}
func (layoutSource) Episodes(_ context.Context, _ core.ProviderRef, order core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	one, two := 2, 1
	if order.Kind == core.OrderDVD {
		one, two = two, one
	}
	return []core.EpisodeDetail{
		{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "301", Type: core.TypeEpisode}, IDs: core.IDs{TMDB: 7001, TVDB: 301},
			Season: season, Episode: one, Title: "Matched", AirDate: "2025-01-02"},
		{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "302", Type: core.TypeEpisode}, IDs: core.IDs{TVDB: 302},
			Season: season, Episode: two, Title: "Provider only", AirDate: "2025-01-01"},
	}, nil
}

func TestSourceOrderPreservesEpisodeIdentityAcrossOrders(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := metadataDate("2026-01-01")
	c, err := New(db, nil, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	c.MetadataSources().Register(layoutSource{})
	show := core.ShowKey(70)
	legacy := core.EpisodeKey(70, 1, 1)
	for _, title := range []core.Title{
		{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 70, TVDB: 300}, Title: "Show", Released: metadataDate("2024-01-01")},
		{Key: legacy, Type: core.TypeEpisode, IDs: core.IDs{TMDB: 7001}, ShowKey: show, ShowIDs: core.IDs{TMDB: 70, TVDB: 300}, Season: 1, Episode: 1, Title: "Matched", Released: metadataDate("2025-01-02")},
	} {
		if err := c.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
	}
	const user = 4
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES (?,?,1)`, user, legacy); err != nil {
		t.Fatal(err)
	}
	official := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	dvd := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	c.SetEpisodeOrderDefault(func(context.Context, *core.Title) (EffectiveEpisodeOrder, error) {
		return EffectiveEpisodeOrder{LibraryDefault: official, LibraryID: 2}, nil
	})
	seasons, err := c.Children(ctx, show)
	if err != nil || len(seasons) != 1 || !seasons[0].Key.Allocated() {
		t.Fatalf("year season: %+v %v", seasons, err)
	}
	items, err := c.Children(ctx, seasons[0].Key)
	if err != nil || len(items) != 2 {
		t.Fatalf("episodes: %+v %v", items, err)
	}
	extra := items[0].Key
	if !extra.Allocated() || items[1].Key != legacy || items[1].ParentKey != seasons[0].Key || items[1].Season != 2025 {
		t.Fatalf("unexpected official identities: %+v", items)
	}
	if err := c.SetEpisodeOrder(ctx, show, dvd); err != nil {
		t.Fatal(err)
	}
	layout, err := c.HydrateEpisodeLayout(ctx, show)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := layout.EpisodeAt(1, 1)
	if !ok || a.Key != legacy {
		t.Fatalf("matched identity changed: %+v", a)
	}
	b, ok := layout.EpisodeOn(metadataDate("2025-01-01"))
	if !ok || b.Key != extra || b.Episode != 2 {
		t.Fatalf("allocated identity changed: %+v", b)
	}
	next, err := c.NextStoredEpisode(ctx, legacy)
	if err != nil || next.Key != extra || next.Season != 1 || next.Episode != 2 {
		t.Fatalf("next: %+v %v", next, err)
	}
	tallies, err := c.AiredEpisodeTallies(ctx, user, []core.RatingKey{show}, time.Time{}, nil)
	if err != nil || tallies[show].Total != 2 || tallies[show].Seasons[1] != (core.EpisodeTally{Aired: 2, Played: 1}) {
		t.Fatalf("watch state: %+v %v", tallies, err)
	}
	special := core.EpisodeKey(70, 0, 1)
	if err := c.UpsertDetailedTitle(ctx, core.Title{Key: special, Type: core.TypeEpisode, ShowKey: show, ShowIDs: core.IDs{TMDB: 70}, Episode: 1,
		Title: "Special", Released: metadataDate("2025-01-01")}); err != nil {
		t.Fatal(err)
	}
	tallies, err = c.AiredEpisodeTallies(ctx, user, []core.RatingKey{show}, metadataDate("2025-01-01"), nil)
	if err != nil || tallies[show].Total != 3 || len(tallies[show].Judge) != 1 || tallies[show].Judge[0] != legacy ||
		tallies[show].Seasons[0].Aired != 1 || tallies[show].Seasons[1] != (core.EpisodeTally{Aired: 1}) {
		t.Fatalf("provider air dates, retained special and watch key: %+v %v", tallies, err)
	}
	if err := c.SetEpisodeOrder(ctx, show, core.EpisodeOrder{}); err != nil {
		t.Fatal(err)
	}
	restored, ok, err := c.CachedEpisodeLayout(ctx, show)
	if err != nil || !ok || restored.Order != official {
		t.Fatalf("restored layout: %+v %v", restored, err)
	}
	if ep, found := restored.EpisodeAt(2025, 2); !found || ep.Key != legacy {
		t.Fatalf("original coordinate changed: %+v", ep)
	}
}

func TestEpisodeOrderBatchFeedsPointReadersAndInvalidates(t *testing.T) {
	c := newChunkTestCatalog(t)
	defer c.Close()
	c.MetadataSources().Register(layoutSource{})
	ctx := t.Context()
	official := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	dvd := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	library := EffectiveEpisodeOrder{LibraryDefault: official, LibraryID: 2, LibraryName: "Series"}
	c.SetEpisodeOrderDefault(func(context.Context, *core.Title) (EffectiveEpisodeOrder, error) {
		return library, nil
	})
	first, second := core.ShowKey(70), core.ShowKey(71)
	if err := c.UpsertDetailedTitles(ctx, []core.Title{
		{Key: first, Type: core.TypeShow, IDs: core.IDs{TMDB: 70, TVDB: 300}, Title: "With override"},
		{Key: second, Type: core.TypeShow, IDs: core.IDs{TMDB: 71, TVDB: 310}, Title: "With default"},
	}); err != nil {
		t.Fatal(err)
	}
	manual, err := c.CreateManualTitle(ctx, ManualTitleInput{Type: "show", Title: "Manual show"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetEpisodeOrder(ctx, first, dvd); err != nil {
		t.Fatal(err)
	}

	measured, stats := store.WithQueryStats(reqmemo.WithPageSnapshot(ctx))
	stats.TrackAllStatements()
	c.PreloadStored(measured, []core.RatingKey{first, second, manual.Key, first})
	check := func(key core.RatingKey, want EffectiveEpisodeOrder) {
		t.Helper()
		got, err := c.EffectiveEpisodeOrder(measured, key)
		if err != nil || got != want {
			t.Fatalf("effective order for %s = %+v, %v, want %+v", key, got, err, want)
		}
	}
	withOverride, withDefault := library, library
	withOverride.Order, withOverride.Override = dvd, dvd
	withDefault.Order = official
	check(first, withOverride)
	check(second, withDefault)
	check(manual.Key, EffectiveEpisodeOrder{Order: manualAired, LibraryDefault: manualAired})
	var batchReads, pointReads int64
	for _, stmt := range stats.Statements() {
		switch {
		case strings.Contains(stmt.SQL, "LEFT JOIN catalog_episode_order o ON o.show_key=t.key"):
			batchReads += stmt.Count
		case strings.Contains(stmt.SQL, "FROM catalog_episode_order WHERE show_key="):
			pointReads += stmt.Count
		}
	}
	if batchReads != 1 || pointReads != 0 {
		t.Fatalf("episode order reads = %d batched and %d point, want 1 and 0", batchReads, pointReads)
	}

	// Reuse the same request after edits to exercise both memoized outcomes.
	if err := c.SetEpisodeOrder(ctx, first, core.EpisodeOrder{}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetEpisodeOrder(ctx, second, dvd); err != nil {
		t.Fatal(err)
	}
	check(first, withDefault)
	check(second, withOverride)
}

type linkedLayoutSource struct{ layoutSource }

func (linkedLayoutSource) Lookup(context.Context, core.ProviderRef) (*core.Title, error) {
	return &core.Title{Type: core.TypeShow, IDs: core.IDs{IMDB: "tt0123000", TVDB: 970}, Title: "Linked", Released: metadataDate("2020-01-01")}, nil
}

type absoluteGapSource struct{ layoutSource }

func (absoluteGapSource) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	counts := []int{32, 21, 18, 17, 24}
	out := make([]core.SeasonSummary, len(counts))
	for i, count := range counts {
		out[i] = core.SeasonSummary{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprint(500 + i), Type: core.TypeSeason}, Season: i + 1, EpisodeCount: count}
	}
	return out, nil
}

func (absoluteGapSource) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	if season != 5 {
		return nil, nil
	}
	return []core.EpisodeDetail{{
		Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "589", Type: core.TypeEpisode},
		IDs: core.IDs{TMDB: 7089, TVDB: 589}, Season: 5, Episode: 1,
		Title: "Compensation for Power", AirDate: "2009-12-17",
	}}, nil
}

func TestSourceOrderBackfillsMissingAbsoluteEpisode(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.MetadataSources().Register(absoluteGapSource{})
	show := core.ShowKey(31910)
	titles := []core.Title{{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 31910, TVDB: 79824}, Title: "Naruto Shippuden", Released: metadataDate("2007-02-15")}}
	for season, count := range []int{32, 21, 18, 17, 24} {
		n := season + 1
		titles = append(titles, core.Title{Key: core.SeasonKey(31910, n), Type: core.TypeSeason, ShowKey: show, Season: n, ChildCount: count, Released: metadataDate("2007-02-15")})
	}
	titles = append(titles, core.Title{Key: core.EpisodeKey(31910, 5, 1), Type: core.TypeEpisode, IDs: core.IDs{TMDB: 7089}, ShowKey: show, Season: 5, Episode: 1, Title: "Compensation for Power", Released: metadataDate("2009-12-17")})
	if err := c.upsertMany(ctx, titles, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	official := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	c.SetEpisodeOrderDefault(func(context.Context, *core.Title) (EffectiveEpisodeOrder, error) {
		return EffectiveEpisodeOrder{LibraryDefault: official, LibraryID: 2}, nil
	})
	seasons, err := c.Children(ctx, show)
	if err != nil {
		t.Fatal(err)
	}
	var fifth core.RatingKey
	for _, season := range seasons {
		if season.Season == 5 {
			fifth = season.Key
		}
	}
	if fifth == 0 {
		t.Fatalf("season 5 missing from provider order: %+v", seasons)
	}
	episodes, err := c.Children(ctx, fifth)
	if err != nil || len(episodes) != 1 {
		t.Fatalf("season 5 episodes = %+v, %v", episodes, err)
	}
	if got := episodes[0].AbsoluteEpisode; got != 89 {
		t.Fatalf("S05E01 absolute = %d, want 89", got)
	}
}

func TestAllocatedSourceAliasKeepsCanonicalWatchIdentity(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.MetadataSources().Register(linkedLayoutSource{})
	canonical := core.ShowKey(700)
	if err := c.UpsertDetailedTitle(ctx, core.Title{Key: canonical, Type: core.TypeShow, IDs: core.IDs{TMDB: 700, IMDB: "tt0123000"},
		Title: "Original", Released: metadataDate("2020-01-01")}); err != nil {
		t.Fatal(err)
	}
	hit := core.MetadataHit{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "970", Type: core.TypeShow}}
	stub, err := c.SourceSummary(ctx, hit)
	if err != nil || !stub.Key.Allocated() {
		t.Fatalf("initial identity: %v %v", stub.Key, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO state_watch(user_id,rating_key,view_count) VALUES (1,?,1)`, stub.Key); err != nil {
		t.Fatal(err)
	}
	c.SetSourceIdentityRekey(func(ctx context.Context, tx *sql.Tx, old, next *core.Title, ranges []core.TitleKeyRange) (func(), error) {
		if len(ranges) != 1 || old.Key != stub.Key || next.Key != canonical {
			t.Fatalf("wrong alias migration: %+v", ranges)
		}
		_, err := tx.ExecContext(ctx, `UPDATE state_watch SET rating_key=? WHERE rating_key=?`, next.Key, old.Key)
		return nil, err
	})
	opened, err := c.Get(ctx, stub.Key)
	if err != nil || opened.Key != canonical || opened.IDs.TMDB != 700 || opened.IDs.TVDB != 970 {
		t.Fatalf("opened: %+v %v", opened, err)
	}
	again, err := c.SourceSummary(ctx, hit)
	if err != nil || again.Key != canonical {
		t.Fatalf("summary after linking: %+v %v", again, err)
	}
	var watchKey core.RatingKey
	if err := db.QueryRowContext(ctx, `SELECT rating_key FROM state_watch WHERE user_id=1`).Scan(&watchKey); err != nil || watchKey != canonical {
		t.Fatalf("watch identity: %v %v", watchKey, err)
	}
	alias, err := c.CachedTitle(ctx, stub.Key)
	if err != nil || alias.Key != canonical {
		t.Fatalf("alias stopped resolving: %+v %v", alias, err)
	}
}

func TestReleaseSplitFromMirroredAiredSeason(t *testing.T) {
	layout := EpisodeLayout{Seasons: map[int]core.RatingKey{1: 1}, Complete: map[int]bool{1: true}}
	aired := time.Date(2014, 10, 4, 0, 0, 0, 0, time.UTC)
	for n := 1; n <= 25; n++ {
		if n == 13 {
			aired = aired.AddDate(0, 3, 0)
		}
		layout.Episodes = append(layout.Episodes, EpisodeCoordinate{Season: 1, Episode: n, AirDate: aired})
		aired = aired.AddDate(0, 0, 7)
	}
	episodes, ok := consecutiveSplitEpisodes(layout, false)
	if !ok {
		t.Fatal("full aired season rejected")
	}
	for _, n := range []int{12, 20, 21} {
		part := splitAtBroadcastBreak(episodes, n)
		if n == 12 {
			if part.Season != 0 {
				t.Fatalf("first cour was renumbered: %+v", part)
			}
		} else if part.Season != 2 || part.Offset != 12 || part.Length != 13 || !part.RequireTitle {
			t.Fatalf("episode %d: wrong split %+v", n, part)
		}
	}
	layout.Complete[1] = false
	if _, ok := consecutiveSplitEpisodes(layout, false); ok {
		t.Fatal("incomplete season accepted as split evidence")
	}
}
