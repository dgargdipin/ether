package stream

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Headers a viewer waits for after a press are read ahead of background
// work; every other probe stays behind it.
func TestAwaitedProbeReadsAheadOfBackgroundWork(t *testing.T) {
	for _, awaited := range []bool{true, false} {
		const part = 16 << 10
		f := newFakeFetcher()
		doc := post(t, f, part, postFile{name: "movie.mkv", data: mkvBytes(9, 40*part)})
		e := newTestEngine(t, f, nil, Options{})
		ctx := t.Context()
		if awaited {
			ctx = core.WithAwaitedProbe(ctx)
		}
		src, err := e.OpenForProbe(ctx, "rel", doc)
		if err != nil {
			t.Fatal(err)
		}
		opened := f.prio(core.PriorityPrefetch)
		if _, err := src.ReadAt(make([]byte, part), 20*part); err != nil {
			t.Fatal(err)
		}
		_ = src.Close()
		if background := f.prio(core.PriorityPrefetch); awaited && background != 0 || !awaited && (opened == 0 || background == opened) {
			t.Fatalf("awaited=%v: %d articles in the background lane (%d while opening)", awaited, background, opened)
		}
	}
}
