package fanart

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
)

var (
	_ core.MetadataSource           = (*Source)(nil)
	_ core.NamedMetadataSource      = (*Source)(nil)
	_ core.ToggleableMetadataSource = (*Source)(nil)
)

// Source exposes Fanart.tv as an image-only core.MetadataSource backed by live
// catalog settings.
type Source struct {
	client *Client
	read   func() config.Catalog
}

// NewCatalogSource builds a Fanart.tv metadata source that reads credentials
// and language dynamically from read.
func NewCatalogSource(read func() config.Catalog, opts ...Option) *Source {
	if read == nil {
		read = func() config.Catalog { return config.Catalog{} }
	}
	return &Source{
		client: NewClient(opts...),
		read:   read,
	}
}

func (s *Source) ID() core.MetadataSourceID { return core.MetadataFanart }
func (s *Source) Name() string              { return "Fanart.tv" }
func (s *Source) Enabled() bool             { return Enabled(s.read()) }
func (s *Source) Configured() bool {
	key, _ := ResolveCredential(s.read())
	return key != ""
}

func (s *Source) Capabilities() core.MetadataCaps {
	return core.MetadataCaps{Images: true}
}

func (s *Source) Images(ctx context.Context, ref core.ProviderRef) (core.Artwork, error) {
	cfg := s.read()
	key, operator := ResolveCredential(cfg)
	if key == "" {
		return core.Artwork{}, ErrKeyRequired
	}
	if operator {
		ctx = egress.WithOperatorCredential(ctx)
	}
	return s.client.Images(ctx, key, operator, ref, cfg.Language)
}

func (s *Source) FindByExternal(_ context.Context, ids core.IDs, typ core.MediaType) ([]core.ProviderRef, error) {
	switch typ {
	case core.TypeMovie:
		if ids.TMDB > 0 {
			return []core.ProviderRef{{
				Source: core.MetadataFanart,
				ID:     strconv.FormatInt(ids.TMDB, 10),
				Type:   core.TypeMovie,
			}}, nil
		}
		if imdb := strings.TrimSpace(ids.IMDB); imdbIDPattern.MatchString(imdb) {
			return []core.ProviderRef{{
				Source: core.MetadataFanart,
				ID:     imdb,
				Type:   core.TypeMovie,
			}}, nil
		}
	case core.TypeShow:
		if ids.TVDB > 0 {
			return []core.ProviderRef{{
				Source: core.MetadataFanart,
				ID:     strconv.FormatInt(ids.TVDB, 10),
				Type:   core.TypeShow,
			}}, nil
		}
	}
	return nil, core.ErrNotFound
}

func (s *Source) Search(context.Context, core.MetadataSearch) ([]core.MetadataHit, error) {
	return nil, core.ErrUnsupported
}

func (s *Source) Lookup(context.Context, core.ProviderRef) (*core.Title, error) {
	return nil, core.ErrUnsupported
}

func (s *Source) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return nil, core.ErrUnsupported
}

func (s *Source) Episodes(context.Context, core.ProviderRef, core.EpisodeOrder, int) ([]core.EpisodeDetail, error) {
	return nil, core.ErrUnsupported
}

func (s *Source) Person(context.Context, core.ProviderRef) (*core.Person, error) {
	return nil, core.ErrUnsupported
}

func (s *Source) Lists(context.Context, core.ListKind, core.MediaType, int) ([]core.MetadataHit, error) {
	return nil, core.ErrUnsupported
}
