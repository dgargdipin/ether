package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestIndexerOrderListsBothKindsInSearchOrder(t *testing.T) {
	source := func(id, name string, enabled bool) plugins.Record {
		return plugins.Record{ID: id, Name: name, Enabled: enabled, Manifest: plugins.Manifest{ID: id, Name: name, Ether: &plugins.EtherBlock{
			Kind: plugins.KindSource, Capabilities: []plugins.Capability{plugins.CapStreamSource},
			Contributes: plugins.Contributes{Source: &plugins.SourceMeta{Class: "direct", Abilities: []string{"file"}}},
		}}}
	}
	recs := []plugins.Record{
		source("org.easynews", "Easynews", true),
		source("org.folders", "Local folders", false),
		{ID: "org.theme", Name: "Theme", Enabled: true, Manifest: plugins.Manifest{Ether: &plugins.EtherBlock{Kind: plugins.KindExtension}}},
	}
	cfg := config.Config{Indexers: []config.Indexer{{ID: "b", Priority: 2}, {ID: "a", Priority: 0}}}
	got := indexerOrder(cfg, recs)
	if want := []string{"a", "b", "plugin:org.easynews", "plugin:org.folders"}; !slices.Equal(got.Order, want) {
		t.Fatalf("upgrade order = %v, want %v", got.Order, want)
	}
	if len(got.Plugins) != 2 || got.Plugins[0].Placed || !got.Plugins[0].Enabled || got.Plugins[1].Enabled || got.Plugins[1].PluginEnabled {
		t.Fatalf("plugin rows = %+v", got.Plugins)
	}
	if got.Plugins[0].Class != "direct" || !slices.Equal(got.Plugins[0].Abilities, []string{"file"}) {
		t.Fatalf("source declaration not passed through: %+v", got.Plugins[0])
	}
	if err := cfg.SetIndexerOrder([]string{"plugin:org.folders", "a", "plugin:org.easynews", "b"}); err != nil {
		t.Fatal(err)
	}
	got = indexerOrder(cfg, recs)
	if want := []string{"plugin:org.folders", "a", "plugin:org.easynews", "b"}; !slices.Equal(got.Order, want) {
		t.Fatalf("saved order = %v, want %v", got.Order, want)
	}
	if !got.Plugins[0].Placed || got.Plugins[0].Plugin != "org.folders" {
		t.Fatalf("plugin rows = %+v", got.Plugins)
	}
}

func TestSourcesFileUsesUnifiedOrderAlongsideProwlarr(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sources.json")
	if err := os.WriteFile(file, []byte(`{"indexers":[{"id":"mounted","url":"https://news.example.test","priority":10}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.SourcesFileEnv, file)
	store, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	prowlarr := config.Prowlarr{URL: "https://prowlarr.example.test", Tags: []int{1}}
	imported := config.Indexer{ID: newznab.ProwlarrIDPrefix(prowlarr) + "1", URL: prowlarr.URL, Priority: 5, Enabled: true}
	if err := store.Update(func(c *config.Config) error {
		applyProwlarrSync(c, prowlarr, []config.Indexer{imported}, false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	recs := []plugins.Record{{ID: "org.source", Name: "Plugin", Enabled: true, Manifest: plugins.Manifest{
		Ether: &plugins.EtherBlock{Kind: plugins.KindSource, Capabilities: []plugins.Capability{plugins.CapStreamSource},
			Contributes: plugins.Contributes{Source: &plugins.SourceMeta{Class: "direct", Abilities: []string{"file"}}}},
	}}}
	want := []string{"plugin:org.source", "mounted", imported.ID}
	if err := store.Update(func(c *config.Config) error { return c.SetIndexerOrder(want) }); err != nil {
		t.Fatal(err)
	}
	if got := indexerOrder(store.Read(), recs).Order; !slices.Equal(got, want) {
		t.Fatalf("unified order = %v, want %v", got, want)
	}
	if err := store.Update(func(c *config.Config) error {
		if _, stopped := applyProwlarrSync(c, prowlarr, nil, false); stopped != 1 {
			t.Fatalf("sync stopped %d indexers, want 1", stopped)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	restarted, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := restarted.Read()
	if order := indexerOrder(got, recs).Order; !slices.Equal(order, want) {
		t.Fatalf("order after sync and restart = %v, want %v", order, want)
	}
	for _, ix := range got.Indexers {
		if ix.ID == imported.ID && (ix.Enabled || ix.ProwlarrImport == nil) {
			t.Fatal("Prowlarr did not retain control of its row")
		}
		if ix.ID == "mounted" && (ix.Priority != 10 || ix.ProwlarrImport != nil) {
			t.Fatal("mounted row was changed by reordering or sync")
		}
	}
}
