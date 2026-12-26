package plex

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

type hubSearchFailureCatalog struct {
	*fakeCatalog
	searchErr, detailsErr, countsErr error
}

func (c *hubSearchFailureCatalog) Search(ctx context.Context, query string, types []frontend.MediaType, limit int) ([]frontend.Title, error) {
	if c.searchErr != nil {
		return nil, c.searchErr
	}
	return c.fakeCatalog.Search(ctx, query, types, limit)
}

func (c *hubSearchFailureCatalog) SearchListDetails(_ context.Context, items []frontend.Title) ([]frontend.Title, error) {
	return items, c.detailsErr
}

func (c *hubSearchFailureCatalog) DeferSearchShowCounts(ctx context.Context) (context.Context, func([]frontend.Title) error) {
	return ctx, func([]frontend.Title) error { return c.countsErr }
}

func TestHubSearchTracesFailedReadStage(t *testing.T) {
	const privateText = "private-input-example"
	deadline := fmt.Errorf("%s: %w", privateText, context.DeadlineExceeded)
	unavailable := fmt.Errorf("%s: %w", privateText, frontend.ErrNotAvailable)
	for _, tt := range []struct {
		name              string
		failure           hubSearchFailureCatalog
		stage, finalPhase string
	}{
		{"candidate read", hubSearchFailureCatalog{searchErr: deadline}, "hub_search_candidates", "hub_search_candidates_failed_deadline"},
		{"list details", hubSearchFailureCatalog{detailsErr: unavailable}, "hub_search_list_details", "hub_search_list_details_failed_unavailable"},
		{"show counts", hubSearchFailureCatalog{countsErr: deadline}, "hub_search_show_counts", "hub_search_show_counts_failed_deadline"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			catalog := tt.failure
			f := newFixture(func(d *testServerDeps) {
				catalog.fakeCatalog = d.Catalog.(*fakeCatalog)
				d.Catalog = &catalog
			})
			defer f.srv.Close()
			ctx, timing := perftrace.WithCatalogueTiming(t.Context())
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs/search?query=Breaking&limit=30&includeCollections=1", nil)
			req.RemoteAddr = "192.168.1.50:51000"
			req.Header.Set("X-Plex-Token", ownerToken)
			req.Header.Set("X-Plex-Client-Identifier", "client-1")
			req.Header.Set("Accept", "application/json")
			rec := httptest.NewRecorder()
			f.srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != notAvailableRetryAfter {
				t.Fatalf("status = %d, Retry-After = %q", rec.Code, rec.Header().Get("Retry-After"))
			}
			phase, phases := timing.Snapshot()
			if phase != tt.finalPhase {
				t.Errorf("final phase = %q, want %q", phase, tt.finalPhase)
			}
			if _, ok := phases[tt.stage]; !ok {
				t.Errorf("phase timings are missing %q: %v", tt.stage, phases)
			}
			for name := range phases {
				if strings.Contains(name, privateText) || strings.Contains(name, "Breaking") {
					t.Errorf("phase contains request or error text: %q", name)
				}
			}
			if strings.Contains(rec.Body.String(), privateText) {
				t.Error("response contains dependency error text")
			}
		})
	}
}
