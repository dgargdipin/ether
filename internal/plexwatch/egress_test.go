package plexwatch

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/egress"
)

func TestAccountPINAndStateUsePlexTVRoute(t *testing.T) {
	proxy, _ := url.Parse("http://proxy.example:3128")
	previous := egress.Current()
	t.Cleanup(func() { egress.Set(previous) })
	client, err := newClient("", "test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := client.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport = %T", client.http.Transport)
	}
	requests := []*http.Request{}
	for _, target := range []string{
		"https://plex.tv/api/v2/pins",
		"https://servers.plex.tv/api/v2/server/access_tokens",
		"https://discover.provider.plex.tv/actions/scrobble",
	} {
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		requests = append(requests, req)
	}
	for _, tc := range []struct {
		policy egress.Policy
		want   bool
	}{
		{policy: egress.Policy{Enabled: true, Proxy: proxy}},
		{policy: egress.Policy{Enabled: true, Proxy: proxy, PlexTV: true}, want: true},
	} {
		egress.Set(tc.policy)
		for _, req := range requests {
			got, err := transport.Proxy(req)
			if err != nil || (got != nil) != tc.want {
				t.Fatalf("%s proxy = %v, err = %v, want routed %t", req.URL, got, err, tc.want)
			}
		}
	}
}
