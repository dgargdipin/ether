package mediabrowser

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestVersionFactsKeepBasenamesOutOfNamesAndExposeSingleVersionPartCount(t *testing.T) {
	count := 2
	i := &instance{protocol: "jellyfin"}
	s := map[string]any{"Name": "1080p Blu-ray"}
	v := frontend.Version{FileName: "Film.mkv", ETag: "revision", PartCount: &count}
	i.versionSourceFacts(s, v)
	if s["Name"] != "1080p Blu-ray" || s["ETag"] != "revision" {
		t.Fatal(s)
	}
	dto := map[string]any{}
	i.versionItemFacts(dto, []frontend.Version{v})
	if dto["PartCount"] != 2 {
		t.Fatal(dto)
	}
	singlePart := 1
	standalone := v
	standalone.PartCount = &singlePart
	dto = map[string]any{}
	i.versionItemFacts(dto, []frontend.Version{standalone})
	if _, ok := dto["PartCount"]; ok {
		t.Fatalf("standalone file advertised additional parts: %v", dto)
	}
	dto = map[string]any{}
	i.versionItemFacts(dto, []frontend.Version{v, v})
	if _, ok := dto["PartCount"]; ok {
		t.Fatal(dto)
	}
	s = map[string]any{}
	i.versionSourceFacts(s, frontend.Version{FileName: "/secret/file.mkv"})
	if _, ok := s["Name"]; ok {
		t.Fatal(s)
	}
	s = map[string]any{}
	(&instance{protocol: "emby"}).versionSourceFacts(s, v)
	if _, ok := s["ETag"]; ok {
		t.Fatal(s)
	}
}

func TestMediaSourceNameUsesFactsInsteadOfReleaseText(t *testing.T) {
	v := frontend.ReleaseVariant{
		Label:   "PrivateTracker · Film.DVD9.PROPER-Group",
		Release: frontend.Release{Name: "Film.DVD9.PROPER-Group", Size: 9*(1<<30) + 410*(1<<20)},
	}
	if got := mediaSourceName(v); got != "DVD · SD · 9.4 GB" {
		t.Fatalf("disc media source = %q", got)
	}
	v.Release = frontend.Release{}
	if got := mediaSourceName(v); got != "Standard" {
		t.Fatalf("sparse media source = %q", got)
	}
}
