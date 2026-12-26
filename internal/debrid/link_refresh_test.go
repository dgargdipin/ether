package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTorBoxMidPlayLinkRejectionRecovery(t *testing.T) {
	for _, alternate := range []bool{false, true} {
		name := "temporary hold after two rejected renewals"
		if alternate {
			name = "fresh link recovers on one approved edge"
		}
		t.Run(name, func(t *testing.T) {
			const size = 4 << 20
			var advance atomic.Int64
			now := func() time.Time { return time.Now().Add(time.Duration(advance.Load())) }
			h := newHarnessWithClock(t, size, now, "torbox")
			h.cacheEverywhere(testHash)
			cfg := h.svc.Config()
			cfg.ReadAheadChunks = -1
			h.svc.UpdateConfig(cfg)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			raw, err := h.svc.Acquire(ctx, torrentRelease("renewal"))
			if err != nil {
				t.Fatal(err)
			}
			e := newFixtureEngine(h.svc, EngineOptions{Now: now, BlockSize: testBlock, HedgeDelay: -1, Logger: h.svc.log})
			defer e.Close()
			source, err := e.Open(ctx, "renewal", raw)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			src := source.(*httpSource)
			if _, err := src.ReadAtContext(ctx, make([]byte, 4096), 0); err != nil || !src.f.hasMedia.Load() {
				t.Fatalf("initial media read did not start playback: %v", err)
			}
			h.media.revokeAll()
			edge := newMediaServer(t, size)
			if alternate {
				e.recent.recordDelivery("torbox-0", urlHost(edge.URL), now(), true)
			}
			var calls atomic.Int32
			var times [3]atomic.Int64
			begin := time.Now()
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/torrents/requestdl" {
					t.Errorf("unexpected API path: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				call := calls.Add(1)
				if call <= int32(len(times)) {
					times[call-1].Store(int64(time.Since(begin)))
				}
				token := fmt.Sprintf("renewed-%d", call)
				link := h.media.URL + "/m/" + token
				if alternate {
					edge.issue(token)
				} else if call > 2 {
					h.media.issue(token)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": link})
			}))
			defer api.Close()
			h.svc.entryByID("torbox-0").p = fixtureTorBox(api.URL)
			read := func() (servedBy, error) {
				body, _, served, err := src.f.rangeGet(ctx, 1<<20, 1<<20+testBlock-1, true)
				if err != nil {
					return served, err
				}
				n, err := io.Copy(io.Discard, body)
				body.Close()
				if err == nil && n != testBlock {
					t.Errorf("read %d bytes, want %d", n, testBlock)
				}
				return served, err
			}
			served, err := read()
			if first := time.Duration(times[0].Load()); first < torBoxRenewalDelay {
				t.Errorf("first link renewal after %v, expected at least %v", first, torBoxRenewalDelay)
			}
			if alternate {
				if err != nil || served.host != urlHost(edge.URL) || calls.Load() != 1 || edge.requests.Load() != 2 {
					t.Fatalf("alternate edge = %+v, %v; API calls %d, edge probe plus read %d", served, err, calls.Load(), edge.requests.Load())
				}
				return
			}
			retry := core.SourceRetryAt(err)
			if retry.IsZero() || errors.Is(err, core.ErrArticleMissing) || calls.Load() != 2 {
				t.Fatalf("expected a temporary hold after two renewals: %v, deadline %v, calls %d", err, retry, calls.Load())
			}
			if gap := time.Duration(times[1].Load() - times[0].Load()); gap < 2*torBoxRenewalDelay {
				t.Errorf("second renewal followed after %v, expected at least %v", gap, 2*torBoxRenewalDelay)
			}
			if _, err := read(); !core.SourceRetryAt(err).Equal(retry) || calls.Load() != 2 {
				t.Fatalf("another read spent a renewal during the hold: %v, calls %d", err, calls.Load())
			}
			advance.Store(int64(retry.Sub(now()) + time.Millisecond))
			if _, err := read(); err != nil || calls.Load() != 3 {
				t.Fatalf("source did not recover after the hold: %v, calls %d", err, calls.Load())
			}
		})
	}
}

type failedRenewalProvider struct {
	Provider
	err   error
	calls int
}

func (p *failedRenewalProvider) Link(context.Context, Handle) (DirectLink, error) {
	p.calls++
	return DirectLink{}, p.err
}

func TestTorBoxPermanentRenewalFailureDoesNotHoldFollowup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider error
		want     error
	}{
		{"original lost", core.ErrNotCached, core.ErrOriginalLost},
		{"article missing", errFileMissing, core.ErrArticleMissing},
		{"replacement size mismatch", nil, core.ErrSourceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const size = 4 << 20
			ctx := t.Context()
			clock := newClock()
			h := newHarnessWithClock(t, size, clock.now, "torbox")
			h.cacheEverywhere(testHash)
			cfg := h.svc.Config()
			cfg.ReadAheadChunks = -1
			h.svc.UpdateConfig(cfg)
			raw, err := h.svc.Acquire(ctx, torrentRelease("renewal"))
			if err != nil {
				t.Fatal(err)
			}
			e := newFixtureEngine(h.svc, EngineOptions{Now: clock.now, BlockSize: testBlock, HedgeDelay: -1, Logger: h.svc.log})
			defer e.Close()
			source, err := e.Open(ctx, "renewal", raw)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			src := source.(*httpSource)
			if _, err := src.ReadAtContext(ctx, make([]byte, 4096), 0); err != nil || !src.f.hasMedia.Load() {
				t.Fatalf("initial read: %v", err)
			}
			entry := h.svc.entryByID("torbox-0")
			failed := &failedRenewalProvider{Provider: entry.p, err: tc.provider}
			if tc.provider != nil {
				entry.p = failed
			} else {
				// Model a renewed payload whose file size disagrees with the
				// size the reader committed to when playback began.
				src.f.mu.Lock()
				src.f.pl.Size--
				src.f.mu.Unlock()
			}
			_, gen := src.f.payload()
			src.f.markLinkExpired(gen)
			clock.add(torBoxRenewalDelay)
			_, _, err = src.f.link(ctx, false)
			if !errors.Is(err, tc.want) || !core.SourceRetryAt(err).IsZero() {
				t.Fatalf("first reader = %v, retry at %v, want %v with no retry time", err, core.SourceRetryAt(err), tc.want)
			}
			if tc.provider == nil && !strings.Contains(err.Error(), "different file size") {
				t.Fatalf("did not exercise size mismatch: %v", err)
			}
			fake := h.provs["torbox-0"]
			fake.mu.Lock()
			calls := fake.calls["link"] + failed.calls
			fake.mu.Unlock()
			_, _, err = src.f.link(ctx, false)
			if !errors.Is(err, core.ErrSourceUnavailable) || !core.SourceRetryAt(err).IsZero() {
				t.Fatalf("follow-up reader = %v, retry at %v, want permanent suppression", err, core.SourceRetryAt(err))
			}
			fake.mu.Lock()
			callsAfter := fake.calls["link"] + failed.calls
			fake.mu.Unlock()
			if callsAfter != calls {
				t.Fatalf("follow-up reader issued another link request (%d -> %d)", calls, callsAfter)
			}
		})
	}
}

// debridgeRig serves /v1/streams with the given ttl_seconds field and links
// into a media server (or from link), on a settable clock.
type debridgeRig struct {
	requests atomic.Int64
	fail     atomic.Bool // answer /v1/streams with an error
	ttlNext  atomic.Pointer[string]
	clock    *testClock
	media    *mediaServer
	svc      *Service
	eng      *Engine
	f        *remoteFile
	pickAt   time.Duration // link age at which readAfterWait picks it; zero is 29 seconds
	withDB   bool          // keep payloads in a database
}

const debridgeRigSize = 4 * testBlock

func newDebridgeRig(t *testing.T, ttl string, link ...func(n int64) string) *debridgeRig {
	t.Helper()
	return (&debridgeRig{}).start(t, ttl, link...)
}

func (r *debridgeRig) start(t *testing.T, ttl string, link ...func(n int64) string) *debridgeRig {
	t.Helper()
	media := newMediaServer(t, debridgeRigSize)
	r.clock, r.media = newClock(), media
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if r.fail.Load() {
			http.Error(w, "unavailable", http.StatusForbidden)
			return
		}
		n := r.requests.Add(1)
		u := ""
		if len(link) > 0 {
			u = link[0](n)
		} else {
			u = media.issue(fmt.Sprintf("db-%d", n))
		}
		field := ttl
		if next := r.ttlNext.Load(); next != nil {
			field = *next
		}
		fmt.Fprintf(w, `{"files":[{"path":"Movie.mkv","size":%d,"link":%q}]%s}`, debridgeRigSize, u, field)
	}))
	t.Cleanup(api.Close)
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "db", Kind: config.DebridDebridge, Enabled: true, BaseURL: api.URL, APIKey: testKey}}}
	opts := Options{Now: r.clock.now}
	if r.withDB {
		db, err := store.OpenMemory(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		opts.DB = db
	}
	r.svc = NewService(cfg, opts)
	t.Cleanup(r.svc.Close)
	ctx := context.Background()
	rel := core.Release{ID: "movie", InfoHash: testHash, MagnetURL: testHash}
	raw, err := r.svc.Acquire(ctx, rel)
	if err != nil {
		t.Fatal(err)
	}
	r.eng = newFixtureEngine(r.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache()})
	t.Cleanup(func() { r.eng.Close() })
	source, err := r.eng.Open(ctx, rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { source.Close() })
	r.f = source.(*httpSource).f
	return r
}

// readAfterWait picks a link at 29 seconds of a 60-second link, waits for a
// connection slot while the clock moves on by wait, and reads the first
// block. before runs once the link is picked.
func (r *debridgeRig) readAfterWait(t *testing.T, wait time.Duration, before func()) error {
	t.Helper()
	r.lookups(t, 1)
	if r.pickAt == 0 {
		r.pickAt = 29 * time.Second
	}
	r.clock.add(r.pickAt)
	for len(r.f.conns) < cap(r.f.conns) {
		r.f.conns <- struct{}{}
	}
	picked := make(chan struct{}, 1)
	r.svc.now = func() time.Time {
		now := r.clock.now()
		select {
		case picked <- struct{}{}:
		default:
		}
		return now
	}
	done := make(chan error, 1)
	go func() {
		body, _, _, err := r.f.rangeGet(context.Background(), 0, testBlock-1, false)
		if err == nil {
			_, err = io.Copy(io.Discard, body)
			body.Close()
		}
		done <- err
	}()
	<-picked
	r.clock.add(wait)
	if before != nil {
		before()
	}
	<-r.f.conns
	err := <-done
	if n := len(r.f.conns); n != cap(r.f.conns)-1 {
		t.Errorf("%d of %d connection slots held after the read", n, cap(r.f.conns))
	}
	for len(r.f.conns) > 0 {
		<-r.f.conns
	}
	r.eng.gate.mu.Lock()
	busy := len(r.eng.gate.busy)
	r.eng.gate.mu.Unlock()
	if busy != 0 {
		t.Errorf("host admission held after the read")
	}
	return err
}

func (r *debridgeRig) lookups(t *testing.T, n int) {
	t.Helper()
	for range n {
		if _, _, err := r.f.link(context.Background(), false); err != nil {
			t.Fatal(err)
		}
	}
}

// A short Debridge link is reused until its own refresh point, then
// regenerated once. The refresh point never falls at or before issuance.
// From four minutes up the usual margin applies.
func TestDebridgeShortLinkReuse(t *testing.T) {
	for _, tc := range []struct {
		ttl     int
		refresh time.Duration // after issue
	}{
		{1, 250 * time.Millisecond},
		{20, 5 * time.Second},
		{25, 6250 * time.Millisecond},
		{26, 6500 * time.Millisecond},
		{33, 8250 * time.Millisecond},
		{34, 34*time.Second - linkUseBudget},
		{60, 30 * time.Second},
		{40, 40*time.Second - linkUseBudget},
		{240, 240*time.Second - linkMargin},
		{3600, time.Hour - linkMargin},
	} {
		t.Run(fmt.Sprint(tc.ttl), func(t *testing.T) {
			r := newDebridgeRig(t, fmt.Sprintf(`,"ttl_seconds":%d`, tc.ttl))
			base := r.requests.Load()
			check := func(want int64) {
				t.Helper()
				if got := r.requests.Load() - base; got != want {
					t.Fatalf("%d stream requests, want %d", got, want)
				}
			}
			r.lookups(t, 5)
			check(0)
			r.clock.add(tc.refresh - time.Millisecond)
			r.lookups(t, 5)
			check(0)
			r.clock.add(time.Millisecond)
			r.lookups(t, 5)
			check(1)
		})
	}
}

// Debridge links without a positive ttl_seconds are kept once fetched for an
// open, as before.
func TestDebridgeLinkWithoutTTL(t *testing.T) {
	for _, ttl := range []string{`,"ttl_seconds":0`, ""} {
		r := newDebridgeRig(t, ttl)
		r.lookups(t, 1)
		base := r.requests.Load()
		for range 5 {
			r.lookups(t, 1)
			r.clock.add(time.Hour)
		}
		if got := r.requests.Load() - base; got != 0 {
			t.Errorf("ttl %q: %d stream requests, want 0", ttl, got)
		}
	}
}

// Other providers keep linkMargin, including short links.
func TestOtherProviderLinkMarginUnchanged(t *testing.T) {
	for _, ttl := range []time.Duration{time.Minute, torBoxLinkTTL} {
		h := newHarness(t, testBlock, config.DebridTorBox)
		clock := newClock()
		h.svc.now = clock.now
		fp := h.provs[config.DebridTorBox+"-0"]
		fp.ttl, fp.now = ttl, clock.now
		h.cacheEverywhere(testHash)
		ctx := context.Background()
		rel := torrentRelease("torrent")
		raw, err := h.svc.Acquire(ctx, rel)
		if err != nil {
			t.Fatal(err)
		}
		eng := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache()})
		source, err := eng.Open(ctx, rel.ID, raw)
		if err != nil {
			t.Fatal(err)
		}
		f := source.(*httpSource).f
		lookups := func(want int) {
			t.Helper()
			base := fp.callCount("link")
			for range 3 {
				if _, _, err := f.link(ctx, false); err != nil {
					t.Fatal(err)
				}
			}
			if got := fp.callCount("link") - base; got != want {
				t.Errorf("%s link: %d links for 3 lookups, want %d", ttl, got, want)
			}
		}
		if ttl <= linkMargin {
			lookups(3) // always due, as before
		} else {
			clock.add(ttl - linkMargin - time.Second)
			lookups(0)
			clock.add(time.Second)
			lookups(1)
		}
		source.Close()
		eng.Close()
	}
}

// A request that picked a fresh short link and then waited for a connection
// past the link's refresh point still sends it: the refresh point only makes
// the next lookup take a new link.
func TestDebridgeDueLinkSentAfterAdmission(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	base := int64(0)
	if err := r.readAfterWait(t, 2*time.Second, func() { base = r.requests.Load() }); err != nil {
		t.Fatal(err)
	}
	if got := r.requests.Load() - base; got != 0 || r.media.requests.Load() != 1 {
		t.Fatalf("%d stream requests, %d media requests after admission; want 0 and 1", got, r.media.requests.Load())
	}
}

// One that waited past the link's expiry sends on a new link.
func TestDebridgeRelinksAfterAdmission(t *testing.T) {
	media := newMediaServer(t, debridgeRigSize)
	var r *debridgeRig
	var admitted atomic.Bool
	var checkAdmission atomic.Bool
	r = newDebridgeRig(t, `,"ttl_seconds":60`, func(n int64) string {
		if checkAdmission.Load() {
			r.eng.gate.mu.Lock()
			admitted.Store(r.eng.gate.busy[dialAddr(media.URL)] == 1)
			r.eng.gate.mu.Unlock()
		}
		return media.issue(fmt.Sprintf("db-%d", n))
	})
	base := int64(0)
	if err := r.readAfterWait(t, 35*time.Second, func() {
		base = r.requests.Load()
		checkAdmission.Store(true)
	}); err != nil {
		t.Fatal(err)
	}
	if got := r.requests.Load() - base; got != 1 {
		t.Fatalf("%d stream requests after admission, want 1", got)
	}
	if !admitted.Load() || media.requests.Load() != 1 {
		t.Fatalf("refreshed during admission: %v, media requests: %d", admitted.Load(), media.requests.Load())
	}
}

// When that refresh fails, the range fails and the expired link is not sent.
func TestDebridgeFailedRelinkAfterAdmission(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	err := r.readAfterWait(t, 35*time.Second, func() { r.fail.Store(true) })
	if err == nil {
		t.Fatal("range read succeeded on an expired link")
	}
	if n := r.media.requests.Load(); n != 0 {
		t.Fatalf("%d media requests on the expired link", n)
	}
}

// A refreshed link on another host is sent under that host's admission.
func TestDebridgeRelinkToAnotherHost(t *testing.T) {
	var r *debridgeRig
	var hosts [2]atomic.Int64
	var gated [2]atomic.Bool
	servers := make([]*httptest.Server, 2)
	for i := range servers {
		servers[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			hosts[i].Add(1)
			r.eng.gate.mu.Lock()
			gated[i].Store(r.eng.gate.busy[dialAddr(servers[i].URL)] == 1 && r.eng.gate.busy[dialAddr(servers[1-i].URL)] == 0)
			r.eng.gate.mu.Unlock()
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, debridgeRigSize))
			w.Header().Set("Content-Length", fmt.Sprint(testBlock))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(make([]byte, testBlock))
		}))
		defer servers[i].Close()
	}
	var moved atomic.Bool
	r = newDebridgeRig(t, `,"ttl_seconds":60`, func(int64) string {
		if moved.Load() {
			return servers[1].URL + "/b"
		}
		return servers[0].URL + "/a"
	})
	if err := r.readAfterWait(t, 35*time.Second, func() { moved.Store(true) }); err != nil {
		t.Fatal(err)
	}
	if hosts[0].Load() != 0 || hosts[1].Load() != 1 || !gated[1].Load() {
		t.Fatalf("requests %d on the old host, %d on the new one; admitted for it: %v", hosts[0].Load(), hosts[1].Load(), gated[1].Load())
	}
}

// A short link that expires during host backoff is not sent: the range
// takes a fresh link instead.
func TestDebridgeRelinksAfterHostBackoff(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	r.lookups(t, 1)
	base := r.requests.Load()
	r.clock.add(29 * time.Second)
	host := strings.TrimPrefix(r.media.URL, "http://")
	b := r.eng.backoff
	b.mu.Lock()
	until := time.Now().Add(time.Hour)
	b.hosts[host] = &hostBackoffState{failures: 1, until: until}
	var waited atomic.Bool
	b.now = func() time.Time {
		if waited.CompareAndSwap(false, true) {
			r.clock.add(35 * time.Second) // the wait outlasts the link
		}
		return until
	}
	b.mu.Unlock()
	body, _, _, err := r.f.rangeGet(context.Background(), 0, testBlock-1, false)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	if got := r.requests.Load() - base; got != 1 || r.media.requests.Load() != 1 {
		t.Fatalf("%d stream requests, %d media requests; want one of each", got, r.media.requests.Load())
	}
	if n := len(r.f.conns); n != 0 {
		t.Errorf("%d connection slots held", n)
	}
	r.eng.gate.mu.Lock()
	busy := len(r.eng.gate.busy)
	r.eng.gate.mu.Unlock()
	if busy != 0 {
		t.Errorf("host admission held after the read")
	}
}

// A payload from an earlier release can renew even when its old URL has no host.
func TestDebridgeRelinkFromHostlessLink(t *testing.T) {
	var r *debridgeRig
	var gated, malformed atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.eng.gate.mu.Lock()
		gated.Store(r.eng.gate.busy[dialAddr(srv.URL)] == 1)
		r.eng.gate.mu.Unlock()
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, debridgeRigSize))
		w.Header().Set("Content-Length", fmt.Sprint(testBlock))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(make([]byte, testBlock))
	}))
	defer srv.Close()
	r = newDebridgeRig(t, `,"ttl_seconds":60`, func(int64) string {
		if malformed.Load() {
			return "http:///a"
		}
		return srv.URL + "/b"
	})
	old, _ := r.f.payload()
	old.Key, old.URL = "legacy-hostless-link", "http:///a"
	before := r.requests.Load()
	src, err := r.eng.Open(t.Context(), "legacy", old.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	body, _, _, err := src.(*httpSource).f.rangeGet(t.Context(), 0, testBlock-1, false)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, body)
	body.Close()
	if err != nil || n != testBlock {
		t.Fatalf("replacement read = %d, %v", n, err)
	}
	if got := r.requests.Load() - before; got != 1 {
		t.Fatalf("provider requests = %d, want one relink", got)
	}
	if !gated.Load() {
		t.Fatal("replacement link sent without admission on its host")
	}
	malformed.Store(true)
	raw, err := r.svc.Acquire(t.Context(), core.Release{ID: "fresh", InfoHash: otherHash, MagnetURL: otherHash})
	if len(raw) != 0 || !errors.Is(err, errMalformedProviderLink) {
		t.Fatalf("fresh malformed link: returned payload=%t error=%v", len(raw) != 0, err)
	}
}

// A replacement taken after admission without a refresh point of its own is
// sent after host backoff as before, even with under two minutes left.
func TestDebridgeLongReplacementSentAfterHostBackoff(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	base := int64(0)
	err := r.readAfterWait(t, 35*time.Second, func() {
		base = r.requests.Load()
		long := `,"ttl_seconds":240`
		r.ttlNext.Store(&long)
		b := r.eng.backoff
		b.mu.Lock()
		until := time.Now().Add(time.Hour)
		b.hosts[strings.TrimPrefix(r.media.URL, "http://")] = &hostBackoffState{failures: 1, until: until}
		var waited atomic.Bool
		b.now = func() time.Time {
			if waited.CompareAndSwap(false, true) {
				r.clock.add(125 * time.Second) // 115 seconds left after the wait
			}
			return until
		}
		b.mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.requests.Load() - base; got != 1 || r.media.requests.Load() != 1 {
		t.Fatalf("%d stream requests, %d media requests; want one of each", got, r.media.requests.Load())
	}
}

// readBlock reads the first block of the rig's file.
func (r *debridgeRig) readBlock(ctx context.Context) error {
	body, _, _, err := r.f.rangeGet(ctx, 0, testBlock-1, false)
	if err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, body)
	body.Close()
	return err
}

// Every short link reaches the media server: a link just issued is read
// without a refresh, and a link read at its refresh point is replaced once
// and the replacement is sent, however short its lifetime.
func TestDebridgeShortLinkReads(t *testing.T) {
	for _, tc := range []struct {
		ttl     int
		refresh time.Duration // after issue, as in TestDebridgeShortLinkReuse
	}{
		{1, 250 * time.Millisecond},
		{20, 5 * time.Second},
		{25, 6250 * time.Millisecond},
		{26, 6500 * time.Millisecond},
		{60, 30 * time.Second},
	} {
		t.Run(fmt.Sprint(tc.ttl), func(t *testing.T) {
			r := newDebridgeRig(t, fmt.Sprintf(`,"ttl_seconds":%d`, tc.ttl))
			read := func(streams, media int64) {
				t.Helper()
				base, mbase := r.requests.Load(), r.media.requests.Load()
				err := r.readBlock(context.Background())
				if got, m := r.requests.Load()-base, r.media.requests.Load()-mbase; err != nil || got != streams || m != media {
					t.Fatalf("%d stream requests, %d media requests (error %v); want %d and %d", got, m, err, streams, media)
				}
			}
			read(0, 1) // the link from the open
			r.clock.add(tc.refresh)
			read(1, 1)
		})
	}
}

// A short link past its refresh point but not its expiry after host backoff
// is still sent.
func TestDebridgeDueLinkSentAfterHostBackoff(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	r.lookups(t, 1)
	base := r.requests.Load()
	r.clock.add(29 * time.Second)
	b := r.eng.backoff
	b.mu.Lock()
	until := time.Now().Add(time.Hour)
	b.hosts[strings.TrimPrefix(r.media.URL, "http://")] = &hostBackoffState{failures: 1, until: until}
	var waited atomic.Bool
	b.now = func() time.Time {
		if waited.CompareAndSwap(false, true) {
			r.clock.add(5 * time.Second) // past the refresh point, 26 seconds left
		}
		return until
	}
	b.mu.Unlock()
	if err := r.readBlock(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.requests.Load() - base; got != 0 || r.media.requests.Load() != 1 {
		t.Fatalf("%d stream requests, %d media requests; want 0 and 1", got, r.media.requests.Load())
	}
}

// A replacement taken after admission is sent as its own link: the replay
// marker of the link it replaced does not keep it from following a redirect.
func TestDebridgeReplacementLeavesReplayEdge(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	r.lookups(t, 1)
	r.f.mu.Lock()
	r.f.pl.OnReplayEdge = true
	r.f.mu.Unlock()
	base := int64(0)
	err := r.readAfterWait(t, 35*time.Second, func() {
		base = r.requests.Load()
		target := r.media.issue("target")
		r.media.mu.Lock()
		r.media.redirect[fmt.Sprintf("db-%d|bytes=0-%d", base+1, testBlock-1)] = target
		r.media.mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.requests.Load() - base; got != 1 || r.media.requests.Load() != 2 {
		t.Fatalf("%d stream requests, %d media requests; want 1 and 2 (the redirect followed)", got, r.media.requests.Load())
	}
}

func TestDebridgeReplacementUsesPluginRouting(t *testing.T) {
	var routed atomic.Bool
	guarded := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		routed.Store(req.Header.Get("X-Test-Route") == "plugin")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, debridgeRigSize))
		w.Header().Set("Content-Length", fmt.Sprint(testBlock))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(make([]byte, testBlock))
	}))
	defer guarded.Close()
	r := (&debridgeRig{withDB: true}).start(t, `,"ttl_seconds":60`)
	err := r.readAfterWait(t, 35*time.Second, func() {
		p, _ := r.f.payload()
		p.Kind, p.Provider = "plugin:example", "plugin:example/debrid"
		p.URL, p.Link, p.Origin = guarded.URL+"/file", guarded.URL+"/file", guarded.URL
		p.Headers = map[string]string{"X-Test-Route": "plugin"}
		p.Expires, p.RefreshAt = time.Time{}, time.Time{}
		r.svc.savePayload(context.Background(), p)
	})
	if err != nil || !routed.Load() || r.media.requests.Load() != 0 {
		t.Fatalf("replacement used plugin routing: %v, original media requests: %d, error: %v", routed.Load(), r.media.requests.Load(), err)
	}
}

func TestDebridgeReplacementHonorsAnalysisPause(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	release, err := r.svc.BeginAnalysis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	r.clock.add(29 * time.Second)
	limit := r.eng.gate.limit
	var admitted atomic.Bool
	r.eng.gate.limit = func(addr string) (int, time.Time) {
		if admitted.CompareAndSwap(false, true) {
			r.clock.add(35 * time.Second)
			r.svc.applyRemoteAnalysisPause("db", r.clock.now().Add(time.Minute))
		}
		return limit(addr)
	}
	err = r.readBlock(context.WithValue(ctx, analysisReadKey{}, true))
	if !errors.Is(err, core.ErrBudgetExhausted) || r.media.requests.Load() != 0 {
		t.Fatalf("media requests during analysis pause: %d, error: %v", r.media.requests.Load(), err)
	}
}

// A replacement on another host waits out that host's backoff, not the old
// host's.
func TestDebridgeReplacementWaitsOnItsHost(t *testing.T) {
	first, other := newMediaServer(t, debridgeRigSize), newMediaServer(t, debridgeRigSize)
	var moved atomic.Bool
	r := newDebridgeRig(t, `,"ttl_seconds":60`, func(n int64) string {
		if moved.Load() {
			return other.issue(fmt.Sprintf("db-%d", n))
		}
		return first.issue(fmt.Sprintf("db-%d", n))
	})
	var checked atomic.Bool
	err := r.readAfterWait(t, 35*time.Second, func() {
		moved.Store(true)
		b := r.eng.backoff
		b.mu.Lock()
		b.hosts[strings.TrimPrefix(other.URL, "http://")] = &hostBackoffState{failures: 1}
		b.now = func() time.Time { checked.Store(true); return time.Time{} } // backoff already over
		b.mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !checked.Load() || first.requests.Load() != 0 || other.requests.Load() != 1 {
		t.Fatalf("backoff checked on the new host: %v; %d requests on the old host, %d on the new one", checked.Load(), first.requests.Load(), other.requests.Load())
	}
}

// Links that expire before every send end the read within the attempt
// limit: each attempt takes at most its lookup's link and one after
// admission, and none is sent.
func TestDebridgeExpiringLinksBounded(t *testing.T) {
	first, second := newMediaServer(t, debridgeRigSize), newMediaServer(t, debridgeRigSize)
	r := newDebridgeRig(t, `,"ttl_seconds":1`, func(n int64) string {
		host := first
		// Each attempt's replacement moves hosts and passes admission again.
		if n%2 == 0 {
			host = second
		}
		return host.issue(fmt.Sprintf("db-%d", n))
	})
	base := r.requests.Load()
	r.svc.now = func() time.Time {
		r.clock.add(2 * time.Second) // each check finds the link expired
		return r.clock.now()
	}
	if err := r.readBlock(context.Background()); err == nil {
		t.Fatal("range read succeeded on expired links")
	}
	if got, sent := r.requests.Load()-base, first.requests.Load()+second.requests.Load(); got != 2*maxRangeAttempts || sent != 0 {
		t.Fatalf("%d stream requests, %d media requests; want %d and 0", got, sent, 2*maxRangeAttempts)
	}
}

// A link without a refresh point of its own is not sent past its expiry
// either: a 240-second link picked at 119 seconds that waits 122 seconds for
// a connection is replaced.
func TestDebridgeLongLinkRelinksAfterAdmission(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":240`)
	r.pickAt = 119 * time.Second
	base := int64(0)
	if err := r.readAfterWait(t, 122*time.Second, func() { base = r.requests.Load() }); err != nil {
		t.Fatal(err)
	}
	if got := r.requests.Load() - base; got != 1 || r.media.requests.Load() != 1 {
		t.Fatalf("%d stream requests, %d media requests after admission; want 1 and 1", got, r.media.requests.Load())
	}
}

// Another provider's link that expires while waiting for a connection is
// sent as before.
func TestOtherProviderExpiryAfterAdmissionUnchanged(t *testing.T) {
	clock := newClock()
	h := newHarnessWithClock(t, testBlock, clock.now, config.DebridTorBox)
	fp := h.provs[config.DebridTorBox+"-0"]
	fp.ttl, fp.now = 10*time.Minute, clock.now
	h.cacheEverywhere(testHash)
	ctx := context.Background()
	rel := torrentRelease("torrent")
	raw, err := h.svc.Acquire(ctx, rel)
	if err != nil {
		t.Fatal(err)
	}
	eng := newFixtureEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache()})
	defer eng.Close()
	source, err := eng.Open(ctx, rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	f := source.(*httpSource).f
	initial, _ := f.payload()
	if initial.Expires.IsZero() || !h.svc.fresh(initial) {
		t.Fatal("the original link must be fresh before admission and have an expiry")
	}
	// Host admission runs after the range has picked its link and before
	// the post-admission expiry check.
	gate := eng.gate
	gate.mu.Lock()
	limit := gate.limit
	var admitted atomic.Bool
	gate.limit = func(addr string) (int, time.Time) {
		if admitted.CompareAndSwap(false, true) {
			clock.add(time.Hour)
		}
		return limit(addr)
	}
	gate.mu.Unlock()
	links, media := fp.callCount("link"), h.media.requests.Load()
	body, _, _, err := f.rangeGet(ctx, 0, testBlock-1, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, body)
	body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !admitted.Load() || !h.svc.expired(initial) {
		t.Fatal("the original link must expire during admission")
	}
	if got, m := fp.callCount("link")-links, h.media.requests.Load()-media; got != 0 || m != 1 {
		t.Fatalf("%d links, %d media requests; want 0 and 1", got, m)
	}
}

// A short link whose lookup replacement stands on a dead node, and needs two
// more links to leave it, is still read: the reroute wave finds the live
// one, as on main.
func TestDebridgeShortLinkLeavesDeadHost(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	media := newMediaServer(t, debridgeRigSize)
	r := newDebridgeRig(t, `,"ttl_seconds":20`, func(n int64) string {
		if n == 2 || n == 3 {
			return deadURL + fmt.Sprintf("/m/db-%d", n)
		}
		return media.issue(fmt.Sprintf("db-%d", n))
	})
	b := r.eng.backoff
	b.mu.Lock()
	b.hosts[strings.TrimPrefix(deadURL, "http://")] = &hostBackoffState{failures: hostDownAfter, last: b.now()}
	b.mu.Unlock()
	base := r.requests.Load()
	r.clock.add(5 * time.Second) // the refresh point: the lookup replaces onto the dead host
	err := r.readBlock(context.Background())
	if got := r.requests.Load() - base; err != nil || got != 3 || media.requests.Load() != 1 {
		t.Fatalf("%d stream requests, %d media requests (error %v); want 3 and 1", got, media.requests.Load(), err)
	}
}

// A replacement taken after admission is not sent to a host under a
// Retry-After pause.
func TestDebridgeReplacementRespectsMediaPause(t *testing.T) {
	first, other := newMediaServer(t, debridgeRigSize), newMediaServer(t, debridgeRigSize)
	var moved atomic.Bool
	r := newDebridgeRig(t, `,"ttl_seconds":60`, func(n int64) string {
		if moved.Load() {
			return other.issue(fmt.Sprintf("db-%d", n))
		}
		return first.issue(fmt.Sprintf("db-%d", n))
	})
	err := r.readAfterWait(t, 35*time.Second, func() {
		moved.Store(true)
		r.eng.pauseMedia("db", other.URL, http.StatusTooManyRequests, time.Minute)
	})
	if err == nil || other.requests.Load() != 0 {
		t.Fatalf("%d requests to the paused host (error %v); want none and an error", other.requests.Load(), err)
	}
}

// A replacement that serves a stored ZIP member is read at the member's
// offset, not at the start of the archive.
func TestDebridgeReplacementZipMemberRange(t *testing.T) {
	const offset = 4096
	outer := int64(offset + debridgeRigSize)
	var ranges atomic.Pointer[string]
	zip := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rg := req.Header.Get("Range")
		ranges.Store(&rg)
		var a, b int64
		fmt.Sscanf(rg, "bytes=%d-%d", &a, &b)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, outer))
		w.Header().Set("Content-Length", fmt.Sprint(b-a+1))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(make([]byte, b-a+1))
	}))
	defer zip.Close()
	r := (&debridgeRig{withDB: true}).start(t, `,"ttl_seconds":60`)
	err := r.readAfterWait(t, 35*time.Second, func() {
		p, _ := r.f.payload()
		p.URL, p.Expires, p.RefreshAt = zip.URL+"/outer", r.clock.now().Add(time.Hour), time.Time{}
		p.Zip = &ZipMember{OuterSize: outer, DataOffset: offset, CompSize: debridgeRigSize, Method: archive.ZIPMethodStore}
		r.svc.savePayload(context.Background(), p)
	})
	got := ""
	if p := ranges.Load(); p != nil {
		got = *p
	}
	if want := fmt.Sprintf("bytes=%d-%d", offset, offset+testBlock-1); err != nil || got != want {
		t.Fatalf("range %q (error %v), want %q", got, err, want)
	}
}

// A stale 60-second link refreshed onto a host already found down is
// rerouted to a live host, which answers 502 three times and then the range:
// the read completes, as on main.
func TestDebridgeRerouteThenServerErrors(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	var served atomic.Int64
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if served.Add(1) <= 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, debridgeRigSize))
		w.Header().Set("Content-Length", fmt.Sprint(testBlock))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(make([]byte, testBlock))
	}))
	defer live.Close()
	media := newMediaServer(t, debridgeRigSize)
	r := newDebridgeRig(t, `,"ttl_seconds":60`, func(n int64) string {
		switch {
		case n == 1:
			return media.issue("db-1")
		case n == 2:
			return deadURL + "/m/db-2"
		}
		return live.URL + fmt.Sprintf("/m/db-%d", n)
	})
	b := r.eng.backoff
	b.mu.Lock()
	b.hosts[strings.TrimPrefix(deadURL, "http://")] = &hostBackoffState{failures: hostDownAfter, last: b.now()}
	b.mu.Unlock()
	r.clock.add(30 * time.Second) // stale: the lookup refreshes onto the dead host
	if err := r.readBlock(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := served.Load(); n != 4 {
		t.Fatalf("%d requests on the live host, want 4", n)
	}
}

// Two Debridge accounts hold the file. The lookup refreshes the first one's
// 240-second link at 120 seconds; that link answers 429 with Retry-After, and
// the urgent read moves to the second account and completes, as on main.
func TestDebridgeRateLimitedRefreshMovesProvider(t *testing.T) {
	media := newMediaServer(t, debridgeRigSize)
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer limited.Close()
	var calls [2]atomic.Int64
	var bReady atomic.Bool
	api := func(i int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if i == 1 && !bReady.Load() {
				http.Error(w, "unavailable", http.StatusForbidden)
				return
			}
			n := calls[i].Add(1)
			u := media.issue(fmt.Sprintf("p%d-%d", i, n))
			if i == 0 && n > 1 {
				u = limited.URL + "/m/limited"
			}
			fmt.Fprintf(w, `{"files":[{"path":"Movie.mkv","size":%d,"link":%q}],"ttl_seconds":240}`, debridgeRigSize, u)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	a, b := api(0), api(1)
	clock := newClock()
	cfg := config.Debrid{Providers: []config.DebridProvider{
		{ID: "a", Kind: config.DebridDebridge, Enabled: true, BaseURL: a.URL, APIKey: testKey, Priority: 0},
		{ID: "b", Kind: config.DebridDebridge, Enabled: true, BaseURL: b.URL, APIKey: "other-test-key", Priority: 1},
	}}
	svc := NewService(cfg, Options{Now: clock.now})
	t.Cleanup(svc.Close)
	ctx := context.Background()
	rel := core.Release{ID: "movie", InfoHash: testHash, MagnetURL: testHash}
	raw, err := svc.Acquire(ctx, rel)
	if err != nil {
		t.Fatal(err)
	}
	bReady.Store(true)
	eng := newFixtureEngine(svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache()})
	t.Cleanup(func() { eng.Close() })
	source, err := eng.Open(ctx, rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { source.Close() })
	f := source.(*httpSource).f
	if p, _ := f.payload(); p.Provider != "a" {
		t.Fatalf("opened on %q, want a", p.Provider)
	}
	clock.add(120 * time.Second) // stale: the lookup refreshes onto the rate-limited link
	body, _, _, err := f.rangeGet(ctx, 0, testBlock-1, true)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	if p, _ := f.payload(); p.Provider != "b" || calls[1].Load() != 1 {
		t.Fatalf("read on %q after %d links from b; want b after 1", p.Provider, calls[1].Load())
	}
}
