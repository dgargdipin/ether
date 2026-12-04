package collections

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
)

const maxArrBodyBytes = 128 << 20

var arrClient = newArrClient()

func newArrClient() *http.Client {
	c := egress.Client(egress.CapDirect, 15*time.Second)
	// The owner provides the exact base URL. Never forward the key to a
	// redirect target or do a second request to the list.
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

type arrItem struct {
	TMDB int64  `json:"tmdbId"`
	TVDB int64  `json:"tvdbId"`
	IMDB string `json:"imdbId"`
}

// arrGET performs a single authenticated list request. Errors leave the
// URL and credentials out of the message shown to the owner.
func arrGET(ctx context.Context, a config.ArrIntegration) ([]byte, error) {
	req, err := http.NewRequestWithContext(egress.WithOperatorCredential(ctx), http.MethodGet, a.ListURL(), nil)
	if err != nil {
		return nil, fmt.Errorf("Couldn't reach %s at that address", a.Brand())
	}
	req.Header.Set("X-Api-Key", a.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpclient.UserAgent())
	resp, err := arrClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Couldn't reach %s at that address", a.Brand())
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%s didn't accept that API key", a.Brand())
	case http.StatusOK:
	default:
		return nil, fmt.Errorf("%s didn't return its library. Check the server address", a.Brand())
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArrBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s didn't return a valid library", a.Brand())
	}
	if len(data) > maxArrBodyBytes {
		return nil, fmt.Errorf("%s sent a library response that was too large", a.Brand())
	}
	return data, nil
}

func readArr(ctx context.Context, a config.ArrIntegration) ([]arrItem, error) {
	data, err := arrGET(ctx, a)
	if err != nil {
		return nil, err
	}
	// Reject malformed, truncated or null responses before changing membership.
	var items []arrItem
	if err := json.Unmarshal(data, &items); err != nil || items == nil {
		return nil, fmt.Errorf("%s didn't return a valid library", a.Brand())
	}
	return items, nil
}

// TestArr reads the same list as a sync and only counts entries.
func TestArr(ctx context.Context, a config.ArrIntegration) (int, error) {
	items, err := readArr(ctx, a)
	return len(items), err
}

// GatherArrCatalogueSource uses the same bounded external-ID matching as
// remote collection lists. It accepts a server-side connection instead of
// storing credentials or connection definitions in collection specs.
func (s *Service) GatherArrCatalogueSource(ctx context.Context, a config.ArrIntegration) (CatalogueSync, error) {
	items, err := readArr(ctx, a)
	if err != nil {
		return CatalogueSync{}, err
	}
	refs := make([]ExternalRef, 0, len(items))
	for _, item := range items {
		ref := ExternalRef{TMDB: item.TMDB, Type: a.MediaType()}
		if a.Kind == "sonarr" {
			ref.TVDB, ref.IMDB = item.TVDB, strings.TrimSpace(item.IMDB)
		}
		if ref.TMDB > 0 || ref.TVDB > 0 || ref.IMDB != "" {
			refs = append(refs, ref)
		}
	}
	g := &Gather{Ctx: ctx, Svc: s, Src: core.CollectionSource{Kind: a.Kind}}
	titles, _ := g.ResolveExternal(a.Brand(), refs, len(items)-len(refs))
	if err := ctx.Err(); err != nil {
		return CatalogueSync{}, err
	}
	return CatalogueSync{Titles: titles, Listed: len(items)}, nil
}
