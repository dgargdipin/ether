package playback

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestReleaseIndexCacheSaveLookupSizeMismatchAndRestart(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()
	shared := func(h *harness, o *Options) {
		h.db = db
		h.dataDir = dir
		o.DataDir = dir
	}

	h1 := newHarness(t, nil, nil, shared)

	sampleNZB := []byte(`<?xml version="1.0"?><nzb><file subject="Movie.2025.2160p.mkv" poster="p"><groups><group>alt.test</group></groups><segments><segment bytes="1048576" number="1">seg1@test.example</segment></segments></file></nzb>`)
	nzbRel := core.Release{
		ID:       "rel-usenet-4k",
		Name:     "Movie.2025.2160p.mkv",
		Protocol: core.ProtocolUsenet,
	}
	torrentRel := core.Release{
		ID:       "rel-torrent-4k",
		Name:     "Movie.2025.2160p.mp4",
		Protocol: core.ProtocolTorrent,
		InfoHash: "0123456789abcdef0123456789abcdef01234567",
	}

	const fileSize = int64(42 << 30)
	points := []IndexPoint{
		{Offset: 4096, Time: 0, SampleSize: 65536},
		{Offset: 10 << 20, Time: 2 * time.Second, SampleSize: 131072},
		{Offset: 24 << 20, Time: 5 * time.Second, SampleSize: 98304},
	}

	// Save both a Usenet NZB index and a torrent InfoHash index.
	h1.m.saveReleaseIndex(ctx, false, 0, nzbRel, sampleNZB, fileSize, points, core.KeyframeIndexMKVCues, false)
	h1.m.saveReleaseIndex(ctx, false, 0, torrentRel, nil, fileSize, points, core.KeyframeIndexMP4STSS, false)

	// Immediate in-memory lookup hits with exact points and provenance.
	gotPts, gotSrc, ok := h1.m.cachedReleaseIndexForPayload(ctx, false, 0, nzbRel, sampleNZB, fileSize)
	if !ok || gotSrc != core.KeyframeIndexMKVCues || !slices.Equal(gotPts, points) {
		t.Fatalf("in-memory NZB lookup = (%+v, %q, %v), want (%+v, %q, true)", gotPts, gotSrc, ok, points, core.KeyframeIndexMKVCues)
	}
	gotPts, gotSrc, ok = h1.m.cachedReleaseIndexForPayload(ctx, false, 0, torrentRel, nil, fileSize)
	if !ok || gotSrc != core.KeyframeIndexMP4STSS || !slices.Equal(gotPts, points) {
		t.Fatalf("in-memory torrent lookup = (%+v, %q, %v), want (%+v, %q, true)", gotPts, gotSrc, ok, points, core.KeyframeIndexMP4STSS)
	}

	// Size mismatch must reject the cached index.
	if pts, src, hit := h1.m.cachedReleaseIndexForPayload(ctx, false, 0, nzbRel, sampleNZB, fileSize+1); hit || len(pts) != 0 || src != "" {
		t.Fatalf("size mismatch hit in memory: (%+v, %q, %v), want miss", pts, src, hit)
	}

	// Unproven source must never be upgraded to a verified source.
	unprovenRel := core.Release{
		ID:       "rel-unproven",
		Protocol: core.ProtocolTorrent,
		InfoHash: "fedcba9876543210fedcba9876543210fedcba98",
	}
	h1.m.saveReleaseIndex(ctx, false, 0, unprovenRel, nil, fileSize, points, core.KeyframeIndexSource("guessed"), false)
	if _, src, hit := h1.m.cachedReleaseIndexForPayload(ctx, false, 0, unprovenRel, nil, fileSize); !hit || src != "" {
		t.Fatalf("unproven source = (%q, %v), want (\"\", true)", src, hit)
	}

	if err := h1.m.Close(); err != nil {
		t.Fatal(err)
	}

	// Fresh manager simulating restart must reload from SQLite release_indexes.
	h2 := newHarness(t, nil, nil, shared)

	gotPts, gotSrc, ok = h2.m.cachedReleaseIndexForPayload(ctx, false, 0, nzbRel, sampleNZB, fileSize)
	if !ok || gotSrc != core.KeyframeIndexMKVCues || !slices.Equal(gotPts, points) {
		t.Fatalf("post-restart NZB lookup = (%+v, %q, %v), want (%+v, %q, true)", gotPts, gotSrc, ok, points, core.KeyframeIndexMKVCues)
	}
	gotPts, gotSrc, ok = h2.m.cachedReleaseIndexForPayload(ctx, false, 0, torrentRel, nil, fileSize)
	if !ok || gotSrc != core.KeyframeIndexMP4STSS || !slices.Equal(gotPts, points) {
		t.Fatalf("post-restart torrent lookup = (%+v, %q, %v), want (%+v, %q, true)", gotPts, gotSrc, ok, points, core.KeyframeIndexMP4STSS)
	}
	// Size mismatch must also reject SQLite rows after restart.
	if pts, src, hit := h2.m.cachedReleaseIndexForPayload(ctx, false, 0, torrentRel, nil, fileSize-1); hit || len(pts) != 0 || src != "" {
		t.Fatalf("post-restart size mismatch hit: (%+v, %q, %v), want miss", pts, src, hit)
	}
}

func TestProbeGenerationReusesReleaseProbeAndIndexWithoutResumeRow(t *testing.T) {
	ctx := context.Background()
	mp4Bytes := indexedMP4(true)
	start := 0 * time.Second
	const infoHash = "abcdef0123456789abcdef0123456789abcdef01"

	makeRels := func() []*fakeRelease {
		r := mkv("rel4k", int64(len(mp4Bytes)), 100*time.Minute)
		r.Name = "Feature.2025.2160p.mp4"
		r.Content = mp4Bytes
		r.Height, r.Codec, r.BitrateKbps = 2160, "hevc", 45000
		r.FormatStartTime = &start
		return []*fakeRelease{r}
	}

	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()
	shared := func(h *harness, o *Options) {
		h.db = db
		h.dataDir = dir
		o.DataDir = dir
	}

	bindInfoHash := func(h *harness) {
		for i := range h.resolver.candidates {
			h.resolver.candidates[i].Protocol = core.ProtocolTorrent
			h.resolver.candidates[i].InfoHash = infoHash
		}
	}

	// First play by owner populates release_probes and release_indexes via startIndexFill.
	h1 := newHarness(t, makeRels(), []string{"rel4k"}, shared)
	bindInfoHash(h1)

	ps1 := h1.prepare(owner, movieKey, "owner-client")
	if got := h1.tr.probes; got != 1 {
		t.Fatalf("first play probes = %d, want 1", got)
	}
	g1 := h1.m.lookup(ps1.ID).current()
	<-g1.indexReady
	g1.fills.Wait()
	snap1 := g1.infoSnapshot()
	if snap1.KeyframesSource != core.KeyframeIndexMP4STSS || len(snap1.Keyframes) == 0 {
		t.Fatalf("first play index fill = (%q, %d keyframes), want mp4_stss and >0", snap1.KeyframesSource, len(snap1.Keyframes))
	}
	if err := h1.m.Close(); err != nil {
		t.Fatal(err)
	}

	// Second play by a different viewer (no playback_resume row) after restart must:
	// 1. Reuse release_probes (0 probe calls)
	// 2. Hydrate keyframes from release_indexes immediately before StartHLS (needIndex=false)
	h2 := newHarness(t, makeRels(), []string{"rel4k"}, shared)
	bindInfoHash(h2)

	ps2 := h2.prepare(friend, movieKey, "friend-client")
	if got := h2.tr.probes; got != 0 {
		t.Fatalf("cross-viewer replay probes = %d, want 0 (release-cache hit)", got)
	}
	if ps2.Info.Estimated || ps2.Info.Duration != 100*time.Minute || ps2.Info.Size != int64(len(mp4Bytes)) {
		t.Fatalf("cross-viewer replay info = %+v", ps2.Info)
	}
	if ps2.Info.KeyframesSource != core.KeyframeIndexMP4STSS || len(ps2.Info.Keyframes) != len(snap1.Keyframes) {
		t.Fatalf("cross-viewer replay keyframes = (%q, %d), want (%q, %d)",
			ps2.Info.KeyframesSource, len(ps2.Info.Keyframes), core.KeyframeIndexMP4STSS, len(snap1.Keyframes))
	}
	g2 := h2.m.lookup(ps2.ID).current()
	select {
	case <-g2.indexReady:
	default:
		t.Fatal("cross-viewer replay did not mark indexReady immediately from release_indexes")
	}
	if err := h2.m.Close(); err != nil {
		t.Fatal(err)
	}

	// If the opened source's byte size changes, stale release_probes and
	// release_indexes entries must both be rejected and re-probed (using a
	// third viewer with no resume row so the release-cache path is exercised).
	third := &core.User{ID: 3, Username: "third"}
	h3 := newHarness(t, makeRels(), []string{"rel4k"}, shared)
	bindInfoHash(h3)
	h3.engine.mu.Lock()
	h3.engine.releases["rel4k"].Size = int64(len(mp4Bytes)) + 1024
	h3.engine.releases["rel4k"].Content = append(append([]byte(nil), mp4Bytes...), make([]byte, 1024)...)
	h3.engine.mu.Unlock()

	ps3 := h3.prepare(third, movieKey, "third-client-changed")
	if got := h3.tr.probes; got != 1 {
		t.Fatalf("size-changed probes = %d, want 1 (stale release-cache rejected)", got)
	}
	if ps3.Info.Size != int64(len(mp4Bytes))+1024 {
		t.Fatalf("size-changed info size = %d, want %d", ps3.Info.Size, int64(len(mp4Bytes))+1024)
	}
}
