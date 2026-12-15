package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// cachedOnlyOff is the owner switching "Cached only" off.
func cachedOnlyOff(h *harness) {
	cfg := h.svc.Config()
	cfg.CachedOnly = false
	h.svc.UpdateConfig(cfg)
}

// With cached-only off, torrents the provider reports uncached stay in the
// results (after cached ones) so playback can send them to download.
func TestIndexerKeepsUncachedTorrentsWhenDownloadsAllowed(t *testing.T) {
	h := newHarness(t, 1<<20, "torbox")
	h.provs["torbox-0"].bulk = true
	h.provs["torbox-0"].cached[testHash] = true
	cachedOnlyOff(h)
	uncached := strings.Repeat("99", 20)
	inner := &fakeInner{results: []core.Release{
		{ID: "t-unc", Name: "Uncached", Protocol: core.ProtocolTorrent, InfoHash: uncached},
		{ID: "t-cached", Name: "Cached", Protocol: core.ProtocolTorrent, InfoHash: testHash},
	}}
	got, err := NewIndexer(inner, h.svc).Search(context.Background(), core.SearchRequest{Type: core.TypeMovie, Title: "Movie"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range got {
		ids = append(ids, r.ID)
	}
	if strings.Join(ids, ",") != "t-cached,t-unc" {
		t.Fatalf("results %v, want the uncached torrent kept after the cached one", ids)
	}
}

// A provider with a bulk availability check (TorBox) reports the torrent
// uncached during the search; with cached-only off, a Play's checks never
// start downloads, the resolver's QueueDownload sends the title's best
// release once, a retry follows that download instead of adding it again,
// and it plays when the download is done.
func TestQueueDownloadSendsOneReleasePerTitleAndFollowsIt(t *testing.T) {
	h := newHarness(t, 1<<20, "torbox")
	tb := h.provs["torbox-0"]
	tb.bulk = true
	cachedOnlyOff(h)
	other := strings.Repeat("cd", 20)
	if cached, definitive := h.svc.CheckCached(t.Context(), []string{testHash, other}); !definitive || cached[testHash] {
		t.Fatalf("availability check: %v %v", cached, definitive)
	}

	first := torrentRelease("r1")
	first.TitleIDs = core.IDs{TMDB: 603}
	// A check is only a check, cached-only or not.
	if _, err := h.svc.Acquire(t.Context(), first); !errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrDownloadQueued) || tb.downloading != 0 {
		t.Fatalf("check: err=%v downloading=%d", err, tb.downloading)
	}
	// Background checks (detail-page warm-up) never start downloads.
	bg := core.WithBackgroundBudget(t.Context(), func(context.Context, string, string, int64) error { return nil })
	if _, err := h.svc.QueueDownload(bg, first); errors.Is(err, core.ErrDownloadQueued) || tb.downloading != 0 {
		t.Fatalf("background: err=%v downloading=%d", err, tb.downloading)
	}
	if _, err := h.svc.QueueDownload(t.Context(), first); !errors.Is(err, core.ErrDownloadQueued) {
		t.Fatalf("queue: %v, want ErrDownloadQueued", err)
	}
	if tb.downloading != 1 {
		t.Fatalf("downloads started: %d, want 1", tb.downloading)
	}

	// Another release of the same title is not sent as well.
	second := torrentRelease("r2")
	second.InfoHash = other
	second.TitleIDs = first.TitleIDs
	if _, err := h.svc.QueueDownload(t.Context(), second); !errors.Is(err, core.ErrDownloadQueued) || tb.adds != 1 {
		t.Fatalf("second release: err=%v adds=%d", err, tb.adds)
	}
	// A retry of the queued release follows its download.
	if _, err := h.svc.Acquire(t.Context(), first); !errors.Is(err, core.ErrDownloadQueued) || tb.adds != 1 {
		t.Fatalf("retry while downloading: err=%v adds=%d", err, tb.adds)
	}

	// The download finished: the queued release now plays, from the
	// torrent already on the account, even with cached-only back on.
	tb.mu.Lock()
	tb.cached[testHash] = true
	tb.mu.Unlock()
	cfg := h.svc.Config()
	cfg.CachedOnly = true
	h.svc.UpdateConfig(cfg)
	if _, err := h.svc.Acquire(t.Context(), first); err != nil {
		t.Fatalf("after download: %v", err)
	}
	if tb.adds != 1 {
		t.Fatalf("torrents added: %d, want 1 (the queued one reused)", tb.adds)
	}
}

// Cached-only on keeps the old behaviour: nothing is sent to download.
func TestAcquireCachedOnlyNeverDownloads(t *testing.T) {
	h := newHarness(t, 1<<20, "torbox")
	tb := h.provs["torbox-0"]
	tb.bulk = true
	h.svc.CheckCached(t.Context(), []string{testHash})
	if _, err := h.svc.Acquire(t.Context(), torrentRelease("r1")); !errors.Is(err, core.ErrNotCached) || errors.Is(err, core.ErrDownloadQueued) || tb.downloading != 0 {
		t.Fatalf("cached-only: err=%v downloading=%d", err, tb.downloading)
	}
}

func TestUnconfirmedMissKeepsProviderFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/streams":
			fmt.Fprint(w, `{"transient":true,"transient_reason":"not_cached_slate"}`)
		case "/torrents/createtorrent", "/v1/api/torrents/createtorrent":
			http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		default:
			fmt.Fprint(w, `{"success":true,"data":[]}`)
		}
	}))
	defer server.Close()
	cfg := config.Debrid{Providers: []config.DebridProvider{
		{ID: "bridge", Kind: "debridge", BaseURL: server.URL, APIKey: "bridge-key", Enabled: true, Priority: 1},
		{ID: "box", Kind: "torbox", BaseURL: server.URL, APIKey: "box-key", Enabled: true, Priority: 2},
	}}
	rel := core.Release{ID: "fixture", Name: "Fixture.2020.1080p", InfoHash: testHash, Protocol: core.ProtocolTorrent}
	opts := Options{NewProvider: func(provider config.DebridProvider, opts ProviderOptions) (Provider, error) {
		opts.BaseURL = server.URL
		opts.HTTPClient = server.Client()
		if provider.Kind == "torbox" {
			return newTorBox(provider.APIKey, opts), nil
		}
		return newDebridge(provider.APIKey, opts), nil
	}}
	svc := NewService(cfg, opts)
	if _, err := svc.Acquire(t.Context(), rel); !errors.Is(err, ErrTransport) || errors.Is(err, core.ErrNotCached) {
		t.Fatalf("Acquire with an unchecked provider = %v", err)
	}
	svc = NewService(cfg, opts)
	if _, err := svc.QueueDownload(t.Context(), rel); !errors.Is(err, ErrTransport) || errors.Is(err, core.ErrDownloadQueued) {
		t.Fatalf("QueueDownload without a confirmed download = %v", err)
	}
}
