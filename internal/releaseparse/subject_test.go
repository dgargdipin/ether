package releaseparse

import (
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestParseMultipartSubjectFilename(t *testing.T) {
	const rebel = "Rebel Moon – Part Two Directors Cut (2024) 1080p 10bit WEBRip HEVC x265 [Hindi NF DDP ATMOS 5.1 448kbps + English AAC 5.1] ESub ~ PSA.mkv"
	for _, tc := range []struct {
		name, file, original string
	}{
		{"quoted movie", rebel, rebel},
		{"Windows-1252 dash", strings.Replace(rebel, "–", "â€“", 1), rebel},
		{"repeated Latin-1 dash", strings.Replace(rebel, "–", "Ã\u0083Â¢Ã\u0082Â\u0080Ã\u0082Â\u0094", 1), rebel},
		{"movie part number", "Dune – Part 2 (2024) 1080p WEB-DL x264.mkv", "Dune – Part 2 (2024) 1080p WEB-DL x264.mkv"},
		{"episode part number", "Show.S05.Part.2.S05E09.1080p.WEB-DL.mkv", "Show.S05.Part.2.S05E09.1080p.WEB-DL.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subject := `[1/3] - "` + tc.file + `" yEnc (1/1000)`
			if got, want := Parse(subject), Parse(tc.original); !reflect.DeepEqual(got, want) {
				t.Fatalf("parsed subject as %+v, want %+v", got, want)
			}
		})
	}
	if info := Parse(`[1/3] - "` + rebel + `"`); info.Year != 2024 || info.Container != "mkv" ||
		!strings.HasPrefix(info.Title, "Rebel Moon - Part Two") || TitleMatches(info, "Dune: Part Two") {
		t.Fatalf("wrong movie identity from multipart subject: %+v", info)
	}
	if info := Parse(`[1/3] - "Show.S05.Part.2.S05E09.1080p.WEB-DL.mkv"`); !EpisodeMatchesRequest(info, core.SearchRequest{Type: core.TypeEpisode, Season: 5, Episode: 9}) {
		t.Fatalf("episode numbering lost in multipart subject: %+v", info)
	}
	const ordinary = `[Group] Show "Episode Title" S01E02 1080p.mkv`
	if got := SourceFilename(ordinary); got != ordinary {
		t.Fatalf("ordinary bracketed release was treated as a subject: %q", got)
	}
}
