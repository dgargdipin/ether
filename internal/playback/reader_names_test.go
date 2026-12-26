package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type namedReads struct {
	*fakeSource
	names []string
}

func (s *namedReads) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	s.names = append(s.names, core.SourceReadOrigin(ctx).Component)
	return s.fakeSource.ReadAt(p, off)
}

// A provider's log says who reads for a title page, and nobody reads without
// a name.
func TestVersionHeaderReadsAreNamed(t *testing.T) {
	h := newHarness(t, nil, nil)
	src := &namedReads{fakeSource: &fakeSource{rel: mkv("r1", 2<<30, 136*time.Minute)}}
	h.m.deps.OpenCachedDebrid = func(context.Context, core.Release) (core.MediaSource, error) { return src, nil }
	h.m.readVersionHeader(t.Context(), core.Release{ID: "r1", Protocol: core.ProtocolTorrent}, 1<<20, nil)
	if len(src.names) == 0 {
		t.Fatal("nothing was read")
	}
	for _, name := range src.names {
		if name != "playback.version_header" {
			t.Fatalf("reads named %q", src.names)
		}
	}
}
