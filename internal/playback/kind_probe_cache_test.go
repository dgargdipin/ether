package playback

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type flacProbeTranscoder struct {
	*fakeTranscoder
	probeCount atomic.Int32
	size       *atomic.Int64
}

func (t *flacProbeTranscoder) Probe(_ context.Context, _ string) (*core.MediaInfo, error) {
	t.probeCount.Add(1)
	sz := t.size.Load()
	return &core.MediaInfo{
		Container:   "flac",
		Duration:    4 * time.Minute,
		Size:        sz,
		BitrateKbps: 1024,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "audio", Codec: "flac", Channels: 2, SampleRate: 44100, BitrateKbps: 1024},
		},
	}, nil
}

type sizedKindAudioSource struct {
	id   string
	name string
	size int64
}

func (s *sizedKindAudioSource) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= s.size {
		return 0, io.EOF
	}
	n := int64(len(p))
	if off+n > s.size {
		n = s.size - off
	}
	for i := int64(0); i < n; i++ {
		p[i] = byte((off + i) % 251)
	}
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
}
func (s *sizedKindAudioSource) Size() int64       { return s.size }
func (s *sizedKindAudioSource) Name() string      { return s.name }
func (s *sizedKindAudioSource) ReleaseID() string { return s.id }
func (s *sizedKindAudioSource) Close() error      { return nil }

func kindAudioInput(key core.RatingKey, sourceID, relID string, size *atomic.Int64) core.KindInput {
	title := &core.Title{
		Key:        key,
		Type:       core.TypeEpisode,
		MediaClass: core.MediaClassMusic,
		MediaRole:  core.MediaRoleTrack,
		Title:      "Lossless Track",
		Runtime:    4 * time.Minute,
	}
	return core.KindInput{
		Title:    title,
		SourceID: sourceID,
		OpenCandidate: func(_ context.Context, _ []string) (core.MediaSource, core.Release, error) {
			sz := size.Load()
			return &sizedKindAudioSource{id: relID, name: "01 - Track.flac", size: sz}, core.Release{
				ID:       relID,
				Name:     "01 - Track.flac",
				Protocol: core.ProtocolHTTP,
				Size:     sz,
			}, nil
		},
	}
}

func TestKindProbeCacheReusesAudioProbeAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	dir := t.TempDir()

	var fileSize atomic.Int64
	fileSize.Store(30_000_000)

	var augments atomic.Int32
	shared := func(h *harness, o *Options) {
		h.db = db
		h.dataDir = dir
		o.DataDir = dir
	}

	h1 := newHarness(t, nil, nil, shared)
	tr1 := &flacProbeTranscoder{fakeTranscoder: h1.tr, size: &fileSize}
	h1.m.deps.Transcoder = tr1
	h1.m.deps.AugmentMedia = func(_ context.Context, _ *core.Title, _ *core.User, _ *core.Resolution, _ core.MediaSource, _ *core.MediaInfo) {
		augments.Add(1)
	}

	key := core.PluginKey(401)
	in := kindAudioInput(key, "ftp-track-1", "plugin:ftp:track-1", &fileSize)

	// First play probes once and persists.
	ps1, err := h1.m.PrepareKind(ctx, owner, in, defaultCaps("audio-client-1"))
	if err != nil {
		t.Fatalf("first PrepareKind: %v", err)
	}
	if got := tr1.probeCount.Load(); got != 1 {
		t.Fatalf("first PrepareKind probes = %d, want 1", got)
	}
	if ps1.Info.Estimated || ps1.Info.Container != "flac" || ps1.Info.Size != 30_000_000 {
		t.Fatalf("first PrepareKind info = %+v, want probed flac", ps1.Info)
	}
	if !ps1.Info.HasPlayableMedia() || len(ps1.Info.Streams) != 1 || ps1.Info.Streams[0].Codec != "flac" {
		t.Fatalf("first PrepareKind streams = %+v, want flac audio", ps1.Info.Streams)
	}
	h1.m.waitResumeSaves()
	h1.m.Stop(ps1.ID)

	// Warm replay on the same manager with identical size skips ffprobe completely.
	beforeAugment := augments.Load()
	ps2, err := h1.m.PrepareKind(ctx, owner, in, defaultCaps("audio-client-1"))
	if err != nil {
		t.Fatalf("second PrepareKind: %v", err)
	}
	if got := tr1.probeCount.Load(); got != 1 {
		t.Fatalf("second PrepareKind probes = %d, want 1 (0 new probes)", got)
	}
	if ps2.Info.Estimated || ps2.Info.Container != "flac" || ps2.Info.Size != 30_000_000 || ps2.Info.Duration != 4*time.Minute {
		t.Fatalf("second PrepareKind info = %+v, want cached flac", ps2.Info)
	}
	if augments.Load() != beforeAugment+1 {
		t.Fatalf("AugmentMedia calls = %d, want %d (needsAugment must stay enabled)", augments.Load(), beforeAugment+1)
	}
	h1.m.Stop(ps2.ID)
	if err := h1.m.Close(); err != nil {
		t.Fatal(err)
	}

	// Fresh manager simulating restart reuses the persisted probe from release_probes.
	h2 := newHarness(t, nil, nil, shared)
	tr2 := &flacProbeTranscoder{fakeTranscoder: h2.tr, size: &fileSize}
	h2.m.deps.Transcoder = tr2

	ps3, err := h2.m.PrepareKind(ctx, owner, in, defaultCaps("audio-client-2"))
	if err != nil {
		t.Fatalf("post-restart PrepareKind: %v", err)
	}
	if got := tr2.probeCount.Load(); got != 0 {
		t.Fatalf("post-restart PrepareKind probes = %d, want 0 (persisted cache hit)", got)
	}
	if ps3.Info.Estimated || ps3.Info.Container != "flac" || ps3.Info.Size != 30_000_000 {
		t.Fatalf("post-restart PrepareKind info = %+v", ps3.Info)
	}
	h2.m.Stop(ps3.ID)
}

func TestKindProbeCacheInvalidatesOnSizeChangeAndIsolatesCandidates(t *testing.T) {
	ctx := context.Background()
	var fileSize atomic.Int64
	fileSize.Store(30_000_000)

	h := newHarness(t, nil, nil)
	tr := &flacProbeTranscoder{fakeTranscoder: h.tr, size: &fileSize}
	h.m.deps.Transcoder = tr

	key1 := core.PluginKey(402)
	in1 := kindAudioInput(key1, "ftp-track-2", "plugin:ftp:cand-a", &fileSize)

	// 1. Initial probe.
	ps1, err := h.m.PrepareKind(ctx, owner, in1, defaultCaps("c1"))
	if err != nil {
		t.Fatalf("PrepareKind 1: %v", err)
	}
	if got := tr.probeCount.Load(); got != 1 {
		t.Fatalf("probes after 1st play = %d, want 1", got)
	}
	h.m.Stop(ps1.ID)

	// 2. Size changes: cached probe must be invalidated and re-probed.
	fileSize.Store(31_500_000)
	ps2, err := h.m.PrepareKind(ctx, owner, in1, defaultCaps("c1"))
	if err != nil {
		t.Fatalf("PrepareKind 2 (size changed): %v", err)
	}
	if got := tr.probeCount.Load(); got != 2 {
		t.Fatalf("probes after size change = %d, want 2", got)
	}
	if ps2.Info.Size != 31_500_000 {
		t.Fatalf("size-changed info size = %d, want 31500000", ps2.Info.Size)
	}
	h.m.Stop(ps2.ID)

	// 3. Replay at the new size hits the refreshed cache.
	ps3, err := h.m.PrepareKind(ctx, owner, in1, defaultCaps("c1"))
	if err != nil {
		t.Fatalf("PrepareKind 3 (updated cache hit): %v", err)
	}
	if got := tr.probeCount.Load(); got != 2 {
		t.Fatalf("probes after updated cache hit = %d, want 2", got)
	}
	h.m.Stop(ps3.ID)

	// 4. Different candidate release ID with identical byte size must not collide.
	inCandB := kindAudioInput(key1, "ftp-track-2", "plugin:ftp:cand-b", &fileSize)
	ps4, err := h.m.PrepareKind(ctx, owner, inCandB, defaultCaps("c1"))
	if err != nil {
		t.Fatalf("PrepareKind 4 (other candidate): %v", err)
	}
	if got := tr.probeCount.Load(); got != 3 {
		t.Fatalf("probes for distinct candidate = %d, want 3", got)
	}
	h.m.Stop(ps4.ID)

	// 5. Different plugin item key with identical release ID and byte size must not collide.
	inOtherKey := kindAudioInput(core.PluginKey(403), "ftp-track-2", "plugin:ftp:cand-a", &fileSize)
	ps5, err := h.m.PrepareKind(ctx, owner, inOtherKey, defaultCaps("c1"))
	if err != nil {
		t.Fatalf("PrepareKind 5 (other item key): %v", err)
	}
	if got := tr.probeCount.Load(); got != 4 {
		t.Fatalf("probes for distinct item key = %d, want 4", got)
	}
	h.m.Stop(ps5.ID)
}
