package playback

import (
	"bytes"
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/container/ebml"
	"github.com/braedonsaunders/ether/internal/core"
)

func coveredSpanBytes(spans [][2]int64, lo, hi int64) int64 {
	var clamped [][2]int64
	for _, sp := range spans {
		a, b := max(sp[0], lo), min(sp[1], hi)
		if b > a {
			clamped = append(clamped, [2]int64{a, b})
		}
	}
	if len(clamped) == 0 {
		return 0
	}
	slices.SortFunc(clamped, func(a, b [2]int64) int {
		if c := cmp.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return cmp.Compare(a[1], b[1])
	})
	var total int64
	curLo, curHi := clamped[0][0], clamped[0][1]
	for _, sp := range clamped[1:] {
		if sp[0] <= curHi {
			curHi = max(curHi, sp[1])
			continue
		}
		total += curHi - curLo
		curLo, curHi = sp[0], sp[1]
	}
	total += curHi - curLo
	return total
}

func TestOpeningWarmRunsForInteractiveExplicitPlay(t *testing.T) {
	for _, proto := range []core.Protocol{"plex", "jellyfin", "vela"} {
		t.Run(string(proto), func(t *testing.T) {
			rel := mkv("opening-"+string(proto), 20<<20, 10*time.Second)
			h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
			caps := defaultCaps("client-" + string(proto))
			caps.Protocol = proto

			ps, err := h.m.Prepare(core.WithExplicitPlay(t.Context()), owner, movieKey, caps)
			if err != nil {
				t.Fatalf("Prepare(%s): %v", proto, err)
			}
			g := h.m.lookup(ps.ID).current()
			wantHi := g.openingWarmSpan()
			if wantHi < openingWarmMinBytes || wantHi > openingWarmMaxBytes {
				t.Fatalf("openingWarmSpan = %d, want in [%d, %d]", wantHi, openingWarmMinBytes, openingWarmMaxBytes)
			}

			src := h.engine.sources[len(h.engine.sources)-1]
			deadline := time.Now().Add(5 * time.Second)
			for {
				if covered := coveredSpanBytes(src.readSpans(), 0, wantHi); covered >= wantHi {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s: opening warm covered %d of %d bytes (spans=%v)", proto, coveredSpanBytes(src.readSpans(), 0, wantHi), wantHi, src.readSpans())
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestOpeningWarmSkipsNonInteractiveAndSmallFixtures(t *testing.T) {
	explicit := core.WithExplicitPlay(context.Background())
	cases := []struct {
		name string
		size int64
		ctx  context.Context
		caps core.ClientCaps
	}{
		{name: "download", size: 20 << 20, ctx: explicit, caps: core.ClientCaps{ClientID: "c1", Protocol: "plex", Download: true}},
		{name: "original download", size: 20 << 20, ctx: explicit, caps: core.ClientCaps{ClientID: "c2", Protocol: "vela", OriginalDownload: true}},
		{name: "broadcast", size: 20 << 20, ctx: explicit, caps: core.ClientCaps{ClientID: "c3", Protocol: "plex", BroadcastBitrateKbps: 8000}},
		{name: "disc navigation", size: 20 << 20, ctx: core.WithDiscNavigation(explicit), caps: core.ClientCaps{ClientID: "c4", Protocol: "vela"}},
		{name: "not explicit", size: 20 << 20, ctx: context.Background(), caps: core.ClientCaps{ClientID: "c5", Protocol: "plex"}},
		{name: "small fixture", size: 512 << 10, ctx: explicit, caps: core.ClientCaps{ClientID: "c6", Protocol: "plex"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := mkv("skip", tc.size, 30*time.Second)
			h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
			ps, err := h.m.Prepare(tc.ctx, owner, movieKey, tc.caps)
			if err != nil {
				t.Fatalf("Prepare(%s): %v", tc.name, err)
			}
			g := h.m.lookup(ps.ID).current()
			<-g.indexReady
			time.Sleep(30 * time.Millisecond)
			src := h.engine.sources[len(h.engine.sources)-1]
			for _, sp := range src.readSpans() {
				if sp[0] == 0 && sp[1]-sp[0] >= openingWarmMinBytes {
					t.Fatalf("%s: unexpected opening warm read span %v", tc.name, sp)
				}
			}
			if tc.size <= openingWarmMinFileSize && g.openingWarmSpan() != 0 {
				t.Fatalf("%s: openingWarmSpan = %d, want 0", tc.name, g.openingWarmSpan())
			}
		})
	}

	t.Run("warm extras context", func(t *testing.T) {
		rel := mkv("extras", 20<<20, 30*time.Second)
		h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
		ps := h.prepare(owner, movieKey, "extras")
		g := h.m.lookup(ps.ID).current()
		<-g.indexReady
		src := h.engine.sources[len(h.engine.sources)-1]
		before := len(src.readSpans())

		g.mu.Lock()
		g.needOpeningWarm = true
		g.mu.Unlock()
		h.m.startGenerationFills(core.WithWarmExtras(core.WithExplicitPlay(g.ctx)), g)
		time.Sleep(30 * time.Millisecond)
		if after := len(src.readSpans()); after != before {
			t.Fatalf("warm extras ran opening warm: spans=%v", src.readSpans()[before:])
		}
	})
}

type blockingOpeningSource struct {
	*fakeSource
	blockUntil int64
	started    chan struct{}
	startOnce  sync.Once
	cancelled  atomic.Int32
}

func (s *blockingOpeningSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off < s.blockUntil && len(p) >= warmPartBytes {
		s.startOnce.Do(func() { close(s.started) })
		<-ctx.Done()
		s.cancelled.Add(1)
		return 0, ctx.Err()
	}
	return s.fakeSource.ReadAt(p, off)
}

type gatedChunkSource struct {
	*fakeSource
	gateOff   int64
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
	cancelled atomic.Int32
	chunk0    atomic.Int32
}

func (s *gatedChunkSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off == s.gateOff && len(p) >= warmPartBytes {
		s.chunk0.Add(1)
		s.startOnce.Do(func() { close(s.started) })
		select {
		case <-s.release:
		case <-ctx.Done():
			s.cancelled.Add(1)
			return 0, ctx.Err()
		}
	}
	return s.fakeSource.ReadAt(p, off)
}

func TestWarmInputExtendsRunningOpeningWarmWithoutCancelling(t *testing.T) {
	// 200 MiB over 10s = 20 MiB/s -> openingWarmSpan caps at 24 MiB, while
	// WarmInput(0, 2s) spans past 24 MiB (up to 48 MiB).
	rel := mkv("extend-open", 200<<20, 10*time.Second)
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	ps := h.prepare(owner, movieKey, "extend-open")
	g := h.m.lookup(ps.ID).current()
	<-g.indexReady
	// Keyframes every 20 MiB (1s): WarmInput(0, 1.5s) needs up to 40 MiB (> 24 MiB).
	var points []IndexPoint
	for i := int64(0); i < 10; i++ {
		points = append(points, IndexPoint{Offset: i * (20 << 20), Time: time.Duration(i) * time.Second})
	}
	g.setIndex(points, "")

	baseSrc := h.engine.sources[len(h.engine.sources)-1]
	before := len(baseSrc.readSpans())
	gs := &gatedChunkSource{
		fakeSource: baseSrc,
		gateOff:    0,
		started:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	g.src = gs

	h.m.warmGenerationOpening(g)
	select {
	case <-gs.started:
	case <-time.After(2 * time.Second):
		t.Fatal("opening warm did not start")
	}

	// Encoder's own WarmInput extends past openingWarmMaxBytes (24 MiB -> 40 MiB).
	// Must join and extend the running warm without cancelling or restarting chunk 0.
	h.m.WarmInput(h.m.urlFor(g), 0, 1500*time.Millisecond)
	if got := gs.cancelled.Load(); got != 0 {
		t.Fatalf("WarmInput cancelled running opening warm (%d cancellations)", got)
	}
	close(gs.release)

	wantHi := int64(40 << 20)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if covered := coveredSpanBytes(baseSrc.readSpans()[before:], 0, wantHi); covered >= wantHi {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("extended warm covered %d of %d bytes (spans=%v)", coveredSpanBytes(baseSrc.readSpans()[before:], 0, wantHi), wantHi, baseSrc.readSpans()[before:])
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := gs.cancelled.Load(); got != 0 {
		t.Fatalf("running opening warm was cancelled %d times, want 0", got)
	}
	if got := gs.chunk0.Load(); got != 1 {
		t.Fatalf("chunk 0 read %d times, want 1 (must extend in place, not restart from 0)", got)
	}
}

func TestOpeningWarmCancelledBySeekWarmInput(t *testing.T) {
	rel := mkv("cancel-open", 200<<20, 100*time.Second)
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	ps := h.prepare(owner, movieKey, "cancel-open")
	g := h.m.lookup(ps.ID).current()
	<-g.indexReady

	bs := &blockingOpeningSource{
		fakeSource: h.engine.sources[len(h.engine.sources)-1],
		blockUntil: openingWarmMaxBytes,
		started:    make(chan struct{}),
	}
	g.src = bs

	h.m.warmGenerationOpening(g)
	select {
	case <-bs.started:
	case <-time.After(2 * time.Second):
		t.Fatal("opening warm did not start")
	}

	// A resume seek warm far from offset 0 must cancel the opening warm.
	h.m.WarmInput(h.m.urlFor(g), 60*time.Second, 70*time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for bs.cancelled.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("WarmInput for seek did not cancel opening warm")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testEBMLElem(id uint64, payload []byte) []byte {
	var idBytes []byte
	switch {
	case id <= 0xff:
		idBytes = []byte{byte(id)}
	case id <= 0xffff:
		idBytes = []byte{byte(id >> 8), byte(id)}
	case id <= 0xffffff:
		idBytes = []byte{byte(id >> 16), byte(id >> 8), byte(id)}
	default:
		idBytes = []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
	}
	sz := uint64(len(payload))
	sizeBytes := []byte{
		byte(0x10 | ((sz >> 24) & 0x0f)),
		byte(sz >> 16),
		byte(sz >> 8),
		byte(sz),
	}
	out := make([]byte, 0, len(idBytes)+len(sizeBytes)+len(payload))
	out = append(out, idBytes...)
	out = append(out, sizeBytes...)
	out = append(out, payload...)
	return out
}

func buildTestMKV(includeInfo, tracksBeforeCluster bool, extraVoidBytes int) (data []byte, firstClusterOffset int64) {
	ebmlHeader := testEBMLElem(0x1a45dfa3, []byte{0x42, 0x86, 0x81, 0x01})
	seekHead := testEBMLElem(ebmlIDSeekHead, []byte("seekhead-to-tail-cues"))
	headCues := testEBMLElem(ebmlIDCues, []byte("optional-head-cues"))
	infoElem := testEBMLElem(ebmlIDInfo, []byte("matroska-segment-info"))
	tracksElem := testEBMLElem(ebmlIDTracks, []byte("matroska-video-audio-tracks"))
	clusterElem := testEBMLElem(ebmlIDCluster, []byte("first-cluster-gop-payload-bytes"))
	tailCues := testEBMLElem(ebmlIDCues, []byte("tail-cues-data"))

	var segBody []byte
	segBody = append(segBody, seekHead...)
	if extraVoidBytes > 0 {
		segBody = append(segBody, testEBMLElem(0xec, make([]byte, extraVoidBytes))...)
	}
	if includeInfo {
		segBody = append(segBody, infoElem...)
	}
	if tracksBeforeCluster {
		segBody = append(segBody, tracksElem...)
	}
	segBody = append(segBody, headCues...)
	clusterRelOffset := len(segBody)
	segBody = append(segBody, clusterElem...)
	if !tracksBeforeCluster {
		segBody = append(segBody, tracksElem...)
	}
	segBody = append(segBody, tailCues...)

	seg := testEBMLElem(ebmlIDSegment, segBody)
	data = append(ebmlHeader, seg...)
	// 4-byte Segment ID + 4-byte Segment size VINT precedes segBody.
	firstClusterOffset = int64(len(ebmlHeader) + 8 + clusterRelOffset)
	return data, firstClusterOffset
}

func TestZeroSeekInputFindsFirstClusterPatchesHeaderAndServesLoopback(t *testing.T) {
	mkvBytes, wantCluster := buildTestMKV(true, true, 0)
	rel := mkv("zero-seek", int64(len(mkvBytes)), time.Minute)
	rel.Content = mkvBytes

	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	ps := h.prepare(owner, movieKey, "zero-seek")
	g := h.m.lookup(ps.ID).current()
	rawInput := h.m.urlFor(g)

	projected, ok := h.m.ZeroSeekInput(t.Context(), rawInput)
	if !ok {
		t.Fatal("ZeroSeekInput returned ok=false for valid MKV")
	}
	u, err := url.Parse(projected)
	if err != nil {
		t.Fatalf("parse projected URL: %v", err)
	}
	gotCluster, err := strconv.ParseInt(u.Query().Get("cluster"), 10, 64)
	if err != nil || gotCluster != wantCluster {
		t.Fatalf("projected cluster = %d (err=%v), want %d", gotCluster, err, wantCluster)
	}

	g.indexedMu.Lock()
	header := bytes.Clone(g.indexedHeader)
	g.indexedMu.Unlock()
	if int64(len(header)) != wantCluster {
		t.Fatalf("indexedHeader len = %d, want %d", len(header), wantCluster)
	}

	// Verify patched header: Segment has unknown size, SeekHead/Cues became Void,
	// and Info + Tracks remain intact.
	var sawSegmentUnknown, sawVoid, sawInfo, sawTracks bool
	for at := 0; at < len(header); {
		id, idLen := ebml.Vint(header[at:], true)
		size, sizeLen := ebml.Vint(header[at+idLen:], false)
		head := idLen + sizeLen
		if id == ebmlIDSegment {
			sawSegmentUnknown = ebml.Unknown(size, sizeLen)
			at += head
			continue
		}
		switch id {
		case ebmlIDSeekHead, ebmlIDCues:
			t.Fatalf("unpatched SeekHead/Cues element 0x%x remained in projected header", id)
		case 0xec:
			sawVoid = true
		case ebmlIDInfo:
			sawInfo = true
		case ebmlIDTracks:
			sawTracks = true
		}
		at += head + int(size)
	}
	if !sawSegmentUnknown || !sawVoid || !sawInfo || !sawTracks {
		t.Fatalf("patched header flags: segUnknown=%v void=%v info=%v tracks=%v", sawSegmentUnknown, sawVoid, sawInfo, sawTracks)
	}

	// serveIndexedLoopback must serve the projected cluster URL and stream
	// patched header + original Cluster bytes onwards.
	fetch := func(rawURL string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, rawURL, nil)
		r.SetPathValue("session", g.sess.id)
		r.SetPathValue("token", g.token)
		w := httptest.NewRecorder()
		h.m.serveLoopback(w, r)
		return w
	}
	res := fetch(projected)
	if res.Code != http.StatusOK {
		t.Fatalf("projected loopback status = %d, want 200", res.Code)
	}
	wantBody := append(bytes.Clone(header), mkvBytes[wantCluster:]...)
	if !bytes.Equal(res.Body.Bytes(), wantBody) {
		t.Fatalf("projected loopback body mismatch: got %d bytes, want %d", res.Body.Len(), len(wantBody))
	}

	// Arbitrary byte offsets must still be rejected with 400 Bad Request.
	for _, bad := range []string{rawInput + "?cluster=1", rawInput + "?cluster=99999", rawInput + "?cluster=0"} {
		if w := fetch(bad); w.Code != http.StatusBadRequest {
			t.Fatalf("arbitrary cluster %q returned %d, want 400", bad, w.Code)
		}
	}
}

func TestZeroSeekInputRejectsMissingInfoOrTracksBeforeCluster(t *testing.T) {
	cases := []struct {
		name                string
		includeInfo         bool
		tracksBeforeCluster bool
	}{
		{name: "tracks after cluster", includeInfo: true, tracksBeforeCluster: false},
		{name: "missing info", includeInfo: false, tracksBeforeCluster: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mkvBytes, _ := buildTestMKV(tc.includeInfo, tc.tracksBeforeCluster, 0)
			rel := mkv("reject", int64(len(mkvBytes)), time.Minute)
			rel.Content = mkvBytes
			h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
			ps := h.prepare(owner, movieKey, "reject")
			g := h.m.lookup(ps.ID).current()

			if got, ok := h.m.ZeroSeekInput(t.Context(), h.m.urlFor(g)); ok || got != "" {
				t.Fatalf("%s: ZeroSeekInput = (%q, %v), want (\"\", false)", tc.name, got, ok)
			}
		})
	}
}

func TestZeroSeekInputProgressiveReadBeyondInitialWindow(t *testing.T) {
	// Place > 256 KiB of Void before Info/Tracks/Cluster so ZeroSeekInput must
	// grow its prefix read beyond zeroSeekInitialRead.
	mkvBytes, wantCluster := buildTestMKV(true, true, zeroSeekInitialRead+32<<10)
	rel := mkv("large-head", int64(len(mkvBytes)), time.Minute)
	rel.Content = mkvBytes
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	ps := h.prepare(owner, movieKey, "large-head")
	g := h.m.lookup(ps.ID).current()

	projected, ok := h.m.ZeroSeekInput(t.Context(), h.m.urlFor(g))
	if !ok {
		t.Fatal("ZeroSeekInput failed for MKV with header > 256 KiB")
	}
	u, err := url.Parse(projected)
	if err != nil {
		t.Fatal(err)
	}
	gotCluster, err := strconv.ParseInt(u.Query().Get("cluster"), 10, 64)
	if err != nil || gotCluster != wantCluster {
		t.Fatalf("projected cluster = %d (err=%v), want %d", gotCluster, err, wantCluster)
	}
}

func TestZeroSeekEncoderInputScopeHeadersValidation(t *testing.T) {
	mkvBytes, _ := buildTestMKV(true, true, 0)
	rel := mkv("scoped-zero-seek", int64(len(mkvBytes)), time.Minute)
	rel.Content = mkvBytes
	h := newOwnedHarness(t, []*fakeRelease{rel}, []string{rel.ID})
	ps, outcome, err := h.m.PrepareSurfaceSource(t.Context(), owner, movieKey, defaultCaps("zero-seek-scope"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	scope := inputLease(t, h.m, ps.ID, outcome)
	if err := scope.ClaimInput(func(error) {}); err != nil {
		t.Fatal(err)
	}
	g := h.m.lookup(ps.ID).current()
	rawInput := h.m.urlFor(g)

	projected, ok := scope.ZeroSeekInput(t.Context(), rawInput)
	if !ok {
		t.Fatal("scope.ZeroSeekInput returned false")
	}
	headers, err := scope.HeadersForInput(projected)
	if err != nil || headers[core.EncoderInputScopeHeader] != scope.id {
		t.Fatalf("HeadersForInput(projected) = (%v, %v), want scope header", headers, err)
	}

	for _, bad := range []string{
		rawInput + "?cluster=999",
		rawInput + "?cluster=0",
		rawInput + "?cluster=-1",
		rawInput + "?cluster=010",
		rawInput + "?cluster=abc",
		projected + "&background=1",
	} {
		if _, err := scope.HeadersForInput(bad); err == nil {
			t.Fatalf("bogus cluster URL accepted by HeadersForInput: %q", bad)
		}
	}
}
