package frontend

import (
	"context"
	"errors"
)

type PeopleScope string

const (
	PeopleAll               PeopleScope = ""
	PeopleVideo             PeopleScope = "video"
	PeopleVideoWithEpisodes PeopleScope = "video_with_episodes"
	PeopleMovies            PeopleScope = "movie"
	PeopleSeries            PeopleScope = "series"
	PeopleEpisodes          PeopleScope = "episode"
)

var ErrPeopleQuery = errors.New("frontend: invalid people query")

type PeopleQuery struct {
	ViewID string
	Query  string
	Limit  int
	Scope  PeopleScope
	// IndexedOnly refuses to scan the title catalogue when a name index is unavailable.
	IndexedOnly bool
	// ItemKeys scopes the catalogue search to the resolved titles of a
	// viewer's personal shelf. A non-nil empty slice matches nothing.
	ItemKeys []RatingKey
	// PluginResultsOnly retains only plugin people from the combined search's page.
	PluginResultsOnly bool
}

type PersonReadOptions struct{ Prefetch bool }

// PersonDetail contains only facts from currently visible credits, plus optional
// cached person metadata. Artwork remains bound to the authorized title that owns it.
type PersonDetail struct {
	ID, Name, IMDB string
	TMDB           int64
	ArtworkItem    RatingKey
	Images         []Image
	KnownFor       string
	Biography      string
	Birthday       string
	Roles          []string
}

// PeopleReader resolves existing person facet IDs through current visible
// credit membership, including episode-only credits. Reads never resolve media
// sources. Prefetch must not schedule a provider refresh.
type PeopleReader interface {
	People(context.Context, *Viewer, Device, PeopleQuery) ([]PersonDetail, error)
	Person(context.Context, *Viewer, Device, string, PersonReadOptions) (PersonDetail, error)
	// PersonCredit checks one current cached title-credit membership.
	PersonCredit(context.Context, *Viewer, Device, RatingKey, int64) (PersonDetail, error)
}

// PeopleImageReader checks exact portrait ownership and current credit policy
// in one host-owned snapshot. Generic ItemArtwork is not a substitute.
// The optional trusted admission callback must not publish; it runs after the
// exact descriptor match, before final policy validation and lease release.
type PeopleImageReader interface {
	AuthorizePersonImage(context.Context, *Viewer, Device, RatingKey, Image, func(context.Context) error) error
}

// PersonArtwork constructs known portrait descriptors only from the detached
// current title supplied by a host's authorized credit snapshot. It performs no
// metadata lookup, refresh, scheduling, or independent title-cache read.
type PersonArtwork interface {
	PersonImages(context.Context, ArtworkRequest, Title) ([]Image, error)
}

// PersonImageTarget binds a portrait to its current credited title.
type PersonImageTarget struct {
	Item  RatingKey
	Image Image
}

// PeopleImageBatchReader validates exact descriptors and current credits in
// one host policy proof. Output is usable only on success; false entries deny.
type PeopleImageBatchReader interface {
	AuthorizePersonImages(context.Context, *Viewer, Device, []PersonImageTarget) ([]bool, error)
}

// PersonImageGrantBatch issues independently revocable portrait capabilities.
// Results align with input, with empty secrets for denied portraits.
type PersonImageGrantBatch interface {
	IssuePersonImages(context.Context, string, Device, []PersonImageTarget) ([]string, error)
}

// FacetPager pages a facet list (Jellyfin and Emby /Studios, /Genres):
// Facets' values [offset, offset+limit) in its order, and how many it
// lists, without listing every value of the library.
type FacetPager interface {
	FacetPage(ctx context.Context, viewer *Viewer, device Device, viewID, kind string, offset, limit int) ([]FacetValue, int, error)
}

// LevelFacetPager pages a facet list scoped to a plugin hierarchy level or
// protocol item type. Only plugin libraries scope by level; every other
// library answers its indexed FacetPage.
type LevelFacetPager interface {
	FacetPageAtLevel(ctx context.Context, viewer *Viewer, device Device, viewID, level, kind string, offset, limit int) ([]FacetValue, int, error)
}

// FacetPerson is one person entry in a plugin library's people tab.
type FacetPerson struct {
	Person    PersonDetail
	ItemCount int
}

// FacetPersonPage is one page of people in a plugin library's people tab.
type FacetPersonPage struct {
	Items []FacetPerson
	Total int
	More  bool
}

// LibraryFacetPeople is an optional Experience capability returning a single
// page of people for a plugin library's declared people-type facet field.
type LibraryFacetPeople interface {
	LibraryFacetPeople(ctx context.Context, viewer *Viewer, device Device, viewID, field, order string, page PageQuery) (FacetPersonPage, error)
}
