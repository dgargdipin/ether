package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

const raisingDionTVmaze = `{"externals":{"thetvdb":335985,"imdb":"tt7826108"}}`

func TestTVmazeVerificationCache(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		ttl    time.Duration
	}{
		{"match", http.StatusOK, tvmazeMatchTTL},
		{"missing", http.StatusNotFound, tvmazeUnverifiedTTL},
		{"upstream error", http.StatusServiceUnavailable, tvmazeUnverifiedTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.UserAgent() != httpclient.UserAgent() {
					t.Errorf("unexpected user agent %q", r.UserAgent())
				}
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					fmt.Fprint(w, raisingDionTVmaze)
				}
			}))
			defer srv.Close()

			var v tvmazeVerification
			var callers sync.WaitGroup
			start := time.Now()
			for range 24 {
				callers.Go(func() {
					err := v.verify(t.Context(), srv.URL, 335985, 93392, "tt7826108", nil)
					if (err == nil) != (tc.status == http.StatusOK) {
						t.Errorf("verdict = %v for HTTP %d", err, tc.status)
					}
				})
			}
			callers.Wait()
			if got := hits.Load(); got != 1 {
				t.Fatalf("concurrent lookups made %d requests, want 1", got)
			}
			key := tvmazeKey{tvdb: 335985, imdb: "tt7826108"}
			entry, ok := v.verdict(key)
			if !ok || entry.expires.Before(start.Add(tc.ttl)) || entry.expires.After(time.Now().Add(tc.ttl)) {
				t.Fatalf("invalid expiration %v, want TTL %v", entry.expires, tc.ttl)
			}
			entry.expires = time.Now().Add(-time.Second)
			v.store(key, entry)
			_ = v.verify(t.Context(), srv.URL, key.tvdb, 93392, key.imdb, nil)
			if got := hits.Load(); got != 2 {
				t.Fatalf("expired verdict: %d requests, want 2", got)
			}
		})
	}
}

func TestTVmazeVerificationUsesMetadataProxy(t *testing.T) {
	previous := egress.Current()
	t.Cleanup(func() { egress.Set(previous) })
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "tvmaze.invalid" {
			t.Errorf("proxied host = %q", r.URL.Host)
		}
		fmt.Fprint(w, raisingDionTVmaze)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	egress.Set(egress.Policy{Enabled: true, Proxy: proxyURL, Metadata: true})
	var v tvmazeVerification
	if err := v.verify(t.Context(), "http://tvmaze.invalid", 335985, 93392, "tt7826108", nil); err != nil {
		t.Fatal(err)
	}
}

func TestTVmazeVerificationTimeoutStaysUnverified(t *testing.T) {
	var hits atomic.Int32
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(entered)
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	var v tvmazeVerification
	ctx, cancel := context.WithCancel(t.Context())
	caller := make(chan error, 1)
	go func() { caller <- v.verify(ctx, srv.URL, 335985, 93392, "tt7826108", nil) }()
	select {
	case <-entered:
	case err := <-caller:
		cancel()
		t.Fatalf("lookup finished before reaching fixture: %v", err)
	}
	cancel()
	if err := <-caller; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller = %v", err)
	}
	if err := v.verify(t.Context(), srv.URL, 335985, 93392, "tt7826108", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("upstream timeout = %v", err)
	}
	if err := v.verify(t.Context(), srv.URL, 335985, 93392, "tt7826108", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cached upstream timeout = %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("timeout lookups made %d requests, want 1", got)
	}
}

type tvmazeTestIndexer struct{ detailQueryIndexer }

func (tvmazeTestIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return []byte("fixture payload"), nil
}
func (tvmazeTestIndexer) Check(context.Context, []byte) (bool, error) { return true, nil }

func TestResolveRaisingDionWithLegacyTVDBAndIMDb(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var lookups atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tv/93392":
					fmt.Fprint(w, `{"id":93392,"external_ids":{"imdb_id":"tt7826108","tvdb_id":473968}}`)
				case "/lookup/shows":
					lookups.Add(1)
					if r.URL.Query().Get("thetvdb") != "335985" {
						t.Errorf("unexpected TVmaze lookup %s", r.URL)
					}
					w.WriteHeader(status)
					if status == http.StatusOK {
						fmt.Fprint(w, raisingDionTVmaze)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			a := &App{tmdb: tmdb.New("test-key", quietLog(), tmdb.WithBaseURL(srv.URL), tmdb.WithMaxRetries(0))}
			idx := tvmazeTestIndexer{}
			for i := range 24 {
				const name = "Raising.Dion.S01E09.ISSUE.109.Storm.Killer.2160p.NF.WEB-DL.DDP5.1.Atmos.H.265-POWER"
				id := fmt.Sprint(i)
				tvdb := int64(335985)
				if i > 15 {
					tvdb += int64(i) // Distinct conflicts share the same lookup budget.
				}
				idx.releases = append(idx.releases, core.Release{ID: id, GUID: id, Name: name, Indexer: "fixture", Size: 2 << 30, Info: releaseparse.Parse(name), TitleIDs: core.IDs{TVDB: tvdb, IMDB: "tt7826108"}})
			}
			s := resolver.New(idx, idx, nil, config.Defaults(""), resolver.Options{
				Logger: quietLog(),
				VerifyTitleIDs: func(ctx context.Context, kind core.MediaType, reported, expected core.IDs) (resolver.TitleIDVerdict, error) {
					return a.verifyTitleIDsWithTVmaze(ctx, kind, reported, expected, srv.URL)
				},
			})
			defer s.Close()

			episode := &core.Title{
				Key: core.EpisodeKey(93392, 1, 9), Type: core.TypeEpisode, Title: "ISSUE #109: Storm Killer",
				ShowKey: core.ShowKey(93392), ShowTitle: "Raising Dion", ShowYear: 2019, Season: 1, Episode: 9,
				ShowIDs: core.IDs{TMDB: 93392, TVDB: 473968, IMDB: "tt7826108"},
			}
			res, err := s.Resolve(t.Context(), core.ResolveRequest{Title: episode, Client: core.ClientCaps{MaxHeight: 2160, VideoCodecs: []string{"hevc"}}})
			if status == http.StatusOK {
				if err != nil || res == nil || res.Release.TitleIDs != episode.ShowIDs || res.Release.Info.Height != 2160 {
					t.Fatalf("Resolve = %+v, %v", res, err)
				}
			} else if !errors.Is(err, core.ErrNotAvailable) {
				t.Fatalf("Resolve with TVmaze unavailable = %+v, %v", res, err)
			}
			if got := lookups.Load(); got != 1 {
				t.Fatalf("TVmaze requests = %d, want 1", got)
			}
		})
	}
}

type officialTVDBFixture struct {
	core.MetadataSource
	configured bool
	lookups    int
	ids        core.IDs
	err        error
}

func (f *officialTVDBFixture) ID() core.MetadataSourceID { return core.MetadataTVDB }
func (f *officialTVDBFixture) Configured() bool          { return f.configured }
func (f *officialTVDBFixture) ShowExternalIDs(_ context.Context, _ int64) (core.IDs, error) {
	f.lookups++
	return f.ids, f.err
}

func TestVerifyTVDBAliasThroughConfiguredSource(t *testing.T) {
	const unmapped = `{"externals":{"thetvdb":335985,"imdb":null}}`
	const wrong = `{"externals":{"thetvdb":335985,"imdb":"tt99999"}}`
	match := core.IDs{TVDB: 335985, TMDB: 93392, IMDB: "tt7826108"}
	cases := []struct {
		name         string
		status       int
		body         string
		unconfigured bool
		ids          core.IDs
		sourceErr    error
		lookups      int
		verified     bool
	}{
		{name: "missing TVmaze show", status: 404, ids: match, lookups: 1, verified: true},
		{name: "missing TVmaze IMDb link", status: 200, body: unmapped, ids: core.IDs{TVDB: 335985, TMDB: 93392}, lookups: 1, verified: true},
		{name: "no TheTVDB key", status: 404, unconfigured: true, ids: match},
		{name: "TVmaze matches", status: 200, body: raisingDionTVmaze, verified: true},
		{name: "TVmaze identifies a different show", status: 200, body: wrong, ids: match},
		{name: "TVmaze unavailable", status: 503, ids: match},
		{name: "TheTVDB unavailable", status: 404, lookups: 1, sourceErr: errors.New("fixture unavailable")},
		{name: "TheTVDB IDs disagree", status: 404, lookups: 1, ids: core.IDs{TVDB: 335985, TMDB: 93392, IMDB: "tt99999"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mazeLookups atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tv/93392":
					fmt.Fprint(w, `{"id":93392,"external_ids":{"imdb_id":"tt7826108","tvdb_id":473968}}`)
				case "/find/335985":
					fmt.Fprint(w, `{}`)
				case "/lookup/shows":
					mazeLookups.Add(1)
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				default:
					t.Errorf("unexpected lookup %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			official := &officialTVDBFixture{configured: !tc.unconfigured, ids: tc.ids, err: tc.sourceErr}
			a := &App{
				tmdb:            tmdb.New("test-key", quietLog(), tmdb.WithBaseURL(srv.URL), tmdb.WithMaxRetries(0)),
				metadataSources: core.NewMetadataSources(official),
			}
			reported := core.IDs{TVDB: 335985, IMDB: "tt7826108"}
			expected := core.IDs{TVDB: 473968, TMDB: 93392, IMDB: "tt7826108"}
			for range 2 {
				verdict, err := a.verifyTitleIDsWithTVmaze(t.Context(), core.TypeShow, reported, expected, srv.URL)
				if tc.verified {
					if verdict != resolver.TitleIDVerified || err != nil {
						t.Fatalf("verdict=%v err=%v, want verified", verdict, err)
					}
				} else if verdict != resolver.TitleIDConflict || err == nil {
					t.Fatalf("verdict=%v err=%v, want unverified conflict", verdict, err)
				}
			}
			if official.lookups != tc.lookups || mazeLookups.Load() != 1 {
				t.Fatalf("TVDB lookups=%d want=%d, TVmaze lookups=%d want=1", official.lookups, tc.lookups, mazeLookups.Load())
			}
		})
	}
}

func TestTVmazeVerificationWithoutExpectedIMDbOrTVDB(t *testing.T) {
	var mazeLookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tv/93392":
			fmt.Fprint(w, `{"id":93392,"external_ids":{}}`)
		case "/find/335985":
			fmt.Fprint(w, `{}`)
		case "/lookup/shows":
			mazeLookups.Add(1)
			fmt.Fprint(w, raisingDionTVmaze)
		default:
			t.Errorf("unexpected lookup %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, tc := range []struct {
		name string
		tmdb int64
		want resolver.TitleIDVerdict
		err  error
	}{
		{"official TMDB match", 93392, resolver.TitleIDVerified, nil},
		{"official TMDB mismatch", 93393, resolver.TitleIDConflict, errTVmazeUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			official := &officialTVDBFixture{configured: true, ids: core.IDs{TVDB: 335985, TMDB: tc.tmdb, IMDB: "tt7826108"}}
			a := &App{
				tmdb:            tmdb.New("test-key", quietLog(), tmdb.WithBaseURL(srv.URL), tmdb.WithMaxRetries(0)),
				metadataSources: core.NewMetadataSources(official),
			}
			reported := core.IDs{TVDB: 335985}
			expected := core.IDs{TMDB: 93392}
			verdict, err := a.verifyTitleIDsWithTVmaze(t.Context(), core.TypeShow, reported, expected, srv.URL)
			if verdict != tc.want || !errors.Is(err, tc.err) || official.lookups != 1 {
				t.Fatalf("verify = %v, %v with %d official lookups; want %v, %v with one lookup", verdict, err, official.lookups, tc.want, tc.err)
			}
		})
	}
	if got := mazeLookups.Load(); got != 0 {
		t.Errorf("TVmaze received %d lookups without an expected IMDb ID", got)
	}
}
