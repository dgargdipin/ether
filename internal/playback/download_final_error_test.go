package playback

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet"
)

// badCounter counts MarkBad calls and reports the marked releases as locally
// blocked, as the real resolver does.
type badCounter struct {
	core.Resolver
	n       atomic.Int32
	blocked atomic.Value // map[string]bool
}

func (b *badCounter) MarkBad(ctx context.Context, id, reason string) error {
	b.n.Add(1)
	m, _ := b.blocked.Load().(map[string]bool)
	next := map[string]bool{id: true}
	for k := range m {
		next[k] = true
	}
	b.blocked.Store(next)
	return b.Resolver.MarkBad(ctx, id, reason)
}

func (b *badCounter) LocalReleaseBlocked(id string) bool {
	m, _ := b.blocked.Load().(map[string]bool)
	return m[id]
}

func downloadRangeServer(t *testing.T, m *Manager, id string, ended *atomic.Int32) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := core.WithDownloadRange(r.Context())
		ctx = core.WithDownloadSourceEnded(ctx, func() { ended.Add(1) })
		m.ServeRange(w, r.WithContext(ctx), id)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A permanent mid-stream failure on a kind session read in download-range
// mode ends the session: the release is marked bad once, the caller is told
// the source ended, a later ranged read never gets bytes, and a new session
// opens the next copy.
func TestKindDownloadRangePermanentFailureEndsSession(t *testing.T) {
	relA := mkv("final-a", 200_000, 100*time.Second)
	relB := mkv("final-b", 200_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{relA, relB}, nil)
	bad := &badCounter{Resolver: h.m.deps.Resolver}
	h.m.deps.Resolver = bad
	in := kindCandidateInput(core.PluginKey(110), []kindCandidateSpec{
		{fake: relA, protocol: core.ProtocolUsenet},
		{fake: relB, protocol: core.ProtocolUsenet},
	}, nil)

	ps, err := h.m.PrepareKind(context.Background(), owner, in, defaultCaps("final-err"))
	if err != nil {
		t.Fatalf("PrepareKind: %v", err)
	}
	if ps.Resolution == nil || ps.Resolution.Release.ID != "final-a" {
		t.Fatalf("release = %+v, want final-a", ps.Resolution)
	}
	relA.setFail(50_000, 60_000, core.ErrArticleMissing)
	var ended atomic.Int32
	srv := downloadRangeServer(t, h.m, ps.ID, &ended)

	resp, _, _ := get(t, srv.URL, map[string]string{"Range": "bytes=50000-"})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failing read = %d, want 503", resp.StatusCode)
	}
	if ended.Load() != 1 || bad.n.Load() != 1 {
		t.Fatalf("ended=%d markBad=%d, want 1 and 1", ended.Load(), bad.n.Load())
	}
	if _, ok := h.m.Session(ps.ID); ok {
		t.Fatal("session still present after a permanent source failure")
	}
	resp, body, _ := get(t, srv.URL, map[string]string{"Range": "bytes=50000-"})
	if resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusOK || len(body) > 0 && resp.StatusCode < 400 {
		t.Fatalf("retry after end = %d with %d bytes, want no body", resp.StatusCode, len(body))
	}
	if bad.n.Load() != 1 {
		t.Fatalf("markBad ran %d times, want 1", bad.n.Load())
	}

	ps2, err := h.m.PrepareKind(context.Background(), owner, in, defaultCaps("final-err"))
	if err != nil {
		t.Fatalf("second PrepareKind: %v", err)
	}
	if ps2.Resolution == nil || ps2.Resolution.Release.ID != "final-b" {
		t.Fatalf("new session release = %+v, want final-b", ps2.Resolution)
	}
}

// A transient failure keeps the retryable 503: the session survives and the
// source-ended hook is not called.
func TestKindDownloadRangeTransientFailureKeepsSession(t *testing.T) {
	relA := mkv("trans-a", 200_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{relA}, nil)
	in := kindCandidateInput(core.PluginKey(111), []kindCandidateSpec{
		{fake: relA, protocol: core.ProtocolUsenet},
	}, nil)
	ps, err := h.m.PrepareKind(context.Background(), owner, in, defaultCaps("trans-err"))
	if err != nil {
		t.Fatalf("PrepareKind: %v", err)
	}
	relA.setFail(50_000, 60_000, usenet.ErrProviderBackoff)
	var ended atomic.Int32
	srv := downloadRangeServer(t, h.m, ps.ID, &ended)

	resp, _, _ := get(t, srv.URL, map[string]string{"Range": "bytes=50000-"})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failing read = %d, want 503", resp.StatusCode)
	}
	if ended.Load() != 0 {
		t.Fatalf("source-ended hook ran %d times on a transient failure", ended.Load())
	}
	if _, ok := h.m.Session(ps.ID); !ok {
		t.Fatal("session ended on a transient failure")
	}
	relA.setFail(0, 0, nil)
	resp, _, _ = get(t, srv.URL, map[string]string{"Range": "bytes=50000-50999"})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("retry after recovery = %d, want 206", resp.StatusCode)
	}
}
