package newznab

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPluginKindIndexerCategoryOverride(t *testing.T) {
	sent := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.URL.Query().Get("t") == "caps" {
			_, _ = w.Write([]byte(`<caps><searching><search available="yes"/></searching><categories><category id="1000" name="First"/><category id="4000" name="Second"><subcat id="4050" name="Restricted"/></category></categories></caps>`))
			return
		}
		sent <- r.URL.Query().Get("cat")
		_, _ = w.Write([]byte(`<rss><channel></channel></rss>`))
	}))
	defer server.Close()
	cfg := testConfig(server.URL)
	cfg.KindCategories = map[string][]int{"org.fixture:first": {4050}}
	client := New(cfg, nil, Options{})
	for _, scenario := range []struct{ key, want string }{
		{"org.fixture:first", "4050"},
		{"org.fixture:other", "1000,4000"},
	} {
		req := core.SearchRequest{Title: "Fixture", Category: "1000,4000", CategoryKey: scenario.key}
		if _, err := client.Search(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-sent:
			if got != scenario.want {
				t.Fatalf("%s sent %q, want %q", scenario.key, got, scenario.want)
			}
		default:
			t.Fatalf("no search sent for %s", scenario.key)
		}
	}
}
