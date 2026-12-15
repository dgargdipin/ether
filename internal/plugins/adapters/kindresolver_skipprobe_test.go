package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// probeEngine lists like the stream engine: exact sizes after a probe,
// approximate ones when the probe is skipped and the names are readable.
type probeEngine struct {
	stubEngine
	probes *atomic.Int32
	obf    bool
}

func (e probeEngine) ListFilesWith(_ context.Context, _ string, _ []byte, skip bool) ([]core.ReleaseFile, core.ReleaseListStats, error) {
	if skip && !e.obf {
		return []core.ReleaseFile{{Path: "Album.flac", Size: 9, SizeApproximate: true}}, core.ReleaseListStats{ProbeSkipped: true}, nil
	}
	e.probes.Add(1)
	return []core.ReleaseFile{{Path: "Album.flac", Size: 10}}, core.ReleaseListStats{}, nil
}

func (e probeEngine) ListFiles(ctx context.Context, id string, data []byte) ([]core.ReleaseFile, error) {
	files, _, err := e.ListFilesWith(ctx, id, data, false)
	return files, err
}

// oldListEngine has no ListFilesWith, like an engine from before the flag.
type oldListEngine struct{ stubEngine }

func (oldListEngine) ListFiles(context.Context, string, []byte) ([]core.ReleaseFile, error) {
	return []core.ReleaseFile{{Path: "Album.flac", Size: 10}}, nil
}

func newSkipProbeResolver(t *testing.T, eng core.Engine) *KindResolver {
	t.Helper()
	nzbs := map[string][]byte{"https://idx.test/nzb/1": []byte(`<nzb><file poster="p" date="1" subject="&quot;Album.flac&quot; yEnc (1/1)"><groups><group>a.b</group></groups>` +
		`<segments><segment bytes="1031" number="1">a@x</segment></segments></file></nzb>`)}
	kr := NewKindResolver(KindResolverDeps{Indexer: &releaseFilesIndexer{nzbs: nzbs}, Engine: eng})
	t.Cleanup(kr.closeSourceFlights)
	return kr
}

func skipProbeQuery(skip bool) core.SourceQuery {
	return core.SourceQuery{
		Kind:      "release_files",
		SkipProbe: skip,
		Candidate: &core.SourceCandidate{NZBURL: "https://idx.test/nzb/1", Indexer: "idx"},
	}
}

func TestReleaseFilesSkipProbe(t *testing.T) {
	ctx := context.Background()
	probes := &atomic.Int32{}
	kr := newSkipProbeResolver(t, probeEngine{probes: probes})

	res, err := kr.ResolveSourcesWithResult(ctx, "p", skipProbeQuery(true))
	if err != nil || !res.ProbeSkipped || probes.Load() != 0 {
		t.Fatalf("skip listing = %+v, %v, probes=%d; want probeSkipped and no probe", res, err, probes.Load())
	}
	if f := res.Candidates[0].Files; len(f) != 1 || !f[0].SizeApproximate {
		t.Fatalf("files = %+v, want approximate sizes", f)
	}
	// Repeating the probe-less call reads its cache entry.
	res, err = kr.ResolveSourcesWithResult(ctx, "p", skipProbeQuery(true))
	if err != nil || !res.ProbeSkipped || probes.Load() != 0 {
		t.Fatalf("second skip listing = %+v, %v", res, err)
	}
	// A full listing must not read the probe-less cache entry.
	res, err = kr.ResolveSourcesWithResult(ctx, "p", skipProbeQuery(false))
	if err != nil || res.ProbeSkipped || probes.Load() != 1 {
		t.Fatalf("full listing = %+v, %v, probes=%d; want the probe to run once", res, err, probes.Load())
	}
	if f := res.Candidates[0].Files; f[0].SizeApproximate || f[0].Size != 10 {
		t.Fatalf("full listing files = %+v, want exact", f)
	}
	// Now cached as full: a skip request is served from it, and reports the probe ran.
	res, err = kr.ResolveSourcesWithResult(ctx, "p", skipProbeQuery(true))
	if err != nil || res.ProbeSkipped || probes.Load() != 1 || res.Candidates[0].Files[0].SizeApproximate {
		t.Fatalf("skip after full = %+v, %v, probes=%d; want the cached full listing", res, err, probes.Load())
	}
}

// The obfuscated-name guard itself lives in the stream engine and is tested
// against the real ListFilesWith in internal/stream; this only checks that the
// resolver reports and caches what the engine did when it probed anyway.
func TestReleaseFilesSkipProbeEngineProbedAnyway(t *testing.T) {
	probes := &atomic.Int32{}
	kr := newSkipProbeResolver(t, probeEngine{probes: probes, obf: true})
	res, err := kr.ResolveSourcesWithResult(context.Background(), "p", skipProbeQuery(true))
	if err != nil || res.ProbeSkipped || probes.Load() != 1 {
		t.Fatalf("obfuscated skip listing = %+v, %v, probes=%d; want probe to run", res, err, probes.Load())
	}
}

func TestReleaseFilesDefaultUnchangedAndOldEngine(t *testing.T) {
	// Old callers: no flag, the result carries no probeSkipped.
	probes := &atomic.Int32{}
	kr := newSkipProbeResolver(t, probeEngine{probes: probes})
	res, err := kr.ResolveSourcesWithResult(context.Background(), "p", skipProbeQuery(false))
	if err != nil || res.ProbeSkipped || probes.Load() != 1 {
		t.Fatalf("default listing = %+v, %v, probes=%d", res, err, probes.Load())
	}
	// An engine without ListFilesWith ignores the flag and probes as before.
	kr = newSkipProbeResolver(t, oldListEngine{})
	res, err = kr.ResolveSourcesWithResult(context.Background(), "p", skipProbeQuery(true))
	if err != nil || res.ProbeSkipped || len(res.Candidates[0].Files) != 1 {
		t.Fatalf("old-engine listing = %+v, %v", res, err)
	}
}

// statsEngine reports probe time only through ListFilesWith, like the stream
// engine; its plain ListFiles has no stats to give.
type statsEngine struct{ stubEngine }

func (statsEngine) ListFilesWith(context.Context, string, []byte, bool) ([]core.ReleaseFile, core.ReleaseListStats, error) {
	return []core.ReleaseFile{{Path: "Album.flac", Size: 10}}, core.ReleaseListStats{ProbeDuration: 1500 * time.Millisecond}, nil
}

func (statsEngine) ListFiles(context.Context, string, []byte) ([]core.ReleaseFile, error) {
	return []core.ReleaseFile{{Path: "Album.flac", Size: 10}}, nil
}

// A full listing (no skipProbe) must still report how long its probe ran, so
// the debug log does not show probeMs=0 for a listing that spent its time probing.
func TestListNZBFilesReportsProbeTimeOnFullListing(t *testing.T) {
	kr := newSkipProbeResolver(t, statsEngine{})
	_, st, err := kr.listNZBFiles(context.Background(), "r", nil, false)
	if err != nil || st.ProbeDuration != 1500*time.Millisecond || st.ProbeSkipped {
		t.Fatalf("stats = %+v, %v; want the probe duration reported", st, err)
	}
}

// gateEngine blocks probe-less listings until released, so a test can overlap
// them with full listings. Full listings return at once.
type gateEngine struct {
	stubEngine
	started chan struct{} // closed when the first probe-less listing starts
	release chan struct{} // close to let probe-less listings finish
	once    sync.Once
	probes  atomic.Int32
}

func (e *gateEngine) ListFilesWith(ctx context.Context, _ string, _ []byte, skip bool) ([]core.ReleaseFile, core.ReleaseListStats, error) {
	if skip {
		e.once.Do(func() { close(e.started) })
		select {
		case <-e.release:
		case <-ctx.Done():
			return nil, core.ReleaseListStats{}, ctx.Err()
		}
		return []core.ReleaseFile{{Path: "Album.flac", Size: 9, SizeApproximate: true}}, core.ReleaseListStats{ProbeSkipped: true}, nil
	}
	e.probes.Add(1)
	return []core.ReleaseFile{{Path: "Album.flac", Size: 10}}, core.ReleaseListStats{}, nil
}

func (e *gateEngine) ListFiles(ctx context.Context, id string, data []byte) ([]core.ReleaseFile, error) {
	files, _, err := e.ListFilesWith(ctx, id, data, false)
	return files, err
}

// lockedIndexer makes the shared test indexer's call counter safe for the
// overlapping listings below.
type lockedIndexer struct {
	*releaseFilesIndexer
	mu sync.Mutex
}

func (i *lockedIndexer) FetchNZB(ctx context.Context, rel core.Release) ([]byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.releaseFilesIndexer.FetchNZB(ctx, rel)
}

func newGateResolver(t *testing.T, eng core.Engine) *KindResolver {
	t.Helper()
	nzbs := map[string][]byte{"https://idx.test/nzb/1": []byte(`<nzb><file poster="p" date="1" subject="&quot;Album.flac&quot; yEnc (1/1)"><groups><group>a.b</group></groups>` +
		`<segments><segment bytes="1031" number="1">a@x</segment></segments></file></nzb>`)}
	nzbs["https://idx.test/nzb/1:noprobe"] = nzbs["https://idx.test/nzb/1"]
	kr := NewKindResolver(KindResolverDeps{Indexer: &lockedIndexer{releaseFilesIndexer: &releaseFilesIndexer{nzbs: nzbs}}, Engine: eng})
	t.Cleanup(kr.closeSourceFlights)
	return kr
}

// A full listing that arrives while a probe-less one is in flight must not
// join it (and inherit its approximate sizes): it runs its own flight.
func TestReleaseFilesFullListingDoesNotJoinSkipFlight(t *testing.T) {
	eng := &gateEngine{started: make(chan struct{}), release: make(chan struct{})}
	kr := newGateResolver(t, eng)
	released := false
	releaseGate := func() {
		if !released {
			released = true
			close(eng.release)
		}
	}
	defer releaseGate()

	skipDone := make(chan error, 1)
	go func() {
		_, err := kr.ResolveSourcesWithResult(context.Background(), "p", skipProbeQuery(true))
		skipDone <- err
	}()
	select {
	case <-eng.started:
	case <-time.After(5 * time.Second):
		t.Fatal("probe-less listing never started")
	}

	type outcome struct {
		res core.SourceResolveResult
		err error
	}
	for i, locator := range []string{"https://idx.test/nzb/1", "https://idx.test/nzb/1:noprobe"} {
		full := skipProbeQuery(false)
		full.Candidate.NZBURL = locator
		fullDone := make(chan outcome, 1)
		go func() {
			res, err := kr.ResolveSourcesWithResult(context.Background(), "p", full)
			fullDone <- outcome{res, err}
		}()
		select {
		case o := <-fullDone:
			if o.err != nil || o.res.ProbeSkipped || o.res.Candidates[0].Files[0].SizeApproximate || eng.probes.Load() != int32(i+1) {
				t.Fatalf("full listing %q = %+v, %v, probes=%d; want its own exact listing", locator, o.res, o.err, eng.probes.Load())
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("full listing %q waited on the probe-less flight", locator)
		}
	}
	releaseGate()
	if err := <-skipDone; err != nil {
		t.Fatal(err)
	}
}

// A probe-less listing that finishes after a full one must not replace it in
// the cache, or the next full caller would run the probe again.
func TestReleaseFilesSkipFlightDoesNotReplaceFullCache(t *testing.T) {
	eng := &gateEngine{started: make(chan struct{}), release: make(chan struct{})}
	kr := newGateResolver(t, eng)
	released := false
	releaseGate := func() {
		if !released {
			released = true
			close(eng.release)
		}
	}
	defer releaseGate()

	skipDone := make(chan error, 1)
	go func() {
		_, err := kr.ResolveSourcesWithResult(context.Background(), "p", skipProbeQuery(true))
		skipDone <- err
	}()
	select {
	case <-eng.started:
	case <-time.After(5 * time.Second):
		t.Fatal("probe-less listing never started")
	}
	if res, err := kr.ResolveSourcesWithResult(context.Background(), "p", skipProbeQuery(false)); err != nil || res.ProbeSkipped || eng.probes.Load() != 1 {
		t.Fatalf("full listing = %+v, %v, probes=%d", res, err, eng.probes.Load())
	}
	releaseGate()
	if err := <-skipDone; err != nil {
		t.Fatal(err)
	}
	// The probe-less result has landed; the cache must still hold the full one.
	res, err := kr.ResolveSourcesWithResult(context.Background(), "p", skipProbeQuery(false))
	if err != nil || res.ProbeSkipped || res.Candidates[0].Files[0].SizeApproximate || eng.probes.Load() != 1 {
		t.Fatalf("full listing after skip = %+v, %v, probes=%d; want the cached full listing", res, err, eng.probes.Load())
	}
}

func TestReleaseFilesSkipPreservesFullCacheAtCapacity(t *testing.T) {
	kr := newSkipProbeResolver(t, oldListEngine{})
	files := []core.ReleaseFile{{Path: "Album.flac", Size: 10}}
	kr.storeUsenetReleaseFiles("full", files, false)
	full := kr.releaseFilesCache["full"]
	full.lastUsed = full.lastUsed.Add(-time.Minute)
	kr.releaseFilesCache["full"] = full
	for i := 1; i < maxReleaseFilesCacheEntries; i++ {
		kr.storeUsenetReleaseFiles(strconv.Itoa(i), files, false)
	}

	kr.storeUsenetReleaseFiles("full", []core.ReleaseFile{{Path: "Album.flac", Size: 9, SizeApproximate: true}}, true)
	if got, _, ok := kr.lookupUsenetReleaseFiles("full", false); !ok || got[0].Size != 10 {
		t.Fatalf("full listing at capacity = %+v, found %v; want original exact size", got, ok)
	}
}

func TestDetachedUsenetListingSharesFlightAndCache(t *testing.T) {
	eng := &gateEngine{started: make(chan struct{}), release: make(chan struct{})}
	kr := newSkipProbeResolver(t, eng)
	unblock := sync.OnceFunc(func() { close(eng.release) })
	t.Cleanup(unblock)
	q := skipProbeQuery(true)
	q.Detach = true
	start := func(id string, q core.SourceQuery) {
		t.Helper()
		res, err := kr.ResolveSourcesWithResult(t.Context(), id, q)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := json.Marshal(res)
		if err != nil || string(wire) != `{"candidates":[],"started":true}` {
			t.Fatalf("reply = %s, %v", wire, err)
		}
	}
	start("p", q)
	<-eng.started
	// Fill p's other slots with blocked work. The original listing is still
	// joinable, and another plugin can start its own work.
	for i := 1; i < maxDetachedListingsPerPlugin; i++ {
		_, _, err := kr.runSourceFlight(t.Context(), strconv.Itoa(i), time.Minute, sourceFlightWait{detach: true, pluginID: "p"}, func(ctx context.Context) (any, error) {
			select {
			case <-eng.release:
			case <-ctx.Done():
			}
			return nil, nil
		}, nil)
		if !errors.Is(err, errSourceWorkStarted) {
			t.Fatal(err)
		}
	}
	start("p", q)
	start("other", q)
	_, _, err := kr.runSourceFlight(t.Context(), "overflow", time.Minute, sourceFlightWait{detach: true, pluginID: "p"}, nil, nil)
	if !errors.Is(err, plugins.ErrRateLimited) {
		t.Fatalf("fourth start = %v", err)
	}

	q.Detach, q.TimeoutMS = false, 1
	start("p", q)
	unblock()
	q.TimeoutMS = 0
	res, err := kr.ResolveSourcesWithResult(t.Context(), "p", q)
	if err != nil || res.Started || !res.ProbeSkipped || len(res.Candidates) != 1 || len(res.Candidates[0].Files) != 1 {
		t.Fatalf("collect = %+v, %v", res, err)
	}
	q.Detach = true
	res, err = kr.ResolveSourcesWithResult(t.Context(), "p", q)
	if err != nil || res.Started || !res.ProbeSkipped || len(res.Candidates) != 1 {
		t.Fatalf("cached detach = %+v, %v", res, err)
	}
}
