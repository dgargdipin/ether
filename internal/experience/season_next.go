package experience

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SeasonNextEpisode selects resume, then the first available episode after the
// last watched one, then the first available aired episode. An active resume
// remains eligible even if discovery availability has changed since playback.
// eps must already be in viewer-visible presentation order.
func SeasonNextEpisode(eps []core.Title, st map[core.RatingKey]core.WatchStatus, now time.Time, unavailable func(*core.Title) bool) *core.Title {
	lastWatched, resume := -1, -1
	var resumeState core.WatchStatus
	for i := range eps {
		if eps[i].Type != core.TypeEpisode || (!eps[i].Released.IsZero() && eps[i].Released.After(now)) {
			continue
		}
		ws := st[eps[i].Key]
		ws.Key = eps[i].Key
		if ws.MoreRecentResume(resumeState) {
			resume, resumeState = i, ws
		}
		if ws.ContinueFinished() {
			lastWatched = i
		}
	}
	if resume >= 0 {
		return &eps[resume]
	}
	for i := lastWatched + 1; i < len(eps); i++ {
		if eps[i].Type != core.TypeEpisode || (!eps[i].Released.IsZero() && eps[i].Released.After(now)) {
			continue
		}
		if !st[eps[i].Key].ContinueFinished() && (unavailable == nil || !unavailable(&eps[i])) {
			return &eps[i]
		}
	}
	for i := range eps {
		if eps[i].Type == core.TypeEpisode && (eps[i].Released.IsZero() || !eps[i].Released.After(now)) && (unavailable == nil || !unavailable(&eps[i])) {
			return &eps[i]
		}
	}
	return nil
}
