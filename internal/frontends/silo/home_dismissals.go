package silo

import (
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// homeDismissal removes a card from the viewer's Continue Watching or Next Up
// row (PUT /api/v2/home/dismissals/{surface}/{id}). Both rows read the same
// per-viewer removal, keyed by the movie or by the episode's show, and resume
// state is kept, so playing the title again brings it back. A card another
// device has already played past removes nothing: the reply is the same 204
// and the next Home shows the newer card.
func (i *instance) homeDismissal(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	surface := r.PathValue("surface")
	switch surface {
	case "continue_watching", "next_up":
	default:
		notFound(w)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		notFound(w)
		return
	}
	var body struct {
		ProgressUpdatedAt time.Time `json:"progress_updated_at"`
		SeriesID          string    `json:"series_id"`
	}
	if decode(r, &body) != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	missing := ""
	if surface == "continue_watching" && body.ProgressUpdatedAt.IsZero() {
		missing = "progress_updated_at"
	} else if surface == "next_up" && body.SeriesID == "" {
		missing = "series_id"
	}
	if missing != "" {
		problem(w, http.StatusUnprocessableEntity, siloProblemPrefix+"validation_failed", "Validation failed", missing+" is required")
		return
	}
	seen := body.ProgressUpdatedAt
	if surface == "next_up" {
		seen = time.Time{}
	}
	ctx := frontend.WithWatchOrigin(r.Context(), frontend.WatchOrigin{Surface: "silo", ClientID: device(r).ID})
	stale, err := i.dismissalStale(r.WithContext(ctx), v, key, seen)
	if err == nil && !stale {
		err = i.host.Experience.RemoveFromContinue(ctx, v, key)
	}
	if err != nil {
		personalItemError(w, err)
		return
	}
	i.dropViewerSections(v.ID)
	w.WriteHeader(http.StatusNoContent)
}

// progressTime is the time a card in progress carries as its resume point.
func progressTime(st frontend.WatchStatus) time.Time {
	at := st.UpdatedAt
	if st.LastViewedAt.After(at) {
		at = st.LastViewedAt
	}
	return at.UTC().Truncate(time.Millisecond)
}

// dismissalStale reads the viewer's progress again and reports whether the
// title was played since the card was drawn. A removal covers the whole show,
// so applying it then would hide the newer episode or resume point. seen is
// the card's progress time; it is zero for a Next Up card, which has none.
func (i *instance) dismissalStale(r *http.Request, v *frontend.Viewer, key frontend.RatingKey, seen time.Time) (bool, error) {
	states, err := i.host.Experience.UserData(r.Context(), v, []frontend.RatingKey{key})
	if err != nil {
		return false, err
	}
	st := states[key]
	if seen.IsZero() {
		if st.CurrentResume() {
			return true, nil
		}
	} else if st.LastViewedAt.Truncate(time.Millisecond).After(seen) {
		// Playback moves LastViewedAt; a rating or a like moves only UpdatedAt.
		return true, nil
	}
	if key.Kind() != frontend.KindEpisode {
		return false, nil
	}
	show := key.Parent().Parent()
	if key.Allocated() {
		detail, err := i.host.Experience.Item(r.Context(), frontend.ItemRequest{Viewer: v, Device: device(r), Key: key, IntroOnly: true})
		if err != nil {
			return false, err
		}
		show = detail.Title.EpisodeShowKey()
	}
	rows, err := i.snapshotRows(r, frontend.RowRequest{Viewer: v, Device: device(r), Placement: frontend.PlacementHome, Purpose: frontend.RowContinue, Limit: 50})
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.Purpose != frontend.RowContinue {
			continue
		}
		for _, title := range rowTitles(row) {
			if title.EpisodeShowKey() != show {
				continue
			}
			if title.Key == key {
				return false, nil
			}
			if !seen.IsZero() || st.ViewCount > 0 {
				return true, nil
			}
			// Next Up may pick its episode by other rules, so another episode
			// here is newer only while it is being watched.
			states, err := i.host.Experience.UserData(r.Context(), v, []frontend.RatingKey{title.Key})
			return states[title.Key].CurrentResume(), err
		}
	}
	return false, nil
}
