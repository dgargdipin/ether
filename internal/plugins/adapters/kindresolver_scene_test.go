package adapters

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPluginSceneReleaseIdentity(t *testing.T) {
	item := core.KindItem{Title: "Robin Vale, Morning Light", Released: time.Date(2026, 4, 19, 0, 0, 0, 0, time.UTC).Unix()}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"Example.Site.2026.Robin.Vale.Morning.Light.TAG.MP4-GROUP", true},
		{"Example.Site.2026.Robin.Vale.Morning.Light.2160p.TAG.MP4-GROUP", true},
		{"EXS.Robin.Vale.Morning.Light.2160p", true},
		{"Example.Site.2026.04.19.Robin.Vale.Morning.Light.1080p", true},
		{"Example.Site.2026.04.20.Robin.Vale.Morning.Light.1080p", false},
		{"Example.Site.2025.Robin.Vale.Morning.Light.1080p", false},
		{"EXS.Robin.Vale.Evening.Light.2160p", false},
		{"EXS.Drew.Vale.Morning.Light.2160p", false},
		{"EXS.Robin.Vale.Morning.Light.Again.2160p", false},
	} {
		if got := sceneNameMatches(item, tc.name); got != tc.want {
			t.Errorf("%s: match = %v, want %v", tc.name, got, tc.want)
		}
	}
}
