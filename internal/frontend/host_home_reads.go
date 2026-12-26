package frontend

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type EpisodeTally = core.EpisodeTally
type HomePlaylistCard = core.HomePlaylistCard
type SpokenHomeBook = core.SpokenHomeBook

// HomeEpisodeSuccessors reads indexed successor candidates for visible shows.
type HomeEpisodeSuccessors interface {
	HomeNextEpisodes(context.Context, int64, []RatingKey) (map[RatingKey]*Title, error)
}

// OwnedHomeEpisodeTallies reads counts in the library's source.
type OwnedHomeEpisodeTallies interface {
	HomeOwnedEpisodeTallies(context.Context, string, int64, []RatingKey) (map[RatingKey]AiredEpisodeTally, error)
}

type HomeEpisodeCardOrder interface {
	HomeCardOrder(context.Context, *User, []RatingKey, []RatingKey) (map[RatingKey]HomeEpisodeGroup, error)
}

type OwnedHomeEpisodeCardOrder interface {
	HomeOwnedCardOrder(context.Context, *User, []RatingKey, []RatingKey, string) (map[RatingKey]HomeEpisodeGroup, error)
}

type LiveTVGuideShelfReader interface {
	GuideShelf(context.Context, *User, time.Time, time.Time, string, int) ([]LiveTVProgramme, []LiveTVChannel, error)
}

type SpokenHomeFactsReader interface {
	SpokenHomeFacts(context.Context, *User, []RatingKey, []RatingKey) (map[RatingKey]SpokenHomeBook, error)
}

// HomePlaylistReader accepts a library filter. The host compiles the filter
// and reads playlist summaries without exposing storage predicates.
type HomePlaylistReader interface {
	HomePlaylistCards(context.Context, int64, int, LibraryID, MediaType, *Filter, int) ([]HomePlaylistCard, error)
}
