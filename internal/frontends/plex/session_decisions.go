package plex

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func decisionOwner(pr *Request) frontend.DecisionOwner {
	if pr.User == nil {
		return frontend.DecisionOwner{}
	}
	return frontend.DecisionOwner{ID: trackID(pr.User.ID, pr.ClientID, pr.SessionID), UserID: pr.User.ID, ClientID: pr.ClientID, SessionID: pr.SessionID}
}
func (s *Server) armDecision(pr *Request, key frontend.RatingKey) {
	s.decisionArms.Arm(context.Background(), decisionOwner(pr), key)
}
func (s *Server) decisionArmed(pr *Request, key frontend.RatingKey) bool {
	return s.decisionArms.Armed(decisionOwner(pr), key)
}
func (s *Server) disarmDecision(pr *Request, key frontend.RatingKey) {
	s.decisionArms.Disarm(context.Background(), decisionOwner(pr), key)
}

func (s *Server) startDecisionArmed(r *http.Request, pr *Request, p playRequest) bool {
	owner := decisionOwner(pr)
	if s.cl != nil && (r.URL.Query().Get("session") != "" || r.URL.Query().Get("transcodeSessionId") != "") {
		owner.Generation = p.sessionID
	}
	return s.decisionArms.Armed(owner, p.key)
}
func (s *Server) refreshDecisionArms(now time.Time) { s.decisionArms.Refresh(now) }
func (s *Server) clearOwnDecisionArms()             { s.decisionArms.ClearOwn() }

// admitStart makes the decision a start request implies when the player sent
// none, as PMS does: Plex clients may open start.m3u8/start.mpd/start
// directly. It is handleDecision's admission with the start's own
// parameters: arm this player and title for the start's delivery generation,
// then wait for the source outside the owner gate. The start itself then
// prepares through the same policy path a decision uses, and keeps its own
// superseded (410) and session ownership (403) checks.
//
// The arm scopes a decision to one player and title. The HLS handler checks stopped
// deliveries again under the owner gate before opening an encoder.
//
// It returns nil once it has answered the request.
func (s *Server) admitStart(w http.ResponseWriter, r *http.Request) *http.Request {
	ctx := r.Context()
	if r.Method == http.MethodGet {
		ctx = frontend.WithExplicitPlay(ctx)
		r = r.WithContext(ctx)
	}
	pr := FromContext(ctx)
	if pr == nil || pr.User == nil {
		return r // lockPlaybackRequest answers 401
	}
	p, err := s.parsePlayRequest(r)
	if err != nil {
		return r // the start's own parse answers 400
	}
	selector := ""
	if p.fallbackEntry != nil {
		selector = p.fallbackEntry.requested.variantRelease
	} else {
		selector = s.resolveVariantSelection(ctx, pr, &p)
	}
	if isReleaseChoice(selector) {
		if !s.canChooseRelease(pr.User) {
			writePlaybackStatus(w, http.StatusForbidden)
			return nil
		}
		if strings.HasPrefix(selector, releaseHandlePrefix) {
			if _, err := s.releaseChoices.handle(selector, pr.User.ID, p.key, s.now(), false); err != nil {
				s.writeStartErr(w, r, pr, err)
				return nil
			}
		}
	}
	if s.decisionArmed(pr, p.key) {
		if !s.isExpKindKey(p.key) {
			return r
		}
		if e, ok := s.transcodes.get(p.sessionID); ok && e.playID != "" {
			return r
		}
		if err, failed := s.transcodes.takeFailure(p.sessionID, pr.User.ID, p.key, s.now()); failed && !errors.Is(err, frontend.ErrPrepareSlow) && !errors.Is(err, frontend.ErrPreparing) && !errors.Is(err, frontend.ErrJobsBusy) {
			return r
		}
	} else {
		owner := decisionOwner(pr)
		owner.Generation = p.sessionID
		if s.decisionArms.Stopped(ctx, owner, p.key) {
			if strings.HasSuffix(r.URL.Path, "/start.m3u8") {
				return r // use the completed decision, if any, under the owner gate
			}
			writePlaybackStatus(w, http.StatusBadRequest)
			return nil
		}
		if tt := chi.URLParam(r, "ttype"); tt != "video" && tt != "music" && tt != "audio" {
			return r // nothing to decide; the start refuses it unarmed
		}
		owner.Probe = r.Method == http.MethodHead
		s.decisionArms.Arm(ctx, owner, p.key)
		s.clearAttemptTermination(owner.ID)
		if isPlayableKey(p.key) {
			s.recentClients.recordTitle(r, pr, p.key, s.now())
		}
	}
	preparedCtx, _, err := s.awaitSource(ctx, r, pr, p)
	if playbackAdmissionInterrupted(w, r, ctx) {
		return nil
	}
	if err != nil {
		if strings.HasSuffix(r.URL.Path, "/start.m3u8") {
			owner := decisionOwner(pr)
			owner.Generation = p.sessionID
			if s.decisionArms.Stopped(ctx, owner, p.key) {
				s.finishLateHLSStart(w, r, pr, &p, "delivery_stopped_during_admission")
				return nil
			}
		}
		s.log.Info("start playback failed", "key", p.key, "reason", playbackMessage(err), "err", err, "decision", "implicit")
		s.writeStartErr(w, r, pr, err)
		return nil
	}
	return r.WithContext(preparedCtx)
}
