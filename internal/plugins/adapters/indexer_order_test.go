package adapters_test

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

func sourcePlugin(id, name string, enabled bool) plugins.Record {
	return plugins.Record{ID: id, Name: name, Enabled: enabled, Manifest: plugins.Manifest{
		ID: id, Name: name,
		Ether: &plugins.EtherBlock{Kind: plugins.KindSource, Capabilities: []plugins.Capability{plugins.CapStreamSource}},
	}}
}

func rowIDs(rows []config.Indexer) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.ID
	}
	return out
}

// The plugin list arrives in name order (plugins.Manager.List), the order
// unplaced sources were always searched in.
var orderPlugins = []plugins.Record{
	sourcePlugin("org.tosho", "Anime Tosho", true),
	sourcePlugin("org.easynews", "Easynews", true),
	sourcePlugin("org.folders", "Local folders", false),
}

var orderOwner = []config.Indexer{
	{ID: "b", Name: "B", Priority: 1, Enabled: true},
	{ID: "a", Name: "A", Priority: 0, Enabled: true},
	{ID: "c", Name: "C", Priority: 2, Enabled: false},
}

// An upgrade has no placements: the one order must be exactly how the two
// lists were searched before, the owner's rows by priority and then every
// enabled plugin source by name at the old fixed priority.
func TestSearchOrderWithoutPlacementsKeepsUpgradeBehaviour(t *testing.T) {
	rows := adapters.OrderSourceRows(orderOwner, adapters.PluginSourceRows(orderPlugins, nil, false))
	want := []string{"a", "b", "c", "plugin:org.tosho", "plugin:org.easynews"}
	if got := rowIDs(rows); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	for _, r := range rows[3:] {
		if r.Priority != config.UnplacedPluginPriority || !r.IsAddon() || !r.Enabled {
			t.Fatalf("plugin row = %+v, want an enabled add-on row at the unplaced priority", r)
		}
	}
	// The console lists the switched-off source too, in place and disabled.
	withOff := adapters.OrderSourceRows(orderOwner, adapters.PluginSourceRows(orderPlugins, nil, true))
	if got := rowIDs(withOff); !slices.Equal(got, append(slices.Clone(want), "plugin:org.folders")) {
		t.Fatalf("console order = %v", got)
	}
	if withOff[5].Enabled {
		t.Fatal("a switched-off plugin source is listed as enabled")
	}
}

func TestSearchOrderInterleavesPlacedPluginSources(t *testing.T) {
	var c config.Config
	c.Indexers = slices.Clone(orderOwner)
	if err := c.SetIndexerOrder([]string{"plugin:org.easynews", "a", "plugin:org.tosho", "b"}); err != nil {
		t.Fatal(err)
	}
	rows := adapters.OrderSourceRows(c.Indexers, adapters.PluginSourceRows(orderPlugins, c.PluginIndexers, false))
	want := []string{"plugin:org.easynews", "a", "plugin:org.tosho", "b", "c"}
	if got := rowIDs(rows); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	// Saved add-on rows are never searched from the owner's list: the
	// plugin record is the only source of a plugin row.
	stale := append(slices.Clone(c.Indexers), config.Indexer{ID: "plugin:gone", Kind: config.IndexerKindAddon, Plugin: "gone", Enabled: true})
	if got := rowIDs(adapters.OrderSourceRows(stale, nil)); slices.Contains(got, "plugin:gone") {
		t.Fatalf("a saved add-on row was searched: %v", got)
	}
}

type orderBackend struct{ hash string }

func (b orderBackend) Search(context.Context, core.SearchRequest, func(context.Context, string) error) ([]core.Release, error) {
	return []core.Release{{GUID: "g-" + b.hash, Name: "Film.2020.1080p.WEB-DL.x264-GRP", Size: 4 << 30, Protocol: core.ProtocolTorrent, InfoHash: b.hash}}, nil
}

func (orderBackend) FetchNZB(context.Context, core.Release, func(context.Context, string) error) ([]byte, error) {
	return nil, core.ErrNotAvailable
}

func (orderBackend) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

// The search manager fans out in the one order and, when an owner indexer
// and a plugin source return the same torrent, keeps the copy from the
// source placed first: placing the plugin above the owner's indexer is
// honoured, and so is the reverse.
func TestSearchManagerHonoursOneOrderAcrossKinds(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	owner := []config.Indexer{{ID: "site", Name: "Site", URL: "https://site.invalid", Kind: config.IndexerKindCardigann, Definition: "fake", Protocol: "torrent", Enabled: true}}
	recs := []plugins.Record{sourcePlugin("org.easynews", "Easynews", true)}
	opts := newznab.Options{Backend: func(config.Indexer) (newznab.Backend, error) { return orderBackend{hash: hash}, nil }}
	req := core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2020, IDs: core.IDs{IMDB: "tt0000001"}}
	for _, tc := range []struct {
		order  []string
		winner string
	}{
		{[]string{"plugin:org.easynews", "site"}, "plugin:org.easynews"},
		{[]string{"site", "plugin:org.easynews"}, "site"},
		{nil, "site"}, // unplaced: after the owner's rows, as before
	} {
		var c config.Config
		c.Indexers = slices.Clone(owner)
		if tc.order != nil {
			if err := c.SetIndexerOrder(tc.order); err != nil {
				t.Fatal(err)
			}
		}
		rows := adapters.OrderSourceRows(c.Indexers, adapters.PluginSourceRows(recs, c.PluginIndexers, false))
		m := newznab.NewManager(nil, rows, opts)
		var clients []string
		for _, cl := range m.Clients() {
			clients = append(clients, cl.Config().ID)
		}
		if clients[0] != tc.winner {
			t.Fatalf("order %v: clients searched as %v, want %s first", tc.order, clients, tc.winner)
		}
		rels, err := m.Search(context.Background(), req)
		m.Close()
		if err != nil || len(rels) != 1 {
			t.Fatalf("order %v: search = %v, %v; want one merged release", tc.order, rels, err)
		}
		if rels[0].IndexerID != tc.winner || len(rels[0].Fallbacks) != 1 {
			t.Fatalf("order %v: kept %s (fallbacks %d), want %s first with the other as fallback", tc.order, rels[0].IndexerID, len(rels[0].Fallbacks), tc.winner)
		}
	}
}
