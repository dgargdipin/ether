package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestDebridgeCacheCheck(t *testing.T) {
	var batches atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		batches.Add(1)
		if r.Method != "POST" || r.URL.RequestURI() != "/v1/cache/check" || r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Errorf("cache request: %s %s", r.Method, r.URL)
		}
		body, err := io.ReadAll(r.Body)
		var in struct {
			Items     []string `json:"items"`
			Consumer  string   `json:"consumer"`
			WithFiles bool     `json:"with_files"`
		}
		d := json.NewDecoder(strings.NewReader(string(body)))
		d.DisallowUnknownFields()
		if err != nil || d.Decode(&in) != nil || len(body) > 1<<20 || len(in.Items) > 5000 || in.Consumer != "public" || !in.WithFiles {
			t.Errorf("invalid cache request, %d bytes, %d items", len(body), len(in.Items))
		}
		results := make([]map[string]any, 0, len(in.Items))
		for i, item := range in.Items {
			results = append(results, map[string]any{"item": item, "cached": i%3 == 0, "degraded": i%3 == 2,
				"files": []map[string]any{{"path": "Episode.mkv", "size": 123, "idx": 42}}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results, "degraded_kinds": []string{"upstream"}})
	}))
	defer srv.Close()
	p := newDebridge(testKey, fastOpts(srv.URL))
	ctx := context.Background()
	first := []string{strings.ToUpper(testHash), strings.Repeat("cd", 20), strings.Repeat("ef", 20), strings.ToUpper(testHash)}
	hits, err := p.CheckCached(ctx, first)
	if err != nil || VerdictOf(hits, first[0]) != CacheCached || VerdictOf(hits, first[1]) != CacheNotCached || VerdictOf(hits, first[2]) != CacheUnknown {
		t.Fatalf("verdicts: %v, %v", hits, err)
	}
	for _, tc := range []struct {
		items []string
	}{
		{slices.Repeat([]string{testHash}, 5001)},
		{slices.Repeat([]string{bareMagnet(testHash) + "&dn=" + strings.Repeat("<", 1200)}, 200)},
	} {
		batches.Store(0)
		got, err := p.cacheCheck(ctx, tc.items)
		if err != nil || len(got) != len(tc.items) || batches.Load() != 2 {
			t.Fatalf("batching: %d answers across %d requests, %v", len(got), batches.Load(), err)
		}
		for i, result := range got {
			if result.Item != tc.items[i] {
				t.Fatalf("wrong item at position %d", i)
			}
		}
	}
}

func TestDebridgeStreams(t *testing.T) {
	var requests atomic.Int64
	var ttl atomic.Int64
	ttl.Store(3600)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.RequestURI() != "/v1/streams" || r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Errorf("stream request: %s %s", r.Method, r.URL)
		}
		var args map[string]string
		if err := json.NewDecoder(r.Body).Decode(&args); err != nil || len(args) != 2 || args["consumer"] != "public" || args["src"] != bareMagnet(testHash) {
			t.Errorf("stream args: %v, %v", args, err)
		}
		a := `{"path":"Season/Show.S01E01.mkv","size":3000000,"link":"https://cdn.example/ep1"}`
		b := `{"path":"Season/Show.S01E02.mkv","size":3000000,"link":"https://cdn.example/ep2"}`
		if requests.Add(1)%2 == 0 {
			a, b = b, a
		}
		fmt.Fprintf(w, `{"link":"https://cdn.example/default","redirectable":false,"ttl_seconds":%d,"files":[{"path":"text.txt","link":"https://cdn.example/text","size":1},{"path":"empty.mkv","link":"","size":7},%s,%s]}`, ttl.Load(), a, b)
	}))
	defer srv.Close()
	now := time.Now()
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "db", Kind: config.DebridDebridge, Enabled: true, BaseURL: srv.URL, APIKey: testKey}}}
	s := NewService(cfg, Options{Now: func() time.Time { return now }})
	ctx := context.Background()
	idx := 0
	rel := core.Release{ID: "pack", InfoHash: testHash, MagnetURL: testHash, Target: &core.ReleaseTarget{FileIndex: &idx, ExactFile: "Season/Show.S01E02.mkv"}}
	raw, err := s.Acquire(ctx, rel)
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(raw)
	if err != nil || p.URL != "https://cdn.example/ep2" || !p.Expires.Equal(now.Add(time.Hour)) || requests.Load() != 1 {
		t.Fatalf("acquire: %+v, %v; %d requests", p, err, requests.Load())
	}
	legacy := p
	legacy.Link = p.URL
	decoded, err := DecodePayload(legacy.Encode())
	if err != nil || decoded.URL != "" || decoded.Link != "" || decoded.Path != p.Path {
		t.Fatalf("legacy descriptor retained an assumed link: %+v, %v", decoded, err)
	}
	ttl.Store(0)
	refreshed, err := s.Refresh(ctx, p, true)
	if err != nil || refreshed.URL != p.URL || !refreshed.noCache || !refreshed.Expires.IsZero() || strings.Contains(string(refreshed.Encode()), p.URL) {
		t.Fatalf("zero TTL refresh: %+v, %v", refreshed, err)
	}
	eng := newFixtureEngine(s, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache()})
	defer eng.Close()
	for i := range 2 {
		source, err := eng.Open(ctx, rel.ID, refreshed.Encode())
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := source.(core.DirectURLSource).DirectURL(); ok {
			t.Error("Debridge link exposed to the client")
		}
		source.Close()
		if requests.Load() != int64(i+3) {
			t.Errorf("expected a fresh stream link on each open, got %d requests", requests.Load())
		}
	}
}

func TestDebridgeStreamFailures(t *testing.T) {
	cases := []struct {
		code   string
		status int
		reason string
		want   error
	}{
		{"unauthenticated", 401, "", ErrAuth},
		{"insufficient_scope", 403, "", ErrAuth},
		{"user_disabled", 403, "", ErrAuth},
		{"quota_exceeded", 403, "", errDebridgeQuota},
		{"no_upstream_configured", 412, "", errDebridgeNoUpstream},
		{"rate_limited", 429, "", ErrRateLimited},
		{"try_again", 503, "", ErrRateLimited},
		{"no_capacity", 503, "", ErrRateLimited},
		{"not_cached", 502, "content_refused", core.ErrNotCached},
		{"upstream_error", 502, "upstream_rejected", nil},
		{"", 200, "not_cached_slate", core.ErrNotCached},
		{"", 200, "provider_auth_failed", ErrAuth},
		{"", 200, "provider_auth_blocked", ErrAuth},
		{"", 200, "provider_premium_expired", ErrAuth},
		{"", 200, "provider_plan_restricted", ErrAuth},
		{"", 200, "verify_timeout", ErrTransient},
		{"", 200, "stream_cap", ErrTransient},
		{"", 200, "plan_cap", ErrTransient},
	}
	for _, tc := range cases {
		t.Run(tc.code+tc.reason, func(t *testing.T) {
			var hits atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Retry-After", "45")
				w.WriteHeader(tc.status)
				if tc.code == "" {
					fmt.Fprintf(w, `{"transient":true,"transient_reason":%q,"link":"https://cdn.example/slate"}`, tc.reason)
				} else {
					fmt.Fprintf(w, `{"error":%q,"reason":%q,"message":"misleading private message"}`, tc.code, tc.reason)
				}
			}))
			defer srv.Close()
			opts := fastOpts(srv.URL)
			now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
			opts.Now = func() time.Time { return now }
			p := newDebridge(testKey, opts)
			ctx := context.Background()
			acq, err := p.Acquire(ctx, acquireReq(true))
			if acq != nil || err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || strings.Contains(err.Error(), "misleading private message") || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("acquire: %+v, %v", acq, err)
			}
			if tc.want == ErrRateLimited || tc.want == errDebridgeQuota {
				until := now.Add(90 * time.Second)
				if tc.code == "rate_limited" {
					until = now.Add(45 * time.Second)
				}
				if tc.want == errDebridgeQuota {
					until = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				}
				now = until.Add(-time.Second)
				_, _ = p.Acquire(ctx, acquireReq(true))
				if hits.Load() != 1 {
					t.Fatal("retried during the pause")
				}
				now = until
				_, _ = p.Acquire(ctx, acquireReq(true))
				if hits.Load() != 2 {
					t.Fatal("request did not resume after the pause")
				}
			}
		})
	}
}

func TestDebridgeAccountHealth(t *testing.T) {
	var unavailable atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/v1/account" || r.Header.Get("Authorization") != "Bearer "+testKey {
			t.Errorf("account request: %s %s", r.Method, r.URL)
		}
		fmt.Fprintf(w, `{"customer_id":"owner","byte_cap_per_month":null,"limit_used":1,"premium_until":1,"byo_upstreams":[{"label":"backup","enabled":true,"cooldown":true,"cooldown_reason":"premium_expired"},{"label":"primary","enabled":%t,"cooldown":false}]}`, !unavailable.Load())
	}))
	defer srv.Close()
	p := newDebridge(testKey, fastOpts(srv.URL))
	a, err := p.Account(context.Background())
	if err != nil || !a.Premium || !a.Expires.IsZero() || a.User != "owner" || !strings.Contains(a.Warning, "premium_expired") {
		t.Fatalf("account: %+v, %v", a, err)
	}
	unavailable.Store(true)
	_, err = p.Account(context.Background())
	if err == nil || !strings.Contains(err.Error(), "premium_expired") {
		t.Fatalf("account: %v", err)
	}
}

func TestExcludedProviderCannotOpenSavedLink(t *testing.T) {
	config.SetDebridKindAllowedFunc(func(kind string) bool { return kind == config.DebridDebridge })
	t.Cleanup(func() { config.SetDebridKindAllowedFunc(nil) })
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "old", Kind: config.DebridRealDebrid, Enabled: true, APIKey: testKey}}}
	s := NewService(cfg, Options{NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) {
		t.Fatal("excluded provider constructed")
		return nil, nil
	}})
	if s.Enabled() || len(s.Config().Providers) != 1 {
		t.Fatal("saved provider should remain configured and inactive")
	}
	e := newFixtureEngine(s, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache()})
	defer e.Close()
	p := Payload{Provider: "old", Kind: config.DebridRealDebrid, InfoHash: testHash, Path: "movie.mkv", Size: 10, URL: "https://cdn.example/saved", Expires: time.Now().Add(time.Hour)}
	src, err := e.Open(context.Background(), "movie", p.Encode())
	if src != nil || !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("opened blocked payload: %v, %v", src, err)
	}
}

func TestDebridgeListingFallsBackAndSlatesStayUnsaved(t *testing.T) {
	var fileList, slate, noUpstream atomic.Bool
	var streams atomic.Int64
	slate.Store(true)
	fileList.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/cache/check":
			files := "[]"
			if fileList.Load() {
				files = `[{"path":"Show.S01E01.mkv","size":100,"idx":42}]`
			}
			fmt.Fprintf(w, `{"results":[{"item":%q,"cached":true,"degraded":false,"files":%s}]}`, testHash, files)
		case "/v1/account":
			fmt.Fprint(w, `{"byo_upstreams":[{"enabled":true,"cooldown":false}]}`)
		case "/v1/streams":
			streams.Add(1)
			switch {
			case noUpstream.Load():
				w.WriteHeader(http.StatusPreconditionFailed)
				fmt.Fprint(w, `{"error":"no_upstream_configured"}`)
			case slate.Load():
				fmt.Fprint(w, `{"transient":true,"transient_reason":"not_cached_slate","files":[{"path":"Show.S01E01.mkv","size":100,"link":"https://cdn.example/slate"}]}`)
			default:
				fmt.Fprint(w, `{"files":[{"path":"Show.S01E01.mkv","size":100,"link":"https://cdn.example/episode"}],"ttl_seconds":0}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	pc := config.DebridProvider{ID: "db", Kind: config.DebridDebridge, Enabled: true, BaseURL: srv.URL, APIKey: testKey}
	s := NewService(config.Debrid{Providers: []config.DebridProvider{pc}}, Options{})
	rel := core.Release{ID: "list", InfoHash: testHash}
	ctx := context.Background()
	files, err := s.ListReleaseFiles(ctx, rel)
	if err != nil || len(files) != 1 || files[0].Index != 0 || streams.Load() != 0 {
		t.Fatalf("best-effort listing: %+v, %v, %d stream requests", files, err, streams.Load())
	}
	fileList.Store(false)
	for range 2 {
		got, err := s.Acquire(ctx, rel)
		if len(got) != 0 || !errors.Is(err, core.ErrNotCached) {
			t.Fatalf("slate resolve: %s, %v", got, err)
		}
	}
	if st := s.Stats()[0]; streams.Load() != 2 || st.Cached != 0 || st.NotCached != 2 {
		t.Fatalf("slate persisted or counted as a successful resolve: %+v, %d stream requests", st, streams.Load())
	}
	slate.Store(false)
	files, err = s.ListReleaseFiles(ctx, rel)
	if err != nil || len(files) != 1 || files[0].Path != "Show.S01E01.mkv" || streams.Load() != 3 {
		t.Fatalf("stream fallback: %+v, %v, %d stream requests", files, err, streams.Load())
	}
	noUpstream.Store(true)
	for range 2 {
		if _, err := s.Acquire(ctx, rel); !errors.Is(err, errDebridgeNoUpstream) {
			t.Fatalf("no upstream: %v", err)
		}
	}
	if streams.Load() != 4 {
		t.Fatalf("retried without an upstream, %d stream requests", streams.Load())
	}
	noUpstream.Store(false)
	if err := s.Test(ctx, pc); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Acquire(ctx, rel); err != nil || streams.Load() != 5 {
		t.Fatalf("account health did not clear the failure: %v, %d stream requests", err, streams.Load())
	}
}

func TestDebridDefaultAddressForSavedAccountAndTest(t *testing.T) {
	for _, tc := range []struct {
		name, locked        string
		custom, wantDefault bool
	}{
		{name: "existing empty address", wantDefault: true},
		{name: "owner override", custom: true},
		{name: "locked override", locked: "true", custom: true, wantDefault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var builtIn, custom atomic.Int64
			accountServer := func(requests *atomic.Int64) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/account" || r.Header.Get("Authorization") != "Bearer "+testKey {
						t.Errorf("unexpected account request %s", r.URL.Path)
					}
					requests.Add(1)
					_, _ = io.WriteString(w, `{"username":"account","byo_upstreams":[{"enabled":true}]}`)
				}))
			}
			defaultServer, customServer := accountServer(&builtIn), accountServer(&custom)
			defer defaultServer.Close()
			defer customServer.Close()
			t.Setenv(config.DebridDefaultURLsEnv, "debridge="+defaultServer.URL)
			t.Setenv(config.DebridDefaultURLsLockedEnv, tc.locked)
			provider := config.DebridProvider{ID: "db", Kind: config.DebridDebridge, Enabled: true, APIKey: testKey}
			if tc.custom {
				provider.BaseURL = customServer.URL
			}
			svc := NewService(config.Debrid{Providers: []config.DebridProvider{provider}}, Options{})
			entry := svc.entryByID(provider.ID)
			if entry == nil || entry.p == nil {
				t.Fatal("saved account did not construct")
			}
			if _, err := entry.p.Account(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := svc.Test(t.Context(), provider); err != nil {
				t.Fatal(err)
			}
			if tc.wantDefault && (builtIn.Load() != 2 || custom.Load() != 0) ||
				!tc.wantDefault && (custom.Load() != 2 || builtIn.Load() != 0) {
				t.Fatalf("default requests %d, custom requests %d", builtIn.Load(), custom.Load())
			}
		})
	}
}

func TestDebridgeAcquiresListedFileByIndex(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/cache/check":
			fmt.Fprintf(w, `{"results":[{"item":%q,"cached":true,"degraded":false,"files":[{"path":"03.flac","size":300,"idx":30},{"path":"01.flac","size":100,"idx":10},{"path":"02.flac","size":200,"idx":20}]}]}`, testHash)
		case "/v1/streams":
			io.WriteString(w, `{"ttl_seconds":3600,"files":[{"path":"03.flac","size":300,"link":"https://cdn.example/03"},{"path":"01.flac","size":100},{"path":"02.flac","size":200,"link":"https://cdn.example/02"}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "db", Kind: config.DebridDebridge, Enabled: true, BaseURL: srv.URL, APIKey: testKey}}}
	s := NewService(cfg, Options{})
	rel := core.Release{ID: "album", InfoHash: testHash}
	files, err := s.ListReleaseFiles(t.Context(), rel)
	if err != nil || len(files) != 3 || files[1].Path != "02.flac" {
		t.Fatalf("listed files = %+v, %v", files, err)
	}
	rel.Target = &core.ReleaseTarget{FileIndex: &files[1].Index, AllowNonVideo: true}
	raw, err := s.Acquire(t.Context(), rel)
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePayload(raw)
	if err != nil || p.Path != "02.flac" || p.URL != "https://cdn.example/02" {
		t.Fatalf("acquired %+v, %v", p, err)
	}
	rel.Target.FileIndex = &files[0].Index
	if _, err := s.Acquire(t.Context(), rel); !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("index for unlinked file should fail selection: %v", err)
	}
}
