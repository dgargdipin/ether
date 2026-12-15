package adapters

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
)

type namedByteSource struct {
	kindstream.ByteSource
	name, mime string
	size       int64
}

func (n namedByteSource) Name() string { return n.name }
func (n namedByteSource) MIME() string { return n.mime }
func (n namedByteSource) Size() int64  { return n.size }

func TestPluginAudioStreamOnlyWrapsBoundedAudio(t *testing.T) {
	for _, tc := range []struct {
		name string
		bs   namedByteSource
		rel  core.Release
		mime string
		want bool
	}{
		{"flac by extension", namedByteSource{name: "a/b.FLAC", size: 24 << 20}, core.Release{}, "", true},
		{"audio mime", namedByteSource{name: "x", mime: "audio/mpeg", size: 1 << 20}, core.Release{}, "", true},
		{"music category", namedByteSource{name: "x", size: 1 << 20}, core.Release{Category: 3040}, "", true},
		{"video file", namedByteSource{name: "movie.mkv", mime: "video/x-matroska", size: 8 << 30}, core.Release{Category: 2000}, "", false},
		{"music video in 3020", namedByteSource{name: "clip.mp4", mime: "video/mp4", size: 80 << 20}, core.Release{Category: 3020}, "", false},
		{"small video", namedByteSource{name: "clip.mkv", size: 50 << 20}, core.Release{Category: 5000}, "", false},
		{"huge audio", namedByteSource{name: "a.flac", size: 3 << 30}, core.Release{}, "", false},
	} {
		if got := pluginAudioStream(tc.bs, tc.rel, tc.mime); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}
