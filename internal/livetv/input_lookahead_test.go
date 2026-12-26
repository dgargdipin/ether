package livetv

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// A 4K picture is 12.4 MB: a programme keeps one second of them ahead, whatever
// memory the server has. Smaller pictures keep three seconds.
func TestInputLookaheadByPictureSize(t *testing.T) {
	for _, tc := range []struct{ height, programme, graphics int }{{2160, 24, 4}, {1080, 90, 8}, {720, 90, 8}} {
		f := transcode.RawFormat{Width: tc.height * 16 / 9, Height: tc.height, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "nv12"}
		share := transcode.NewRawShare(f)
		for programme, want := range map[bool]int{true: tc.programme, false: tc.graphics} {
			i := newSharedBroadcastInput(t.Context(), broadcastPlan{programme: programme}, &broadcastFakeDecoder{format: f, closed: make(chan struct{})}, nil, f, share)
			// A small test machine may give graphics less, never more.
			if got := cap(i.frames); got > want || programme && got != want {
				t.Errorf("%dp, programme %v: %d pictures, want %d", tc.height, programme, got, want)
			}
			i.close()
		}
		share.Close()
	}
}
