package stremio

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type mappingTransport func(*http.Request) (*http.Response, error)

func (f mappingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKeepSpecials(t *testing.T) {
	keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
	play := core.WithExplicitPlay(t.Context())

	var loads int
	mapper := NewSpecialMapper(&http.Client{Transport: mappingTransport(func(r *http.Request) (*http.Response, error) {
		loads++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"meta":{"videos":[{"season":0,"episode":9,"name":"Bonus"}]}}`))}, nil
	})}, "https://map.invalid")
	req := core.SearchRequest{Type: core.TypeEpisode, Episode: 5, EpisodeTitle: "Bonus", IDs: core.IDs{IMDB: "tt123", TMDB: 123}}
	m := Manifest{Resources: Resources{{Name: ResourceStream, Types: []string{TypeSeries}, IDPrefixes: []string{"tt", "tmdb"}}}}
	lookup := func(ctx context.Context, want string, gap bool) {
		ctx, cov := core.WithSearchCoverage(ctx)
		v, ok := LookupStreams(ctx, m, req, nil, mapper)
		if !ok || v.ID != want || cov.Incomplete() != gap {
			t.Errorf("mapping %q gap %v, want %q gap %v", v.ID, cov.Incomplete(), want, gap)
		}
	}

	lookup(keep, "tmdb:123:0:5", true)
	if loads != 0 {
		t.Error("Keep started mapping")
	}
	lookup(play, "tt123:0:9", false)
	lookup(keep, "tt123:0:9", false)
	if loads != 1 {
		t.Error("mapping cache not reused")
	}
}
