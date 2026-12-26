package tmdb

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestKeepTitleTransport(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(context.Context, *Client) error
	}{
		{"search", func(ctx context.Context, c *Client) error {
			_, err := c.SearchMovies(ctx, "The Signal", 1)
			return err
		}},
		{"details", func(ctx context.Context, c *Client) error {
			_, err := c.MovieDetails(ctx, 603)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var first atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if first.CompareAndSwap(false, true) {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprint(w, `{"id":603,"page":1,"total_pages":1,"total_results":1,"results":[{"id":603}]}`)
			}))
			defer srv.Close()
			c := testClient(t, srv, "fixture")
			keep := core.WithKeepAdd(t.Context())
			done := make(chan error, 1)
			go func() { done <- tc.call(keep, c) }()
			select {
			case <-started:
			case err := <-done:
				t.Fatal("Keep never reached the server", err)
			}
			ctx, cancel := context.WithTimeout(core.WithExplicitPlay(keep), 3*time.Second)
			defer cancel()
			err := tc.call(ctx, c)
			close(release)
			if err != nil {
				t.Error("Play did not complete independently", err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}
