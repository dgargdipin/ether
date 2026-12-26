package newznab

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestFallbackCacheParity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		unlimited bool
		want      []string
	}{
		{"rescue", true, []string{"id", "keyword"}}, {"capped", false, []string{"id"}}, {"unlimited", true, []string{"id", "keyword"}},
	} {
		for _, order := range []string{"PlayOnly", "KeepFirst", "PlayFirst", "KeepError"} {
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				if order == "KeepError" && tc.name == "rescue" {
					return
				}
				failing := order == "KeepError"
				cfg := testConfig("https://index.invalid")
				cfg.UnlimitedDailyLimit = tc.unlimited
				if !tc.unlimited {
					cfg.DailyLimit = 100
				}
				transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					q := r.URL.Query()
					body := "<rss><channel/></rss>"
					switch {
					case q.Get("t") == "caps":
						body = loadFixture(t, "caps.xml", cfg.URL)
					case q.Has("imdbid"):
						if failing {
							body = `<error code="201" description="unsupported query"/>`
						}
					default:
						guid := "keyword"
						if q.Has("tmdbid") {
							guid = "id"
							if failing && !tc.unlimited {
								guid = "partial"
							}
						}
						body = `<rss><channel><item><title>Signal.1999.1080p.WEB-DL-GRP</title><guid>` + guid + `</guid><link>https://index.invalid/nzb?id=` + guid + `</link></item></channel></rss>`
					}
					return &http.Response{Request: r, StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				c := New(cfg, nil, Options{UnguardedTransportForTests: transport})
				req := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093", TMDB: 603}, Title: "Signal", Year: 1999}
				play := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
				keep := core.WithKeptBackground(t.Context())
				if tc.name == "rescue" {
					keep = core.WithKeepAdd(t.Context())
				}
				search := func(ctx context.Context) {
					t.Helper()
					search := c.Search
					if tc.name == "rescue" {
						search = c.SearchRescue
					}
					rows, err := search(ctx, req)
					var got []string
					for _, r := range rows {
						got = append(got, r.GUID)
					}
					if err != nil || !slices.Equal(got, tc.want) {
						t.Errorf("play=%t rows=%v want=%v err=%v", core.ExplicitPlay(ctx), got, tc.want, err)
					}
				}
				if failing {
					ctx, coverage := core.WithSearchCoverage(keep)
					rows, err := c.Search(ctx, req)
					if len(rows) != 1 || err != nil {
						t.Fatalf("fallback %v err %v", rows, err)
					}
					if !coverage.Incomplete() {
						t.Error("error path marked complete")
					}
					failing = false
				}
				if order == "KeepFirst" {
					search(keep)
				}
				search(play)
				if order == "PlayFirst" {
					search(keep)
				}
			})
		}
	}
}
