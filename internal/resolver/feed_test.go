package resolver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestFeedValidationNoSearchAndNoTitleNegative(t *testing.T) {
	idx := &fakeIndexer{}
	count := &atomic.Int64{}
	r := rel("good", "The.Signal.1999.1080p.BluRay.x264-GRP", 8000)
	r.Info = releaseparse.Parse(r.Name)
	s := New(idx, fakeHealth{checks: count}, nil, testCfg(), Options{})
	defer s.Close()
	if e := s.VerifyFeedCandidate(t.Context(), matrixTitle(), r); e != nil {
		t.Fatal(e)
	}
	if idx.searches.Load() != 0 || count.Load() != 1 {
		t.Fatal("feed validation searched or skipped health")
	}
	if e := s.VerifyFeedCandidate(t.Context(), matrixTitle(), r); e != nil {
		t.Fatal(e)
	}
	if count.Load() != 2 {
		t.Fatal("refresh used old health cache")
	}
	s2 := New(idx, fakeHealth{unhealthy: map[string]bool{"good": true}}, nil, testCfg(), Options{})
	defer s2.Close()
	if e := s2.VerifyFeedCandidate(t.Context(), matrixTitle(), r); !errors.Is(e, core.ErrSourceUnavailable) {
		t.Fatal(e)
	}
	if known, _ := s2.Available(t.Context(), matrixTitle().Key); known {
		t.Fatal("one failed source made title unavailable")
	}
}
func TestDiscoveredDescriptorAvoidsSearchAndCachedHealthDoesNotRenewObservation(t *testing.T) {
	idx := &fakeIndexer{}
	var observed atomic.Int32
	r := rel("known", "The.Signal.1999.1080p.BluRay.x264-GRP", 8000)
	r.Info = releaseparse.Parse(r.Name)
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{Discovered: func(_ context.Context, _ *core.Title) []core.Release { return []core.Release{r} }, Observed: func(_ context.Context, _ *core.Title, _ core.Release) { observed.Add(1) }})
	defer s.Close()
	for i := 0; i < 2; i++ {
		res, e := s.Resolve(t.Context(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if e != nil || res == nil {
			t.Fatal(res, e)
		}
	}
	if idx.searches.Load() != 0 || observed.Load() != 1 {
		t.Fatalf("searches %d observations %d", idx.searches.Load(), observed.Load())
	}
	for _, trace := range s.Traces() {
		if len(trace.Discovery) != 1 || trace.Discovery[0].Path != "feed" || trace.Discovery[0].Count != 1 {
			t.Fatalf("feed trace: %+v", trace.Discovery)
		}
	}
}

type stremioRejectFetchIndexer struct{ *fakeIndexer }

func (stremioRejectFetchIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, core.ErrReleaseRejected
}

func TestVerifyFeedCandidateAndCheckReleaseHandleProtocolHTTP(t *testing.T) {
	ctx := t.Context()
	// An indexer that fails FetchNZB with ErrReleaseRejected (just like Stremio).
	idx := stremioRejectFetchIndexer{&fakeIndexer{}}
	s := New(idx, nil, nil, testCfg(), Options{})
	defer s.Close()

	httpRel := core.Release{
		ID:             "stremio-http-1",
		Name:           "The.Signal.1999.1080p.WEB-DL.x264-GRP",
		Indexer:        "Aios",
		Protocol:       core.ProtocolHTTP,
		StreamURL:      "http://aiostreams.local/stream/1",
		StreamOnDemand: true,
		Size:           4000 << 20,
		Info:           releaseparse.Parse("The.Signal.1999.1080p.WEB-DL.x264-GRP"),
	}
	if err := s.VerifyFeedCandidate(ctx, matrixTitle(), httpRel); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("VerifyFeedCandidate(on-demand HTTP) = %v, want ErrSourceUnavailable", err)
	}
	directRel := httpRel
	directRel.StreamOnDemand = false
	if err := s.VerifyFeedCandidate(ctx, matrixTitle(), directRel); err != nil {
		t.Fatalf("VerifyFeedCandidate(direct HTTP) = %v, want nil", err)
	}

	uncachedRel := httpRel
	uncachedRel.ID = "stremio-http-uncached"
	uncachedRel.DebridUncached = []string{"rd"}
	if err := s.VerifyFeedCandidate(ctx, matrixTitle(), uncachedRel); !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("VerifyFeedCandidate(uncached HTTP) = %v, want ErrNotCached", err)
	}

	noURLRel := httpRel
	noURLRel.ID = "stremio-http-nourl"
	noURLRel.StreamURL = ""
	if err := s.VerifyFeedCandidate(ctx, matrixTitle(), noURLRel); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("VerifyFeedCandidate(HTTP no URL) = %v, want ErrSourceUnavailable", err)
	}

	// Owner console CheckRelease must not call FetchNZB or auto-blocklist HTTP streams.
	s.rememberReleases(matrixTitle(), []core.Release{httpRel, uncachedRel})
	hr, err := s.CheckRelease(ctx, httpRel.ID, matrixTitle().Key)
	if err != nil {
		t.Fatalf("CheckRelease(HTTP) err = %v", err)
	}
	if !hr.Healthy || hr.Blocked {
		t.Fatalf("CheckRelease(HTTP) = %+v, want healthy & not blocked", hr)
	}
	hrUncached, err := s.CheckRelease(ctx, uncachedRel.ID, matrixTitle().Key)
	if err != nil {
		t.Fatalf("CheckRelease(uncached HTTP) err = %v", err)
	}
	if hrUncached.Healthy || hrUncached.Blocked {
		t.Fatalf("CheckRelease(uncached HTTP) = %+v, want unhealthy & not blocked", hrUncached)
	}
	if err := s.MarkBad(ctx, httpRel.ID, "playback failed"); err != nil {
		t.Fatal(err)
	}
	row := ConsoleRelease{Release: httpRel}
	s.annotateReleaseHealth(ctx, &row)
	if !row.Blocked || row.Health == nil || row.Health.Source != "check" || !row.Health.Healthy {
		t.Fatalf("release = %+v, want the playback block and the previous healthy check", row)
	}
	if checked, err := s.CheckRelease(ctx, httpRel.ID, matrixTitle().Key); err != nil || checked.Source != "blocked" {
		t.Fatalf("CheckRelease(blocked HTTP) = %+v, %v", checked, err)
	}
}
