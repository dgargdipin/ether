package vela

import (
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPluginTitlePresentationWire(t *testing.T) {
	title := core.Title{
		Key: core.PluginKey(42), Title: "Client title", Type: core.TypeEpisode,
		KindLevel: "release", KindLaunchable: true, LibraryID: 38,
		MediaClass: core.MediaClassVideo, MediaRole: "release",
		ShowTitle: "Parent", ShowKey: core.PluginKey(41), LandscapeCard: true,
		KindPresentation: &core.KindTitlePresentation{
			CardShape:     "landscape",
			ViewerActions: &[]string{},
			DetailFacts:   &[]core.KindDetailFact{{Field: "year", Label: "Year", Value: "2026"}},
		},
	}
	wire := titleWire(title)
	if wire["level"] != "release" || wire["libraryId"] != "38" || wire["kind"] != "movie" || wire["showName"] != nil {
		t.Fatalf("wrong plugin title linkage: %#v", wire)
	}
	if fact, ok := wire["clientLaunch"].(object); !ok || fact["version"] != 1 {
		t.Fatalf("wrong launch fact: %#v", wire["clientLaunch"])
	}
	title.KindLaunchable = false
	if _, ok := titleWire(title)["clientLaunch"]; ok {
		t.Fatal("non-launchable title carries a launch fact")
	}
	title.KindLaunchable = true
	encoded, err := json.Marshal(wire["presentation"])
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"cardShape":"landscape","viewerActions":[],"detailFacts":[{"field":"year","label":"Year","value":"2026"}]}`
	if string(encoded) != want {
		t.Fatalf("presentation = %s, want %s", encoded, want)
	}
	thumb := object{"kind": "thumb"}
	poster := object{"kind": "poster"}
	if art := typeAheadPrimaryArtwork(title, []object{thumb, poster}); len(art) != 1 || art[0]["kind"] != "poster" {
		t.Fatalf("typeahead should prefer the cover: %#v", art)
	}
	if art := typeAheadPrimaryArtwork(title, []object{thumb}); len(art) != 1 || art[0]["kind"] != "thumb" {
		t.Fatalf("typeahead should fall back to the screenshot: %#v", art)
	}
}
