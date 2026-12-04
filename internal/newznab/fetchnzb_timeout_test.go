package newznab

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type delayedNZBBody struct {
	reader *strings.Reader
	timer  *time.Timer
	ready  bool
	ctx    context.Context
}

func (b *delayedNZBBody) Read(p []byte) (int, error) {
	if !b.ready {
		select {
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		case <-b.timer.C:
			b.ready = true
		}
	}
	return b.reader.Read(p)
}

func (b *delayedNZBBody) Close() error {
	b.timer.Stop()
	return nil
}

func TestFetchNZBBodyTimeout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
		limit time.Duration
	}{
		{name: "slow body", delay: 31 * time.Second},
		{name: "stalled body", delay: 91 * time.Second, limit: 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(testConfig("https://indexer.example"), nil, Options{Vault: &testVault{}})
				// Return headers immediately and delay the body under the
				// same net/http deadline a real response body would use.
				c.guarded.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: &delayedNZBBody{
							reader: strings.NewReader(fakeNZB),
							timer:  time.NewTimer(tc.delay),
							ctx:    r.Context(),
						},
					}, nil
				})

				ctx := context.Background()
				release := core.Release{ID: "slow", NZBURL: "https://indexer.example/nzb"}
				if tc.limit != 0 {
					for attempt := 1; attempt <= 2; attempt++ {
						started := time.Now()
						body, err := c.FetchNZB(ctx, release)
						if body != nil || !errors.Is(err, context.DeadlineExceeded) || time.Since(started) != tc.limit {
							t.Fatalf("attempt %d: body = %q, err = %v after %s, want deadline exceeded after %s", attempt, body, err, time.Since(started), tc.limit)
						}
						if _, grabs, err := c.counts(ctx); err != nil || grabs != attempt {
							t.Fatalf("attempt %d: counted %d grabs, err = %v", attempt, grabs, err)
						}
					}
					return
				}
				started := time.Now()
				body, err := c.FetchNZB(ctx, release)
				if err != nil || string(body) != fakeNZB {
					t.Fatalf("FetchNZB after %s: body = %q, err = %v", time.Since(started), body, err)
				}
				body, grabbed, err := c.fetchNZBReporting(ctx, release)
				if err != nil || grabbed || string(body) != fakeNZB {
					t.Fatalf("vault replay: body = %q, grabbed = %v, err = %v", body, grabbed, err)
				}
			})
		})
	}
}
