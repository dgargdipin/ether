package playback

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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

type playPathTVDBSource struct {
	core.MetadataSource
}

func (playPathTVDBSource) ID() core.MetadataSourceID { return core.MetadataTVDB }
func (playPathTVDBSource) Configured() bool          { return true }

func (playPathTVDBSource) Capabilities() core.MetadataCaps {
	return core.MetadataCaps{Shows: true, EpisodeOrders: []string{core.OrderAired}}
}

func (playPathTVDBSource) FindByExternalID(_ context.Context, ids core.IDs, typ core.MediaType) ([]core.MetadataHit, error) {
	if typ == core.TypeShow && ids.TVDB == 79824 {
		return []core.MetadataHit{{Ref: core.ProviderRef{Source: core.MetadataTVDB, ID: "79824", Type: core.TypeShow}}}, nil
	}
	return nil, nil
}

func (playPathTVDBSource) Lookup(_ context.Context, ref core.ProviderRef) (*core.Title, error) {
	if ref.ID != "79824" {
		return nil, core.ErrNotFound
	}
	// TVDB series extended payload carries no ChildCount or LeafCount.
	return &core.Title{
		Type:          core.TypeShow,
		IDs:           core.IDs{TMDB: 31910, TVDB: 79824, IMDB: "tt0988824"},
		Title:         "Naruto Shippūden",
		OriginalTitle: "ナルト 疾風伝",
		Language:      "ja",
		Genres:        []string{"Animation"},
		Released:      time.Date(2007, 2, 15, 0, 0, 0, 0, time.UTC),
		Status:        "Ended",
	}, nil
}

func (playPathTVDBSource) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	out := make([]core.SeasonSummary, 22)
	for i := range out {
		out[i] = core.SeasonSummary{
			Ref:          core.ProviderRef{Source: core.MetadataTVDB, ID: fmt.Sprint(8001 + i), Type: core.TypeSeason},
			Season:       i + 1,
			Title:        fmt.Sprintf("Season %d", i+1),
			AirDate:      "2007-02-15",
			EpisodeCount: -1,
		}
	}
	return out, nil
}

func (playPathTVDBSource) Episodes(_ context.Context, _ core.ProviderRef, _ core.EpisodeOrder, season int) ([]core.EpisodeDetail, error) {
	if season != 5 {
		return nil, nil
	}
	return []core.EpisodeDetail{{
		Ref:            core.ProviderRef{Source: core.MetadataTVDB, ID: "79824091", Type: core.TypeEpisode},
		IDs:            core.IDs{TVDB: 79824091},
		Season:         5,
		Episode:        3,
		Absolute:       91,
		Title:          "Orochimaru's Inheritance",
		AirDate:        "2010-01-07",
		RuntimeMinutes: 24,
	}}, nil
}

type nzbAcceptingEngine struct {
	inner *fakeEngine
	rel   *fakeRelease
}

func (e *nzbAcceptingEngine) Open(ctx context.Context, releaseID string, _ []byte) (core.MediaSource, error) {
	e.inner.mu.Lock()
	e.inner.releases[releaseID] = e.rel
	e.inner.mu.Unlock()
	return e.inner.Open(ctx, releaseID, []byte("nzb-"+releaseID))
}

func (e *nzbAcceptingEngine) Prefetch(ctx context.Context, releaseID string, _ []byte, offset, length int64) error {
	return e.inner.Prefetch(ctx, releaseID, []byte("nzb-"+releaseID), offset, length)
}

type healthyChecker struct{}

func (healthyChecker) Check(context.Context, []byte) (bool, error) {
	return true, nil
}

// TestPlayPathCarriesShowEpisodeCountToAnimeQueries verifies issue #1311 end-to-end:
// pressing Play on Naruto Shippūden S05E03 (absolute 91, series total 500) after a
// TVDB show detail refresh and TVDB episode order projection preserves
// ShowEpisodeCount=500 through Catalog.Get -> playback.Prepare -> resolver.Resolve
// -> newznab.Search, issuing 3-digit "091" queries and matching a release indexed
// only under "091".
func TestPlayPathCarriesShowEpisodeCountToAnimeQueries(t *testing.T) {
	ctx := context.Background()
	const releaseTitle = "[Anime Time] Naruto Shippuden - 091 - Orochimaru's Inheritance [1080p][HEVC 10bit x265][AAC][Dual Audio].mkv"
	const validNZB = `<?xml version="1.0"?><nzb><file poster="anime" date="1700000000" subject="` + releaseTitle + `"><groups><group>alt.binaries.anime</group></groups><segments><segment bytes="1048576" number="1">seg1@anime.example</segment></segments></file></nzb>`

	var mu sync.Mutex
	var searchQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		base := "http://" + r.Host
		switch q.Get("t") {
		case "caps":
			fmt.Fprint(w, `<?xml version="1.0"?><caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tvdbid,season,ep"/></searching><categories><category id="5000" name="TV"><subcat id="5070" name="Anime"/></category></categories></caps>`)
		case "search", "tvsearch":
			rawQ := q.Get("q")
			if q.Get("t") == "search" && rawQ != "" {
				mu.Lock()
				searchQueries = append(searchQueries, rawQ)
				mu.Unlock()
			}
			// Simulate altHUB / DrunkenSlug: release "[Anime Time] Naruto Shippuden - 091 - ..."
			// matches ONLY 3-digit "091" queries, not S05E03 and not unpadded "91".
			if strings.HasSuffix(rawQ, " 091") {
				fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/">
  <channel>
    <item>
      <title>%s</title>
      <guid isPermaLink="false">althub-shippuden-091</guid>
      <link>%s/nzb?id=091</link>
      <pubDate>Thu, 07 Jan 2010 12:00:00 +0000</pubDate>
      <enclosure url="%s/nzb?id=091" length="650000000" type="application/x-nzb"/>
      <newznab:attr name="size" value="650000000"/>
      <newznab:attr name="category" value="5070"/>
    </item>
  </channel>
</rss>`, releaseTitle, base, base)
				return
			}
			fmt.Fprint(w, `<?xml version="1.0"?><rss version="2.0"><channel></channel></rss>`)
		default:
			fmt.Fprint(w, validNZB)
		}
	}))
	defer srv.Close()

	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cat.MetadataSources().Register(playPathTVDBSource{})
	official := core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	cat.SetMetadataSourceDefault(func(context.Context, *core.Title) (core.MetadataSourceID, error) {
		return core.MetadataTVDB, nil
	})
	cat.SetEpisodeOrderDefault(func(context.Context, *core.Title) (catalog.EffectiveEpisodeOrder, error) {
		return catalog.EffectiveEpisodeOrder{LibraryDefault: official, LibraryID: 1}, nil
	})

	showKey := core.ShowKey(31910)
	if err := cat.UpsertDetailedTitle(ctx, core.Title{
		Key:           showKey,
		Type:          core.TypeShow,
		IDs:           core.IDs{TMDB: 31910, TVDB: 79824, IMDB: "tt0988824"},
		Title:         "Naruto Shippūden",
		OriginalTitle: "ナルト 疾風伝",
		Language:      "ja",
		Genres:        []string{"Animation"},
		Keywords:      []string{"anime"},
		ChildCount:    20,
		LeafCount:     500,
		Released:      time.Date(2007, 2, 15, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 20; n++ {
		if err := cat.UpsertDetailedTitle(ctx, core.Title{
			Key:        core.SeasonKey(31910, n),
			Type:       core.TypeSeason,
			IDs:        core.IDs{TMDB: int64(3191000 + n)},
			ShowKey:    showKey,
			Season:     n,
			Title:      fmt.Sprintf("Season %d", n),
			ChildCount: 25,
			LeafCount:  25,
			Released:   time.Date(2007, 2, 15, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Refresh show details via TVDB (ChildCount=0, LeafCount=0) and browse Season 5.
	if _, err := cat.Get(ctx, showKey); err != nil {
		t.Fatal(err)
	}
	seasons, err := cat.Children(ctx, showKey)
	if err != nil {
		t.Fatal(err)
	}
	var season5Key core.RatingKey
	for _, s := range seasons {
		if s.Season == 5 {
			season5Key = s.Key
		}
	}
	if season5Key == 0 {
		t.Fatalf("season 5 missing in %+v", seasons)
	}
	eps, err := cat.Children(ctx, season5Key)
	if err != nil || len(eps) != 1 {
		t.Fatalf("season 5 episodes = %+v, err=%v", eps, err)
	}
	targetEpKey := eps[0].Key

	ix := newznab.NewManager(db, []config.Indexer{{
		ID:       "althub",
		Name:     "altHUB",
		URL:      srv.URL,
		Enabled:  true,
		Protocol: "usenet",
	}}, newznab.Options{})
	t.Cleanup(ix.Close)

	dataDir := payloadTempDir(t)
	cfg := config.Defaults(dataDir)
	cfg.Server.DefaultStreamLimit = 0
	resSvc := resolver.New(ix, healthyChecker{}, db, cfg, resolver.Options{})
	t.Cleanup(func() { _ = resSvc.Close() })

	fakeRel := &fakeRelease{ID: "shippuden-091", Name: releaseTitle, Size: 650_000_000, Duration: 24 * time.Minute}
	rawEngine := newFakeEngine(fakeRel)
	tr := newFakeTranscoder(rawEngine)
	quality := config.DefaultQuality()
	mgr, err := New(Deps{
		Resolver:   resSvc,
		Engine:     &nzbAcceptingEngine{inner: rawEngine, rel: fakeRel},
		Transcoder: tr,
		Catalog:    cat,
		Cache:      newFakeCache(),
		State:      newFakeState(),
		SelectProfile: func(caps core.ClientCaps, _ *core.User, _ string) core.QualityProfile {
			return quality.Profiles[1]
		},
		DB: db,
	}, cfg, Options{
		DataDir:     dataDir,
		ChunkSize:   4096,
		ReadAhead:   3,
		PinInterval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })

	ps, err := mgr.Prepare(ctx, owner, targetEpKey, defaultCaps("plex-apple-tv"))
	if err != nil {
		t.Fatalf("Prepare(Shippuden S05E03): %v", err)
	}
	if ps == nil {
		t.Fatal("Prepare returned nil PlaySession")
	}

	mu.Lock()
	gotQueries := slices.Clone(searchQueries)
	mu.Unlock()

	saw091 := false
	for _, q := range gotQueries {
		if q == "Naruto Shippuden 091" || q == "Naruto Shippūden 091" || q == "ナルト 疾風伝 091" {
			saw091 = true
		}
		if strings.HasSuffix(q, " 91") {
			t.Fatalf("live Play search sent unpadded query %q in %v", q, gotQueries)
		}
	}
	if !saw091 {
		t.Fatalf("live Play search never queried 091; queries = %v", gotQueries)
	}
}
