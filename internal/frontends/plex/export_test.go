package plex

import (
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// RequestTestLiveTVGrid exercises the Plex grid with an integration test's live feed.
func RequestTestLiveTVGrid(t *testing.T, live frontend.LiveTV, query string) *httptest.ResponseRecorder {
	t.Helper()
	f := newFixture()
	defer f.srv.Close()
	f.srv.setLiveTV(live)
	f.srv.setTestSubscription(true)
	return f.request(t, "GET", liveProviderPath+"/grid?"+query, map[string]string{"Accept": "application/json"})
}
