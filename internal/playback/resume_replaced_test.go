package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A session that moves to a source without an NZB (an add-on stream) must
// not leave the earlier release remembered: Vela restarts a stalled session
// with a new request, and that request reopened the old release.
func TestStreamSourceForgetsReplacedResumeRelease(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 100_000, time.Minute)}, []string{"A"})
	ctx := context.Background()

	ps := h.prepare(owner, movieKey, "first")
	h.m.Stop(ps.ID)
	h.m.waitResumeSaves()
	if rec, err := h.m.resume.get(ctx, owner.ID, movieKey); err != nil || rec == nil || rec.releaseID != "A" {
		t.Fatalf("stored record %+v (err %v), want A", rec, err)
	}

	ps = h.prepare(owner, movieKey, "second")
	s := h.m.lookup(ps.ID)
	if s == nil {
		t.Fatal("session not found")
	}

	// The same release without its NZB (a local copy) keeps the record.
	h.m.saveResume(ctx, s, &generation{res: &core.Resolution{Title: movieKey, Release: core.Release{ID: "A"}}})
	h.m.waitResumeSaves()
	if rec, err := h.m.resume.get(ctx, owner.ID, movieKey); err != nil || rec == nil || rec.releaseID != "A" {
		t.Fatalf("record after same release %+v (err %v), want A kept", rec, err)
	}
	if live := h.m.resume.livePoint(owner.ID, movieKey); live == nil || live.Release.ID != "A" {
		t.Fatalf("live point after same release %+v, want A kept", live)
	}

	stream := core.Release{ID: "addon", Protocol: core.ProtocolHTTP, StreamURL: "https://example.invalid/stream.mkv", StreamOnDemand: true}
	h.m.saveResume(ctx, s, &generation{res: &core.Resolution{Title: movieKey, Release: stream}})
	h.m.waitResumeSaves()
	if live := h.m.resume.livePoint(owner.ID, movieKey); live != nil {
		t.Fatalf("live point %s kept after the stream took over", live.Release.ID)
	}
	if rec, err := h.m.resume.get(ctx, owner.ID, movieKey); err != nil || rec != nil {
		t.Fatalf("stored record %+v (err %v) kept after the stream took over", rec, err)
	}
	h.m.Stop(ps.ID)
}
