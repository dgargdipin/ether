package availability

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type rejectIDValidator struct {
	*fakeValidator
	reject map[string]string
}

func (v rejectIDValidator) FeedCandidate(ctx context.Context, t *core.Title, r core.Release) (core.Release, string, error) {
	if reason := v.reject[r.ID]; reason != "" {
		return r, reason, nil
	}
	return v.fakeValidator.FeedCandidate(ctx, t, r)
}

func TestVerifyPassChecksDualLinkAddonTorrentsAndUsenet(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	x.c.Availability.Verify = false
	x.c.Availability.Monitor = true
	x.c.Availability.MovieMode = config.ModePlayable
	x.c.Availability.ShowMode = config.ModePlayable
	x.c.Availability.Debrid = true
	x.c.Debrid.Providers = []config.DebridProvider{{ID: "tb", Kind: config.DebridTorBox, Enabled: true, APIKey: "k"}}
	x.c.Usenet.Providers = []config.UsenetProvider{{Enabled: true, Host: "news.local"}}
	x.f.sources = nil // search-only addon install

	movTor := core.Title{
		Key: core.MovieKey(9101), Type: core.TypeMovie, Title: "Dual Link Torrent",
		Year: 2026, Released: x.now.Add(-24 * time.Hour),
	}
	movNzb := core.Title{
		Key: core.MovieKey(9102), Type: core.TypeMovie, Title: "Dual Link Usenet",
		Year: 2026, Released: x.now.Add(-24 * time.Hour),
	}
	movHTTP := core.Title{
		Key: core.MovieKey(9103), Type: core.TypeMovie, Title: "On Demand Only HTTP",
		Year: 2026, Released: x.now.Add(-24 * time.Hour),
	}
	x.cat.titles[movTor.Key] = movTor
	x.cat.titles[movNzb.Key] = movNzb
	x.cat.titles[movHTTP.Key] = movHTTP

	torHash := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	cacheChecked := map[string]bool{}
	x.s.d.CacheCheck = func(_ context.Context, hashes []string) (map[string]bool, bool) {
		out := map[string]bool{}
		for _, h := range hashes {
			cacheChecked[strings.ToLower(h)] = true
			if strings.EqualFold(h, torHash) {
				out[h] = true
			}
		}
		return out, true
	}

	// Simulate Stremio add-on releases where newznab/origin.go stamped StreamOnDemand=true
	// because StreamURL is populated alongside InfoHash or NZBURL.
	x.s.RecordSearch(ctx, &movTor, []core.Release{{
		ID: "addon-tor", Name: "Dual.Link.Torrent.2026.1080p.WEB-DL", Indexer: "AIOStreams",
		Protocol: core.ProtocolTorrent, InfoHash: torHash,
		StreamURL: "https://addon.local/fallback/tor", StreamOnDemand: true,
	}})
	x.s.RecordSearch(ctx, &movNzb, []core.Release{{
		ID: "addon-nzb", Name: "Dual.Link.Usenet.2026.1080p.WEB-DL", Indexer: "AIOStreams",
		Protocol: core.ProtocolUsenet, NZBURL: "https://addon.local/nzb/1",
		StreamURL: "https://addon.local/fallback/nzb", StreamOnDemand: true,
	}})
	x.s.RecordSearch(ctx, &movHTTP, []core.Release{{
		ID: "addon-http", Name: "On.Demand.Only.HTTP.2026.1080p.WEB-DL", Indexer: "AIOStreams",
		Protocol: core.ProtocolHTTP, StreamURL: "https://addon.local/stream/1", StreamOnDemand: true,
	}})

	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}

	gp := x.s.currentGatePolicy()
	if !cacheChecked[torHash] || !x.s.isGateOpen(ctx, gp, movTor.Key) {
		t.Fatalf("dual-link addon torrent was skipped by verifyPass: cacheChecked=%v gateOpen=%v", cacheChecked[torHash], x.s.isGateOpen(ctx, gp, movTor.Key))
	}
	if !x.s.isGateOpen(ctx, gp, movNzb.Key) {
		t.Fatalf("dual-link addon Usenet NZB was skipped by verifyPass (calls=%d)", x.v.calls)
	}
	if x.s.isGateOpen(ctx, gp, movHTTP.Key) {
		t.Fatal("on-demand HTTP-only addon stream unexpectedly opened gate")
	}
	if x.v.calls != 1 {
		t.Fatalf("VerifyFeedCandidate calls=%d, want 1 (only Usenet NZB, not HTTP StreamOnDemand)", x.v.calls)
	}
}

func TestDirectHTTPVerificationWithNoProviderAllowance(t *testing.T) {
	x := setup(t)
	ctx := t.Context()
	x.c.Availability.Monitor = false
	x.c.Availability.Checks = 0
	feed := x.f.sources[0]
	title := x.cat.titles[core.MovieKey(1)]
	direct := core.Release{
		ID: "direct-http", Name: "Film.2020.1080p.WEB-DL", Indexer: feed.Name,
		Protocol: core.ProtocolHTTP, StreamURL: "https://stream.example/film",
	}
	if err := x.s.remember(ctx, feed, title, direct, x.s.policy()); err != nil {
		t.Fatal(err)
	}
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if !x.s.isGateOpen(ctx, x.s.currentGatePolicy(), title.Key) {
		t.Fatal("direct HTTP descriptor was skipped when the provider allowance was zero")
	}
}

func TestViewerSearchRetainsUncachedTorrentForLaterVerification(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	x.c.Availability.Verify = false
	x.c.Availability.Monitor = true
	x.c.Availability.MovieMode = config.ModePlayable
	x.c.Availability.Debrid = true
	x.c.Debrid.Providers = []config.DebridProvider{{ID: "tb", Kind: config.DebridTorBox, Enabled: true, APIKey: "k"}}
	x.f.sources = nil // search-only addon install

	mov := core.Title{
		Key: core.MovieKey(9201), Type: core.TypeMovie, Title: "Late Cache Movie",
		Year: 2026, Released: x.now.Add(-20 * 24 * time.Hour),
		IDs: core.IDs{IMDB: "tt0009201"},
	}
	x.cat.titles = map[core.RatingKey]core.Title{mov.Key: mov}
	x.s.d.Catalog = probeCatalog{
		fakeCatalog: x.cat,
		homes:       map[core.RatingKey]time.Time{mov.Key: x.now.Add(-time.Hour)},
	}
	x.s.d.Validator = rejectIDValidator{fakeValidator: x.v, reject: map[string]string{"cam-bad": "quality profile rejected CAM"}}

	torHash := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	cached := false
	cacheCalls := 0
	x.s.d.CacheCheck = func(_ context.Context, hashes []string) (map[string]bool, bool) {
		cacheCalls++
		out := map[string]bool{}
		for _, h := range hashes {
			if cached && strings.EqualFold(h, torHash) {
				out[h] = true
			}
		}
		return out, true
	}
	x.s.d.Search = func(context.Context, core.SearchRequest) ([]core.Release, error) {
		t.Fatal("verification searched for a title")
		return nil, nil
	}
	x.s.RecordSearch(ctx, &mov, []core.Release{
		{ID: "cam-bad", Name: "Late.Cache.Movie.2026.HDCAM", Indexer: "AIOStreams", Protocol: core.ProtocolUsenet, NZBURL: "https://nzb.local/cam"},
		{ID: "tor-good", Name: "Late.Cache.Movie.2026.1080p.WEB-DL", Indexer: "AIOStreams", Protocol: core.ProtocolTorrent, InfoHash: torHash},
	})
	// The first verification retains the torrent without opening the gate.
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	gp := x.s.currentGatePolicy()
	if x.s.isGateOpen(ctx, gp, mov.Key) {
		t.Fatal("uncached torrent opened gate")
	}
	if cacheCalls != 1 {
		t.Fatalf("cacheCalls=%d on first cycle, want 1 (no redundant verifyPass re-check)", cacheCalls)
	}
	if ex, err := x.s.Explain(ctx, mov.Key); err != nil || ex.Code != "release_date" {
		t.Fatalf("Explain=%+v err=%v, want display by release date", ex, err)
	}

	// 61 minutes later, TorBox caches the torrent. verifyPass re-checks the remembered
	// hash without repeating the indexer probe and opens the gate.
	cached = true
	x.now = x.now.Add(61 * time.Minute)
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if !x.s.isGateOpen(ctx, gp, mov.Key) {
		t.Fatal("remembered probe torrent did not open gate once cached on TorBox")
	}
}

type failingEpisodesCatalog struct {
	*fakeCatalog
	err error
}

func (f failingEpisodesCatalog) CachedDiscoveryEpisodes(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, error) {
	return nil, f.err
}

func TestVerifyTitleDoesNotSynthesizePremiereForUnreleasedShowOrError(t *testing.T) {
	t.Run("unreleased and undated shows", func(t *testing.T) {
		x := setup(t)
		ctx := context.Background()
		x.c.Availability.Verify = false
		x.c.Availability.Monitor = true
		x.c.Availability.ShowMode = config.ModePlayable

		futureShow := core.Title{
			Key: core.ShowKey(9301), Type: core.TypeShow, IDs: core.IDs{TMDB: 9301},
			Title: "Future Premiere", Released: x.now.Add(48 * time.Hour),
		}
		undatedShow := core.Title{
			Key: core.ShowKey(9302), Type: core.TypeShow, IDs: core.IDs{TMDB: 9302},
			Title: "Undated Premiere",
		}
		x.cat.titles[futureShow.Key] = futureShow
		x.cat.titles[undatedShow.Key] = undatedShow

		futureEpKey := core.EpisodeKey(9301, 1, 1)
		undatedEpKey := core.EpisodeKey(9302, 1, 1)
		if err := x.s.remember(ctx, x.f.sources[0], core.Title{Key: futureEpKey, Type: core.TypeEpisode, Title: "Future Premiere"}, core.Release{
			ID: "fut-s01e01", Name: "Future.Premiere.S01E01.1080p.WEB-DL", Indexer: "Fake", Protocol: core.ProtocolUsenet, NZBURL: "https://nzb.local/fut",
		}, x.s.policy()); err != nil {
			t.Fatal(err)
		}
		if err := x.s.remember(ctx, x.f.sources[0], core.Title{Key: undatedEpKey, Type: core.TypeEpisode, Title: "Undated Premiere"}, core.Release{
			ID: "und-s01e01", Name: "Undated.Premiere.S01E01.1080p.WEB-DL", Indexer: "Fake", Protocol: core.ProtocolUsenet, NZBURL: "https://nzb.local/und",
		}, x.s.policy()); err != nil {
			t.Fatal(err)
		}

		if err := x.s.Cycle(ctx); err != nil {
			t.Fatal(err)
		}
		gp := x.s.currentGatePolicy()
		if x.s.isGateOpen(ctx, gp, futureEpKey) {
			t.Fatal("synthetic S01E01 opened gate for unreleased future show")
		}
		if x.s.isGateOpen(ctx, gp, undatedEpKey) {
			t.Fatal("synthetic S01E01 opened gate for undated show")
		}
		if x.v.calls != 0 {
			t.Fatalf("VerifyFeedCandidate spent %d checks on unreleased/undated synthetic S01E01", x.v.calls)
		}
	})

	t.Run("CachedDiscoveryEpisodes error fails closed", func(t *testing.T) {
		x := setup(t)
		ctx := context.Background()
		releasedShow := core.Title{
			Key: core.ShowKey(9303), Type: core.TypeShow, IDs: core.IDs{TMDB: 9303},
			Title: "Errored Episodes Show", Released: x.now.Add(-time.Hour),
		}
		x.cat.titles[releasedShow.Key] = releasedShow
		x.s.d.Catalog = failingEpisodesCatalog{fakeCatalog: x.cat, err: errors.New("db busy")}

		epKey := core.EpisodeKey(9303, 1, 1)
		got, err := x.s.verifyTitle(ctx, epKey, x.now)
		if err == nil || got != nil {
			t.Fatalf("verifyTitle synthesized %+v (err=%v) despite CachedDiscoveryEpisodes error", got, err)
		}
	})

	t.Run("manual and local undated episodes do not need playable gate", func(t *testing.T) {
		x := setup(t)
		cfg := x.c.Availability
		cfg.ShowMode = config.ModePlayable
		if x.s.needsPlayableGate(core.Title{Key: core.EpisodeKey(9304, 1, 1), Type: core.TypeEpisode, ManualType: "manual"}, x.now, cfg) {
			t.Fatal("manual undated episode returned needsPlayableGate=true")
		}
		if x.s.needsPlayableGate(core.Title{Key: core.LocalKey(42), Type: core.TypeEpisode}, x.now, cfg) {
			t.Fatal("local undated episode returned needsPlayableGate=true")
		}
	})
}

func TestVerifyYieldsToPlaybackStartAndResumesDuringPlayback(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	x.c.Availability.Verify = false
	x.c.Availability.Monitor = true
	x.c.Availability.MovieMode = config.ModePlayable
	x.c.Availability.Debrid = true
	x.c.Debrid.Providers = []config.DebridProvider{{ID: "tb", Kind: config.DebridTorBox, Enabled: true, APIKey: "k"}}
	x.f.sources = []core.ReleaseFeed{{ID: "tor", Name: "Tor", Generation: "g1", Protocol: core.ProtocolTorrent, Supported: true}}

	// Queue 30 torrents so pass 1 caps at 24 and would normally trigger pass 2 for the rest.
	for i := 1; i <= 30; i++ {
		mov := core.Title{
			Key: core.MovieKey(int64(9400 + i)), Type: core.TypeMovie, Title: "Batch Movie",
			Year: 2026, Released: x.now.Add(-24 * time.Hour),
		}
		x.cat.titles[mov.Key] = mov
		hash := strings.Repeat("a", 38) + string([]byte{'0' + byte(i/10), '0' + byte(i%10)})
		if err := x.s.remember(ctx, x.f.sources[0], mov, core.Release{
			ID: "rel-" + hash[38:], Name: "Batch.Movie.2026.1080p.WEB-DL",
			Indexer: "Tor", Protocol: core.ProtocolTorrent, InfoHash: hash,
		}, x.s.policy()); err != nil {
			t.Fatal(err)
		}
	}

	active := false
	x.s.d.Active = func() bool { return active }
	var yield context.CancelFunc
	x.s.d.VerifyContext = func(parent context.Context) (context.Context, func()) {
		ctx, cancel := context.WithCancel(parent)
		yield = cancel
		return ctx, cancel
	}
	cacheCalls := 0
	allCached := false
	x.s.d.CacheCheck = func(_ context.Context, hashes []string) (map[string]bool, bool) {
		cacheCalls++
		if !allCached {
			// An incoming playback reservation interrupts the first cache call.
			active = true
			yield()
			return nil, false
		}
		if len(hashes) != 1 {
			t.Fatalf("cache batch during playback = %d, want 1", len(hashes))
		}
		out := make(map[string]bool, len(hashes))
		for _, h := range hashes {
			out[h] = true
		}
		return out, true
	}

	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if cacheCalls != 1 {
		t.Fatalf("verify continued into further passes during active playback: cacheCalls=%d, want 1", cacheCalls)
	}

	// Unchecked torrents must NOT have been deferred +1h because playback started mid-RPC.
	var deferred int
	if err := x.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_releases WHERE next_check > ?`, x.now.Unix()).Scan(&deferred); err != nil {
		t.Fatal(err)
	}
	if deferred != 0 {
		t.Fatalf("playback pause deferred %d torrents by +1h, want 0", deferred)
	}

	// The next cycle verifies them while playback is open.
	allCached = true
	if err := x.s.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	gp := x.s.currentGatePolicy()
	if !x.s.isGateOpen(ctx, gp, core.MovieKey(9401)) || !x.s.isGateOpen(ctx, gp, core.MovieKey(9430)) {
		t.Fatal("torrents did not verify while playback was open")
	}
}
