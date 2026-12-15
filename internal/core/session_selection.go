package core

import "time"

// SessionCandidate is the identity and delivery state needed for selection.
type SessionCandidate struct {
	ID, Surface, ClientID, Release string
	Viewer                         int64
	Title                          RatingKey
	Opened                         bool
	StartedAt                      time.Time
}

type SessionSelectionPurpose uint8

const (
	ReuseSession SessionSelectionPurpose = iota
	ItemProgressSession
)

// SessionSelection chooses among live candidates. A nil scope accepts identities
// that the caller has already matched, including any protocol-specific aliases.
type SessionSelection struct {
	Purpose SessionSelectionPurpose
	Scope   *SessionScope
	Release string
	Exact   bool
}

type SessionScope struct {
	Surface    string
	AnySurface bool
	Viewer     int64
	ClientID   string
	Title      RatingKey
}

func (s SessionSelection) Prefers(candidate SessionCandidate, best *SessionCandidate) bool {
	if scope := s.Scope; scope != nil &&
		(candidate.Viewer != scope.Viewer || candidate.ClientID != scope.ClientID || candidate.Title != scope.Title ||
			(!scope.AnySurface && candidate.Surface != scope.Surface)) {
		return false
	}
	if s.Purpose == ReuseSession && s.Exact && s.Release == "" {
		return false
	}
	if s.Purpose == ReuseSession && s.Release != "" && candidate.Release != s.Release {
		return false
	}
	if best == nil {
		return true
	}
	if candidate.Opened != best.Opened {
		return candidate.Opened
	}
	if !candidate.StartedAt.Equal(best.StartedAt) {
		return candidate.StartedAt.After(best.StartedAt)
	}
	return candidate.ID > best.ID
}
