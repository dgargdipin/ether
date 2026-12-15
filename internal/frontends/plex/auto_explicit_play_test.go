package plex

import (
	"context"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// explicitPlayPlayback records whether each Auto preparation is a viewer's
// explicit Play (core.ExplicitPlay), the mark the debrid cache-hint ask needs.
type explicitPlayPlayback struct {
	frontend.Playback
	mu    sync.Mutex
	marks []bool
}

func (p *explicitPlayPlayback) Prepare(ctx context.Context, u *core.User, k core.RatingKey, caps core.ClientCaps) (*core.PlaySession, error) {
	p.mu.Lock()
	p.marks = append(p.marks, core.ExplicitPlay(ctx))
	p.mu.Unlock()
	return p.Playback.Prepare(ctx, u, k, caps)
}

func (p *explicitPlayPlayback) seen() []bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]bool(nil), p.marks...)
}

// Plex Auto's stream start is a viewer's Play, as a picked version's is:
// its source preparation carries core.ExplicitPlay, so a debrid lead not
// known cached gets the cache-hint ask Vela and Silo already get.
func TestPlexAutoPlayIsExplicitPlay(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	capture := &explicitPlayPlayback{Playback: f.playback}
	f.srv.setPlayback(capture)
	rec := f.get(t, "/video/:/transcode/universal/decision?path=/library/metadata/"+fightClub.Key.String()+"&directPlay=0&directStream=1&session=auto-explicit&protocol=hls")
	if rec.Code != 200 {
		t.Fatalf("decision %d: %s", rec.Code, rec.Body.String())
	}
	got := capture.seen()
	if len(got) == 0 {
		t.Fatal("Auto Play never prepared a source")
	}
	for i, marked := range got {
		if !marked {
			t.Fatalf("Auto preparation %d not marked as an explicit Play: %v", i, got)
		}
	}
}
