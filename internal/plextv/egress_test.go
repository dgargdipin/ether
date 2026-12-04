package plextv

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/egress"
)

func TestPlexAccountClientsFollowOnlyPlexTVRoute(t *testing.T) {
	proxy, _ := url.Parse("http://proxy.example:3128")
	previous := egress.Current()
	t.Cleanup(func() { egress.Set(previous) })

	client, err := New(Options{Identity: Identity{Product: "Ether", ClientIdentifier: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	mainTransport, ok := client.hc.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("main transport = %T", client.hc.Transport)
	}
	presence := NewPresence(PresenceOptions{Client: client})
	presenceTransport, ok := presence.o.StreamClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("presence transport = %T", presence.o.StreamClient.Transport)
	}

	requests := []*http.Request{
		mustPlexRequest(t, "https://plex.tv/api/v2/pins"),
		mustPlexRequest(t, "https://plex.tv/api/claim/token.json"),
		mustPlexRequest(t, "https://plex.tv/api/claim/exchange"),
		mustPlexRequest(t, "https://plex.tv/devices.xml"),
		mustPlexRequest(t, "https://plex.tv/api/v2/resources"),
		mustPlexRequest(t, "https://servers.plex.tv/api/v2/server/access_tokens"),
		mustPlexRequest(t, "https://servers.plex.tv/api/v2/server/users"),
		mustPlexRequest(t, "https://servers.plex.tv/api/v2/devices/test/certificate/subject"),
		mustPlexRequest(t, "https://servers.plex.tv/api/v2/devices/test/certificate/csr"),
		mustPlexRequest(t, "https://servers.plex.tv/api/v2/devices/test/certificate/download"),
		mustPlexRequest(t, "https://plex.tv/api/downloads/5.json"),
		mustPlexRequest(t, "https://community.plex.tv/api"),
	}
	for _, policy := range []struct {
		name string
		p    egress.Policy
		want bool
	}{
		{name: "route off", p: egress.Policy{Enabled: true, Proxy: proxy}},
		{name: "other routes on", p: egress.Policy{Enabled: true, Proxy: proxy, Indexers: true, Debrid: true, Usenet: true, Metadata: true, Extras: true}},
		{name: "Plex account route", p: egress.Policy{Enabled: true, Proxy: proxy, PlexTV: true}, want: true},
	} {
		t.Run(policy.name, func(t *testing.T) {
			egress.Set(policy.p)
			for _, req := range requests {
				assertPlexProxy(t, mainTransport.Proxy, req, proxy, policy.want)
			}
			assertPlexProxy(t, presenceTransport.Proxy, mustPlexRequest(t, "https://pubsub01.plex.bz/sub/eventsource/1/server"), proxy, policy.want)
		})
	}
}

func TestPlexAccountCallsUseProxyOnlyWhenRouteEnabled(t *testing.T) {
	previous := egress.Current()
	t.Cleanup(func() { egress.Set(previous) })

	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		switch r.URL.Path {
		case "/api/v2/pins":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":42,"code":"ABCD"}`))
		case "/api/claim/token.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"claim-test"}`))
		case "/api/v2/server/access_tokens":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<MediaContainer></MediaContainer>`))
		case "/api/v2/devices/test/certificate/subject":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<subject commonName="*.0123456789abcdef0123456789abcdef.plex.direct"/>`))
		case "/api/downloads/5.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"computer":{"Linux":{"version":"1.43.4.9999-abcdef"}}}`))
		case "/api":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"allFriendsV2":[]}}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer proxySrv.Close()
	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}

	client, err := New(Options{
		BaseURL:      "http://plex.example.invalid",
		Identity:     Identity{Product: "Ether", ClientIdentifier: "test"},
		RetryBackoff: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	community := &CommunityClient{URL: "http://community.example.invalid/api", MaxRetries: -1}

	egress.Set(egress.Policy{Enabled: true, Proxy: proxyURL, Debrid: true, Usenet: true, Metadata: true})
	ctx := context.Background()
	if _, err := client.CreatePIN(ctx); err == nil {
		t.Fatal("CreatePIN unexpectedly succeeded without PlexTV route")
	}
	if _, err := LatestPublicVersion(ctx, nil, "http://plex.example.invalid/api/downloads/5.json"); err == nil {
		t.Fatal("LatestPublicVersion unexpectedly succeeded without PlexTV route")
	}
	if _, err := community.Friends(ctx, "tok"); err == nil {
		t.Fatal("CommunityClient.Friends unexpectedly succeeded without PlexTV route")
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy hits with PlexTV off = %d, want 0", proxyHits.Load())
	}

	egress.Set(egress.Policy{Enabled: true, Proxy: proxyURL, PlexTV: true})
	if _, err := client.CreatePIN(ctx); err != nil {
		t.Fatalf("CreatePIN via proxy: %v", err)
	}
	if _, err := client.ClaimToken(ctx, "owner-tok"); err != nil {
		t.Fatalf("ClaimToken via proxy: %v", err)
	}
	if _, err := client.AccessTokens(ctx, "server-tok"); err != nil {
		t.Fatalf("AccessTokens via proxy: %v", err)
	}
	if _, _, err := client.CertificateSubject(ctx, "server-tok"); err != nil {
		t.Fatalf("CertificateSubject via proxy: %v", err)
	}
	if _, err := LatestPublicVersion(ctx, nil, "http://plex.example.invalid/api/downloads/5.json"); err != nil {
		t.Fatalf("LatestPublicVersion via proxy: %v", err)
	}
	if _, err := community.Friends(ctx, "owner-tok"); err != nil {
		t.Fatalf("CommunityClient.Friends via proxy: %v", err)
	}
	if proxyHits.Load() != 6 {
		t.Fatalf("proxy hits with PlexTV on = %d, want 6", proxyHits.Load())
	}
}

func mustPlexRequest(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func assertPlexProxy(t *testing.T, selectProxy func(*http.Request) (*url.URL, error), req *http.Request, want *url.URL, routed bool) {
	t.Helper()
	got, err := selectProxy(req)
	if err != nil {
		t.Fatal(err)
	}
	if routed && (got == nil || got.String() != want.String()) {
		t.Fatalf("%s proxy = %v, want %v", req.URL, got, want)
	}
	if !routed && got != nil {
		t.Fatalf("%s unexpectedly proxied through %v", req.URL, got)
	}
}
