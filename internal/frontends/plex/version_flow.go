package plex

import (
	"context"
	"database/sql"
	"github.com/braedonsaunders/ether/internal/frontend"
	"time"
)

const versionPreplayTTL = frontend.VersionPreplayTTL
const (
	versionRead   = frontend.VersionRead
	versionOffer  = frontend.VersionOffer
	versionFreeze = frontend.VersionFreeze
	versionEnd    = frontend.VersionEnd
	versionTouch  = frontend.VersionTouch
)

type versionSnapshot struct {
	variants []frontend.ReleaseVariant
	frozen   bool
	until    time.Time
}
type versionFlowStore struct{ flows frontend.VersionFlows }

func newVersionFlowStore(s *Server, db *sql.DB) *versionFlowStore {
	flows := s.sessionRuntime().NewVersionFlows(s.ctx, db)
	s.wg.Add(1)
	go func() { defer s.wg.Done(); flows.Run() }()
	return &versionFlowStore{flows: flows}
}
func (v *versionFlowStore) call(ctx context.Context, k playIdentityKey, vs []frontend.ReleaseVariant, mode int, now time.Time, ttl time.Duration) (versionSnapshot, error) {
	snap, err := v.flows.Call(ctx, frontend.VersionFlowKey{UserID: k.userID, ClientID: k.clientID, Key: k.key}, vs, mode, now, ttl)
	return versionSnapshot{snap.Variants, snap.Frozen, snap.Until}, err
}

func (s *Server) endVersionFlow(ctx context.Context, k playIdentityKey) {
	now := s.now()
	restarting := s.trackRestarts.pending(k, now)
	s.playIDs.mu.Lock()
	if e := s.playIDs.m[k]; e != nil {
		// End the freeze, keep the issued list: a stopped timeline is also
		// how a client restarts playback to apply a subtitle it just
		// downloaded (#389). It re-reads the item and addresses the Part
		// from the list it still holds, then re-decides with its held
		// mediaIndex; clearing the list here collapsed that re-read to
		// one Media and refused the index. The list expires with the
		// identity instead (playIdentityTTL from last use).
		if !e.configured || !restarting {
			e.frozen = false
			e.selected = 0
			e.admittedRelease = ""
			e.admittedPlayID = ""
			e.autoAligned = ""
		}
		e.flowUntil = time.Time{}
		e.at = now
	}
	s.playIDs.mu.Unlock()
	if s.versionFlows != nil {
		if _, err := s.versionFlows.call(ctx, k, nil, versionEnd, s.now(), 0); err != nil {
			s.log.Warn("end version flow", "err", err)
		}
	}
}

// liveOtherVersion returns the play ID of a live session this client already
// admitted for p.key on a different Media than the one p asked for, or "".
// Plex apps can send a decision for each listed Media of the title they are
// starting. A failed decision for one version answers that request only: it
// must not record the failure for, terminate, or thaw the session already
// admitted on another version.
func (s *Server) liveOtherVersion(pr *Request, p *playRequest) string {
	if pr == nil || pr.User == nil || p == nil || p.key == 0 || s.playback() == nil {
		return ""
	}
	admittedMedia, playID := s.playIDs.admitted(s.playIdentityFor(pr, p.key))
	if playID == "" || admittedMedia == 0 {
		return ""
	}
	requested := p.mediaID
	if requested == 0 {
		switch {
		case p.mediaIndex == 0 && p.requestedPart == 0:
			requested = int64(p.key) // Auto
		case p.mediaIndex > 0 && admittedMedia == int64(p.key):
			// A listed version other than the admitted Auto row.
		default:
			return ""
		}
	}
	if requested == admittedMedia {
		return ""
	}
	ps, ok := s.playback().Session(playID)
	if !ok || ps == nil || ps.Liveness == frontend.SessionLivenessStopped {
		return ""
	}
	return playID
}

// startQuestionsTime is how long after a version was admitted a decision for
// another one can belong to the same press of Play.
const startQuestionsTime = 5 * time.Second

// asksAboutEmptyRow reports a question that belongs to the start of another
// version: Plex for Android asks about every listed Media when a viewer
// presses Play on one of them. Looking up a row that no file fills yet means
// a search at the indexers and an NZB download, which only a viewer who picks
// that row should cause.
//
// A pick must never be refused, also not while the other version hangs. A
// request in a new playback session, one that comes later than the questions
// of a start, and one after the other version played or stopped is a pick.
func (s *Server) asksAboutEmptyRow(pr *Request, p *playRequest) bool {
	if !frontend.IsExplicitVersionSlotSelector(p.variantRelease) {
		return false
	}
	row, issued := s.issuedVersion(s.playIdentityFor(pr, p.key), p.variantRelease)
	if !issued || !placeholderSlot(row) {
		return false
	}
	playID := s.liveOtherVersion(pr, p)
	if playID == "" {
		return false
	}
	ps, ok := s.playback().Session(playID)
	if !ok || ps == nil || ps.StartupMediaDelivered() || ps.MediaDelivered() {
		return false
	}
	at, session := s.playIDs.admittedDecision(s.playIdentityFor(pr, p.key))
	return session == pr.SessionID && s.now().Sub(at) < startQuestionsTime
}

// endFailedVersionFlow ends the version flow after a failed admission,
// unless another version of the title is already live for this client.
func (s *Server) endFailedVersionFlow(ctx context.Context, pr *Request, p *playRequest) {
	if playID := s.liveOtherVersion(pr, p); playID != "" {
		s.log.Info("plex version admission failed; kept the admitted version", "key", p.key, "client", pr.ClientID,
			"mediaIndex", p.mediaIndex, "mediaID", p.mediaID, "admitted", playID)
		return
	}
	s.endVersionFlow(ctx, s.playIdentityFor(pr, p.key))
}
