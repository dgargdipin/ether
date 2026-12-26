package core

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// TitleWatchLookup returns the fully watched titles in a viewer's candidate set.
type TitleWatchLookup func(context.Context, *User, []Title) (map[RatingKey]bool, error)

// HomeSituation carries local time for row ranking and client context for impressions.
type HomeSituation struct {
	Device        string   // Device class recorded with impressions.
	Protocol      Protocol `json:"-"` // Delivery protocol, independent of the client product.
	Daypart       string
	Weekend       bool
	Now           time.Time
	LibraryID     int
	Tab           string
	TitlesWatched func(context.Context, *User, []Title) (map[RatingKey]bool, error) `json:"-"`

	Product, Platform, SessionID, ClientID string
}

// NeutralHomeRow carries a stable producer identity and semantic row type.
// Kind is the owner-layout identity (for example a collection rule), not a wire context.
type NeutralHomeRow struct {
	TitleMessage     *rowtext.Message `json:"-"`
	CollectionEdited bool
	ItemLimit        int // Visible title count when Items includes dedupe alternatives.
	ID, Title, Kind  string
	// ProducerID identifies the source of a library projection whose ID is
	// unique to the projection.
	ProducerID string
	// UnwatchedItemCount is supplied by renderers with painted watch state.
	UnwatchedItemCount   *int
	Purpose              RowPurpose
	Type                 MediaType
	Items                []Title
	ItemCount            int
	RankedTop10          bool
	PreviewOnFocus       bool
	PreviewOnFocusPolicy *bool
	Always               bool
	// Style is the owner's row style (RowPolicy.Style); "" leaves the
	// app's own style in place.
	Style string
	// HideWatched asks the app to drop the viewer's watched titles.
	HideWatched bool
	// Present is how the app should draw the row (Recommendations pages).
	// The engine fills it in FinalizeNeutralHome; apps copy it to the wire.
	Present RowPresentation
}

// NeutralHomeLayoutSource arranges rows without a protocol-specific context.
type NeutralHomeLayoutSource interface {
	FinalizeNeutralHome(context.Context, *User, HomeSituation, string, []NeutralHomeRow) ([]NeutralHomeRow, error)
}

// NeutralImpression is a server-issued snapshot of a delivered row.
type NeutralImpression struct {
	Surface            Protocol
	ObservedAt         time.Time // When the client reported the impression.
	Situation          HomeSituation
	RowID, Kind, Title string
	Purpose            RowPurpose
	Rank               int
	Items              []RatingKey
	Collection         RatingKey
	Item               RatingKey // Parent item for detail rows.
	Placement, ViewID  string
	Entries            []NeutralEntryRef
	// EntryOffset is where Entries[0] sits in the delivered row. A card's
	// receipt carries only its own entry, so it records its offset here.
	EntryOffset int `json:",omitempty"`
}

// NeutralEntryRef identifies one delivered entry in a stable namespace.
type NeutralEntryRef struct {
	Kind, ID               string
	Badge                  string `json:"badge,omitempty"`
	Watchlist              bool   `json:"watchlist,omitempty"`
	DetailCollectionMember bool   `json:"detailCollectionMember,omitempty"`
}

// NeutralImpressionSink records a validated server-issued row snapshot.
type NeutralImpressionSink interface {
	RecordNeutralImpression(*User, NeutralImpression)
}
