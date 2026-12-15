package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
)

// MyKids backs the "My kids" section of /ether/me: the Kids accounts the
// owner linked to the signed-in viewer as their parent. Every method takes
// the signed-in viewer as parentID and checks the link, and that the kid
// is still a Kids account, on every call. A kid the parent may not manage
// is core.ErrNotFound, answered 404 like a viewer that does not exist.
type MyKids interface {
	// Kids lists the parent's kids with today's watch time and what they
	// are watching now; an empty list for a viewer with no kids.
	Kids(ctx context.Context, parentID int64) (any, error)
	// KidPolicy is the part of a kid's settings a parent may change.
	KidPolicy(ctx context.Context, parentID, kidID int64) (any, error)
	// SaveKidPolicy merges the named fields into the kid's settings; a
	// field a parent may not change is refused.
	SaveKidPolicy(ctx context.Context, parentID, kidID int64, fields map[string]json.RawMessage) (any, error)
	// KidBonus adds bonus time for today.
	KidBonus(ctx context.Context, parentID, kidID int64, minutes int) (any, error)
	// MessageKid messages every stream of the kid, and with stop stops
	// them with the message as the reason.
	MessageKid(ctx context.Context, parentID, kidID int64, message string, stop bool) (any, error)
	// SelfContentGuide lets an adult manage only their own optional guide filter.
	SelfContentGuide(ctx context.Context, viewerID int64) (any, error)
	SaveSelfContentGuide(ctx context.Context, viewerID int64, fields map[string]json.RawMessage) (any, error)
}

// MyKidsInvalid is a parent request that breaks a rule; its text is shown
// to the parent.
type MyKidsInvalid string

func (e MyKidsInvalid) Error() string { return string(e) }

const maxMyKidsBody = 64 << 10

// myKidsParent is the signed-in viewer for a /api/me/kids route, or false
// after answering.
func (h *Handler) myKidsParent(w http.ResponseWriter, r *http.Request) (*core.Viewer, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return nil, false
	}
	viewer, err := h.portalViewer(r)
	if err != nil || viewer == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return nil, false
	}
	if h.deps.MyKids == nil {
		writeError(w, http.StatusNotFound, "not_found", "No such kid.")
		return nil, false
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxMyKidsBody)
	}
	return viewer, true
}

// myKidID is the {id} of a /api/me/kids/{id}/... route. A malformed id is
// a kid that does not exist.
func myKidID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "not_found", "No such kid.")
		return 0, false
	}
	return id, true
}

func (h *Handler) myKidsReply(w http.ResponseWriter, r *http.Request, v any, err error) {
	var invalid MyKidsInvalid
	switch {
	case errors.Is(err, core.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "No such kid.")
	case errors.As(err, &invalid):
		writeError(w, http.StatusBadRequest, "invalid", string(invalid))
	case err != nil:
		h.log.WarnContext(r.Context(), "my kids", "err", err)
		writeError(w, http.StatusInternalServerError, "my_kids", "That didn't work. Try again.")
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

// handleMyKids is GET /api/me/kids.
func (h *Handler) handleMyKids(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.myKidsParent(w, r)
	if !ok {
		return
	}
	v, err := h.deps.MyKids.Kids(r.Context(), viewer.ID)
	h.myKidsReply(w, r, v, err)
}

func (h *Handler) handleMyContentGuide(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.myKidsParent(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		v, err := h.deps.MyKids.SelfContentGuide(r.Context(), viewer.ID)
		h.myKidsReply(w, r, v, err)
		return
	}
	var fields map[string]json.RawMessage
	if decodeJSON(r, &fields) != nil || len(fields) == 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	v, err := h.deps.MyKids.SaveSelfContentGuide(r.Context(), viewer.ID, fields)
	h.myKidsReply(w, r, v, err)
}

// handleMyKidPolicy is GET and PUT /api/me/kids/{id}/policy.
func (h *Handler) handleMyKidPolicy(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.myKidsParent(w, r)
	if !ok {
		return
	}
	kid, ok := myKidID(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPut {
		v, err := h.deps.MyKids.KidPolicy(r.Context(), viewer.ID, kid)
		h.myKidsReply(w, r, v, err)
		return
	}
	var fields map[string]json.RawMessage
	if decodeJSON(r, &fields) != nil || len(fields) == 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	v, err := h.deps.MyKids.SaveKidPolicy(r.Context(), viewer.ID, kid, fields)
	h.myKidsReply(w, r, v, err)
}

// handleMyKidBonus is POST /api/me/kids/{id}/bonus.
func (h *Handler) handleMyKidBonus(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.myKidsParent(w, r)
	if !ok {
		return
	}
	kid, ok := myKidID(w, r)
	if !ok {
		return
	}
	var body struct {
		Minutes int `json:"minutes"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	v, err := h.deps.MyKids.KidBonus(r.Context(), viewer.ID, kid, body.Minutes)
	h.myKidsReply(w, r, v, err)
}

// handleMyKidMessage is POST /api/me/kids/{id}/message.
func (h *Handler) handleMyKidMessage(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.myKidsParent(w, r)
	if !ok {
		return
	}
	kid, ok := myKidID(w, r)
	if !ok {
		return
	}
	var body struct {
		Message string `json:"message"`
		Stop    bool   `json:"stop"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	v, err := h.deps.MyKids.MessageKid(r.Context(), viewer.ID, kid, body.Message, body.Stop)
	h.myKidsReply(w, r, v, err)
}
