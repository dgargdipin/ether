package adapters

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/stremio"
)

func TestAddonBackendMarksEtherPluginStreams(t *testing.T) {
	b := &addonBackend{instance: "ix1"}
	req := core.SearchRequest{Type: core.TypeMovie, Title: "Interstellar", Year: 2014, IDs: core.IDs{IMDB: "tt0816692"}}
	look := stremio.Lookup{Type: "movie", ID: "tt0816692"}
	streams := []stremio.Stream{{
		Name:  "Direct",
		Title: "Interstellar.2014.1080p.WEB-DL.mkv",
		URL:   "https://cdn.example/interstellar.mkv",
	}}

	plainRec := plugins.Record{ID: "addon.plain", SourceURL: "https://addon.example/manifest.json"}
	plainRels, _, _ := b.convert(t.Context(), plainRec, req, look, streams)
	if len(plainRels) != 1 || !plainRels[0].PlainAddonStream || plainRels[0].PluginStream {
		t.Fatalf("plain addon release = %+v, want PlainAddonStream=true PluginStream=false", plainRels)
	}

	pluginRec := plugins.Record{
		ID:        "plugin.ether",
		SourceURL: "https://plugin.example/manifest.json",
		Manifest:  plugins.Manifest{Ether: &plugins.EtherBlock{}},
	}
	pluginRels, _, _ := b.convert(t.Context(), pluginRec, req, look, streams)
	if len(pluginRels) != 1 || !pluginRels[0].PluginStream {
		t.Fatalf("ether plugin release = %+v, want PluginStream=true", pluginRels)
	}
}
