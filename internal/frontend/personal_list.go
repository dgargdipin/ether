package frontend

import "context"

type PersonalList string

const (
	FavoritesList     PersonalList = "favorite"
	WatchlistList     PersonalList = "watchlist"
	NotInterestedList PersonalList = "not_interested"
)

// PersonalListPage is a window of unique saved identities in membership order.
// NextOffset refers to the membership window, including entries whose titles
// are missing or hidden. Zero marks the last page.
type PersonalListPage struct {
	Keys       []RatingKey
	NextOffset int
	// Saved watchlist entries can have metadata before they are in the catalogue.
	Titles map[RatingKey]Title
	Badges map[RatingKey]string
}

type PersonalListReader interface {
	PersonalList(context.Context, *Viewer, Device, PersonalList, PageQuery) (PersonalListPage, error)
}
