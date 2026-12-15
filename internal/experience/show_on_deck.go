package experience

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ShowOnDeck selects the resumed or next regular episode in the viewer's order.
func ShowOnDeck(eps []core.Title, st map[core.RatingKey]core.WatchStatus, unavailable func(*core.Title) bool) *core.Title {
	return frontend.SelectNextEpisode(eps, st, true, unavailable)
}
