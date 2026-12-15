package debrid

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// patterned is a seekable file of size bytes whose byte i is i%251.
type patterned struct{ size, off int64 }

func (p *patterned) Read(b []byte) (int, error) {
	if p.off >= p.size {
		return 0, io.EOF
	}
	n := int(min(int64(len(b)), p.size-p.off))
	for i := 0; i < n; i++ {
		b[i] = byte((p.off + int64(i)) % 251)
	}
	p.off += int64(n)
	return n, nil
}

func (p *patterned) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		p.off = off
	case io.SeekCurrent:
		p.off += off
	case io.SeekEnd:
		p.off = p.size + off
	}
	return p.off, nil
}

const (
	directSize = 40 << 20
	addonKey   = "ADDONKEY42"
	publicIP   = "93.184.216.34"
)

// directRig is an addon (on loopback, the trusted origin) whose resolver
// redirects to a CDN that the fake guard maps onto a public address.
type directRig struct {
	addon, cdn               *httptest.Server
	resolves, cdnHits        atomic.Int64
	mu                       sync.Mutex
	addonHeaders, cdnHeaders []string
	cdnFail                  atomic.Int64 // answer this many CDN requests with 403
	cdnThrottled             atomic.Bool
	cdnStub                  atomic.Bool
	rotateTarget             atomic.Bool
	oldTargetHits            atomic.Int64
	svc                      *Service
}

func newDirectRig(t *testing.T, cfg config.Debrid) *directRig {
	t.Helper()
	r := &directRig{}
	serve := func(w http.ResponseWriter, req *http.Request, size int64, name string) {
		w.Header().Set("Content-Type", "video/x-matroska")
		http.ServeContent(w, req, name, time.Time{}, &patterned{size: size})
	}
	r.cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.cdnHits.Add(1)
		r.mu.Lock()
		r.cdnHeaders = append(r.cdnHeaders, req.Header.Get("X-Addon-Key"))
		r.mu.Unlock()
		if req.URL.Path == "/old/Movie.2014.1080p.mkv" {
			r.oldTargetHits.Add(1)
			if r.rotateTarget.Load() {
				http.NotFound(w, req)
				return
			}
		}
		if r.cdnThrottled.Load() {
			w.Header().Set("Retry-After", "300")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.cdnStub.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "26624")
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, `{"error":"expired"}`+strings.Repeat(" ", 26624-len(`{"error":"expired"}`)))
			return
		}
		if r.cdnFail.Load() > 0 {
			r.cdnFail.Add(-1)
			http.Error(w, "expired", http.StatusForbidden)
			return
		}
		serve(w, req, directSize, "Movie.2014.1080p.mkv")
	}))
	t.Cleanup(r.cdn.Close)
	r.addon = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.addonHeaders = append(r.addonHeaders, req.Header.Get("X-Addon-Key"))
		r.mu.Unlock()
		switch req.URL.Path {
		case "/" + addonKey + "/resolve":
			r.resolves.Add(1)
			http.Redirect(w, req, "http://cdn.test/dl/Movie.2014.1080p.mkv", http.StatusFound)
		case "/" + addonKey + "/rotate":
			r.resolves.Add(1)
			target := "http://cdn.test/old/Movie.2014.1080p.mkv"
			if r.rotateTarget.Load() {
				target = "http://cdn.test/new/Movie.2014.1080p.mkv"
			}
			http.Redirect(w, req, target, http.StatusFound)
		case "/" + addonKey + "/same-origin.mkv":
			serve(w, req, directSize, "same-origin.mkv")
		case "/" + addonKey + "/placeholder":
			serve(w, req, 2<<20, "downloading.mp4")
		case "/" + addonKey + "/html":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<html>not cached</html>")
		case "/" + addonKey + "/norange":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", "100")
			fmt.Fprint(w, strings.Repeat("x", 100))
		case "/" + addonKey + "/nosize":
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusPartialContent)
			fmt.Fprint(w, "x")
		case "/" + addonKey + "/private":
			http.Redirect(w, req, "http://internal.test/x.mkv", http.StatusFound)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(r.addon.Close)
	// Isolate this fixture from ambient HTTP_PROXY settings. With routing
	// enabled but Stremio disabled, egress explicitly chooses direct.
	previousEgress := egress.Current()
	egress.Set(egress.Policy{Enabled: true})
	t.Cleanup(func() { egress.Set(previousEgress) })
	guard := &safefetch.Guard{
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "cdn.test":
				return []netip.Addr{netip.MustParseAddr(publicIP)}, nil
			case "internal.test":
				return []netip.Addr{netip.MustParseAddr("10.0.0.7")}, nil
			}
			return nil, fmt.Errorf("unknown host %q", host)
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			var d net.Dialer
			if host == publicIP {
				return d.DialContext(ctx, network, r.cdn.Listener.Addr().String())
			}
			if host == "127.0.0.1" {
				return d.DialContext(ctx, network, addr)
			}
			return nil, fmt.Errorf("guard dialed %q", addr)
		},
	}
	r.svc = NewService(cfg, Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), DirectGuard: guard})
	return r
}

func (r *directRig) release(path string) core.Release {
	return core.Release{ID: "http-" + path, Name: "Movie.2014.1080p.WEB-DL-GRP", Protocol: core.ProtocolHTTP,
		StreamURL: r.addon.URL + "/" + addonKey + "/" + path, StreamOrigin: r.addon.URL,
		StreamHeaders: map[string]string{"X-Addon-Key": addonKey}, Size: directSize}
}

func TestDirectPayloadProbesTheAddonLink(t *testing.T) {
	r := newDirectRig(t, config.Debrid{CachedOnly: true})
	raw, err := r.svc.DirectPayload(context.Background(), r.release("resolve"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !p.IsDirect() || p.Size != directSize || p.Name() != "Movie.2014.1080p.mkv" || p.URL != "http://cdn.test/dl/Movie.2014.1080p.mkv" || p.Link != r.addon.URL+"/"+addonKey+"/resolve" {
		t.Fatalf("payload %+v", p)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.addonHeaders) != 1 || r.addonHeaders[0] != addonKey {
		t.Fatalf("addon request headers %v", r.addonHeaders)
	}
	if len(r.cdnHeaders) != 1 || r.cdnHeaders[0] != "" {
		t.Fatalf("addon header followed the redirect to another origin: %v", r.cdnHeaders)
	}
}

func TestDirectPayloadSkipsCoolingRedirectHost(t *testing.T) {
	r := newDirectRig(t, config.Debrid{})
	e := NewEngine(r.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache(), HedgeDelay: -1})
	defer e.Close()
	clock := &testClock{t: time.Now()}
	e.now = clock.now
	r.cdnThrottled.Store(true)
	ctx := t.Context()
	for _, id := range []string{"original", "alternate"} {
		rel := r.release("resolve")
		rel.ID = id
		if _, err := r.svc.DirectPayload(ctx, rel); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("%s: cooldown error = %v", id, err)
		}
	}
	if hits := r.cdnHits.Load(); hits != 1 {
		t.Fatalf("cooling CDN received %d requests", hits)
	}
	if _, err := r.svc.DirectPayload(ctx, r.release("same-origin.mkv")); err != nil {
		t.Fatalf("alternate host could not serve while the CDN cooled: %v", err)
	}
	clock.add(5 * time.Minute)
	r.cdnThrottled.Store(false)
	if _, err := r.svc.DirectPayload(ctx, r.release("resolve")); err != nil {
		t.Fatalf("CDN did not become eligible after Retry-After: %v", err)
	}
}

func TestDirectPayloadRejectsWhatIsNotTheRelease(t *testing.T) {
	r := newDirectRig(t, config.Debrid{CachedOnly: true})
	for path, want := range map[string]error{
		"placeholder": core.ErrNotCached,
		"html":        core.ErrNotCached,
		"norange":     core.ErrSourceUnavailable,
		"nosize":      core.ErrSourceUnavailable,
		"missing":     core.ErrSourceUnavailable,
		"private":     core.ErrSourceUnavailable,
	} {
		_, err := r.svc.DirectPayload(context.Background(), r.release(path))
		if !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", path, err, want)
		}
		if err != nil && strings.Contains(err.Error(), addonKey) {
			t.Errorf("%s: error leaks the link: %v", path, err)
		}
		if errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrArticleCorrupt) || errors.Is(err, core.ErrReleaseRejected) {
			t.Errorf("%s: transient answer would mark the release bad: %v", path, err)
		}
	}
	// Only a malformed link is the release's own fault.
	bad := r.release("x")
	bad.StreamURL = "stremio:///detail/movie/tt1"
	if _, err := r.svc.DirectPayload(context.Background(), bad); !errors.Is(err, core.ErrReleaseRejected) {
		t.Fatalf("malformed link: %v", err)
	}
	// A file far smaller than the size the addon announced is a placeholder.
	rel := r.release("same-origin.mkv")
	rel.Size = 3 * directSize
	if _, err := r.svc.DirectPayload(context.Background(), rel); !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("undersized file: %v", err)
	}
	// Only the addon's own origin is trusted: a private link elsewhere is refused.
	rel = r.release("same-origin.mkv")
	rel.StreamOrigin = "http://other.example"
	if _, err := r.svc.DirectPayload(context.Background(), rel); err == nil {
		t.Fatal("loopback link fetched without its origin being trusted")
	}
}

func TestEngineRelinksAnExpiredAddonStream(t *testing.T) {
	r := newDirectRig(t, config.Debrid{CachedOnly: true, ReadAheadChunks: -1})
	eng := NewEngine(r.svc, EngineOptions{BlockSize: testBlock, HedgeDelay: -1, Logger: r.svc.log})
	defer eng.Close()
	ctx := context.Background()
	ref := core.AddonStreamRef{IndexerID: "addon", Identity: "stream"}
	rel := r.release("resolve")
	rel.AddonStream, rel.StreamOnDemand = &ref, true
	var queries atomic.Int64
	r.svc.opts.RefreshAddonStream = func(_ context.Context, got core.AddonStreamRef) (core.Release, error) {
		if got.IndexerID != ref.IndexerID || got.Identity != ref.Identity {
			return core.Release{}, fmt.Errorf("unexpected stream reference: %+v", got)
		}
		queries.Add(1)
		next := r.release("same-origin.mkv")
		next.AddonStream, next.StreamOnDemand = &ref, true
		return next, nil
	}
	raw, err := r.svc.DirectPayload(ctx, rel)
	if err != nil {
		t.Fatal(err)
	}
	src, err := eng.Open(ctx, rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var buf [1]byte
	if _, err := src.(*httpSource).ReadAtContext(ctx, buf[:], 0); err != nil {
		t.Fatal(err)
	}
	r.cdnStub.Store(true) // the old URL now returns a 26 KiB error instead of media
	const offset = 17 << 20
	if _, err := src.(*httpSource).ReadAtContext(ctx, buf[:], offset); err != nil || buf[0] != byte(offset%251) {
		t.Fatalf("read at %d: byte %d, err %v", offset, buf[0], err)
	}
	if got := queries.Load(); got != 1 {
		t.Fatalf("add-on lookups = %d, want 1", got)
	}
}

func TestEngineReadsDirectStreamsAndRefreshesThroughTheLink(t *testing.T) {
	// Without read-ahead each read below is its own request.
	r := newDirectRig(t, config.Debrid{CachedOnly: true, ReadAheadChunks: -1})
	eng := NewEngine(r.svc, EngineOptions{Inner: &fakeInner{}, BlockSize: testBlock, HedgeDelay: -1, Logger: r.svc.log})
	defer eng.Close()
	rel := r.release("resolve")
	raw, err := r.svc.DirectPayload(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	src, err := eng.Open(context.Background(), rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	rc := src.(interface {
		ReadAtContext(context.Context, []byte, int64) (int, error)
	})
	check := func(off int64) {
		t.Helper()
		buf := make([]byte, 4096)
		n, err := rc.ReadAtContext(context.Background(), buf, off)
		if err != nil && err != io.EOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		for i := 0; i < n; i++ {
			if buf[i] != byte((off+int64(i))%251) {
				t.Fatalf("byte %d wrong", off+int64(i))
			}
		}
	}
	if src.Size() != directSize || src.Name() != "Movie.2014.1080p.mkv" {
		t.Fatalf("source %d %q", src.Size(), src.Name())
	}
	check(0)
	check(17 << 20)
	if r.resolves.Load() != 1 {
		t.Fatalf("media reads went back through the addon's resolver: %d resolves", r.resolves.Load())
	}
	// The CDN link expires: the engine asks the addon's link again.
	r.cdnFail.Store(1)
	check(30 << 20)
	if r.resolves.Load() != 2 {
		t.Fatalf("expired redirect target not re-resolved: %d resolves", r.resolves.Load())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range r.cdnHeaders {
		if h != "" {
			t.Fatal("addon header sent to the CDN")
		}
	}
}

func TestEngineRenewsSavedAddonTargetOnResume(t *testing.T) {
	r := newDirectRig(t, config.Debrid{CachedOnly: true, ReadAheadChunks: -1})
	eng := NewEngine(r.svc, EngineOptions{BlockSize: testBlock, HedgeDelay: -1, Logger: r.svc.log})
	defer eng.Close()
	play := core.WithOnDemandPlay(context.Background(), &core.OnDemandPlay{})
	rel := r.release("rotate")
	rel.StreamOnDemand = true
	rel.AddonStream = &core.AddonStreamRef{IndexerID: "addon"}
	r.svc.opts.RefreshAddonStream = func(context.Context, core.AddonStreamRef) (core.Release, error) {
		return core.Release{}, errors.New("the saved add-on link should resolve without a new search")
	}
	raw, err := r.svc.DirectPayload(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	r.rotateTarget.Store(true)
	src, err := eng.Open(play, rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	stream := src.(*httpSource)
	_, changed := stream.AddonResumePayload()
	const offset = 17 << 20
	buf := make([]byte, 4096)
	if n, err := stream.ReadAtContext(play, buf, offset); err != nil || n != len(buf) {
		t.Fatalf("resumed read: got %d bytes, error %v", n, err)
	}
	for i, b := range buf {
		if b != byte((offset+i)%251) {
			t.Fatalf("wrong byte at offset %d", offset+i)
		}
	}
	if got := r.oldTargetHits.Load(); got != 2 {
		t.Fatalf("old target requests = %d, want one initial probe and one failed range", got)
	}
	if got := r.resolves.Load(); got != 2 {
		t.Fatalf("add-on requests = %d, want one initial probe and one renewal", got)
	}
	saved, err := DecodePayload(raw)
	if err != nil {
		t.Fatal(err)
	}
	const newTarget = "http://cdn.test/new/Movie.2014.1080p.mkv"
	select {
	case <-changed:
	default:
		t.Fatal("the resume payload did not report the new target")
	}
	current, _ := stream.AddonResumePayload()
	if current.URL != newTarget || current.Link != saved.Link {
		t.Fatal("renewal did not keep both the new target and the original link")
	}
	failover := core.WithOnDemandPlay(context.Background(), &core.OnDemandPlay{})
	refreshed, err := r.svc.Refresh(failover, saved, true)
	if err != nil || refreshed.URL != newTarget {
		t.Fatalf("forced refresh did not renew the saved target: %v", err)
	}
}

func TestIndexerPlaysAddonLinksWithoutDebridAccounts(t *testing.T) {
	r := newDirectRig(t, config.Debrid{CachedOnly: true})
	link := r.release("resolve")
	torrentWithLink := link
	torrentWithLink.ID, torrentWithLink.Protocol, torrentWithLink.InfoHash = "t-link", core.ProtocolTorrent, testHash
	bareTorrent := core.Release{ID: "t-bare", Name: "Movie.2014.1080p", Protocol: core.ProtocolTorrent, InfoHash: testHash}
	uncached := link
	uncached.ID, uncached.DebridUncached = "http-uncached", []string{config.DebridRealDebrid}
	usenet := core.Release{ID: "nzb", Name: "Movie.2014.1080p", NZBURL: "https://ix.example/x.nzb"}
	inner := &fakeInner{results: []core.Release{link, torrentWithLink, bareTorrent, uncached, usenet}}
	x := NewIndexer(inner, r.svc)
	usenetReady := false
	x.SetUsenetReady(func() bool { return usenetReady })
	ids := func() map[string]string {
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
	got := ids()
	want := map[string]string{"http-resolve": core.ProtocolHTTP, "t-link": core.ProtocolHTTP}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cached-only, no providers: %v, want %v", got, want)
	}
	// With cached-only off the owner accepts links the addon labels uncached.
	r.svc.UpdateConfig(config.Debrid{CachedOnly: false})
	usenetReady = true
	got = ids()
	if got["http-uncached"] != core.ProtocolHTTP || got["nzb"] != core.ProtocolUsenet || len(got) != 4 {
		t.Fatalf("cached-only off, Usenet ready: %v", got)
	}
	// An HTTP release plays through its link, not a provider.
	raw, err := x.FetchNZB(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	if p, err := DecodePayload(raw); err != nil || !p.IsDirect() {
		t.Fatalf("payload %+v %v", p, err)
	}
	if inner.fetched.Load() != 0 {
		t.Fatal("HTTP release fetched through the Usenet indexer")
	}
}

func TestFailingAddonLinkIsNeverMarkedGone(t *testing.T) {
	r := newDirectRig(t, config.Debrid{CachedOnly: true, ReadAheadChunks: -1})
	eng := NewEngine(r.svc, EngineOptions{Inner: &fakeInner{}, BlockSize: testBlock, HedgeDelay: -1, Logger: r.svc.log})
	defer eng.Close()
	rel := r.release("resolve")
	raw, err := r.svc.DirectPayload(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	src, err := eng.Open(context.Background(), rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	r.cdnFail.Store(1 << 20) // the CDN refuses every request from now on
	_, err = src.(interface {
		ReadAtContext(context.Context, []byte, int64) (int, error)
	}).ReadAtContext(context.Background(), make([]byte, 10), 20<<20)
	if err == nil || errors.Is(err, core.ErrArticleMissing) || errors.Is(err, core.ErrArticleCorrupt) || !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("failing addon link: %v", err)
	}
}
