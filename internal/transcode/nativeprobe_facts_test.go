package transcode

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// tailTaggedMKV is a Matroska file whose per-track BPS tags sit after the
// media, as mkvmerge writes them. It returns the file and the tag offset.
func tailTaggedMKV(t *testing.T) ([]byte, int64) {
	t.Helper()
	avcc := fixturePrivate(t, "h264_aac_srt_chapters.mkv", "V_MPEG4/ISO/AVC")
	tracks := el(mkvTracks,
		el(mkvTrackEntry, elU(mkvTrackNumber, 1), elU(mkvTrackUID, 77), elU(mkvTrackType, 1), elS(mkvCodecID, "V_MPEG4/ISO/AVC"),
			el(mkvCodecPrivate, avcc), elU(mkvDefaultDur, 40000000), el(mkvVideo, elU(mkvPixelWidth, 128), elU(mkvPixelHeight, 72))),
		el(mkvTrackEntry, elU(mkvTrackNumber, 2), elU(mkvTrackUID, 78), elU(mkvTrackType, 2), elS(mkvCodecID, "A_AC3"),
			el(mkvAudio, elF(mkvSampling, 48000), elU(mkvChannels, 6))))
	info := el(mkvInfo, elF(mkvDuration, 60000))
	cluster := el(mkvCluster, make([]byte, 300<<10))
	tag := func(uid uint64, bps string) []byte {
		return el(mkvTag, el(mkvTargets, elU(mkvTagTrackUID, uid)), el(mkvSimpleTag, elS(mkvTagName, "BPS"), elS(mkvTagString, bps)))
	}
	tags := el(mkvTags, tag(77, "4800000"), tag(78, "640000"))
	seek := func(tg uint64) []byte {
		return el(mkvSeekHead, el(mkvSeek, el(mkvSeekID, ebmlID(mkvTags)), elU(mkvSeekPosition, tg)))
	}
	sh := seek(0)
	sh = seek(uint64(len(sh) + len(info) + len(tracks) + len(cluster)))
	data := append(el(mkvEBML, elS(mkvDocType, "matroska")), el(mkvSegment, sh, info, tracks, cluster, tags)...)
	return data, int64(len(data) - len(tags))
}

// heldMKVTail is a range-backed source whose tail read waits for release.
type heldMKVTail struct {
	*bytes.Reader
	tailOff int64
	release chan struct{}
	once    sync.Once
	started chan struct{}
	tail    chan error // the first tail read's outcome
}

func (r *heldMKVTail) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off < r.tailOff {
		return r.ReadAt(p, off)
	}
	first := false
	r.once.Do(func() {
		first = true
		close(r.started)
	})
	select {
	case <-r.release:
	case <-ctx.Done():
		if first {
			r.tail <- ctx.Err()
		}
		return 0, ctx.Err()
	}
	n, err := r.ReadAt(p, off)
	if first {
		r.tail <- err
	}
	return n, err
}

// A slow tail must not hold the playback probe past its wait, and the
// tail read keeps running so later readers of the same bytes join it
// instead of fetching them again.
func TestPlaybackProbeDoesNotCancelSlowTailRead(t *testing.T) {
	data, tailOff := tailTaggedMKV(t)
	src := &heldMKVTail{Reader: bytes.NewReader(data), tailOff: tailOff, release: make(chan struct{}), started: make(chan struct{}), tail: make(chan error, 1)}
	ctx, cancel := context.WithCancel(core.WithPlaybackProbe(t.Context()))
	started := time.Now()
	info, err := ProbeSource(ctx, src, int64(len(data)))
	took := time.Since(started)
	// The playback caller cancels its probe context once the probe returns.
	cancel()
	if err != nil || info == nil || info.Video() == nil {
		t.Fatalf("probe without tail: info=%+v err=%v", info, err)
	}
	if took > 5*time.Second {
		t.Fatalf("probe waited %v for the optional tail", took)
	}
	if info.Streams[0].BitrateKbps != 0 || info.Streams[1].BitrateKbps != 0 {
		t.Fatalf("probe published unread tail facts: %+v", info.Streams)
	}
	select {
	case <-src.started:
	default:
		t.Fatal("tail read never started")
	}
	select {
	case err := <-src.tail:
		t.Fatalf("tail read ended with the probe: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(src.release)
	select {
	case err := <-src.tail:
		if err != nil {
			t.Fatalf("detached tail read failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("detached tail read did not finish")
	}
	// The late result is not merged into the published probe.
	if info.Streams[0].BitrateKbps != 0 {
		t.Fatalf("late tail facts changed the published probe: %+v", info.Streams)
	}
	if !ProbeTrailer(t.Context(), src, int64(len(data)), info) || info.Streams[0].BitrateKbps != 4800 || info.Streams[1].BitrateKbps != 640 {
		t.Fatalf("trailer fill did not complete deferred facts: %+v", info.Streams)
	}
}

// A tail that arrives within the wait is applied exactly as before.
func TestPlaybackProbeKeepsTailFactsThatArriveInTime(t *testing.T) {
	data, tailOff := tailTaggedMKV(t)
	src := &heldMKVTail{Reader: bytes.NewReader(data), tailOff: tailOff, release: make(chan struct{}), started: make(chan struct{}), tail: make(chan error, 1)}
	close(src.release)
	info, err := ProbeSource(core.WithPlaybackProbe(t.Context()), src, int64(len(data)))
	if err != nil || info == nil {
		t.Fatalf("probe: info=%+v err=%v", info, err)
	}
	if info.Streams[0].BitrateKbps != 4800 || info.Streams[1].BitrateKbps != 640 {
		t.Fatalf("in-time tail facts = %d/%d, want 4800/640", info.Streams[0].BitrateKbps, info.Streams[1].BitrateKbps)
	}
}

// A probe abandoned before the wait ends abandons its tail read.
func TestCanceledPlaybackProbeCancelsTailRead(t *testing.T) {
	data, tailOff := tailTaggedMKV(t)
	src := &heldMKVTail{Reader: bytes.NewReader(data), tailOff: tailOff, release: make(chan struct{}), started: make(chan struct{}), tail: make(chan error, 1)}
	ctx, cancel := context.WithCancel(core.WithPlaybackProbe(t.Context()))
	go func() {
		<-src.started
		cancel()
	}()
	if _, err := ProbeSource(ctx, src, int64(len(data))); err != nil {
		t.Fatalf("probe: %v", err)
	}
	select {
	case err := <-src.tail:
		if err == nil {
			t.Fatal("abandoned probe's tail read completed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned probe's tail read kept running")
	}
}
