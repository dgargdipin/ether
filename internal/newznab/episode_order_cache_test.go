package newznab

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestCacheKeyIsolatesEpisodeOrders(t *testing.T) {
	c := New(config.Indexer{Name: "idx", URL: "https://example.invalid"}, nil, Options{})
	base := core.SearchRequest{
		Type:     core.TypeEpisode,
		IDs:      core.IDs{TMDB: 60863, TVDB: 279557},
		Title:    "Night Harbor",
		Year:     2014,
		Season:   1,
		Episode:  21,
		Released: time.Date(2015, 5, 30, 0, 0, 0, 0, time.UTC),
	}
	tmdbAired := base
	tmdbGroup := base
	tmdbGroup.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTMDB, Kind: "group:g1"}
	tvdbAired := base
	tvdbAired.EpisodeSource = core.MetadataTVDB
	tvdbAired.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}
	tvdbDVD := base
	tvdbDVD.EpisodeSource = core.MetadataTVDB
	tvdbDVD.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderDVD}
	tvdbOrderOnly := base
	tvdbOrderOnly.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB, Kind: core.OrderAired}

	if cacheKey(c, tvdbAired) == cacheKey(c, tvdbDVD) {
		t.Fatal("TVDB aired and TVDB DVD share a newznab cache key")
	}
	if cacheKey(c, tmdbAired) == cacheKey(c, tmdbGroup) {
		t.Fatal("TMDB aired and TMDB episode group share a newznab cache key")
	}
	if cacheKey(c, tmdbAired) == cacheKey(c, tvdbOrderOnly) {
		t.Fatal("TVDB EpisodeOrder-only request collided with TMDB aired cache key")
	}
	if cacheKey(c, tvdbAired) != cacheKey(c, tvdbOrderOnly) {
		t.Fatal("TVDB aired key should match regardless of whether EpisodeSource was also populated")
	}
}
