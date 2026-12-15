package plex

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPlexFilePathsDistinguishConfiguredVersions(t *testing.T) {
	f, _ := newVariantPlaybackFixture(t)
	known := core.ReleaseInfo{Height: 1080, Source: core.SourceBluRay, VideoCodec: "h264", Container: "mkv"}
	other := core.ReleaseInfo{Height: 2160, Source: core.SourceWEBDL, VideoCodec: "hevc", DolbyVision: true, Edition: "Extended", Container: "mp4"}
	versions := []core.ReleaseVariant{
		{ID: "auto", Auto: true, Release: core.Release{ID: "auto", Info: known}, Info: core.MediaInfo{Container: "mkv", Estimated: true}},
		{ID: "same-picture", Release: core.Release{ID: "same-picture", Info: known}, Info: core.MediaInfo{Container: "mkv", Estimated: true}},
		{ID: "other-picture", Release: core.Release{ID: "other-picture", Info: other, Name: "private.release.name", Indexer: "private-indexer"}, Info: core.MediaInfo{Container: "mp4", Estimated: true}},
	}
	f.srv.setVariants(&configuredFakeVariants{fakeVariantResolver: f.resolver, plan: versions})
	path := "/library/metadata/" + fightClub.Key.String()
	rec := f.get(t, path, "X-Plex-Product", "Plex Web", "Accept", "application/json")
	media := configuredResponseMedia(t, rec, fightClub.Key)
	const folder = "/Movies/Fjord Harbor (1999)/Fjord Harbor (1999) - "
	want := []string{
		folder + "1080p Blu-ray H.264.mkv",
		folder + "1080p Blu-ray H.264 (2).mkv",
		folder + "2160p WEB-DL HEVC DV Extended.mp4",
	}
	if len(media) != len(want) {
		t.Fatalf("got %d versions, want %d: %s", len(media), len(want), rec.Body)
	}
	for n, m := range media {
		if len(m.Part) != 1 || m.Part[0].File != want[n] {
			t.Errorf("version %d parts = %+v, want file %q", n, m.Part, want[n])
		}
		if len(m.Part) == 1 && !strings.HasPrefix(m.Part[0].Key, "/library/parts/") {
			t.Errorf("version %d playback URL changed: %q", n, m.Part[0].Key)
		}
	}
}
