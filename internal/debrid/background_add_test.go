package debrid

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type accountRequestFunc func(*http.Request) (*http.Response, error)

func (f accountRequestFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBackgroundAccountRequests(t *testing.T) {
	var requests int
	client := &http.Client{Transport: accountRequestFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	play := t.Context()
	unattended := core.WithUnattendedSearch(core.WithSpeculativeGrabs(play))
	warm, promote := core.WithSpeculative(play)
	add := apiRequest{method: http.MethodPost, path: "/torrents/createtorrent"}
	for _, path := range []string{
		"/torrents/addMagnet", "/v4/magnet/upload", "/seedbox/add",
		add.path, "/cloud", "/transfer/create", "/torrents/selectFiles/1", "/v1/streams",
	} {
		_, _, err := call(unattended, client, "http://debrid.invalid", apiRequest{method: http.MethodPost, path: path}, nil)
		if !errors.Is(err, core.ErrForegroundOnly) || requests != 0 {
			t.Fatalf("%s: wanted no request and an undecided result, got %d requests and %v", path, requests, err)
		}
	}
	detachedWarm := inheritReadPriority(context.Background(), warm)
	_, _, err := call(detachedWarm, client, "http://debrid.invalid", add, nil)
	if !errors.Is(err, core.ErrForegroundOnly) || requests != 0 {
		t.Fatalf("detached warm-up made %d requests and returned %v", requests, err)
	}
	promote()
	for _, ctx := range []context.Context{
		detachedWarm,
		core.WithNextEpisodePreparation(unattended, 1, func() bool { return true }),
	} {
		if _, _, err := call(ctx, client, "http://debrid.invalid", add, nil); err != nil {
			t.Fatal(err)
		}
	}
	// Offcloud uses POST for a read-only cache lookup.
	lookup := apiRequest{method: http.MethodPost, path: "/cache/info"}
	if _, _, err := call(unattended, client, "http://debrid.invalid", lookup, nil); err != nil || requests != 3 {
		t.Fatalf("cache lookup: got %d total requests and %v, want 3 and nil", requests, err)
	}
}
