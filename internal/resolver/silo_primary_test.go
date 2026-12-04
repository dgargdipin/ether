package resolver

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

type primarySiloTestIndexer struct {
	fakeIndexer
	primary      []core.Release
	primaryCalls int
	timeout      bool
	t            *testing.T
}

func (i *primarySiloTestIndexer) SearchWithOptions(ctx context.Context, req core.SearchRequest, opts core.IndexerSearchOptions) (core.IndexerSearchResult, error) {
	i.primaryCalls++
	if !slices.Equal(opts.OnlyIndexers, []string{"torrentdb"}) || req.Fresh {
		i.t.Errorf("primary lookup used %+v (fresh=%t)", opts, req.Fresh)
	}
	if i.timeout {
		<-ctx.Done()
		core.NoteSearchIncomplete(ctx)
		core.SearchGatherFrom(ctx).MarkIncomplete()
		return core.IndexerSearchResult{}, ctx.Err()
	}
	return core.IndexerSearchResult{Releases: i.primary}, nil
}

func (i *primarySiloTestIndexer) FetchNZB(_ context.Context, rel core.Release) ([]byte, error) {
	return (debrid.Payload{
		Kind: config.DebridTorBox, Provider: "torbox", InfoHash: rel.InfoHash,
		Path: rel.Name, ReleaseID: rel.ID, Size: rel.Size, URL: "https://example.tb-cdn.pw/dld/fixture",
	}).Encode(), nil
}

func TestSiloPrimaryIndexerPlayback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		height      string
		language    string
		selector    string
		protocol    core.Protocol
		owner       bool
		unhealthy   bool
		timeout     bool
		wantPrimary bool
		wantFleet   bool
	}{
		{name: "ready", height: "1080p", language: "en", owner: true, wantPrimary: true},
		{name: "logical auto", height: "1080p", language: "en", selector: core.KindAutoVersionID, owner: true, wantPrimary: true},
		{name: "too low", height: "720p", language: "en", owner: true, wantPrimary: true, wantFleet: true},
		{name: "original audio unknown", height: "1080p", owner: true, wantPrimary: true, wantFleet: true},
		{name: "health failure", height: "1080p", language: "en", owner: true, unhealthy: true, wantPrimary: true, wantFleet: true},
		{name: "expired budget", height: "1080p", language: "en", owner: true, timeout: true, wantPrimary: true, wantFleet: true},
		{name: "explicit version", height: "1080p", language: "en", selector: "fleet", owner: true, wantFleet: true},
		{name: "another frontend", height: "1080p", language: "en", protocol: "vela", owner: true, wantFleet: true},
		{name: "guest", height: "1080p", language: "en", wantFleet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := rel("local", "The.Signal.1999."+tc.height+".WEB-DL.DD5.1.H264-LOCAL.mkv", 8000)
			primary.Protocol, primary.IndexerID, primary.InfoHash = core.ProtocolTorrent, "torrentdb", hashA
			primary.Info = releaseparse.Parse(primary.Name)
			if tc.language != "" {
				primary.Info.Languages = []string{tc.language}
			}
			fleet := rel("fleet", "The.Signal.1999.1080p.WEB-DL.DD5.1.H264-FLEET.mkv", 8000)
			fleet.Protocol, fleet.IndexerID, fleet.InfoHash = core.ProtocolTorrent, "torrentio", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			idx := &primarySiloTestIndexer{t: t, primary: []core.Release{primary}, timeout: tc.timeout}
			idx.releases = []core.Release{fleet}
			health := fakeHealth{}
			if tc.unhealthy {
				health.unhealthy = map[string]bool{"local": true}
			}
			cfg := testCfg()
			cfg.Debrid.CachedOnly = true
			svc := New(idx, health, nil, cfg, Options{SiloPrimaryIndexer: "torrentdb", SiloPrimaryLookup: idx})
			defer svc.Close()
			title := matrixTitle()
			title.Language = "en"
			caps := webCaps()
			caps.Protocol = "silo"
			if tc.protocol != "" {
				caps.Protocol = tc.protocol
			}
			caps.Containers = []string{"mkv"}
			viewer := &core.User{ID: 1, IsOwner: tc.owner, PreferOriginal: true}
			ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
			ctx, fleetCoverage := core.WithSearchCoverage(ctx)
			ctx, fleetGather, _ := core.WithSearchGather(ctx)
			got, err := svc.Resolve(ctx, core.ResolveRequest{Title: title, Client: caps, User: viewer, Prefer: tc.selector})
			wantID := primary.ID
			if tc.wantFleet {
				wantID = fleet.ID
			}
			if err != nil || got == nil || got.Release.ID != wantID {
				t.Fatalf("Resolve got %+v, %v; want %s", got, err, wantID)
			}
			if (idx.primaryCalls == 1) != tc.wantPrimary || (idx.searches.Load() > 0) != tc.wantFleet {
				t.Fatalf("primary calls=%d fleet calls=%d", idx.primaryCalls, idx.searches.Load())
			}
			if fleetCoverage.Incomplete() || fleetGather.Incomplete() {
				t.Fatal("the primary lookup marked the full fleet search incomplete")
			}
			if !tc.wantFleet {
				if _, ok := svc.peekSearchCacheFor(searchRequestFor(title)); ok {
					t.Fatal("primary answer populated the fleet cache")
				}
				if got.VersionSelector != tc.selector {
					t.Fatalf("got selector %q, want %q", got.VersionSelector, tc.selector)
				}
			}
		})
	}
}
