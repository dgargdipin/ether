package prerolls

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// countingConverter answers every probe with info and counts the probes.
type countingConverter struct {
	mu     sync.Mutex
	probes int
	info   core.MediaInfo
}

func (c *countingConverter) Probe(context.Context, string) (*core.MediaInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probes++
	info := c.info
	info.Streams = append([]core.StreamInfo(nil), c.info.Streams...)
	info.Keyframes = []core.KeyframePoint{{}}
	return &info, nil
}

func (c *countingConverter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.probes
}

func (*countingConverter) Convert(context.Context, string, string, *core.MediaInfo) error {
	return errors.New("not used")
}

func (*countingConverter) Thumbnail(context.Context, string, string, time.Duration) error {
	return errors.New("not used")
}

// A play reads the stored description of a clip and never probes it (#1691).
// A clip published before descriptions were stored has none until the online
// backfill describes it; until then a play still does not probe.
func TestPrerollPlayReadsStoredDescriptionAndNeverProbes(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	conv := &countingConverter{info: core.MediaInfo{
		Container: "mp4", Duration: 9520 * time.Millisecond, BitrateKbps: 6143,
		Streams: []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Profile: "High", Level: 41, Width: 1920, Height: 1080, FrameRate: 23.976, BitDepth: 8, PixelFormat: "yuv420p"},
			{Index: 1, Type: "audio", Codec: "aac", Profile: "LC", Channels: 2, ChannelLayout: "stereo", SampleRate: 48000},
		},
	}}
	s, err := New(Options{DB: db, Dir: t.TempDir(), Converter: conv, Now: func() time.Time { return now }, Rand: func(int) int { return 0 }})
	if err != nil {
		t.Fatal(err)
	}
	ready := func(name string, v videoUpdate) Preroll {
		t.Helper()
		p, err := s.Create(ctx, Input{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.path(p.seq, ".mp4"), []byte("mp4"), 0o600); err != nil {
			t.Fatal(err)
		}
		v.state, v.durationMs, v.width, v.height = StateReady, 9500, 1920, 1080
		if err := s.setVideo(ctx, p.seq, v); err != nil {
			t.Fatal(err)
		}
		return p
	}
	feature := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Night"}
	play := func(p Preroll) core.PrerollClip {
		t.Helper()
		clip, ok := s.Clip(ctx, p.Key())
		if !ok {
			t.Fatalf("%s is not playable", p.Name)
		}
		if picked, ok := s.Pick(ctx, core.PrerollRequest{Viewer: &core.User{ID: 12}, Device: core.DeviceTV, Feature: feature, At: now}); !ok || picked.Key.PrerollID() == 0 {
			t.Fatalf("no pre-roll picked: %+v", picked)
		}
		return clip
	}

	// A clip converted now stores the description of its converted file
	// with it.
	published := ready("Published", videoUpdate{info: &conv.info})
	if clip := play(published); clip.Info == nil || clip.Info.Video() == nil || clip.Info.Video().Level != 41 || len(clip.Info.Streams) != 2 {
		t.Fatalf("published clip description %+v", clip.Info)
	}

	// Clips published before descriptions were stored have none, and a
	// play does not probe them.
	older := ready("Older", videoUpdate{})
	reconverted := ready("Reconverted", videoUpdate{})
	if clip := play(older); clip.Info != nil {
		t.Fatalf("an undescribed clip has a description: %+v", clip.Info)
	}
	if n := conv.count(); n != 0 {
		t.Fatalf("plays probed clips %d times", n)
	}

	// The backfill probes each undescribed clip on this node once, outside
	// any transaction, and online work stores the description. A clip
	// reconverted since its probe keeps the one its new conversion stores.
	s.describeStored(ctx)
	if n := conv.count(); n != 2 {
		t.Fatalf("backfill probed %d clips, want 2", n)
	}
	if _, err := db.ExecContext(ctx, `UPDATE prerolls SET video_generation='next' WHERE seq=?`, reconverted.seq); err != nil {
		t.Fatal(err)
	}
	if err := store.DrainOnlineWork(ctx, db); err != nil {
		t.Fatal(err)
	}
	clip := play(older)
	if clip.Info == nil || clip.Info.Video() == nil || clip.Info.Video().Codec != "h264" || clip.Info.Video().FrameRate != 23.976 || len(clip.Info.Streams) != 2 {
		t.Fatalf("backfilled description %+v", clip.Info)
	}
	if clip.Info.Keyframes != nil {
		t.Fatalf("the stored description kept the keyframe index")
	}
	if p, err := s.bySeq(ctx, reconverted.seq); err != nil || p.media != "" {
		t.Fatalf("a reconverted clip took the old probe: %q %v", p.media, err)
	}

	// Described clips are not probed again, by plays or by a later start.
	play(older)
	play(published)
	s.describeStored(ctx)
	if n := conv.count(); n != 3 {
		t.Fatalf("probes after the backfill: %d, want 3 (the reconverted clip only)", n)
	}
}
