package playback

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSubtitleSourceLeaseRequiresPlayingAndFencesRetirement(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "viewer")
	ctx := context.Background()
	revision := core.SourceRevision(ps)
	called := false
	if err := h.m.WithSourceResource(ctx, ps.ID, revision+"stale", func(context.Context, io.ReaderAt, int64) error {
		called = true
		return nil
	}); !errors.Is(err, core.ErrSourceChanged) || called {
		t.Fatal("stale resource lease admitted", err)
	}
	if err := h.m.WithSourceResource(ctx, ps.ID, revision, func(readCtx context.Context, src io.ReaderAt, size int64) error {
		if size <= 0 || src == nil || readCtx.Err() != nil {
			t.Fatal("invalid resource lease")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.m.LeaseSubtitleSource(ctx, ps.ID, revision); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatal("prepare acquired lease", err)
	}
	if err := h.m.SourcePlaybackProgress(ctx, ps.ID, revision, ps.UserID, ps.ClientID, ps.Key, time.Second, "playing"); err != nil {
		t.Fatal(err)
	}
	lease, err := h.m.LeaseSubtitleSource(ctx, ps.ID, revision)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	st := core.StreamInfo{Type: "subtitle", Codec: "srt", Language: "en", External: true, ExternalURL: "ether-subtitle:fixture"}
	attached, err := lease.Attach(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	again, err := lease.Attach(ctx, st)
	if err != nil || again.Index != attached.Index {
		t.Fatal("duplicate attachment", again, err)
	}
	live, ok := h.m.Session(ps.ID)
	if !ok {
		t.Fatal("session missing")
	}
	found := false
	for _, track := range live.Info.Streams {
		if track.ExternalURL == st.ExternalURL {
			found = true
		}
	}
	if !found {
		t.Fatal("track not in live session")
	}
	if r, _, done, ok := lease.Hold(); !ok || r == nil {
		t.Fatal("correction lease unavailable")
	} else {
		done()
		done()
	}

	if err := h.m.WithSourceSelection(ctx, ps.ID, revision+"stale", func(core.MediaInfo) error { t.Fatal("stale selection admitted"); return nil }); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatal(err)
	}
	if err := h.m.WithSourceSelection(ctx, ps.ID, revision, func(info core.MediaInfo) error {
		for _, st := range info.Streams {
			if st.Index == attached.Index && st.ExternalURL == attached.ExternalURL {
				return nil
			}
		}
		t.Fatal("selection fence omitted attached track")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.m.WithSourceResource(ctx, ps.ID, revision, func(readCtx context.Context, src io.ReaderAt, _ int64) error {
		h.m.Stop(ps.ID)
		if _, err := src.ReadAt(make([]byte, 1), 0); err == nil {
			t.Fatal("retired resource still readable")
		}
		return nil
	}); err == nil {
		t.Fatal("retired artifact published")
	}

	h.m.Stop(ps.ID)
	if err := h.m.WithSourceSelection(ctx, ps.ID, revision, func(core.MediaInfo) error { t.Fatal("stopped selection admitted"); return nil }); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatal(err)
	}

	if lease.Context.Err() == nil {
		t.Fatal("retirement did not cancel")
	}
	if _, err := lease.Attach(ctx, st); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatal("stale attach", err)
	}
	if _, _, _, ok := lease.Hold(); ok {
		t.Fatal("retired correction reader")
	}
	lease.Close()
}

type subtitleSearchRangeSource struct {
	core.MediaSource
	calls   int
	offsets []int64
}

func (*subtitleSearchRangeSource) Name() string { return "playing-file.mkv" }
func (*subtitleSearchRangeSource) Size() int64  { return 1024 * 1024 }
func (s *subtitleSearchRangeSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.calls++
	s.offsets = append(s.offsets, off)
	return len(p), nil
}

func TestSubtitleSearchRangesRespectCancellation(t *testing.T) {
	src := &subtitleSearchRangeSource{}
	life, retire := context.WithCancel(context.Background())
	defer retire()
	lease := &SubtitleSource{Context: life, generation: &generation{src: src}}
	name, size := lease.SearchFile()
	if name != "playing-file.mkv" || size != 1024*1024 {
		t.Fatal(name, size)
	}
	ctx, cancel := context.WithCancel(context.Background())
	for _, off := range []int64{0, size - 65536} {
		if n, err := lease.ReadSearchAt(ctx, make([]byte, 65536), off); err != nil || n != 65536 {
			t.Fatal(n, err)
		}
	}
	if src.calls != 2 || src.offsets[0] != 0 || src.offsets[1] != size-65536 {
		t.Fatal(src.offsets)
	}
	cancel()
	if _, err := lease.ReadSearchAt(ctx, make([]byte, 1), 0); !errors.Is(err, context.Canceled) || src.calls != 2 {
		t.Fatal(err, src.calls)
	}
	retire()
	if _, err := lease.ReadSearchAt(context.Background(), make([]byte, 1), 0); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatal(err)
	}
	// A plain ReaderAt has no cancellation/no-read-ahead contract: fail closed.
	lease = &SubtitleSource{Context: context.Background(), generation: &generation{src: &fakeSource{}}}
	if _, err := lease.ReadSearchAt(context.Background(), make([]byte, 1), 0); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatal(err)
	}
}

func TestSourceSelectionAndActivityDoNotBlockDuringFailover(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "viewer")
	revision := core.SourceRevision(ps)
	s := h.m.lookup(ps.ID)
	if s == nil {
		t.Fatal("session missing")
	}

	// Simulate failoverWith holding failSem across slow candidate opens.
	if err := lock(t.Context(), s.failSem); err != nil {
		t.Fatal(err)
	}
	s.failingOver.Store(true)

	called := false
	if err := h.m.WithSourceSelection(t.Context(), ps.ID, revision, func(core.MediaInfo) error {
		called = true
		return nil
	}); !errors.Is(err, core.ErrSourceChanged) || called {
		t.Fatalf("WithSourceSelection during failover = %v (called=%v), want ErrSourceChanged", err, called)
	}
	if err := h.m.SourcePlaybackProgress(t.Context(), ps.ID, revision, ps.UserID, ps.ClientID, ps.Key, 5*time.Second, "playing"); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatalf("SourcePlaybackProgress during failover = %v, want ErrSourceChanged", err)
	}

	s.failingOver.Store(false)
	unlock(s.failSem)

	if err := h.m.WithSourceSelection(t.Context(), ps.ID, revision, func(core.MediaInfo) error {
		called = true
		return nil
	}); err != nil || !called {
		t.Fatalf("WithSourceSelection after failover = %v (called=%v), want nil", err, called)
	}
	if err := h.m.SourcePlaybackProgress(t.Context(), ps.ID, revision, ps.UserID, ps.ClientID, ps.Key, 5*time.Second, "playing"); err != nil {
		t.Fatalf("SourcePlaybackProgress after failover = %v, want nil", err)
	}
}

// A viewer who pauses to pick a subtitle still gets it on the open source;
// automatic work keeps to a source that is playing.
func TestManualSubtitleLeaseAcceptsPausedPlayback(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"})
	ps := h.prepare(owner, movieKey, "viewer")
	ctx := context.Background()
	revision := core.SourceRevision(ps)
	if _, err := h.m.LeaseManualSubtitleSource(ctx, ps.ID, revision); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatal("a prepared source took a manual lease", err)
	}
	if err := h.m.SourcePlaybackProgress(ctx, ps.ID, revision, ps.UserID, ps.ClientID, ps.Key, time.Second, "paused"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.LeaseSubtitleSource(ctx, ps.ID, revision); !errors.Is(err, core.ErrSourceChanged) {
		t.Fatal("paused playback took an automatic lease", err)
	}
	lease, err := h.m.LeaseManualSubtitleSource(ctx, ps.ID, revision)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	attached, err := lease.Attach(ctx, core.StreamInfo{Type: "subtitle", Codec: "srt", Language: "en", External: true, ExternalURL: "ether-subtitle:paused"})
	if err != nil {
		t.Fatal(err)
	}
	live, ok := h.m.Session(ps.ID)
	if !ok {
		t.Fatal("session missing")
	}
	for _, track := range live.Info.Streams {
		if track.ExternalURL == "ether-subtitle:paused" && track.Index == attached.Index {
			return
		}
	}
	t.Fatal("the paused source does not list the subtitle", live.Info.Streams)
}
