package newznab

import (
	"context"
	"github.com/braedonsaunders/ether/internal/core"
	"testing"
)

func TestSearchCacheParity(t *testing.T) {
	for _, kind := range []string{"", "torznab", "zilean", "cardigann", "stremio", "addon"} {
		t.Run(kind, func(t *testing.T) {
			cfg := testConfig("https://index.invalid")
			if kind == "torznab" {
				cfg.Protocol = "torrent"
			} else {
				cfg.Kind = kind
			}
			c := New(cfg, nil, Options{})
			play := core.WithExplicitPlay(t.Context())
			keep := core.WithKeptBackground(t.Context())
			c.cachePut(play, "title", []core.Release{{ID: "title", Name: "Movie"}})
			for _, ctx := range []context.Context{play, keep} {
				if rows, ok := c.cacheGet(ctx, "title"); !ok || len(rows) != 1 || rows[0].ID != "title" {
					t.Fatal(rows, ok)
				}
			}
			c.cachePut(play, "empty", nil)
			if rows, ok := c.cacheGet(play, "empty"); !ok || len(rows) > 0 {
				t.Fatal("Play empty", rows, ok)
			}
		})
	}
}
