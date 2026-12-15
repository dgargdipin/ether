package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func rangeSearch(episode int) core.SearchRequest {
	return core.SearchRequest{Type: core.TypeEpisode, Season: 1, Episode: episode}
}

// A Usenet range pack gets a per-episode target and release ID so playback
// narrows its NZB to the requested episode instead of the biggest file.
func TestWithTargetUsenetRangePackTargetsEachEpisode(t *testing.T) {
	name := "Hunter.x.Hunter.2011.S01E59-E70.1080p.BluRay.Opus.2.0.x264-CUMiSYUM"
	pack := core.Release{ID: "pack", Name: name, Protocol: core.ProtocolUsenet, Info: releaseparse.Parse(name)}
	if len(pack.Info.Episodes) < 2 || pack.Info.FullSeason {
		t.Fatalf("fixture is not a range pack: %+v", pack.Info)
	}
	e60, e61 := withTarget(pack, rangeSearch(60)), withTarget(pack, rangeSearch(61))
	if e60.Target == nil || e60.Target.Season != 1 || e60.Target.Episode != 60 || e60.Target.PackID != "pack" {
		t.Fatalf("E60 target = %+v", e60.Target)
	}
	if e60.ID == "pack" || e60.ID == e61.ID || e61.Target == nil || e61.Target.Episode != 61 {
		t.Fatalf("release IDs: E60 %q E61 %q", e60.ID, e61.ID)
	}
}

func TestWithTargetRangePackScopeUnchangedElsewhere(t *testing.T) {
	name := "Show.S01E01-E02.1080p.WEB-DL.x264-GRP"
	torrent := core.Release{ID: "t", Name: name, Protocol: core.ProtocolTorrent, Info: releaseparse.Parse(name)}
	if got := withTarget(torrent, rangeSearch(1)); got.ID != "t" || got.Target == nil || got.Target.PackID != "" {
		t.Fatalf("torrent range pack changed: id %q target %+v", got.ID, got.Target)
	}
	single := core.Release{ID: "s", Name: "Show.S01E01.1080p.WEB-DL.x264-GRP", Protocol: core.ProtocolUsenet, Info: releaseparse.Parse("Show.S01E01.1080p.WEB-DL.x264-GRP")}
	if got := withTarget(single, rangeSearch(1)); got.ID != "s" || got.Target != nil {
		t.Fatalf("single-episode Usenet release was targeted: id %q target %+v", got.ID, got.Target)
	}
}

func TestPinPlaybackTargetTargetsUntargetedUsenetRangePack(t *testing.T) {
	name := "Hunter.x.Hunter.2011.S01E59-E70.1080p.BluRay.Opus.2.0.x264-CUMiSYUM"
	pin := core.Release{ID: "pin-pack", Name: name, Protocol: core.ProtocolUsenet, Info: releaseparse.Parse(name)}
	got := pinPlaybackTarget(pin, rangeSearch(60))
	if got.ID != "pin-pack" {
		t.Fatalf("pin ID changed: got %q, want %q", got.ID, "pin-pack")
	}
	if got.Target == nil || got.Target.Season != 1 || got.Target.Episode != 60 || got.Target.PackID != "pin-pack" {
		t.Fatalf("pin target = %+v", got.Target)
	}
}
