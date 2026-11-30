package sessions

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type siloTestDeliverer struct {
	core.Playback
	called string
	url    string
}

func (d *siloTestDeliverer) DirectDelivery(id string) (core.DirectSourceLink, bool) {
	d.called = id
	return core.DirectSourceLink{URL: d.url}, true
}

func TestSiloDirectDeliveryRedirectAndFallback(t *testing.T) {
	const link = "https://edge.indi.tb-cdn.pw/dld/test?token=fixture"
	for _, tc := range []struct {
		name, method, byteRange, conditional, url string
		enabled, want                             bool
	}{
		{"single range", "GET", "bytes=10-99", "", link, true, true},
		{"suffix range", "GET", "bytes=-100", "", link, true, true},
		{"disabled", "GET", "bytes=0-", "", link, false, false},
		{"head", "HEAD", "", "", link, true, false},
		{"multi range", "GET", "bytes=0-99,200-299", "", link, true, false},
		{"conditional", "GET", "bytes=0-", "fixture", link, true, false},
		{"other host", "GET", "", "", "https://edge.tb-cdn.pw.example/dld/test", true, false},
		{"cleartext", "GET", "", "", "http://edge.tb-cdn.pw/dld/test", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &siloTestDeliverer{url: tc.url}
			b := &Broker{deps: BrokerDeps{Playback: d, SiloOwnerDirectDelivery: func() bool { return tc.enabled }}}
			r := httptest.NewRequest(tc.method, "/sessions/media/session/grant/file", nil)
			if tc.byteRange != "" {
				r.Header.Set("Range", tc.byteRange)
			}
			if tc.conditional != "" {
				r.Header.Set("If-Range", tc.conditional)
			}
			w := httptest.NewRecorder()
			if got := b.redirectSiloOriginal(w, r, "source-id"); got != tc.want {
				t.Fatalf("redirected = %v, want %v", got, tc.want)
			}
			if tc.want {
				if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != link || w.Header().Get("Cache-Control") != "private, no-store" || d.called != "source-id" || w.Body.Len() != 0 {
					t.Fatal("redirect did not preserve the source URL, cache policy, or source ID")
				}
			} else if w.Header().Get("Location") != "" {
				t.Fatal("fallback exposed a redirect")
			}
		})
	}
}
