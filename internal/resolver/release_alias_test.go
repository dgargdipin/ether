package resolver

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestSurgeonsAbbreviatedReleaseTitle(t *testing.T) {
	const release = "Surgeons.A.Matter.of.Life.S04E03.1080p.MY5.WEB-DL.AAC2.0.H.264-RAWR"
	var searches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("t") == "caps" {
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tvdbid,imdbid,season,ep"/></searching><categories><category id="5000"><subcat id="5040" name="HD"/></category></categories></caps>`)
			return
		}
		searches.Add(1)
		// Model the queries visible in #961 and the title visible in Prowlarr.
		// This is a synthetic feed, with no release-level metadata IDs.
		if q.Get("t") == "search" && q.Get("q") == "Surgeons A Matter of Life S04E03" &&
			q.Get("cat") == "5040" && q.Get("season") == "" && q.Get("ep") == "" &&
			q.Get("tvdbid") == "" && q.Get("imdbid") == "" && q.Get("tmdbid") == "" {
			fmt.Fprintf(w, `<rss><channel><item><title>%s</title><guid>ra-wr</guid><link>http://%s/api?t=get&amp;id=ra-wr</link><size>3400000000</size></item></channel></rss>`, release, r.Host)
			return
		}
		fmt.Fprint(w, `<rss><channel></channel></rss>`)
	}))
	defer server.Close()
	client := newznab.New(config.Indexer{
		ID: "test", Name: "test", URL: server.URL, APIKey: "test", Enabled: true, TVCategories: []int{5040},
	}, nil, newznab.Options{HTTPClient: server.Client()})
	title := &core.Title{
		Type: core.TypeEpisode, Title: "Episode 3", ShowTitle: "Surgeons: A Matter of Life or Death",
		ShowIDs: core.IDs{TMDB: 231082, TVDB: 437453, IMDB: "tt29603356"}, ShowYear: 2023, Season: 4, Episode: 3,
	}
	req := searchRequestFor(title)
	beforeAlias := req
	beforeAlias.AlternativeTitles = nil
	if results, err := client.SearchRescue(t.Context(), beforeAlias); err != nil || len(results) != 0 {
		t.Fatalf("rescue without alias returned %v, %v", results, err)
	}
	searches.Store(0)
	results, err := client.SearchRescue(t.Context(), req)
	if err != nil || len(results) != 1 || results[0].Name != release {
		t.Fatalf("rescue returned %v, %v after %d searches, want %s", results, err, searches.Load(), release)
	}
	if n := searches.Load(); n > 8 {
		t.Errorf("rescue made %d searches, want at most 8", n)
	}
	if reason := rejectIdentity(results[0], title, req, "en-US"); reason != "" {
		t.Errorf("abbreviated release rejected: %s", reason)
	}
	wrongEpisode := results[0]
	wrongEpisode.Name = strings.Replace(release, "S04E03", "S04E04", 1)
	wrongEpisode.Info = releaseparse.Parse(wrongEpisode.Name)
	if reason := rejectIdentity(wrongEpisode, title, req, "en-US"); reason != "season/episode mismatch" {
		t.Errorf("neighbouring episode rejection = %q", reason)
	}
	other := *title
	other.ShowIDs = core.IDs{TVDB: 123}
	if reason := rejectIdentity(results[0], &other, searchRequestFor(&other), "en-US"); reason == "" {
		t.Error("abbreviated release matched a different series")
	}
}
