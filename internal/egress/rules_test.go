package egress

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestHostRulesRouteEachRequest(t *testing.T) {
	route := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "route")
	}))
	defer route.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "first.example" {
			http.Redirect(w, r, "http://nested.second.example/final", http.StatusFound)
			return
		}
		fmt.Fprint(w, "first")
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "second")
	}))
	defer second.Close()
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "direct")
	}))
	defer direct.Close()

	p := PolicyFrom(config.Outbound{Enabled: true, URL: route.URL, Indexers: true, Rules: []config.OutboundRule{
		{Host: "first.example", Proxy: first.URL},
		{Host: ".second.example", Proxy: second.URL},
		{Host: ".nested.second.example", Proxy: second.URL},
		{Host: "exact.second.example", Proxy: first.URL},
		{Host: "direct.example", Proxy: config.OutboundDirect},
	}})
	c := p.SnapshotClient(CapIndexers, 2*time.Second)
	tr := c.Transport.(*http.Transport)
	t.Cleanup(tr.CloseIdleConnections)
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "direct.example:80" {
			addr = direct.Listener.Addr().String()
		}
		return dial(ctx, network, addr)
	}
	for _, tt := range []struct{ host, want string }{
		{"first.example", "second"},
		{"second.example", "second"},
		{"sub.second.example", "second"},
		{"exact.second.example", "first"},
		{"unmatched.example", "route"},
		{"notsecond.example", "route"},
		{"direct.example", "direct"},
	} {
		t.Run(tt.host, func(t *testing.T) {
			res, err := c.Get("http://" + tt.host)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil || string(body) != tt.want {
				t.Fatalf("response = %q, %v; want %q", body, err, tt.want)
			}
		})
	}
	for _, cap := range []Capability{CapDirect, CapStremio, CapLiveTV, CapDebrid, CapUsenet, CapMetadata, CapExtras, CapPlexTV, CapPlugins} {
		proxy, err := p.ProxyURL(cap, "https://sub.second.example")
		if err != nil || proxy == nil || proxy.String() != second.URL {
			t.Fatalf("capability %d: proxy = %v, %v", cap, proxy, err)
		}
	}
	if proxy, err := p.nntpProxy("second.example:563"); err != nil || proxy == nil || proxy.String() != second.URL {
		t.Fatalf("NNTP proxy = %v, %v", proxy, err)
	}
	if proxy, err := p.nntpProxy("direct.example:563"); err != nil || proxy != nil {
		t.Fatalf("direct NNTP = %v, %v", proxy, err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://A.NESTED.SECOND.EXAMPLE.", nil)
	_, rule, err := p.Connection(CapStremio, req.URL, false)
	if rule != ".nested.second.example" || err != nil {
		t.Fatalf("most specific suffix = %q, %v", rule, err)
	}
}

func TestHostRulesWithRouteProxyDisabled(t *testing.T) {
	p := PolicyFrom(config.Outbound{Rules: []config.OutboundRule{
		{Host: "public.example", Proxy: "http://proxy.example:8080"},
		{Host: "127.0.0.1", Proxy: "http://proxy.example:8080"},
		{Host: "direct.example", Proxy: config.OutboundDirect},
	}})
	for _, host := range []string{"public.example", "127.0.0.1"} {
		req := httptest.NewRequest(http.MethodGet, "https://"+host, nil)
		proxy, err := p.selectProxy(req, CapPlugins)
		if err != nil || (proxy != nil) != (host == "public.example") {
			t.Fatalf("%s: got %v, %v", host, proxy, err)
		}
	}
	for _, tt := range []struct {
		host             string
		proxied, managed bool
	}{
		{"public.example", true, true},
		{"direct.example", false, true},
		{"unmatched.example", false, false},
	} {
		proxy, managed, err := p.ToolProxy(CapExtras, "https://"+tt.host)
		if err != nil || managed != tt.managed || (proxy != nil) != tt.proxied {
			t.Fatalf("%s: got %v, %t, %v", tt.host, proxy, managed, err)
		}
	}

}
