package silo

import (
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func (i *instance) mutation(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	if r.PathValue("kind") == "watched" && frontend.IsCatchUpGUID(r.PathValue("id")) {
		i.catchUpWatched(w, r, v, r.PathValue("id"))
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
	dev := device(r)
	ctx := frontend.WithWatchOrigin(r.Context(), frontend.WatchOrigin{Surface: "silo", ClientID: dev.ID})
	switch r.PathValue("kind") {
	case "not_interested":
		err = i.host.Experience.SetNotInterested(ctx, v, key, r.Method == "PUT")
	case "watchlist":
		err = i.host.Experience.SetWatchlist(ctx, v, key, r.Method == "PUT")
		if errors.Is(err, frontend.ErrWatchlistTraktPending) {
			w.Header().Set("X-Ether-Trakt-Pending", "true")
			err = nil
		}
	default:
		if r.Method == "PUT" {
			err = i.host.Experience.SetFavorite(ctx, v, key, true)
		} else if r.Method == "DELETE" {
			err = i.host.Experience.SetFavorite(ctx, v, key, false)
		}
	case "watched":
		if r.Method == "POST" {
			err = i.host.Experience.SetPlayed(ctx, v, key)
		} else {
			err = i.host.Experience.SetUnplayed(ctx, v, key)
		}
	}
	if err != nil {
		personalItemError(w, err)
		return
	}
	switch r.PathValue("kind") {
	case "watched", "not_interested":
		i.markViewerContinueDirty(v.ID)
	default:
		i.dropViewerSections(v.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}
func (i *instance) progressUpdate(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	writer, ok := i.host.Experience.(frontend.OfflineProgressWriter)
	if !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		notFound(w)
		return
	}
	var body struct {
		PositionSeconds float64 `json:"position_seconds"`
		DurationSeconds float64 `json:"duration_seconds"`
		Played          bool    `json:"played"`
		Refresh         bool    `json:"refresh"`
	}
	if decode(r, &body) != nil || body.PositionSeconds < 0 || body.DurationSeconds < 0 {
		http.Error(w, "Bad Request", 400)
		return
	}
	now := time.Now().UTC()
	sample := frontend.OfflineProgress{
		Position:   time.Duration(body.PositionSeconds * float64(time.Second)),
		Duration:   time.Duration(body.DurationSeconds * float64(time.Second)),
		ObservedAt: now,
		ReceivedAt: now,
		Played:     body.Played,
	}
	dev := device(r)
	ctx := frontend.WithWatchOrigin(r.Context(), frontend.WatchOrigin{Surface: "silo", ClientID: dev.ID})
	if err := writer.SetOfflineProgress(ctx, v, key, sample); err != nil {
		personalItemError(w, err)
		return
	}
	if body.Played || body.Refresh {
		i.markViewerContinueDirty(v.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) mutationRoutes() error {
	if err := i.router.Handle("PUT", "/api/v2/progress/{id}", http.HandlerFunc(i.progressUpdate)); err != nil {
		return err
	}
	if err := i.router.Handle("PUT", "/api/v2/home/dismissals/{surface}/{id}", http.HandlerFunc(i.homeDismissal)); err != nil {
		return err
	}
	for _, e := range []struct{ method, path, kind string }{{"PUT", "/api/v2/not-interested/{id}", "not_interested"}, {"DELETE", "/api/v2/not-interested/{id}", "not_interested"}, {"PUT", "/api/v2/watchlist/{id}", "watchlist"}, {"DELETE", "/api/v2/watchlist/{id}", "watchlist"}, {"PUT", "/api/v2/favorites/{id}", "favorite"}, {"DELETE", "/api/v2/favorites/{id}", "favorite"}, {"POST", "/api/v2/watched/{id}", "watched"}, {"DELETE", "/api/v2/watched/{id}", "watched"}} {
		kind := e.kind
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { r.SetPathValue("kind", kind); i.mutation(w, r) })
		if err := i.router.Handle(e.method, e.path, handler); err != nil {
			return err
		}
	}
	for _, e := range []struct{ path, kind string }{{"/api/v2/favorites/{id}", "favorite"}, {"/api/v2/watchlist/{id}", "watchlist"}} {
		kind := e.kind
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("kind", kind)
			i.membershipItem(w, r)
		})
		if err := i.router.Handle("GET", e.path, handler); err != nil {
			return err
		}
	}
	for _, e := range []struct {
		path string
		kind frontend.PersonalList
	}{{"/api/v2/favorites", frontend.FavoritesList}, {"/api/v2/watchlist", frontend.WatchlistList}} {
		kind := e.kind
		if err := i.router.Handle("GET", e.path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { i.personalList(w, r, kind) })); err != nil {
			return err
		}
	}
	return nil
}

// membershipItem serves one favorite or watchlist entry. added_at is the stored
// membership time, not the title's date added. Absence and inaccessibility are
// both 404; a present row without a real timestamp is unavailable.
func (i *instance) membershipItem(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	reader, ok := i.host.Experience.(frontend.MembershipReader)
	if !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		notFound(w)
		return
	}
	var got frontend.Membership
	if r.PathValue("kind") == "watchlist" {
		got, err = reader.WatchlistItem(r.Context(), v, device(r), key)
	} else {
		got, err = reader.FavoriteItem(r.Context(), v, device(r), key)
	}
	if err != nil {
		personalItemError(w, err)
		return
	}
	if !got.Present {
		notFound(w)
		return
	}
	if got.AddedAt == nil || got.AddedAt.IsZero() {
		http.Error(w, "Membership timestamp unavailable", 503)
		return
	}
	// The app reads membership as {item_id, added_at}; without item_id the
	// read failed and detail pages never showed an item as favourited or
	// on the watchlist.
	id := ids.RatingKeyGUID(key)
	reply(w, 200, map[string]any{"item_id": id, "content_id": id, "added_at": got.AddedAt.UTC().Format("2006-01-02T15:04:05.000Z")})
}
