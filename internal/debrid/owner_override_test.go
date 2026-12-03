package debrid

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestOwnerOverrideSkipsSeriesYearIdentity(t *testing.T) {
	const path = "The Mentalist (2010) S3 E01-24 WEBRip 1080p HEVC AAC ITA ENG - Group/S03E06 The Mentalist Tailleur rosso Chanel (2010) WEBRip 1080p HEVC AAC ITA ENG - Group.mkv"
	target := &core.ReleaseTarget{Season: 3, Episode: 6, ShowYear: 2008, ExactFile: path}
	if fileIdentityMatches(File{Path: path}, target) {
		t.Fatal("a season-year folder unexpectedly matched the show year")
	}
	target.OwnerOverride = true
	if !fileIdentityMatches(File{Path: path}, target) {
		t.Fatal("an owner-bound exact file was still rejected by the series-year guard")
	}
}
