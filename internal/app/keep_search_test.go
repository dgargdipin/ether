package app

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/resolver"
)

func TestKeepSearchBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		keep bool
	}{{"Play", false}, {"Keep", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var vod, usenet, torrent atomic.Bool
			cfg := config.Defaults(t.TempDir())
			fleet := newznab.NewManager(nil, []config.Indexer{
				{ID: "nzb", Name: "NZB", URL: "https://nzb.invalid", Enabled: true, APIKey: "test"},
				{ID: "torrent", Name: "Torrent", URL: "https://torrent.invalid", Enabled: true, APIKey: "test", Protocol: "torrent"},
			}, newznab.Options{UnguardedTransportForTests: keepTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "nzb.invalid" {
					usenet.Store(true)
				} else {
					torrent.Store(true)
				}
				body := "<rss><channel/></rss>"
				if r.URL.Query().Get("t") == "caps" {
					body = `<caps><searching><search available="yes" supportedParams="q"/></searching></caps>`
				}
				return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
			})})
			defer fleet.Close()
			v := &livetv.VODIndexer{Inner: adapters.NewStreamSources(fleet), Service: func() *livetv.Service { vod.Store(true); return nil }}
			title := &core.Title{Type: core.TypeMovie, Key: core.MovieKey(603), Title: "The Signal", Year: 1999, IDs: core.IDs{TMDB: 603}}
			if tc.keep {
				svc := resolver.New(debrid.NewIndexer(v, nil), nil, nil, cfg, resolver.Options{})
				defer svc.Close()
				_, _ = svc.SearchForKeep(t.Context(), title, "1080p")
			} else {
				_, _ = v.Search(core.WithExplicitPlay(t.Context()), core.SearchRequest{Type: title.Type, Title: title.Title, Year: title.Year, IDs: title.IDs})
			}
			if !torrent.Load() || vod.Load() == tc.keep || usenet.Load() == tc.keep {
				t.Fatalf("VOD %v Usenet %v torrent %v", vod.Load(), usenet.Load(), torrent.Load())
			}
		})
	}
}
