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
	ViewerHomeLayoutStamp() string
	ViewerRowBindings(context.Context, core.RowPage, int64, []Row) map[string]core.RowOverride
	SaveViewerRowPage(context.Context, core.RowPage) error
	ViewerRowTitle(context.Context, *Viewer, string, *core.Row) (kind, title string)
}

type RowPage = core.RowPage
type PageVariant = core.PageVariant
type RowOverride = core.RowOverride
type RowPlacement = core.RowPlacement
type RowAudience = core.Audience

const (
	RowPlacementHide    = core.PlacementHide
	RowPlacementShow    = core.PlacementShow
	RowPlacementPinned  = core.PlacementPinned
	RowAudienceEveryone = core.AudienceEveryone
)
