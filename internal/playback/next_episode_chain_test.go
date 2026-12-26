package playback

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// nextEpisodeChain is the real path from "nearly finished" to measured
// tracks: indexer client, resolver and playback manager. Only the indexer's
// server, the Usenet reads and the media probe are stand-ins.
type nextEpisodeChain struct {
	h         *harness
	resolver  *resolver.Service
	fleet     *newznab.Manager
	e1, e2    core.RatingKey
	caps      core.ClientCaps
	allowance *core.NextEpisodeAllowance

	copies   atomic.Int32 // releases the indexer has of each episode
	mu       sync.Mutex
	requests []string
}

type chainEngine struct{ c *nextEpisodeChain }

func (e chainEngine) Open(ctx context.Context, id string, _ []byte) (core.MediaSource, error) {
	f := e.c.h.engine
	f.mu.Lock()
	if f.releases[id] == nil {
		f.releases[id] = mkv(id, 2<<30, 50*time.Minute)
	}
	f.mu.Unlock()
	return f.Open(ctx, id, []byte("nzb-"+id))
}

func (e chainEngine) Prefetch(ctx context.Context, id string, _ []byte, off, n int64) error {
	return e.c.h.engine.Prefetch(ctx, id, []byte("nzb-"+id), off, n)
}

type chainHealth struct{}

func (chainHealth) Check(context.Context, []byte) (bool, error) { return true, nil }

func newNextEpisodeChain(t *testing.T, copies int, ix config.Indexer, prefetch bool) *nextEpisodeChain {
	t.Helper()
	c := &nextEpisodeChain{
		e1: core.EpisodeKey(1396, 4, 1), e2: core.EpisodeKey(1396, 4, 2), caps: defaultCaps("phone"),
		allowance: &core.NextEpisodeAllowance{},
	}
	c.caps.Protocol = "plex"
	c.copies.Store(int32(copies))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("t") {
		case "caps":
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,season,ep"/></searching></caps>`)
			return
		case "get":
			c.note("nzb " + q.Get("id"))
			fmt.Fprintf(w, `<?xml version="1.0"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file poster="a" date="1" subject="&quot;%[1]s.mkv&quot; yEnc (1/1)"><groups><group>a.b</group></groups><segments><segment bytes="700000" number="1">%[1]s@example</segment></segments></file></nzb>`, q.Get("id"))
			return
		}
		c.note("search " + q.Get("ep"))
		fmt.Fprint(w, `<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel>`)
		for n := range int(c.copies.Load()) {
			ep := q.Get("ep")
			name := fmt.Sprintf("Boundary.Bay.S04E%02s.1080p.WEB-DL.H.264-GRP%d", ep, n)
			link := fmt.Sprintf("http://%s/api?t=get&amp;id=e%s-%d", r.Host, ep, n)
			fmt.Fprintf(w, `<item><title>%s</title><guid>%s</guid><link>%s</link><enclosure url="%s" length="2147483648" type="application/x-nzb"/><newznab:attr name="size" value="%d"/></item>`, name, name, link, link, 2147483648+n)
		}
		fmt.Fprint(w, `</channel></rss>`)
	}))
	t.Cleanup(server.Close)
	ix.ID, ix.Name, ix.URL, ix.APIKey, ix.Enabled = "ix", "Indexer One", server.URL, "k", true
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	c.fleet = newznab.NewManager(db, []config.Indexer{ix}, newznab.Options{})
	t.Cleanup(c.fleet.Close)
	c.resolver = resolver.New(c.fleet, chainHealth{}, nil, config.Defaults(t.TempDir()), resolver.Options{})
	t.Cleanup(func() { _ = c.resolver.Close() })
	c.h = newHarness(t, nil, nil, func(h *harness, _ *Options) {
		h.testResolver, h.testEngine = c.resolver, chainEngine{c}
		h.cfg.Cache.PrefetchNextEpisode = prefetch
		for i, key := range []core.RatingKey{c.e1, c.e2} {
			h.catalog.titles[key] = &core.Title{Key: key, Type: core.TypeEpisode, ShowKey: core.ShowKey(1396), ShowTitle: "Boundary Bay",
				Season: 4, Episode: i + 1, Title: fmt.Sprint("Part ", i+1), Runtime: 50 * time.Minute, Released: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}
		}
	})
	return c
}

func (c *nextEpisodeChain) note(what string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, what)
}

func (c *nextEpisodeChain) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.requests
	c.requests = nil
	return out
}

// play watches episode 1, whose page never looked for episode 2.
func (c *nextEpisodeChain) play(t *testing.T) {
	t.Helper()
	ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
	if _, err := c.h.m.Prepare(ctx, owner, c.e1, c.caps); err != nil {
		t.Fatal(err)
	}
	c.take()
}

// know leaves episode 2's releases in the search cache without its NZB.
func (c *nextEpisodeChain) know(t *testing.T) {
	t.Helper()
	ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
	if _, err := c.fleet.Search(ctx, core.SearchRequest{Type: core.TypeEpisode, Title: "Boundary Bay", Season: 4, Episode: 2}); err != nil {
		t.Fatal(err)
	}
	c.take()
}

// prepare runs what the prefetcher starts near the end of episode 1, and
// returns what it asked the indexer for.
func (c *nextEpisodeChain) prepare(t *testing.T) []string {
	t.Helper()
	done := make(chan struct{})
	ctx := core.WithNextEpisodePreparation(core.WithUnattendedSearch(t.Context()), c.e1, nil)
	ctx = core.WithNextEpisodeAllowance(ctx, c.allowance)
	if c.h.m.PrewarmWithOutcome(ctx, owner, c.e2, c.caps, core.PrewarmOptions{Reason: core.PrewarmNextEpisode, PrefetchBytes: 48 << 20, DuringPlayback: true},
		func(core.PrefetchResult) { close(done) }) == core.PrewarmScheduled {
		<-done
	}
	return c.take()
}

// forget drops the prepared file, as another device's report finds it.
func (c *nextEpisodeChain) forget() {
	c.h.m.mu.Lock()
	defer c.h.m.mu.Unlock()
	clear(c.h.m.warm)
	clear(c.h.m.warmMisses)
	clear(c.h.m.warmRequests)
}

func (c *nextEpisodeChain) measured() bool {
	info, ok := c.h.m.WarmProbeInfo(owner, c.caps, c.e2)
	return ok && !info.Estimated && len(info.Streams) > 0
}

func TestNextEpisodeKnownReleaseIsDownloadedOnce(t *testing.T) {
	c := newNextEpisodeChain(t, 1, config.Indexer{}, true)
	c.know(t)
	c.play(t)
	if got := c.prepare(t); !slices.Equal(got, []string{"nzb e2-0"}) || !c.measured() {
		t.Fatalf("asked %v, measured %v; want one NZB and measured tracks", got, c.measured())
	}
}

func TestNextEpisodeAttemptsShareOneDownload(t *testing.T) {
	c := newNextEpisodeChain(t, 3, config.Indexer{}, true)
	c.h.engine.releases = map[string]*fakeRelease{}
	c.know(t)
	c.play(t)
	var asked []string
	for range 4 {
		asked = append(asked, c.prepare(t)...)
		c.forget()
	}
	if len(asked) != 1 {
		t.Fatalf("four attempts asked %v, want one NZB", asked)
	}
}

func TestNextEpisodeOffAsksNothing(t *testing.T) {
	c := newNextEpisodeChain(t, 1, config.Indexer{}, false)
	c.know(t)
	c.play(t)
	if got := c.prepare(t); len(got) != 0 {
		t.Fatalf("asked %v with the preparation off", got)
	}
}

func TestNextEpisodeNeverSearchedIsFound(t *testing.T) {
	c := newNextEpisodeChain(t, 1, config.Indexer{}, true)
	c.play(t)
	if got := c.prepare(t); !slices.Equal(got, []string{"search 2", "nzb e2-0"}) || !c.measured() {
		t.Fatalf("asked %v, measured %v; want one search, one NZB and measured tracks", got, c.measured())
	}
	if got := c.prepare(t); len(got) != 0 {
		t.Fatalf("a prepared episode asked again: %v", got)
	}
}

func TestNextEpisodeAttemptsShareOneSearch(t *testing.T) {
	c := newNextEpisodeChain(t, 0, config.Indexer{}, true)
	var asked []string
	for range 4 {
		asked = append(asked, c.prepare(t)...)
		c.forget()
	}
	if !slices.Equal(asked, []string{"search 2"}) {
		t.Fatalf("four attempts asked %v, want one search", asked)
	}
}

// A search that found nothing must not answer for Play, which asks again.
func TestNextEpisodeEmptySearchLeavesPlayAlone(t *testing.T) {
	c := newNextEpisodeChain(t, 1, config.Indexer{}, true)
	c.play(t)
	c.copies.Store(0)
	if got := c.prepare(t); !slices.Equal(got, []string{"search 2"}) {
		t.Fatalf("asked %v", got)
	}
	c.copies.Store(1)
	ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
	if _, err := c.h.m.Prepare(ctx, owner, c.e2, c.caps); err != nil {
		t.Fatalf("Play after an empty search: %v (asked %v)", err, c.take())
	}
}

// The indexer allows three requests a day, and Play used most of them: the rest is
// Play's, and later reports do not try again.
func TestNextEpisodeLeavesAShortDailyLimitToPlay(t *testing.T) {
	c := newNextEpisodeChain(t, 1, config.Indexer{DailyLimit: 3}, true)
	c.play(t)
	for range 3 {
		if got := c.prepare(t); len(got) != 0 {
			t.Fatalf("asked %v with the daily limit nearly used", got)
		}
		c.forget()
	}
}

func TestNextEpisodeNotReleasedAsksNothing(t *testing.T) {
	c := newNextEpisodeChain(t, 1, config.Indexer{}, true)
	c.play(t)
	c.h.catalog.titles[c.e2].Released = c.h.clock.Now().Add(48 * time.Hour)
	if got := c.prepare(t); len(got) != 0 {
		t.Fatalf("asked %v for an episode that is not out", got)
	}
}
