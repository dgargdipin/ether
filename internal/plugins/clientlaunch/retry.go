package clientlaunch

import "errors"

const DownloadTimeout = "source_download_timeout"
const SourceQueued = "source_queued"

// PreviousAttempt is the only retry information given to the plugin.
type PreviousAttempt struct {
	CandidateRef string `json:"candidateRef"`
	Reason       string `json:"reason"`
}

func (s *Service) recordRetryCandidate(token, candidateRef string, err error) {
	var problem *ResourceProblem
	if candidateRef == "" || !errors.As(err, &problem) || (problem.Code != "preparing" && problem.Code != SourceQueued) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.tickets[token]; entry != nil && !entry.retryUsed {
		entry.retryCandidate = candidateRef
	}
}

// BeginRetry claims a single logical retry of a scoped download. A preparing
// launch POST releases its claim so the client can poll the same attempt.
func (s *Service) BeginRetry(viewer int64, device, item, titleID, token, reason string) (PreviousAttempt, func(bool), bool) {
	if len(token) != 48 || device == "" || reason != DownloadTimeout {
		return PreviousAttempt{}, nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.tickets[token]
	if entry == nil || entry.grant.viewer != viewer || entry.grant.device != device ||
		entry.grant.item != item || entry.titleID != titleID || !s.now().Before(entry.grant.expiry) ||
		entry.retryCandidate == "" || entry.retryClaimed || entry.retryUsed {
		return PreviousAttempt{}, nil, false
	}
	entry.retryClaimed = true
	return PreviousAttempt{CandidateRef: entry.retryCandidate, Reason: reason}, func(terminal bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry.retryUsed = terminal
		entry.retryClaimed = false
	}, true
}
