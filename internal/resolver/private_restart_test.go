package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

const restartPrivateHash = "7777777777777777777777777777777777777777"

func privateTorrent(id, name string) core.Release {
	r := rel(id, name, 8000)
	r.Protocol, r.InfoHash, r.Private = core.ProtocolTorrent, restartPrivateHash, true
	return r
}

// After a restart the library's private copies count once they are read.
func TestLibraryPrivateCopyCountsAfterRestart(t *testing.T) {
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
	v := &replayVault{entry: vault.Entry{
		Key: vault.TorrentKey(restartPrivateHash), Kind: vault.KindTorrent, Private: true,
		Name: "The.Signal.1999.1080p.BluRay.x264-GRP", Size: 8000 << 20, Health: vault.HealthOK,
	}}
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{Vault: v, Verifier: v})
	defer s.Close()
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	var tr Trace
	if _, _, _, err := s.libraryCandidates(context.Background(), req, s.searchRequest(context.Background(), req.Title), core.QualityProfile{Name: "Library", Language: "any"}, "fp", &tr, true); err != nil {
		t.Fatal(err)
	}
	if !core.PrivateHashSeen(restartPrivateHash) {
		t.Fatal("the library's private copy did not count")
	}
}

// After a restart a stored pin's privacy counts when the title resolves.
func TestPinPrivateCopyCountsAfterRestart(t *testing.T) {
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
	ctx := context.Background()
	s := New(&fakeIndexer{releases: movieReleases()}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	if _, err := s.Pin(ctx, req.Title.Key, "", privateTorrent("priv", "The.Signal.1999.1080p.BluRay.x264-GRP"), ""); err != nil {
		t.Fatal(err)
	}
	core.ForgetPrivateHashes() // the restart
	s.Resolve(ctx, req)
	if !core.PrivateHashSeen(restartPrivateHash) {
		t.Fatal("the pinned private copy did not count")
	}
}

// After a restart a discovered private copy counts when the title resolves.
func TestDiscoveredPrivateCopyCountsAfterRestart(t *testing.T) {
	core.ForgetPrivateHashes()
	t.Cleanup(core.ForgetPrivateHashes)
	r := privateTorrent("known", "The.Signal.1999.1080p.BluRay.x264-GRP")
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{Discovered: func(context.Context, *core.Title) []core.Release { return []core.Release{r} }})
	defer s.Close()
	s.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if !core.PrivateHashSeen(restartPrivateHash) {
		t.Fatal("the discovered private copy did not count")
	}
}
