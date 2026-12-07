package collections

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"golang.org/x/sync/errgroup"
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

type ArrItem struct {
	EpisodePaths     []ArrEpisodePath `json:"etherEpisodePaths,omitempty"`
	ID               int              `json:"id"`
	Monitored        bool             `json:"monitored"`
	HasFile          bool             `json:"hasFile"`
	QualityProfileID int              `json:"qualityProfileId"`
	Tags             []int            `json:"tags"`
	Path             string           `json:"path"`
	MovieFile        ArrFile          `json:"movieFile"`
	Statistics       struct {
		EpisodeFileCount int `json:"episodeFileCount"`
	} `json:"statistics"`
	Seasons []ArrSeason `json:"seasons"`
	TMDB    int64       `json:"tmdbId"`
	TVDB    int64       `json:"tvdbId"`
	IMDB    string      `json:"imdbId"`
}

// arrRequest addresses fixed API resources on the configured connection.
func arrRequest(ctx context.Context, a config.ArrIntegration, method, endpoint string, body any, limit int64) ([]byte, error) {
	if !strings.HasPrefix(endpoint, a.URL+"/api/v3/") {
		return nil, errors.New("Arr API request is outside the configured connection")
	}
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(egress.WithOperatorCredential(ctx), method, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("Couldn't reach %s at that address", a.Brand())
	}
	req.Header.Set("X-Api-Key", a.APIKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpclient.UserAgent())
	resp, err := arrClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Couldn't reach %s at that address", a.Brand())
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ArrHTTPError{Brand: a.Brand(), Status: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s didn't return a valid library", a.Brand())
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s sent a library response that was too large", a.Brand())
	}
	return data, nil
}

func readArr(ctx context.Context, a config.ArrIntegration) ([]ArrItem, error) {
	data, err := arrRequest(ctx, a, http.MethodGet, a.ListURL(), nil, maxArrBodyBytes)
	if err != nil {
		var status ArrHTTPError
		if errors.As(err, &status) {
			if status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden {
				return nil, fmt.Errorf("%s didn't accept that API key", a.Brand())
			}
			return nil, fmt.Errorf("%s didn't return its library. Check the server address", a.Brand())
		}
		return nil, err
	}
	// Reject malformed, truncated or null responses before changing membership.
	var items []ArrItem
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
	result, err := s.ResolveArrItems(ctx, a, items)
	if err != nil || a.Kind != "sonarr" || a.ArrPath == "" {
		return result, err
	}
	// File discovery is best effort. A failure reading one show's files
	// should not discard the membership and status of the whole library.
	var group errgroup.Group
	group.SetLimit(4)
	for i := range items {
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			_ = ReadArrFiles(ctx, a, &items[i])
			return nil
		})
	}
	_ = group.Wait()
	return result, nil
}

func (s *Service) ResolveArrItems(ctx context.Context, a config.ArrIntegration, items []ArrItem) (CatalogueSync, error) {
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
	return CatalogueSync{Titles: titles, Listed: len(items), ArrItems: items}, nil
}
