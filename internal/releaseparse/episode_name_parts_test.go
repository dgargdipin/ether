package releaseparse

import "testing"

func TestEpisodeNameParts(t *testing.T) {
	style := func(name, wantSubtitle string) string {
		t.Helper()
		got, subtitle, ok := EpisodeNameParts(name)
		if !ok || subtitle != wantSubtitle {
			t.Fatalf("%s: subtitle %q ok %v, want %q", name, subtitle, ok, wantSubtitle)
		}
		return got
	}
	plain := style("Night.Harbor.2024.S02E13.German.ML.ANiME.1080p.CR.WEB.H264-NEST", "")
	if other := style("Night.Harbor.2024.S02E14.German.ML.ANiME.1080p.CR.WEB.H264-NEST", ""); other != plain {
		t.Fatalf("episodes published alike differ: %q %q", plain, other)
	}
	if other := style("Night.Harbor.2024.S02E14.German.ML.ANiME.720p.CR.WEB.H264-NEST", ""); other == plain {
		t.Fatal("another resolution shares the style")
	}
	titled := style("Show.S02E13.On.to.the.Next.Target.1080p.WEB-DL.H.264-GRP", "On to the Next Target")
	if other := style("Show.S02E14.Another.One.1080p.WEB-DL.H.264-GRP", "Another One"); other != titled {
		t.Fatalf("subtitle is part of the style: %q %q", titled, other)
	}
	tagged := style("Show.S02E01.1080p.WEB-GRP.[4BDDE7F4]", "")
	if other := style("Show.S02E02.1080p.WEB-GRP.[0A1B2C3D]", ""); other != tagged {
		t.Fatalf("checksum is part of the style: %q %q", tagged, other)
	}
	if _, _, ok := EpisodeNameParts("Show - 13 [1080p]"); ok {
		t.Fatal("name without a season marker has parts")
	}
}

func TestEpisodeSubtitleBoundaries(t *testing.T) {
	for _, tag := range []string{"ALL4", "iP", "ITVX", "MY5", "NORDIC", "DSNP", "AMZN", "ATVP", "NF", "HMAX", "MAX", "PCOK", "HULU", "STAN", "CRAV"} {
		name := "Chad.Powers.S02E01." + tag + ".1080p.WEB"
		if !EpisodeTitleMatches(name, "Seventh Quarter") || EpisodeTitleEvidence(name, tag) {
			t.Errorf("source tag %q was treated as a subtitle", tag)
		}
	}
	for _, tc := range []struct {
		name, title     string
		match, evidence bool
	}{
		{"Chad.Powers.S02E03.0.21.1080p.WEB", "Ninth Quarter", true, false},
		{"Chad.Powers.S02E01.Chad.Powers.Seventh.Quarter.1080p.WEB-playWEB", "Seventh Quarter", true, true},
		{"Show.S01E02.Café.and.Friend.1080p.WEB", "CAFE & FRIEND!", true, true},
		{"Show.S01E02.The.Longest.Journy.1080p.WEB", "The Longest Journey", true, true},
		{"Show.S01E02.The.Longest.Journey.Part.2.1080p.WEB", "The Longest Journey, Part 1", false, false},
	} {
		if got := EpisodeTitleMatches(tc.name, tc.title); got != tc.match {
			t.Errorf("%s match = %v, want %v", tc.name, got, tc.match)
		}
		if got := EpisodeTitleEvidence(tc.name, tc.title); got != tc.evidence {
			t.Errorf("%s evidence = %v, want %v", tc.name, got, tc.evidence)
		}
	}
}
