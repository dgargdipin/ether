package remote

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/egress"
)

func TestCheckEgressReportsPlexAccountAddress(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("198.51.100.20"))
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	got := CheckEgress(context.Background(), egress.Policy{
		Enabled: true,
		Proxy:   proxyURL,
		PlexTV:  true,
	}, []string{"http://wan.example.invalid/ip"})
	if got.PlexTVIP != "198.51.100.20" || got.PlexTVError != "" {
		t.Fatalf("Plex account egress = %q, %q", got.PlexTVIP, got.PlexTVError)
	}
	if got.SourceIP != "" || got.PublishedIP != "" {
		t.Fatalf("unrouted probes unexpectedly used the proxy: source=%q published=%q", got.SourceIP, got.PublishedIP)
	}
}
