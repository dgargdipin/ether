package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Owner indexers and plugin sources share one priority scale: the app hands
// the resolver both kinds in the one search order, and equal releases go
// to whichever source the owner placed first, in either direction.
func TestRankingTieFollowsOneOrderAcrossIndexerKinds(t *testing.T) {
	ctx := context.Background()
	release := func(id, indexerID, indexer string) core.Release {
		r := withParsed(rel(id, "The.Signal.2026.1080p.WEB-DL.DDP5.1.H.264-GRP", 8<<10))
		r.Protocol = core.ProtocolUsenet
		r.IndexerID, r.Indexer = indexerID, indexer
		r.PubDate = time.Time{}
		return r
	}
	for _, tc := range []struct {
		name         string
		site, plugin int
		want         string
	}{
		{"plugin placed first", 1, 0, "from-plugin"},
		{"indexer placed first", 0, 1, "from-site"},
		{"plugin never placed", 0, config.UnplacedPluginPriority, "from-site"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testCfg()
			cfg.Indexers = []config.Indexer{
				{ID: "site", Name: "Site", Enabled: true, Priority: tc.site},
				{ID: config.PluginIndexerID("org.easynews"), Name: "Easynews", Kind: config.IndexerKindAddon, Plugin: "org.easynews", Enabled: true, Priority: tc.plugin},
			}
			// The plugin's copy arrives first, so arrival order alone cannot
			// produce the "indexer placed first" answer.
			svc := New(&fakeIndexer{releases: []core.Release{
				release("from-plugin", "plugin:org.easynews", "Easynews"),
				release("from-site", "site", "Site"),
			}}, fakeHealth{}, nil, cfg, Options{})
			t.Cleanup(func() { svc.Close() })
			res, err := svc.Resolve(ctx, core.ResolveRequest{Title: signal2026(), Client: appleTV4K()})
			if err != nil {
				t.Fatal(err)
			}
			if res.Release.ID != tc.want {
				t.Fatalf("picked %q, want %q", res.Release.ID, tc.want)
			}
		})
	}
}
