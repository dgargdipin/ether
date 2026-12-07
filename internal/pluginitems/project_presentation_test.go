package pluginitems

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestProjectLevelPresentation(t *testing.T) {
	actions := []string{}
	facts := []core.KindDetailFactDecl{
		{Field: "year", Label: "Year"},
		{Field: "players", Label: "$t:players"},
		{Field: "developer", Label: "Developer"},
	}
	decl := plugins.MediaKindMeta{
		Library: plugins.KindLibraryDecl{Card: core.CardPoster},
		Levels: []plugins.KindLevel{{
			Key: "release",
			Presentation: &core.KindLevelPresentation{
				CardShape: core.CardLandscape, ViewerActions: &actions, DetailFacts: &facts,
			},
		}},
		Fields: []plugins.KindField{{Key: "players", Type: "int"}, {Key: "developer", Type: "string"}},
	}
	got := ProjectWithText(core.KindItem{
		Level: "release", Released: 946684800,
		Fields: map[string]json.RawMessage{"players": json.RawMessage("2")},
		Art:    []core.KindArtRef{{Role: "backdrop", URL: "https://example.com/wide.jpg"}},
	}, decl, core.Presentations{}, func(key string) (string, bool) {
		return "Players", key == "players"
	})
	if !got.LandscapeCard || got.PosterPath != got.BackdropPath {
		t.Fatalf("expected a landscape card with backdrop fallback, got %+v", got)
	}
	if p := got.KindPresentation; p == nil || p.ViewerActions == nil || len(*p.ViewerActions) != 0 {
		t.Fatalf("explicit empty allowlist lost: %+v", p)
	}
	want := []core.KindDetailFact{{Field: "year", Label: "Year", Value: "2000"}, {Field: "players", Label: "Players", Value: "2"}}
	if !reflect.DeepEqual(*got.KindPresentation.DetailFacts, want) {
		t.Fatalf("detail facts = %+v, want %+v", *got.KindPresentation.DetailFacts, want)
	}
}
