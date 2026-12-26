package safefetch

import (
	"crypto/tls"
	"net/http"
	"strings"
	"time"
)

// CloneRangeHTTPClient caps each host's pool at the configured parallelism
// and gives it idle capacity to retain connections between read-ahead windows. The
// cloned pool belongs to the source and is closed with it; custom transports
// retain their existing pooling policy. Guarded clients keep their routing
// and address policy in the isolated pool.
func CloneRangeHTTPClient(client *http.Client, connections int) (*http.Client, func()) {
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	var pool http.RoundTripper
	switch tr := base.(type) {
	case *http.Transport:
		if tr == nil {
			return client, nil
		}
		pool = cloneRangeTransport(tr, connections)
	case transport:
		public, publicOK := tr.public.(policyTransport)
		trusted, trustedOK := tr.trusted.(policyTransport)
		if !publicOK || !trustedOK {
			return client, nil
		}
		tr.public = cloneRangePolicyTransport(public, connections)
		tr.trusted = cloneRangePolicyTransport(trusted, connections)
		pool = tr
	default:
		return client, nil
	}
	clonedClient := *client
	clonedClient.Transport = pool
	return &clonedClient, clonedClient.CloseIdleConnections
}

func cloneRangeTransport(tr *http.Transport, connections int) *http.Transport {
	clone := tr.Clone()
	clone.MaxIdleConnsPerHost = max(clone.MaxIdleConnsPerHost, connections)
	if connections > 0 && (clone.MaxConnsPerHost == 0 || clone.MaxConnsPerHost > connections) {
		// A worker can take an idle connection while its dial is still pending.
		clone.MaxConnsPerHost = connections
	}
	clone.ForceAttemptHTTP2 = false
	clone.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	if clone.TLSClientConfig != nil {
		clone.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	clone.Protocols = &protocols
	return clone
}

func cloneRangePolicyTransport(p policyTransport, connections int) policyTransport {
	p.direct = cloneRangeTransport(p.direct, connections)
	p.proxied = cloneRangeTransport(p.proxied, connections)
	// The guarded direct dialer and proxied requests use this TLS config
	// separately from the transport's own ALPN settings.
	p.tlsConfig = cloneTLSConfig(p.tlsConfig)
	p.tlsConfig.NextProtos = []string{"http/1.1"}
	p.direct.DialTLSContext = p.guard.dialTLSContext(p.direct.DialContext, p.tlsConfig, p.direct.TLSHandshakeTimeout)
	return p
}

// RangeValidator returns a strong HTTP validator suitable for If-Range.
func RangeValidator(h http.Header) (string, string) {
	etag := strings.TrimSpace(h.Get("ETag"))
	if len(etag) >= 2 && etag[0] == '"' && etag[len(etag)-1] == '"' &&
		strings.IndexFunc(etag[1:len(etag)-1], func(c rune) bool { return c <= ' ' || c == '"' || c == 0x7f }) == -1 {
		return "ETag", etag
	}
	modified, merr := http.ParseTime(h.Get("Last-Modified"))
	date, derr := http.ParseTime(h.Get("Date"))
	if merr == nil && derr == nil && date.Sub(modified) >= time.Minute {
		return "Last-Modified", h.Get("Last-Modified")
	}
	return "", ""
}
