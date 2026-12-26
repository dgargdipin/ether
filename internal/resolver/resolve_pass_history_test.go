package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// With Usenet first, the fallback pass lists the first pass's rows ahead of
// its own. Ranks must stay on the releases they were given to.
func TestHistoryRanksSurviveUsenetFallback(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.SourcePreference = PreferUsenet
	torrent := func(id, name, hash string, mb int64) core.Release {
		r := rel(id, name, mb)
		r.Protocol, r.InfoHash = core.ProtocolTorrent, hash
		return r
	}
	ix := &fakeIndexer{releases: []core.Release{
		rel("usenet1", "The.Signal.1999.1080p.BluRay.x264-AAA", 9000),
		rel("usenet2", "The.Signal.1999.1080p.WEB-DL.x264-CCC", 8000),
		rel("usenet3", "The.Signal.1999.1080p.WEB-DL.x264-DDD", 7000),
		torrent("torrent1", "The.Signal.1999.1080p.BluRay.x264-BBB", "0123456789abcdef0123456789abcdef01234567", 8500),
		torrent("torrent2", "The.Signal.1999.1080p.WEB-DL.x264-EEE", "89abcdef0123456789abcdef0123456789abcdef", 6000),
	}}
	svc := New(ix, fakeHealth{unhealthy: map[string]bool{"usenet": true}}, store.OpenTest(t), cfg, Options{})
	defer svc.Close()
	ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
	res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || res.Release.Protocol != core.ProtocolTorrent {
		t.Fatalf("res=%+v err=%v, want a torrent", res, err)
	}
	if err := svc.flushBookkeeping(t.Context()); err != nil {
		t.Fatal(err)
	}
	page, _, err := svc.History(t.Context(), HistoryFilter{Limit: 1})
	if err != nil || len(page) != 1 {
		t.Fatalf("history = %+v, %v", page, err)
	}
	rows, err := svc.HistorySearch(t.Context(), page[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	winner := false
	for _, r := range rows {
		if r.Rank > 0 && r.Protocol != string(core.ProtocolTorrent) {
			t.Errorf("failed Usenet release %s has rank %d", r.ReleaseID, r.Rank)
		}
		winner = winner || r.ReleaseID == res.Release.ID && r.Rank > 0
	}
	if !winner {
		t.Errorf("the release that played has no rank: %+v", rows)
	}
}
