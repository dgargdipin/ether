package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type originSrc struct{ fakeOriginless }

func (originSrc) Origin() string { return "TorBox" }

type blankOriginSrc struct{ fakeOriginless }

func (blankOriginSrc) Origin() string { return "" }

type fakeOriginless struct{ core.MediaSource }

func TestSourceOrigin(t *testing.T) {
	cases := []struct {
		src     core.MediaSource
		release core.Release
		want    string
	}{
		{originSrc{}, core.Release{Protocol: core.ProtocolTorrent}, "TorBox"},
		{fakeOriginless{}, core.Release{Protocol: core.ProtocolUsenet, NZBRef: "release"}, "Usenet"},
		{fakeOriginless{}, core.Release{Protocol: core.ProtocolTorrent}, "Debrid"},
		{fakeOriginless{}, core.Release{Protocol: core.ProtocolHTTP}, "HTTP"},
		{blankOriginSrc{}, core.Release{Protocol: core.ProtocolUsenet, NZBRef: "release"}, "Usenet"},
		{fakeOriginless{}, core.Release{}, ""},
		{blankOriginSrc{}, core.Release{Protocol: "direct", Indexer: "soulseek"}, "soulseek"},
	}
	for _, c := range cases {
		if got := sourceOrigin(c.src, c.release); got != c.want {
			t.Errorf("sourceOrigin(%T, %q) = %q, want %q", c.src, c.release.Protocol, got, c.want)
		}
	}
}

type tallySrc struct{ fakeOriginless }

func (tallySrc) Origin() string { return "Usenet" }

func (tallySrc) SessionSourceBytes(playID string) (fetched, cached int64) {
	if playID == "behind" {
		return 100, 800
	}
	return 0, 0
}

// The snapshot reports, for this session only, how much of what its source
// served came from the cache instead of the origin.
func TestSnapshotReportsSessionCacheShare(t *testing.T) {
	g := &generation{src: tallySrc{}, res: &core.Resolution{Release: core.Release{ID: "release", Protocol: core.ProtocolUsenet}}}
	s := &session{id: "behind", cur: g}
	g.sess = s
	ps := s.snapshot(time.Now())
	if ps.Origin != "Usenet" || ps.SourceServedBytes != 900 || ps.SourceCachedBytes != 800 {
		t.Fatalf("origin %q, served %d, cached %d; want Usenet, 900, 800", ps.Origin, ps.SourceServedBytes, ps.SourceCachedBytes)
	}
}
