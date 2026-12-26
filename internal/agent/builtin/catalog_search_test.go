package builtin_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/builtin"
	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/core"
)

type catalogSearchFunc struct {
	builtin.CatalogService
	search func(context.Context, string, []core.MediaType, int) ([]core.Title, error)
}

func (c catalogSearchFunc) Search(ctx context.Context, query string, types []core.MediaType, limit int) ([]core.Title, error) {
	return c.search(ctx, query, types, limit)
}

func TestMCPCatalogSearchKeepsCatalogueContextAndOrder(t *testing.T) {
	base, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ctx := core.WithExplicitSearch(core.WithLocalResponse(base))
	wantDeadline, _ := ctx.Deadline()
	titles := []core.Title{
		{Key: core.MovieKey(23), Type: core.TypeMovie, Title: "Star"},
		{Key: core.ShowKey(21), Type: core.TypeShow, Title: "Star Watch"},
		{Key: core.MovieKey(22), Type: core.TypeMovie, Title: "Star Beacon"},
	}
	_, deps := buildDeps()
	deps.Catalog = catalogSearchFunc{search: func(got context.Context, query string, types []core.MediaType, limit int) ([]core.Title, error) {
		if deadline, ok := got.Deadline(); !ok || deadline != wantDeadline || got.Done() != ctx.Done() ||
			!core.ExplicitSearch(got) || !core.LocalResponse(got) {
			t.Fatal("catalogue lost the caller's search context, deadline or cancellation")
		}
		if query != "star" || len(types) != 0 || limit != 25 {
			t.Fatalf("catalogue received different search arguments: query=%q types=%v limit=%d", query, types, limit)
		}
		return titles, nil
	}}
	cat := tools.NewCatalogue()
	if err := cat.Register(builtin.All(deps)...); err != nil {
		t.Fatal(err)
	}
	principal := tools.Principal{IsOwner: true, Surface: "mcp", Scopes: []string{"read"}}
	result, err := callTool(t, cat, ctx, principal, "catalog_search", map[string]any{"query": "star", "limit": 25})
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := result.Data["results"].([]any)
	if !ok {
		t.Fatalf("invalid catalogue results: %v", result.Data)
	}
	var keys []string
	for _, row := range rows {
		keys = append(keys, row.(map[string]any)["key"].(string))
	}
	want := make([]string, 0, len(titles))
	for _, title := range titles {
		want = append(want, fmt.Sprint(int64(title.Key)))
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("MCP returned keys %v, want %v", keys, want)
	}
}
