package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

type MetadataSourceID string

const (
	MetadataManual MetadataSourceID = "manual"
	MetadataTMDB   MetadataSourceID = "tmdb"
	MetadataTVDB   MetadataSourceID = "tvdb"
	MetadataFanart MetadataSourceID = "fanart"
)

var ErrUnsupported = errors.New("metadata operation unsupported")

type MetadataSource interface {
	ID() MetadataSourceID
	Capabilities() MetadataCaps
	Configured() bool
	Search(context.Context, MetadataSearch) ([]MetadataHit, error)
	Lookup(context.Context, ProviderRef) (*Title, error)
	Seasons(context.Context, ProviderRef, EpisodeOrder) ([]SeasonSummary, error)
	Episodes(context.Context, ProviderRef, EpisodeOrder, int) ([]EpisodeDetail, error)
	FindByExternal(context.Context, IDs, MediaType) ([]ProviderRef, error)
	Images(context.Context, ProviderRef) (Artwork, error)
	Person(context.Context, ProviderRef) (*Person, error)
	Lists(context.Context, ListKind, MediaType, int) ([]MetadataHit, error)
}

// NamedMetadataSource supplies a human-readable display name for UI pickers.
type NamedMetadataSource interface {
	MetadataSource
	Name() string
}

// TypedMetadataSource enumerates the exact media types a metadata source serves.
type TypedMetadataSource interface {
	MetadataSource
	MediaTypes() []MediaType
}

// ToggleableMetadataSource reports whether a source is enabled, distinct from
// whether it is currently configured and ready to serve requests.
type ToggleableMetadataSource interface {
	MetadataSource
	Enabled() bool
}

// MetadataEpisodeOrder describes one show-specific episode order option (such
// as a named episode group) offered by a metadata source.
type MetadataEpisodeOrder struct {
	Kind  string `json:"kind"`
	Label string `json:"label,omitempty"`
}

// ShowEpisodeOrdersSource lists per-show episode order options when a source
// advertises dynamic episode orders ("group:*").
type ShowEpisodeOrdersSource interface {
	MetadataSource
	EpisodeOrders(context.Context, ProviderRef) ([]MetadataEpisodeOrder, error)
}

// MetadataSourceName returns source's human-readable name, falling back to its ID.
func MetadataSourceName(source MetadataSource) string {
	if source == nil {
		return ""
	}
	if named, ok := source.(NamedMetadataSource); ok {
		if name := strings.TrimSpace(named.Name()); name != "" {
			return name
		}
	}
	return string(source.ID())
}

// MetadataSourceEnabled reports whether source is enabled.
func MetadataSourceEnabled(source MetadataSource) bool {
	if source == nil {
		return false
	}
	if toggleable, ok := source.(ToggleableMetadataSource); ok {
		return toggleable.Enabled()
	}
	return source.Configured()
}

// MetadataSourceMediaTypes returns source's declared media types, falling back
// to movie and show capability flags.
func MetadataSourceMediaTypes(source MetadataSource) []MediaType {
	if source == nil {
		return nil
	}
	if typed, ok := source.(TypedMetadataSource); ok {
		if types := typed.MediaTypes(); len(types) > 0 {
			out := make([]MediaType, 0, len(types))
			seen := make(map[MediaType]bool, len(types))
			for _, typ := range types {
				if typ != "" && !seen[typ] {
					seen[typ] = true
					out = append(out, typ)
				}
			}
			return out
		}
	}
	caps := source.Capabilities()
	out := make([]MediaType, 0, 2)
	if caps.Movies {
		out = append(out, TypeMovie)
	}
	if caps.Shows {
		out = append(out, TypeShow)
	}
	return out
}

type MetadataCaps struct {
	Movies        bool     `json:"movies,omitempty"`
	Shows         bool     `json:"shows,omitempty"`
	People        bool     `json:"people,omitempty"`
	Images        bool     `json:"images,omitempty"`
	Search        bool     `json:"search,omitempty"`
	Lists         bool     `json:"lists,omitempty"`
	EpisodeOrders []string `json:"episodeOrders,omitempty"`
}

// ProviderRef identifies an item in one provider's namespace.
type ProviderRef struct {
	Source MetadataSourceID `json:"source"`
	ID     string           `json:"id"`
	Type   MediaType        `json:"type"`
}

type EpisodeOrder struct {
	Source MetadataSourceID `json:"source"`
	Kind   string           `json:"kind"`
}

// Normalized returns o with unset source or kind filled in as TMDB aired order.
func (o EpisodeOrder) Normalized() EpisodeOrder {
	if o.Source == "" {
		o.Source = MetadataTMDB
	}
	if o.Kind == "" {
		o.Kind = OrderAired
	}
	return o
}

const (
	OrderAired    = "aired"
	OrderDVD      = "dvd"
	OrderAbsolute = "absolute"
)

type SeasonSummary struct {
	Ref          ProviderRef `json:"ref"`
	Season       int         `json:"season"`
	Title        string      `json:"title,omitempty"`
	Summary      string      `json:"summary,omitempty"`
	PosterPath   string      `json:"posterPath,omitempty"`
	AirDate      string      `json:"airDate,omitempty"`
	EpisodeCount int         `json:"episodeCount"`
}

type EpisodeDetail struct {
	Aired          *EpisodeNumber `json:"aired,omitempty"`
	Ref            ProviderRef    `json:"ref"`
	IDs            IDs            `json:"ids,omitempty"`
	Season         int            `json:"season"`
	Episode        int            `json:"episode"`
	Absolute       int            `json:"absolute,omitempty"`
	AirDate        string         `json:"airDate,omitempty"` // YYYY-MM-DD
	Title          string         `json:"title,omitempty"`
	Summary        string         `json:"summary,omitempty"`
	StillPath      string         `json:"stillPath,omitempty"`
	RuntimeMinutes int            `json:"runtimeMinutes,omitempty"`
}

type MetadataSearch struct {
	Title    string    `json:"title"`
	Year     int       `json:"year,omitempty"`
	Type     MediaType `json:"type"`
	Language string    `json:"language,omitempty"`
}

type MetadataHit struct {
	Released   time.Time   `json:"released,omitzero"`
	Adult      bool        `json:"adult,omitempty"`
	Ref        ProviderRef `json:"ref"`
	IDs        IDs         `json:"ids,omitempty"`
	Title      string      `json:"title"`
	Year       int         `json:"year,omitempty"`
	Summary    string      `json:"summary,omitempty"`
	PosterPath string      `json:"posterPath,omitempty"`
}

type Artwork = ArtworkImages

type ListKind string

const (
	ListTrending ListKind = "trending"
	ListPopular  ListKind = "popular"
	ListNew      ListKind = "new"
)

// MetadataSources is safe for concurrent use. Registration order is retained
// so the first configured source can be used as a default.
type MetadataSources struct {
	mu      sync.RWMutex
	sources []MetadataSource
}

func NewMetadataSources(sources ...MetadataSource) *MetadataSources {
	r := &MetadataSources{}
	for _, source := range sources {
		r.Register(source)
	}
	return r
}

func (r *MetadataSources) Register(source MetadataSource) {
	if source == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, current := range r.sources {
		if current.ID() == source.ID() {
			r.sources[i] = source
			return
		}
	}
	r.sources = append(r.sources, source)
}

func (r *MetadataSources) Unregister(id MetadataSourceID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, current := range r.sources {
		if current.ID() == id {
			r.sources = append(r.sources[:i], r.sources[i+1:]...)
			return
		}
	}
}

func (r *MetadataSources) Get(id MetadataSourceID) MetadataSource {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, source := range r.sources {
		if source.ID() == id {
			return source
		}
	}
	return nil
}

func (r *MetadataSources) All() []MetadataSource {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]MetadataSource(nil), r.sources...)
}

func (r *MetadataSources) Configured() []MetadataSource {
	r.mu.RLock()
	sources := append([]MetadataSource(nil), r.sources...)
	r.mu.RUnlock()
	configured := sources[:0]
	for _, source := range sources {
		if source.Configured() {
			configured = append(configured, source)
		}
	}
	return configured
}

type metadataRefreshContextKey struct{}

// WithMetadataRefresh requests fresh source data for an explicit metadata
// refresh. Providers may reuse responses fetched during the same refresh.
func WithMetadataRefresh(ctx context.Context) context.Context {
	if MetadataRefreshRequested(ctx) {
		return ctx
	}
	return context.WithValue(ctx, metadataRefreshContextKey{}, time.Now())
}

func MetadataRefreshRequested(ctx context.Context) bool {
	return !MetadataRefreshStarted(ctx).IsZero()
}

// MetadataRefreshStarted distinguishes responses from this explicit action
// from entries already in the provider cache when the action began.
func MetadataRefreshStarted(ctx context.Context) time.Time {
	started, _ := ctx.Value(metadataRefreshContextKey{}).(time.Time)
	return started
}
