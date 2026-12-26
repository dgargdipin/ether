package playback

import (
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// In a cluster the playback_resume row is shared, but the NZB it names is
// kept in the data directory of the node that saved it. Another node finds
// the row without the file. That is no stored point on this node, not an
// error: resume warming failed on every timeline update and logged
// "prefetch job failed ... no such file or directory" for each one.
func TestResumePointWithNZBOnAnotherNodeIsNone(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("fresh", 10000, time.Minute)}, []string{"fresh"})
	ctx := t.Context()
	caps := defaultCaps("client")
	saved := &core.Resolution{Release: core.Release{ID: "saved"}, NZB: []byte("nzb-saved")}
	if err := h.m.Remember(ctx, owner, movieKey, caps, saved); err != nil {
		t.Fatal(err)
	}
	if p, err := h.m.ResumePoint(ctx, owner.ID, movieKey); err != nil || p == nil {
		t.Fatalf("saving node lost its own point: %+v %v", p, err)
	}

	// Become the other node: the row stays, this process's copies and the
	// file do not.
	rs := h.m.resume
	rs.freshMu.Lock()
	clear(rs.fresh)
	clear(rs.live)
	rs.freshMu.Unlock()
	rs.nzbMu.Lock()
	clear(rs.nzbCache)
	rs.nzbMu.Unlock()
	if err := os.Remove(rs.nzbPath(nzbHash(saved.NZB))); err != nil {
		t.Fatal(err)
	}

	if p, err := h.m.ResumePoint(ctx, owner.ID, movieKey); err != nil || p != nil {
		t.Fatalf("other node: got %+v %v, want no point and no error", p, err)
	}
	ps := h.prepare(owner, movieKey, "client")
	if ps.Resolution.Release.ID != "fresh" {
		t.Fatalf("other node played %q, want a fresh resolution", ps.Resolution.Release.ID)
	}
}
