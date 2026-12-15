package mediabrowser

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

func TestPlaybackRequestTraceOmitsSecrets(t *testing.T) {
	r := httptest.NewRequest("GET", "/Videos/private-id/stream.private-suffix?static=true&Api_Key=private-key&PlaySessionId=private-session&private-field=private-value", nil)
	r.SetPathValue("name", "stream.private-suffix")
	r.Header.Set("Range", "bytes=123-456")
	r.Header.Set("Authorization", "Bearer private-authorization")
	got := playbackRequestTrace(route.Route{Method: "GET", Pattern: "/Videos/{id}/{name}"}, r)
	if !strings.HasPrefix(got, "GET /Videos/{id}/stream.{container}?PlaySessionId&Static · Range · Static=true · PlaySessionId=#") {
		t.Fatalf("missing playback request context: %q", got)
	}
	for _, forbidden := range []string{"private", "Api_Key", "Bearer", "bytes="} {
		if strings.Contains(got, forbidden) {
			t.Errorf("request trace includes %q: %q", forbidden, got)
		}
	}
}
