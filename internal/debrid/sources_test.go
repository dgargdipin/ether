package debrid

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// inventoryInner is an inner indexer that reports its configured sources.
type inventoryInner struct {
	fakeInner
	missing error
	torrent bool
}

func (i *inventoryInner) MissingSources() error   { return i.missing }
func (i *inventoryInner) HasTorrentIndexer() bool { return i.torrent }

func TestIndexerMissingSources(t *testing.T) {
	h := newHarness(t, 1<<20, "realdebrid")
	usenet := false
	inner := &inventoryInner{}
	x := NewIndexer(inner, h.svc)
	// Without the Usenet check wired, only "no indexers at all" is known.
	if err := x.MissingSources(); err != nil {
		t.Fatalf("unwired: %v", err)
	}
	x.SetUsenetReady(func() bool { return usenet })
	if err := x.MissingSources(); !errors.Is(err, core.ErrNoTorrentSources) || !errors.Is(err, core.ErrNoSources) || !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("debrid only, no torrent indexer: %v", err)
	}
	inner.torrent = true
	if err := x.MissingSources(); err != nil {
		t.Fatalf("torrent indexer present: %v", err)
	}
	inner.torrent, usenet = false, true
	if err := x.MissingSources(); err != nil {
		t.Fatalf("usenet provider present: %v", err)
	}
	inner.missing = core.ErrNoSources
	if err := x.MissingSources(); !errors.Is(err, core.ErrNoSources) || errors.Is(err, core.ErrNoTorrentSources) {
		t.Fatalf("no indexers: %v", err)
	}
	// An enabled plugin source is a source, though not a Usenet provider.
	inner.missing, usenet = nil, false
	plugins := true
	x.SetPluginSources(func() bool { return plugins })
	if err := x.MissingSources(); err != nil {
		t.Fatalf("plugin source present: %v", err)
	}
	if x.UsenetReady() {
		t.Fatal("a plugin source counted as a Usenet provider")
	}
	plugins = false
	if err := x.MissingSources(); !errors.Is(err, core.ErrNoTorrentSources) {
		t.Fatalf("plugin source off again: %v", err)
	}
	// Without debrid, a missing torrent indexer is not a problem.
	h.svc.UpdateConfig(config.Debrid{})
	if err := x.MissingSources(); err != nil {
		t.Fatalf("debrid off: %v", err)
	}
}

// With every Usenet provider off, an enabled plugin source must not keep
// Usenet releases in search: each would fail in Play before the plugin's own
// links were tried. Its links stay, and Usenet returns with a provider.
func TestPluginSourceDoesNotKeepUsenetReleasesWithoutProvider(t *testing.T) {
	r := newDirectRig(t, config.Debrid{})
	link := r.release("plugin")
	nzb := core.Release{ID: "nzb", Name: "Movie.2014.1080p", NZBURL: "https://ix.example/x.nzb", Protocol: core.ProtocolUsenet}
	inner := &fakeInner{results: []core.Release{nzb, link}}
	x := NewIndexer(inner, r.svc)
	usenet := false
	x.SetUsenetReady(func() bool { return usenet })
	x.SetPluginSources(func() bool { return true })
	ids := func() map[string]string {
		t.Helper()
		rels, err := x.Search(context.Background(), core.SearchRequest{Type: core.TypeMovie, Title: "Movie"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, rel := range rels {
			out[rel.ID] = rel.Protocol
		}
		return out
	}
	if got := ids(); len(got) != 1 || got["http-plugin"] != core.ProtocolHTTP {
		t.Fatalf("no Usenet provider, plugin source on: %v, want only the plugin link", got)
	}
	before := inner.fetched.Load()
	if _, err := x.FetchNZB(context.Background(), nzb); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("Usenet release without a provider: %v", err)
	}
	if inner.fetched.Load() != before {
		t.Fatal("fetched an NZB with no Usenet provider to read it")
	}
	usenet = true
	if got := ids(); got["nzb"] != core.ProtocolUsenet || got["http-plugin"] != core.ProtocolHTTP {
		t.Fatalf("Usenet provider on: %v", got)
	}
}

// A provider paused after rejecting its key keeps reporting ErrAuth, so a
// later play can say the key was rejected rather than "not available".
func TestAuthPauseStaysClassifiable(t *testing.T) {
	h := newHarness(t, 1<<20, "realdebrid")
	h.cacheEverywhere(testHash)
	p := h.provs["realdebrid-0"]
	p.mu.Lock()
	p.authFail = true
	p.mu.Unlock()
	for i := range 2 {
		_, err := h.svc.Acquire(context.Background(), torrentRelease("t"))
		if !errors.Is(err, ErrAuth) || !errors.Is(err, core.ErrDebridAuth) {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if i == 1 && !strings.Contains(err.Error(), "paused") {
			t.Fatalf("second acquire should hit the auth pause: %v", err)
		}
	}
}
