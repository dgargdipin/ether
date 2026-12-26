package subtitles

import (
	"io"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPreparedSubtitleStaysReadableDuringALongPlay(t *testing.T) {
	f := newOSFake(t)
	s := newSvc(t, f, config.OpenSubtitles{}, t.TempDir())
	clock := time.Now()
	s.now = func() time.Time { return clock }
	budget := NewAutomaticBudget(store.OpenTest(t))
	var work lifecycle.Group
	t.Cleanup(work.Close)
	p := automaticFixture()
	src := PreparedTrackSource{ReleaseID: "copy", Revision: "a", Size: 100}
	tracks := s.PrepareTracks(t.Context(), work.Start, budget, p, src, time.Now().Add(3*time.Second))
	if len(tracks) != 1 {
		t.Fatalf("tracks=%v", tracks)
	}
	wire := core.PreparedSubtitleWireKey(tracks[0].ExternalURL)
	open := func(playID string) (int, error) {
		r, _, err := s.OpenPreparedTrack(t.Context(), work.Start, budget, p.Viewer, p.Title.Key, playID, src, wire, "srt")
		if err != nil {
			return 0, err
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		return len(b), err
	}
	n, err := open("play")
	if err != nil || n == 0 {
		t.Fatalf("first read: %d bytes, %v", n, err)
	}
	clock = clock.Add(61 * time.Minute)
	n, err = open("play")
	if err != nil || n == 0 {
		t.Errorf("the same play lost its cached subtitle after an hour: %d bytes, %v", n, err)
	}
}
