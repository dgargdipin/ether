package resolver

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// setRescueAnswer makes inner's next answers (the rescue's) a public copy of
// the shared hash and a new hash C.
func setRescueAnswer(inner *gapIndexer) {
	inner.mu.Lock()
	inner.canonical = []core.Release{hintTorrent("b-public", "Show.S01E28.720p.HDTV-GRP", hintHashShared, false), hintTorrent("c", "Show.S01E28.480p.WEB-DL-GRP", hintHashC, false)}
	inner.mu.Unlock()
	inner.missing = false
}

// The canonical results reused alone (as the console's rules preview
// reads them) leave out a hash whose private copy only the alias query
// saw.
func TestSearchCacheHintsCanonicalReuseKeepsAliasPrivacy(t *testing.T) {
	inner := &aliasIndexer{
		canonical: []core.Release{
			hintTorrent("b-public", "Show.1080p.WEB-DL-GRP", hintHashShared, false),
			hintTorrent("a", "Show.720p.HDTV-GRP", hintHashPublic, false),
		},
		alias: []core.Release{hintTorrent("b-private", "Show.S02E01.1080p.WEB-DL-PRIV", hintHashShared, true)},
	}
	svc, hinter := newHintSearchService(t, inner)
	ctx := hintPlaybackCtx(t)
	req := svc.searchRequest(ctx, hintSearchTitle())
	if _, _, err := svc.searchWithNumbering(ctx, &req, true); err != nil || !inner.aliased {
		t.Fatalf("search: %v (alias ran %v)", err, inner.aliased)
	}
	hinter.calls()
	if _, cached, err := svc.searchCached(hintPlaybackCtx(t), searchRequestFor(hintSearchTitle()), false); err != nil || !cached {
		t.Fatalf("canonical reuse: cached %v, %v", cached, err)
	}
	calls := hinter.calls()
	if len(calls) != 2 || !slices.Equal(calls[1], []string{hintHashPublic}) {
		t.Fatalf("asked %v, want only the public hash on the canonical reuse", calls)
	}
}

// An incomplete detail refill keeps any private copies out of a later
// rescue's ask.
func TestSearchCacheHintsRefillPrivacyReachesRescue(t *testing.T) {
	inner := &gapIndexer{aliasIndexer: &aliasIndexer{canonical: []core.Release{
		hintTorrent("a", "Show.S01E28.1080p.WEB-DL-GRP", hintHashPublic, false),
		hintTorrent("b-private", "Show.S01E28.720p.WEB-DL-PRIV", hintHashShared, true),
	}}, missing: true}
	svc, hinter := newHintSearchService(t, inner)
	done := svc.RefillSearchCache(hintSearchTitle())
	if done == nil {
		t.Fatal("no refill started")
	}
	<-done
	hinter.calls()
	entry, cached := svc.searchEntryFor(searchRequestFor(hintSearchTitle()))
	if !cached || !entry.incomplete || !slices.Contains(entry.private, hintHashShared) {
		t.Fatal("the incomplete refill did not retain its private-copy evidence")
	}
	before := len(hinter.calls())
	setRescueAnswer(inner)
	ctx := core.WithIndexerPurpose(hintPlaybackCtx(t), core.IndexerPurposeRescue)
	if _, path := svc.searchRescue(ctx, searchRequestFor(hintSearchTitle())); path != "live-complete" {
		t.Fatalf("rescue answered from %q", path)
	}
	calls := hinter.calls()
	if len(calls) != before+1 || !slices.Equal(calls[before], []string{hintHashC}) {
		t.Fatalf("asked %v, want only C from the rescue", calls)
	}
}

// A .torrent that preparation found private keeps its hash out of a later
// rescue's ask, though no search result carried the private flag.
func TestSearchCacheHintsPreparedPrivacyReachesRescue(t *testing.T) {
	inner := &gapIndexer{aliasIndexer: &aliasIndexer{canonical: []core.Release{
		hintTorrent("a", "Show.S01E28.1080p.WEB-DL-GRP", hintHashPublic, false),
		{ID: "b-file", Name: "Show.S01E28.720p.WEB-DL-PRIV", Protocol: core.ProtocolTorrent, NZBURL: "https://tracker.example/1.torrent", Size: 2 << 30, IndexerID: "idx"},
	}}}
	svc, hinter := newHintSearchService(t, inner)
	ctx := hintPlaybackCtx(t)
	req := svc.searchRequest(ctx, hintSearchTitle())
	if _, _, err := svc.searchWithNumbering(ctx, &req, true); err != nil {
		t.Fatal(err)
	}
	hinter.calls()
	svc.cachePreparedSources(hintSearchTitle(), map[string]core.Release{"b-file": {ID: "b-file", Protocol: core.ProtocolTorrent, InfoHash: hintHashShared, Private: true}})
	setRescueAnswer(inner)
	rctx := core.WithIndexerPurpose(hintPlaybackCtx(t), core.IndexerPurposeRescue)
	if _, path := svc.searchRescue(rctx, req); path != "live-complete" {
		t.Fatalf("rescue answered from %q", path)
	}
	calls := hinter.calls()
	if len(calls) != 2 || !slices.Equal(calls[1], []string{hintHashC}) {
		t.Fatalf("asked %v, want the primary ask, then only C from the rescue", calls)
	}
}
