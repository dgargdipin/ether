package plex

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestLiveProgrammeArtworkUsesLocalRoute(t *testing.T) {
	var s *Server
	p := frontend.LiveTVProgramme{ID: "channel-1700000000000"}
	for _, tc := range []struct {
		path, kind, want string
		key              frontend.RatingKey
	}{
		{"https://dtil.tmsimg.com/poster.jpg", frontend.ImageStill, liveProgrammeArtPrefix + p.ID + "/still", 0},
		{"https://dtil.tmsimg.com/backdrop.jpg", frontend.ImageBackdrop, liveProgrammeArtPrefix + p.ID + "/backdrop", 1},
		{"/abc123.jpg", frontend.ImageStill, "/library/metadata/1/thumb/1", 1},
		{"/abc123.jpg", frontend.ImageBackdrop, "/library/metadata/1/art/1", 1},
		{"/abc123.jpg", frontend.ImageStill, liveProgrammeArtPrefix + p.ID + "/still", 0},
		{"", frontend.ImageStill, "", 1},
	} {
		if got := s.liveProgrammeArtwork(p, tc.key, tc.kind, tc.path); got != tc.want {
			t.Errorf("artwork for %q (%s) = %q, want %q", tc.path, tc.kind, got, tc.want)
		}
	}
}

// TestLiveProgrammeMetadataGrandparentUsesShowKey covers the review fix: for
// an airing episode, GrandparentThumb/GrandparentArt must resolve against the
// show's own catalog key, not the episode's - the episode key's /thumb route
// serves the episode's still, not the show's poster.
func TestLiveProgrammeMetadataGrandparentUsesShowKey(t *testing.T) {
	var s *Server
	episodeKey := frontend.RatingKey(2)
	showKey := frontend.RatingKey(1)
	p := frontend.LiveTVProgramme{
		ID: "p1",
		Item: frontend.LiveTVItem{
			Key:     episodeKey,
			ShowKey: showKey,
			GUID:    "plex://episode/abc",
			Thumb:   "/episode-still.jpg",
			Art:     "/show-backdrop.jpg",
		},
	}
	md := s.liveProgrammeMetadata(frontend.LiveTVChannel{}, p, false, "")
	if !strings.HasPrefix(md.GrandparentThumb, "/library/metadata/"+showKey.String()+"/thumb/") {
		t.Fatalf("GrandparentThumb did not use the show's key: %q", md.GrandparentThumb)
	}
	if !strings.HasPrefix(md.GrandparentArt, "/library/metadata/"+showKey.String()+"/art/") {
		t.Fatalf("GrandparentArt did not use the show's key: %q", md.GrandparentArt)
	}
	if !strings.HasPrefix(md.Art, "/library/metadata/"+episodeKey.String()+"/art/") {
		t.Fatalf("episode-level Art unexpectedly used the show's key: %q", md.Art)
	}
}

// TestLiveProgrammeMetadataGrandparentFallsBackToEpisodeKey covers the case
// where the guide never resolved a show key (e.g. a standalone airing): the
// grandparent fields should fall back to the episode's own key rather than
// going unresolved.
func TestLiveProgrammeMetadataGrandparentFallsBackToEpisodeKey(t *testing.T) {
	var s *Server
	episodeKey := frontend.RatingKey(3)
	p := frontend.LiveTVProgramme{
		ID: "p2",
		Item: frontend.LiveTVItem{
			Key:   episodeKey,
			GUID:  "plex://episode/def",
			Thumb: "/episode-still.jpg",
		},
	}
	md := s.liveProgrammeMetadata(frontend.LiveTVChannel{}, p, false, "")
	if !strings.HasPrefix(md.GrandparentThumb, "/library/metadata/"+episodeKey.String()+"/thumb/") {
		t.Fatalf("GrandparentThumb did not fall back to the episode key: %q", md.GrandparentThumb)
	}
}
