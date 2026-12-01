package sessions

import (
	"io"
	"os"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// directPlayTextSubtitlesEnabled restores the conservative behaviour (a remux
// whenever a client asks for progressive text cues) with ETHER_DP_TEXT_SUBS=0.
var directPlayTextSubtitlesEnabled = sync.OnceValue(func() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ETHER_DP_TEXT_SUBS"))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
})

// directPlayTextSubtitles reports whether this session can keep direct play and
// still serve the text tracks the client declared.
//
// A direct play starts no playback pipeline, so there is no cue tee to read a
// window from, and serveProgressiveSubtitle would answer 503. serveSubtitle
// already answers such a request instead with the complete track
// (X-Ether-Subtitle-Complete: 1), extracted straight from the source's Matroska
// index: one small range read per subtitle line rather than a read of the whole
// release. When that path is available the remux buys nothing but latency.
//
// Deliberately narrow. Vela only, so no other frontend's subtitle contract
// changes. Sources the index reader can open only, because FFmpeg reading a
// whole remote release is slower than the viewer will wait. Plain text codecs
// only: authored ASS keeps its remux, since flattening it to WebVTT discards
// the styling and positioning that make it worth carrying.
func (b *Broker) directPlayTextSubtitles(req frontend.PlanRequest, ps *core.PlaySession, tracks []int) bool {
	if !directPlayTextSubtitlesEnabled() || req.Protocol != "vela" || b.deps.ExtractSubtitle == nil {
		return false
	}
	if _, ok := b.deps.Playback.(interface {
		SourceReader(string) (io.ReaderAt, int64, func(), bool)
	}); !ok {
		return false
	}
	for _, index := range tracks {
		stream, ok := subtitleStream(ps.Info, index)
		if !ok || stream.External || !transcode.IsTextSubtitle(stream.Codec) {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(stream.Codec)) {
		case "subrip", "srt", "webvtt", "mov_text", "text":
		default:
			return false
		}
	}
	return true
}
