package frontend

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

var ErrRowPageConflict = errors.New("row page revision changed")

// ProfileRowPages edits the viewer's variant in the shared Recommendations page.
type ProfileRowPages interface {
	ViewerRowPage(context.Context, string) core.RowPage
	HomeLayoutStampSource
	ViewerRowBindings(context.Context, core.RowPage, int64, []Row) map[string]core.RowOverride
	SaveViewerRowPage(context.Context, core.RowPage) error
	ViewerRowTitle(context.Context, *Viewer, string, *core.Row) (kind, title string)
}

// HomeLayoutStampSource identifies the effective Home Designer layout.
type HomeLayoutStampSource interface {
	ViewerHomeLayoutStamp() string
}

// SuggestionSlotPageSource reports whether a viewer's page for a section
// fills Picked by Ether slots, so a client caps rows only after filling them.
type SuggestionSlotPageSource interface {
	PageUsesSuggestionSlots(context.Context, *User, string) bool
}

// RecentlyAddedHomeSkipSource names the Home titles a library page's
// Recently Added leaves out, so a client that builds that feed itself
// removes them before taking its limit.
type RecentlyAddedHomeSkipSource interface {
	RecentlyAddedHomeSkip(ctx context.Context, viewer *User, hc HubContext, section string) map[RatingKey]bool
}

type RowPage = core.RowPage
type PageVariant = core.PageVariant
type RowOverride = core.RowOverride
type RowPlacement = core.RowPlacement
type RowAudience = core.Audience

const (
	RowPlacementHide    = core.PlacementHide
	RowPlacementPinned  = core.PlacementPinned
	RowAudienceEveryone = core.AudienceEveryone
)
