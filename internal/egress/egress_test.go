package egress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestEnvironmentProxyBypass(t *testing.T) {
	// net/http caches the environment proxy on first use in a process.
	if os.Getenv("ETHER_TEST_ENVIRONMENT_PROXY") != "1" {
		t.Setenv("ETHER_TEST_ENVIRONMENT_PROXY", "1")
		t.Setenv("HTTP_PROXY", "http://proxy.example:8080")
		t.Setenv("HTTPS_PROXY", "http://proxy.example:8443")
		t.Setenv("NO_PROXY", "environment.example")
		t.Setenv("REQUEST_METHOD", "")
		cmd := exec.Command(os.Args[0], "-test.run=^TestEnvironmentProxyBypass$")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("proxy test subprocess: %v\n%s", err, out)
		}
		return
	}

	Set(Policy{Bypass: []string{".Owner.Example."}})
	for raw, want := range map[string]string{
		"http://owner.example/":          "",
		"https://sub.owner.example:443/": "",
		"http://environment.example/":    "",
		"https://environment.example/":   "",
		"http://not-owner.example/":      "http://proxy.example:8080",
		"https://ordinary.example/":      "http://proxy.example:8443",
		"http://192.168.0.42/":           "http://proxy.example:8080",
	} {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		u, err := ProxyFunc(CapDirect)(req)
		got := ""
		if u != nil {
			got = u.String()
		}
		if err != nil || got != want {
			t.Errorf("%s: proxy = %q, err = %v, want %q", raw, got, err, want)
		}
	}
}

func TestRouteMatrix(t *testing.T) {
	var hits int
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	u, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	prev := Current()
	t.Cleanup(func() { Set(prev) })

	Set(Policy{Enabled: true, Proxy: u, Indexers: true, Stremio: true, LiveTV: true, Debrid: true, Usenet: true})
	if err := get(CapIndexers, "http://indexer.example/search"); err != nil {
		t.Fatal(err)
	}
	if hits != 1 {
		t.Fatalf("indexer hits %d", hits)
	}
	if err := get(CapLiveTV, "http://provider.example/live"); err != nil {
		t.Fatal(err)
	}
	if hits != 2 {
		t.Fatalf("Live TV hits %d", hits)
	}
	before := hits
	_ = get(CapDirect, "http://indexer.example/plex")
	_ = get(CapMetadata, "http://indexer.example/meta")
	if hits != before {
		t.Fatalf("direct or metadata used the proxy: %d -> %d", before, hits)
	}

	// Live TV alone through the proxy; add-ons stay direct.
	Set(Policy{Enabled: true, Proxy: u, LiveTV: true})
	if err := get(CapLiveTV, "http://provider.example/live"); err != nil {
		t.Fatal(err)
	}
	_ = get(CapStremio, "http://indexer.example/addon")
	if hits != before+1 {
		t.Fatalf("Live TV-only route hits %d, want %d", hits, before+1)
	}
	before = hits

	Set(Policy{Enabled: true, Proxy: u, Metadata: true})
	if err := get(CapMetadata, "http://indexer.example/meta"); err != nil {
		t.Fatal(err)
	}
	if hits != before+1 {
		t.Fatalf("metadata opt-in hits %d", hits)
	}
	before = hits

	// A Plex-account-only deployment must not carry any media/source route.
	Set(Policy{Enabled: true, Proxy: u, PlexTV: true})
	if err := get(CapPlexTV, "http://plex.tv/api/v2/resources"); err != nil {
		t.Fatal(err)
	}
	for _, cap := range []Capability{CapDirect, CapIndexers, CapStremio, CapPlugins, CapDebrid, CapUsenet, CapLiveTV, CapMetadata, CapExtras} {
		_ = get(cap, "http://stream.example/media")
	}
	if conn, err := Dial(context.Background(), "tcp", "news.example.invalid:563"); err == nil {
		_ = conn.Close()
	}
	if hits != before+1 {
		t.Fatalf("Plex account route carried debrid, Usenet or stream relay traffic: %d -> %d", before, hits)
	}

	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer local.Close()
	before = hits
	if err := get(CapIndexers, local.URL); err != nil {
		t.Fatal(err)
	}
	if hits != before {
		t.Fatal("loopback was proxied")
	}
}

func TestBypassAndNoProxyForInClusterHosts(t *testing.T) {
	prev := Current()
	t.Cleanup(func() { Set(prev) })

	envProxy := "http://env-proxy.example:3128"
	t.Setenv("HTTP_PROXY", envProxy)
	t.Setenv("HTTPS_PROXY", envProxy)
	t.Setenv("NO_PROXY", ".svc.cluster.local,metadata.internal,10.42.0.0/16")

	mustReq := func(raw string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}

	// Policy disabled: outbound.bypass and NO_PROXY extend standard environment proxy behavior.
	disabled := Policy{Enabled: false, Bypass: []string{"cache.local"}}
	for _, target := range []string{
		"http://10.42.0.15:8080/3/movie/1",
		"http://127.0.0.1:9000/v4/login",
		"http://tmdb.metadata.svc.cluster.local:8080/3/movie/1",
		"http://metadata.internal/sync/watched",
		"http://tmdb.cache.local/3/movie/1",
	} {
		got, err := disabled.selectProxy(mustReq(target), CapMetadata)
		if err != nil || got != nil {
			t.Fatalf("disabled selectProxy(%q) = (%v, %v), want direct", target, got, err)
		}
	}
	if got, err := disabled.selectProxy(mustReq("https://api.themoviedb.org/3/movie/1"), CapMetadata); err != nil || got == nil || got.String() != envProxy {
		t.Fatalf("disabled public selectProxy = (%v, %v), want %s", got, err, envProxy)
	}

	// Policy enabled with Metadata routed: private IPs, outbound.bypass, and NO_PROXY still stay direct.
	cfgProxy, err := url.Parse("http://configured-proxy.example:8888")
	if err != nil {
		t.Fatal(err)
	}
	enabled := Policy{Enabled: true, Proxy: cfgProxy, Metadata: true, Bypass: []string{"cache.local"}}
	for _, target := range []string{
		"http://10.42.0.15:8080/3/movie/1",
		"http://tmdb.metadata.svc.cluster.local:8080/3/movie/1",
		"http://tmdb.cache.local/3/movie/1",
	} {
		got, err := enabled.selectProxy(mustReq(target), CapMetadata)
		if err != nil || got != nil {
			t.Fatalf("enabled selectProxy(%q) = (%v, %v), want direct", target, got, err)
		}
		gotURL, err := enabled.ProxyURL(CapMetadata, target)
		if err != nil || gotURL != nil {
			t.Fatalf("enabled ProxyURL(%q) = (%v, %v), want direct", target, gotURL, err)
		}
	}
	if got, err := enabled.selectProxy(mustReq("https://api.themoviedb.org/3/movie/1"), CapMetadata); err != nil || got == nil || got.String() != cfgProxy.String() {
		t.Fatalf("enabled public selectProxy = (%v, %v), want %s", got, err, cfgProxy)
	}
}

func TestFailClosedDoesNotDialDirect(t *testing.T) {
	prev := Current()
	t.Cleanup(func() { Set(prev) })
	Set(Policy{Enabled: true, Indexers: true})
	err := get(CapIndexers, "http://indexer.example/search")
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err %v, want not configured", err)
	}
}

func get(cap Capability, raw string) error {
	c := Client(cap, time.Second)
	resp, err := c.Get(raw)
	if resp != nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	return err
}

func TestOperatorCredentialProxySelection(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://ambient.example:8080")
	t.Setenv("HTTPS_PROXY", "http://ambient.example:8443")
	t.Setenv("NO_PROXY", "bypass.example")
	t.Setenv("REQUEST_METHOD", "")
	old := Current()
	t.Cleanup(func() { Set(old) })
	Set(Policy{Enabled: true, Metadata: true, Proxy: &url.URL{Scheme: "http", Host: "owner.example:8080"}})
	for _, tc := range []struct {
		name, target, route, want string
		operator, wantError       bool
	}{
		{name: "owner", target: "https://service.example", want: "http://owner.example:8080"},
		{name: "operator HTTP direct", target: "http://service.example", operator: true},
		{name: "operator HTTPS direct", target: "https://service.example", operator: true},
		{name: "operator proxy", target: "https://service.example", route: "socks5://operator.example:8080", want: "socks5://operator.example:8080", operator: true},
		{name: "operator opt-in", target: "https://service.example", route: "environment", want: "http://ambient.example:8443", operator: true},
		{name: "operator bypass", target: "https://bypass.example", route: "http://operator.example:8080", operator: true},
		{name: "invalid operator route", target: "https://service.example", route: "invalid", operator: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ETHER_OPERATOR_PROXY", tc.route)
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			if tc.operator {
				req = req.WithContext(WithOperatorCredential(req.Context()))
			}
			proxy, err := ProxyFunc(CapMetadata)(req)
			got := ""
			if proxy != nil {
				got = proxy.String()
			}
			if (err != nil) != tc.wantError || got != tc.want {
				t.Fatalf("proxy = %q, err = %v, want %q (error %v)", got, err, tc.want, tc.wantError)
			}
		})
	}
	t.Setenv("ETHER_OPERATOR_PROXY", "")
	Set(Policy{})
	req := httptest.NewRequest(http.MethodGet, "https://service.example", nil)
	if proxy, err := ProxyFunc(CapMetadata)(req.WithContext(WithOperatorCredential(req.Context()))); proxy != nil || err != nil {
		t.Fatalf("operator inherited ambient proxy with owner policy disabled: %v, %v", proxy, err)
	}
}

func TestPluginSourceRouteSelection(t *testing.T) {
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	proxyURL := &url.URL{Scheme: "socks5h", Host: "proxy.example:1080"}
	for _, tc := range []struct {
		name    string
		source  Capability
		policy  Policy
		proxied bool
		fails   bool
	}{
		{name: "debrid cache hint", source: CapDebrid, policy: Policy{Debrid: true}, proxied: true},
		{name: "plugin indexer", source: CapIndexers, policy: Policy{Indexers: true}, proxied: true},
		{name: "Usenet source", source: CapUsenet, policy: Policy{Usenet: true}, proxied: true},
		{name: "existing Stremio route", source: CapDebrid, policy: Policy{Stremio: true}, proxied: true},
		{name: "unrelated source", source: CapIndexers, policy: Policy{Debrid: true}},
		{name: "explicit bypass", source: CapDebrid, policy: Policy{Debrid: true, Bypass: []string{"source.example"}}},
		{name: "missing proxy", source: CapDebrid, policy: Policy{Debrid: true}, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.policy
			p.Enabled = true
			if !tc.fails {
				p.Proxy = proxyURL
			}
			req := httptest.NewRequest(http.MethodPost, "https://source.example/cache", nil)
			req = req.WithContext(WithPluginSourceRoute(req.Context(), tc.source))
			for _, selectProxy := range []func(Capability, *http.Request) (*url.URL, error){
				func(cap Capability, req *http.Request) (*url.URL, error) {
					return p.selectProxy(req, cap)
				},
				p.ExplicitProxy,
			} {
				got, err := selectProxy(CapPlugins, req)
				if errors.Is(err, ErrNotConfigured) != tc.fails || (err != nil && !tc.fails) {
					t.Fatalf("proxy route error = %v, want missing proxy %v", err, tc.fails)
				}
				var want *url.URL
				if tc.proxied {
					want = proxyURL
				}
				if got != want {
					t.Fatalf("proxy = %v, want %v", got, want)
				}
			}
		})
	}
}
