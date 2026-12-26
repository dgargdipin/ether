package problems

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/logredact"
)

const sourceHealthTTL = 15 * time.Minute
const sourceHealthLimit = 256

// ObservePluginSource keeps the latest failure for each plugin in memory.
// A successful publication clears the observation. Requests never persist it.
func (s *Service) ObservePluginSource(id, name string, err error) {
	if s == nil || id == "" {
		return
	}
	recordID := "home-source:" + id
	var message string
	if err != nil {
		message = logredact.String(err.Error())
		if s.opts.Redactor != nil {
			if redact := s.opts.Redactor(); redact != nil {
				message = redact(message)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, exists := s.sourceHealth[recordID]
	if r.Status == StatusMuted {
		return
	}
	if err == nil {
		delete(s.sourceHealth, recordID)
		return
	}
	if s.mutes[key(TypePluginHealth, id)] {
		return
	}
	if s.sourceHealth == nil {
		s.sourceHealth = make(map[string]record)
	}
	now := s.now().Truncate(time.Millisecond)
	if !exists || r.Status == StatusResolved || now.Sub(r.LastSeen) >= sourceHealthTTL {
		if !exists && len(s.sourceHealth) >= sourceHealthLimit {
			var oldest string
			var at time.Time
			var resolved bool
			for key, observed := range s.sourceHealth {
				if observed.Status == StatusMuted {
					continue
				}
				isResolved := observed.Status == StatusResolved
				seen := observed.LastSeen
				if isResolved {
					seen = observed.ResolvedAt
				}
				// Drop resolved history before displacing an open problem.
				if oldest == "" || (isResolved && !resolved) || (isResolved == resolved && seen.Before(at)) {
					oldest, at, resolved = key, seen, isResolved
				}
			}
			if oldest == "" {
				return
			}
			delete(s.sourceHealth, oldest)
		}
		r = record{ID: recordID, Type: TypePluginHealth, Severity: Warning, Status: StatusOpen, FirstSeen: now}
	}
	r.Subject = Subject{Kind: "plugin", ID: id, Name: cmp.Or(name, id)}
	r.LastSeen = now
	r.Occurrences++
	r.Facts = map[string]string{factRawError: clip(message, 1000)}
	s.sourceHealth[recordID] = r
}

func (s *Service) sourceProblems() []*record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sourceProblemsLocked(s.now())
}

func (s *Service) sourceProblemsLocked(now time.Time) []*record {
	var out []*record
	for id, r := range s.sourceHealth {
		if sourceProblemExpired(r, now) {
			delete(s.sourceHealth, id)
		} else if !s.mutes[key(r.Type, r.Subject.ID)] {
			out = append(out, &r)
		}
	}
	return out
}

func sourceProblemExpired(r record, now time.Time) bool {
	switch r.Status {
	case StatusMuted:
		return false
	case StatusResolved:
		return now.Sub(r.ResolvedAt) >= sourceHealthTTL
	default:
		return now.Sub(r.LastSeen) >= sourceHealthTTL
	}
}

func filterSourceProblems(records []*record, q Query, facets bool) []*record {
	matches := sourceProblemMatcher(q, facets)
	return slices.DeleteFunc(slices.Clone(records), func(r *record) bool { return !matches(r) })
}

func sourceProblemMatcher(q Query, facets bool) func(*record) bool {
	typ, area, severity := strings.TrimSpace(q.Type), strings.TrimSpace(q.Area), strings.TrimSpace(q.Severity)
	_, hasRef := ParseRef(q.Q)
	query := strings.ToLower(strings.TrimSpace(q.Q))
	status := q.Status
	if status == "" {
		status = StatusOpen
	}
	return func(r *record) bool {
		if hasRef || (typ != "" && typ != r.Type) ||
			(!facets && ((area != "" && area != "plugins") || (severity != "" && severity != r.Severity))) {
			return false
		}
		// The Problems history tab also includes muted items.
		if r.Status != status && !(status == StatusResolved && r.Status == StatusMuted) {
			return false
		}
		return query == "" || strings.Contains(strings.ToLower(problemHeadline(r).english), query) ||
			strings.Contains(strings.ToLower(r.Subject.Name), query) || strings.Contains(r.Type, query)
	}
}

func (s *Service) resolveSourceProblem(id string) (*record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	r, ok := s.sourceHealth[id]
	if !ok || sourceProblemExpired(r, now) || s.mutes[key(r.Type, r.Subject.ID)] {
		return nil, ErrNotFound
	}
	if r.Status == StatusResolved {
		return nil, nil
	}
	s.markSourceResolvedLocked(&r, now)
	return &r, nil
}

func (s *Service) resolveOpenSourceProblems(q Query) []*record {
	q.Status = StatusOpen
	matches := sourceProblemMatcher(q, false)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var resolved []*record
	for _, r := range s.sourceProblemsLocked(now) {
		if matches(r) {
			s.markSourceResolvedLocked(r, now)
			resolved = append(resolved, r)
		}
	}
	return resolved
}

func (s *Service) markSourceResolvedLocked(r *record, at time.Time) {
	r.storedStatus = r.Status
	r.Status, r.ResolvedAt, r.ResolvedBy = StatusResolved, at, "owner"
	r.Headline = problemHeadline(r).english
	s.sourceHealth[r.ID] = *r
}

func (s *Service) setSourceMute(id string, mute bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.sourceHealth[id]
	if !ok {
		return ErrNotFound
	}
	if mute {
		r.Status, r.ResolvedAt = StatusMuted, s.now()
	} else {
		if r.Status == StatusResolved {
			r.LastSeen = s.now()
		}
		r.Status, r.ResolvedAt = StatusOpen, time.Time{}
	}
	s.sourceHealth[id] = r
	return nil
}
