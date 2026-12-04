package collections

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestArrConnectionErrors(t *testing.T) {
	ctx := context.Background()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Api-Key") {
		case "bad-key":
			w.WriteHeader(http.StatusUnauthorized)
		case "redirect":
			http.Redirect(w, r, "/redirected", http.StatusFound)
		case "invalid":
			_, _ = fmt.Fprint(w, `[{"tvdbId":981}`)
		default:
			_, _ = fmt.Fprint(w, `[{"tvdbId":981},{"tmdbId":134}]`)
		}
	}))
	row := config.ArrIntegration{ID: "sonarr", Kind: "sonarr", Name: "Home", URL: remote.URL}
	for _, tc := range []struct{ key, want string }{
		{"bad-key", "Sonarr didn't accept that API key"},
		{"redirect", "Sonarr didn't return its library. Check the server address"},
		{"invalid", "Sonarr didn't return a valid library"},
	} {
		row.APIKey = tc.key
		if _, err := TestArr(ctx, row); err == nil || err.Error() != tc.want {
			t.Errorf("%s: got %v, want %q", tc.key, err, tc.want)
		}
	}
	row.APIKey = "ok"
	if count, err := TestArr(ctx, row); count != 2 || err != nil {
		t.Fatalf("test = %d, %v", count, err)
	}
	remote.Close()
	if _, err := TestArr(ctx, row); err == nil || err.Error() != "Couldn't reach Sonarr at that address" {
		t.Fatalf("unreachable: %v", err)
	}
}
