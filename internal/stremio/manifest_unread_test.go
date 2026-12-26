package stremio

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
)

const (
	tmdbManifest = `{"id":"x","resources":[{"name":"stream","types":["movie","series"],"idPrefixes":["tt","tmdb:"]}]}`
	imdbManifest = `{"id":"x","resources":[{"name":"stream","types":["movie","series"],"idPrefixes":["tt"]}]}`
)

// manifestAddon is an add-on reached without a network. manifest and
// streams answer their routes and can be replaced between searches.
type manifestAddon struct {
	manifest, streams func(*http.Request) (*http.Response, error)
	asked             []string
}

func (a *manifestAddon) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/manifest.json") {
		return a.manifest(r)
	}
	a.asked = append(a.asked, strings.TrimPrefix(r.URL.Path, "/"+secret+"/stream/"))
	return a.streams(r)
}

func answer(status int, body, retry string) func(*http.Request) (*http.Response, error) {
	return func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		if retry != "" {
			h.Set("Retry-After", retry)
		}
		return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
}

func refuse(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }

func hang(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func (a *manifestAddon) client(t *testing.T) (*newznab.Client, *Backend) {
	t.Helper()
	svc := NewServiceWithOptions(Options{Client: &http.Client{Transport: a, Timeout: defaultTimeout}, Anime: &fakeAnime{}})
	cfg := config.Indexer{ID: "ad", Name: "Addon", Kind: config.IndexerKindStremio, Protocol: "torrent", URL: "http://addon.invalid/" + secret + "/manifest.json", Enabled: true}
	b, err := svc.Backend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return newznab.New(cfg, nil, newznab.Options{Backend: svc.Backend}), b.(*Backend)
}

func covered(t *testing.T, c *newznab.Client, req core.SearchRequest) ([]core.Release, bool, error) {
	t.Helper()
	ctx, cov := core.WithSearchCoverage(t.Context())
	rels, err := c.Search(ctx, req)
	return rels, cov.Incomplete(), err
}

var (
	tmdbMovie = core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: 603}, Title: "Movie", Year: 2014}
	imdbMovie = core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0816692", TMDB: 603}, Title: "Movie", Year: 2014}
)

// An add-on whose manifest cannot be read was not asked about a title it
// might take by another id. That is a failed source, not an empty answer:
// nothing is kept, and the next search asks once the manifest is back.
func TestUnreadManifestIsNotAnEmptyAnswer(t *testing.T) {
	for name, manifest := range map[string]func(*http.Request) (*http.Response, error){
		"server error": answer(http.StatusInternalServerError, "", ""),
		"refused":      answer(http.StatusForbidden, "", ""),
		"unreachable":  refuse,
		"not JSON":     answer(http.StatusOK, "<html>", ""),
		"error object": answer(http.StatusOK, `{"error":"try again later"}`, ""),
		"empty object": answer(http.StatusOK, `{}`, ""),
		"only an id":   answer(http.StatusOK, `{"id":"x"}`, ""),
	} {
		t.Run(name, func(t *testing.T) {
			a := &manifestAddon{manifest: manifest, streams: answer(http.StatusOK, movieStreams("", hashA), "")}
			c, _ := a.client(t)
			rels, incomplete, err := covered(t, c, tmdbMovie)
			if err == nil || len(rels) != 0 || !incomplete || len(a.asked) != 0 {
				t.Errorf("unread manifest: rels=%d incomplete=%v err=%v asked=%v", len(rels), incomplete, err, a.asked)
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Errorf("error shows the add-on's path: %v", err)
			}
			a.manifest = answer(http.StatusOK, tmdbManifest, "")
			rels, incomplete, err = covered(t, c, tmdbMovie)
			if err != nil || len(rels) != 1 || incomplete || strings.Join(a.asked, ",") != "movie/tmdb:603.json" {
				t.Errorf("manifest back: rels=%d incomplete=%v err=%v asked=%v", len(rels), incomplete, err, a.asked)
			}
		})
	}
}

// Which searches an unread manifest fails: only those it alone kept from
// being asked. What the add-on is known not to take stays an empty answer.
func TestUnreadManifestFailsOnlyWhatItKeptFromBeingAsked(t *testing.T) {
	episode := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{TVDB: 7}, Title: "Show", Season: 1, Episode: 2}
	season := core.SearchRequest{Type: core.TypeSeason, IDs: core.IDs{TMDB: 5}, Title: "Show", Season: 1}
	special := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: "tt1", TMDB: 5}, Title: "Show", Episode: 2}
	imdbSpecial := special
	imdbSpecial.IDs.TMDB = 0
	down := answer(http.StatusInternalServerError, "", "")
	notOne := answer(http.StatusOK, `{"error":"try again later"}`, "")
	for _, tc := range []struct {
		name     string
		earlier  string // a manifest read before, now due for a refresh
		manifest func(*http.Request) (*http.Response, error)
		req      core.SearchRequest
		asked    string
		fails    bool
	}{
		{name: "movie by TMDB", manifest: down, req: tmdbMovie, fails: true},
		{name: "episode by TVDB", manifest: down, req: episode, fails: true},
		{name: "season by TMDB", manifest: down, req: season, fails: true},
		{name: "special without an IMDb number", manifest: down, req: special, fails: true},
		{name: "special with only an IMDb id", manifest: down, req: imdbSpecial},
		{name: "movie by IMDb", manifest: down, req: imdbMovie, asked: "movie/tt0816692.json"},
		{name: "movie without ids", manifest: down, req: core.SearchRequest{Type: core.TypeMovie, Title: "Movie"}},
		{name: "whole show", manifest: down, req: core.SearchRequest{Type: core.TypeShow, IDs: core.IDs{TMDB: 5}, Title: "Show"}},
		{name: "known to take only IMDb", manifest: answer(http.StatusOK, imdbManifest, ""), req: tmdbMovie},
		{name: "refresh failed, known to take only IMDb", earlier: imdbManifest, manifest: down, req: tmdbMovie},
		{name: "no manifest, movie by IMDb", manifest: notOne, req: imdbMovie, asked: "movie/tt0816692.json"},
		{name: "refreshed with no manifest, known to take TMDB", earlier: tmdbManifest, manifest: notOne, req: tmdbMovie, asked: "movie/tmdb:603.json"},
		{name: "manifest without an id", manifest: answer(http.StatusOK, `{"resources":["stream"],"types":["movie"],"idPrefixes":["tmdb:"]}`, ""), req: tmdbMovie, asked: "movie/tmdb:603.json"},
		{name: "manifest with only catalogs", manifest: answer(http.StatusOK, `{"id":"x","catalogs":[{"type":"movie","id":"top"}]}`, ""), req: imdbMovie},
		{name: "refresh failed, known to take TMDB", earlier: tmdbManifest, manifest: down, req: tmdbMovie, asked: "movie/tmdb:603.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &manifestAddon{manifest: tc.manifest, streams: answer(http.StatusOK, `{"streams":[]}`, "")}
			c, b := a.client(t)
			if tc.earlier != "" {
				a.manifest = answer(http.StatusOK, tc.earlier, "")
				if _, err := b.currentManifest(t.Context()); err != nil {
					t.Fatal(err)
				}
				a.manifest = tc.manifest
				b.now = func() time.Time { return time.Now().Add(2 * manifestTTL) }
			}
			rels, incomplete, err := covered(t, c, tc.req)
			if len(rels) != 0 || (err != nil) != tc.fails || incomplete != tc.fails || strings.Join(a.asked, ",") != tc.asked {
				t.Fatalf("rels=%d incomplete=%v err=%v asked=%v, want fails=%v asked=%q", len(rels), incomplete, err, a.asked, tc.fails, tc.asked)
			}
		})
	}
}

// A failing manifest costs the add-on no more than a failing stream
// request does: the same failure on either route leaves the next title
// asked, or the add-on paused, alike.
func TestUnreadManifestHurtsNoMoreThanAFailedStream(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   func(*http.Request) (*http.Response, error)
		paused bool
	}{
		{name: "server error", fail: answer(http.StatusInternalServerError, "", "")},
		{name: "unreachable", fail: refuse},
		{name: "no answer", fail: hang},
		{name: "rate limited", fail: answer(http.StatusTooManyRequests, "", "120"), paused: true},
		{name: "busy until", fail: answer(http.StatusServiceUnavailable, "", "120"), paused: true},
	} {
		for _, route := range []string{"stream", "manifest"} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := &manifestAddon{manifest: answer(http.StatusOK, tmdbManifest, ""), streams: tc.fail}
					if route == "manifest" {
						a.manifest, a.streams = tc.fail, answer(http.StatusOK, movieStreams("", hashA), "")
					}
					c, _ := a.client(t)
					for i := range 6 { // more than the breaker's threshold
						req := tmdbMovie
						req.IDs.TMDB += int64(i)
						_, _, err := covered(t, c, req)
						if err == nil || errors.Is(err, core.ErrBudgetExhausted) != tc.paused || errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("search %d: %v", i+1, err)
						}
					}
					a.streams = answer(http.StatusOK, movieStreams("", hashA), "")
					rels, _, err := covered(t, c, imdbMovie)
					if tc.paused {
						if !errors.Is(err, core.ErrBudgetExhausted) {
							t.Fatalf("add-on not paused: rels=%d err=%v", len(rels), err)
						}
						return
					}
					if err != nil || len(rels) != 1 {
						t.Fatalf("next title by IMDb: rels=%d err=%v", len(rels), err)
					}
				})
			})
		}
	}
}

// A kept title's background search fails too, without pausing the add-on.
func TestUnreadManifestFailsAKeptSearch(t *testing.T) {
	a := &manifestAddon{manifest: answer(http.StatusInternalServerError, "", ""), streams: answer(http.StatusOK, movieStreams("", hashA), "")}
	c, _ := a.client(t)
	ctx := core.WithKeptBackground(t.Context())
	for i := range 6 {
		if rels, err := c.Search(ctx, tmdbMovie); err == nil || errors.Is(err, newznab.ErrIndexerPaused) || len(rels) != 0 {
			t.Fatalf("search %d: rels=%d err=%v", i+1, len(rels), err)
		}
	}
	a.manifest = answer(http.StatusOK, tmdbManifest, "")
	if rels, err := c.Search(ctx, tmdbMovie); err != nil || len(rels) != 1 {
		t.Fatalf("manifest back: rels=%d err=%v", len(rels), err)
	}
}

// A caller that leaves while the manifest is read gets its own error.
func TestUnreadManifestReportsTheCallersCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	a := &manifestAddon{manifest: func(r *http.Request) (*http.Response, error) { cancel(); return hang(r) }}
	_, b := a.client(t)
	if _, err := b.Search(ctx, tmdbMovie, noReserve); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want the cancellation", err)
	}
}
