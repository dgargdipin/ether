package watchlist

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/braedonsaunders/ether/internal/egress"
)

func TestCommunityAndDiscoverUseSeparateRoutes(t *testing.T) {
	proxy, _ := url.Parse("http://proxy.example:3128")
	previous := egress.Current()
	t.Cleanup(func() { egress.Set(previous) })
	service := New(nil, Options{})
	communityTransport, ok := service.o.Community.Client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("community transport = %T", service.o.Community.Client.Transport)
	}
	discoverTransport, ok := service.o.Client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Discover transport = %T", service.o.Client.Transport)
	}
	communityRequest, err := http.NewRequest(http.MethodGet, "https://community.plex.tv/api", nil)
	if err != nil {
		t.Fatal(err)
	}
	discoverRequest, err := http.NewRequest(http.MethodGet, "https://discover.provider.plex.tv/library/sections/watchlist/all", nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		policy              egress.Policy
		community, discover bool
	}{
		{policy: egress.Policy{Enabled: true, Proxy: proxy, PlexTV: true}, community: true},
		{policy: egress.Policy{Enabled: true, Proxy: proxy, Metadata: true}, discover: true},
	} {
		egress.Set(tc.policy)
		community, err := communityTransport.Proxy(communityRequest)
		if err != nil || (community != nil) != tc.community {
			t.Fatalf("community proxy = %v, err = %v, want routed %t", community, err, tc.community)
		}
		discover, err := discoverTransport.Proxy(discoverRequest)
		if err != nil || (discover != nil) != tc.discover {
			t.Fatalf("Discover proxy = %v, err = %v, want routed %t", discover, err, tc.discover)
		}
	}
}
