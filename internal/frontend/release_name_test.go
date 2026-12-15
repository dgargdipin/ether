package frontend

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type playingFile struct {
	core.MediaSource
	name, origin string
}

func (f playingFile) Name() string   { return f.name }
func (f playingFile) Origin() string { return f.origin }

func TestPlayingSourceDisplay(t *testing.T) {
	pack := core.Release{Name: "Show.S01", NZBRef: "pack", Info: core.ReleaseInfo{FullSeason: true}}
	tests := []struct {
		name         string
		release      core.Release
		file         playingFile
		releaseName  string
		sourceOrigin string
	}{
		{"opened episode", pack, playingFile{name: "pack/Show.S01E03.mkv"}, "Show.S01E03.mkv", "Usenet"},
		{"unknown episode", pack, playingFile{}, "Show.S01", "Usenet"},
		{"episode locator", pack, playingFile{name: "https://media.example/secret"}, "", "Usenet"},
		{"debrid name", core.Release{Protocol: core.ProtocolTorrent}, playingFile{origin: "TorBox"}, "", "TorBox"},
		{"debrid host", core.Release{Protocol: core.ProtocolTorrent}, playingFile{origin: "media.example"}, "", "Debrid"},
		{"indexer only", core.Release{Indexer: "Some Indexer"}, playingFile{}, "", ""},
		{"local", core.Release{Protocol: "direct", GUID: "local-file:1", Name: "A Movie.mkv"}, playingFile{}, "A Movie.mkv", "Local file"},
		{"plugin", core.Release{Protocol: "direct", GUID: "plugin:example:lazy:1", Indexer: "Indexer"}, playingFile{origin: "Example Plugin"}, "", "Example Plugin"},
		{"content plugin", core.Release{Protocol: core.ProtocolHTTP, PlaybackPluginName: "Example Plugin"}, playingFile{origin: "HTTP"}, "", "Example Plugin"},
		{"add-on stream", core.Release{Protocol: core.ProtocolHTTP, Indexer: "AIOStreams", StreamOrigin: "http://addon.example:3010"}, playingFile{origin: "HTTP"}, "", "AIOStreams"},
		{"add-on host indexer", core.Release{Protocol: core.ProtocolHTTP, Indexer: "addon.example:3010", StreamOrigin: "http://addon.example:3010"}, playingFile{origin: "HTTP"}, "", ""},
		{"debrid add-on stream", core.Release{Protocol: core.ProtocolHTTP, Indexer: "Torrentio", StreamOrigin: "http://addon.example", StreamProvider: "realdebrid"}, playingFile{origin: "HTTP"}, "", ""},
		{"plugin indexer only", core.Release{Protocol: "direct", GUID: "plugin:example:lazy:1", Indexer: "Indexer"}, playingFile{}, "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session := &core.PlaySession{Resolution: &core.Resolution{Release: tc.release}, Source: tc.file, Origin: tc.file.origin}
			if session.Origin == "" {
				session.Origin = tc.release.DeliveryOrigin()
			}
			got := PlayingSourceDisplay(session)
			if got.ReleaseName != tc.releaseName || got.SourceOrigin != tc.sourceOrigin {
				t.Fatalf("display labels = %+v, want %q and %q", got, tc.releaseName, tc.sourceOrigin)
			}
		})
	}
}
