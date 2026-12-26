package pluginitems

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestProjectExtractsMusicBrainzCoverIDs(t *testing.T) {
	decl := plugins.MediaKindMeta{
		Key:   "music",
		Label: "Music",
		Media: string(core.MediaClassMusic),
		Levels: []plugins.KindLevel{
			{Key: "artist", Label: "Artist", Container: true, Role: string(core.MediaRoleArtist)},
			{Key: "album", Label: "Album", Container: true, Role: string(core.MediaRoleAlbum)},
			{Key: "track", Label: "Track", Playable: true, Role: string(core.MediaRoleTrack)},
		},
	}

	const rgUpper = "11111111-2222-3333-4444-55555555555A"
	const rgLower = "11111111-2222-3333-4444-55555555555a"
	const relLower = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	fromFields := Project(core.KindItem{
		Level: "album",
		Title: "Field Album",
		Fields: map[string]json.RawMessage{
			"releaseGroupMbid": json.RawMessage(`"` + rgUpper + `"`),
			"releaseMbid":      json.RawMessage(`"` + relLower + `"`),
		},
	}, decl, core.Presentations{})
	if fromFields.ReleaseGroupMBID != rgLower || fromFields.ReleaseMBID != relLower {
		t.Fatalf("fields projection = (%q, %q), want (%q, %q)", fromFields.ReleaseGroupMBID, fromFields.ReleaseMBID, rgLower, relLower)
	}
	wantURLs := []string{
		"https://coverartarchive.org/release/" + relLower + "/front-500",
		"https://coverartarchive.org/release-group/" + rgLower + "/front-500",
	}
	if got := fromFields.CoverArtArchiveURLs(); !slices.Equal(got, wantURLs) {
		t.Fatalf("CoverArtArchiveURLs = %v, want %v", got, wantURLs)
	}

	fromHints := Project(core.KindItem{
		Level: "album",
		Title: "Hint Album",
		Hints: json.RawMessage(`{"release_group_mbid":"` + rgUpper + `","release_mbid":"not-a-uuid"}`),
	}, decl, core.Presentations{})
	if fromHints.ReleaseGroupMBID != rgLower || fromHints.ReleaseMBID != "" {
		t.Fatalf("hints projection = (%q, %q), want (%q, \"\")", fromHints.ReleaseGroupMBID, fromHints.ReleaseMBID, rgLower)
	}

	invalid := Project(core.KindItem{
		Level: "album",
		Title: "Invalid MBID Album",
		Fields: map[string]json.RawMessage{
			"releaseGroupMbid": json.RawMessage(`"../escape"`),
			"releaseMbid":      json.RawMessage(`"11111111-2222-3333-4444-55555555555g"`),
		},
	}, decl, core.Presentations{})
	if invalid.ReleaseGroupMBID != "" || invalid.ReleaseMBID != "" || len(invalid.CoverArtArchiveURLs()) != 0 {
		t.Fatalf("expected invalid MBIDs to be ignored, got (%q, %q, %v)", invalid.ReleaseGroupMBID, invalid.ReleaseMBID, invalid.CoverArtArchiveURLs())
	}
}

func TestProjectAcceptsLegacyMusicCoverArtRoles(t *testing.T) {
	decl := plugins.MediaKindMeta{
		Key:   "music",
		Label: "Music",
		Media: string(core.MediaClassMusic),
		Levels: []plugins.KindLevel{
			{Key: "album", Label: "Album", Container: true, Role: string(core.MediaRoleAlbum)},
		},
	}
	for _, role := range []string{"cover", "front", "square", "COVER"} {
		const coverURL = "https://covers.example.test/album.jpg"
		got := Project(core.KindItem{
			Level: "album",
			Title: "Legacy Cover Album",
			Art:   []core.KindArtRef{{Role: role, URL: coverURL}},
		}, decl, core.Presentations{})
		if got.PosterPath != coverURL {
			t.Fatalf("role %q: PosterPath = %q, want %q", role, got.PosterPath, coverURL)
		}
	}
}
