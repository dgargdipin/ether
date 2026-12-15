package debrid

import (
	"net"
	"net/http"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

// NewStreamingTransport is an HTTP transport tuned for media streaming:
// keep-alive, HTTP/2 when offered, many idle connections per host and
// connect/TLS timeouts that tolerate a busy CDN edge.
func NewStreamingTransport() *http.Transport {
	return newStreamingTransport(nil)
}

func newFixtureEngine(svc *Service, opts EngineOptions) *Engine {
	wrap := opts.WrapMediaTransport
	opts.WrapMediaTransport = func(next http.RoundTripper) http.RoundTripper {
		fixture := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if net.ParseIP(req.URL.Hostname()).IsLoopback() {
				req = req.WithContext(safefetch.WithTrustedOrigin(req.Context(), req.URL.String()))
			}
			return next.RoundTrip(req)
		})
		if wrap != nil {
			return wrap(fixture)
		}
		return fixture
	}
	return NewEngine(svc, opts)
}
