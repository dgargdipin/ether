package newznab

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestSearchMatchLeavesPrimaryAndDoesNotCacheSkippedAlternates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		id    string
		until func(context.Context, func([]core.Release) bool) (context.Context, context.CancelFunc, func() bool)
		skip  bool
	}{
		{name: "console", id: "source", until: UntilConsoleMatch, skip: true},
		{name: "playback Prowlarr", id: "prowlarr-source", until: UntilPlaybackMatch, skip: true},
		{name: "playback direct", id: "source", until: UntilPlaybackMatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeIndexer(t, "emptyimdb")
			client := New(config.Indexer{ID: tc.id, URL: fake.server.URL, Enabled: true}, nil, Options{HTTPClient: fake.server.Client()})
			req := core.SearchRequest{Type: core.TypeMovie, Title: "Example", IDs: core.IDs{IMDB: "tt1234567"}}
			ctx, stop, _ := tc.until(t.Context(), func([]core.Release) bool { return true })
			defer stop()
			ctx.Value(searchFallbackKey{}).(searchFallbacks).answered([]core.Release{{ID: "other-source"}})

			got, err := client.Search(ctx, req)
			if !tc.skip {
				if err != nil || len(got) == 0 {
					t.Fatalf("direct search should still try alternates: %v, %v", got, err)
				}
				return
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("search after a match: %v", err)
			}
			fake.mu.Lock()
			primary, alternates := fake.hits["movie"], fake.hits["search"]
			fake.mu.Unlock()
			if primary == 0 || alternates > 0 {
				t.Fatalf("wanted a primary request and no skipped alternates, got primary=%d alternate=%d", primary, alternates)
			}
			if got, err := client.Search(t.Context(), req); err != nil || len(got) == 0 {
				t.Fatalf("full search should still try alternates: %v, %v", got, err)
			}
		})
	}
}
