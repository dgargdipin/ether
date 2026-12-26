package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type awaitedProbeEngine struct {
	*fakeEngine
	awaited []bool
}

func (e *awaitedProbeEngine) OpenForProbe(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	e.awaited = append(e.awaited, core.IsAwaitedProbe(ctx))
	return e.Open(ctx, id, nzb)
}

// A press in Plex waits for these headers, so they are not background work.
func TestPlexTapHeadersAreAwaited(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 136*time.Minute)}, nil)
	engine := &awaitedProbeEngine{fakeEngine: h.engine}
	h.m.deps.Engine = engine
	_, release := h.m.readPlexTapHeaders(t.Context(), tapHeaderPayload{core.Release{ID: "r1"}, []byte("nzb-r1")})
	if release != nil {
		release()
	}
	if len(engine.awaited) != 1 || !engine.awaited[0] {
		t.Fatalf("probe opens awaited = %v, want one that is", engine.awaited)
	}
}
