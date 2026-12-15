package transcode

import (
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/logredact"
)

// RelayOpeningFailure is available only to in-process callers. Playlist
// responses keep their existing generic message.
func (s *Session) RelayOpeningFailure() (first error, argumentFailure bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.relayOpeningError, s.relayArgumentFailure
}

// relayArgumentError identifies errors that another run with the same
// command cannot fix. Decode errors, missing streams, and generic filter or
// encoder initialization errors can depend on the arriving media.
func relayArgumentError(stderr string) string {
	for line := range strings.SplitSeq(stderr, "\n") {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "unrecognized option") ||
			strings.Contains(lower, "option not found") ||
			namelessFilterMiss(lower) || missingFilter(lower) != "" ||
			strings.Contains(lower, "unknown encoder") ||
			strings.Contains(lower, "error parsing global options") {
			return line
		}
	}
	return ""
}

func (s *Session) recordRelayExitLocked(r *run, err error) string {
	stderr := strings.TrimSpace(r.stderr.String())
	last := logredact.String(stderr[strings.LastIndexByte(stderr, '\n')+1:])
	exit := err
	if proc, ok := r.proc.(failedProc); ok {
		exit = redactScopedCommandError(proc.Process.Err(), r.spec)
	}
	status, reason := "0", "input ended"
	if exit != nil {
		status = logredact.String(exit.Error())
	}
	if err != nil {
		reason = "encoder failed"
	}
	// If Ether stopped the muxer after rejecting a fragment, its process
	// exit status and stderr can both be empty. Keep the validation error.
	var mediaError string
	if errors.Is(err, errNegativeFMP4DecodeTime) {
		mediaError = logredact.String(err.Error())
	}
	stopping := s.closed || r.stopped || s.cur != r
	switch {
	case stopping:
		reason = r.stopReason
		if reason == "" {
			reason = "producer stopped"
		}
	case r.stalled:
		reason = "encoder stalled"
	case r.decodeFallback != "":
		reason = r.decodeFallback
	}
	s.log.Info("owned relay encoder exited", "run", r.seq, "reason", reason,
		"exit_status", status, "stderr", last, "media_error", mediaError, "segments", r.produced)
	if stopping || s.liveTarget > 0 || r.produced > 0 {
		return ""
	}
	var argumentError string
	if err != nil && !r.stalled {
		argumentError = logredact.String(relayArgumentError(stderr))
	}
	if s.relayOpeningError == nil {
		detail := last
		if argumentError != "" {
			detail = argumentError
		} else if mediaError != "" {
			detail = mediaError
		} else if err != nil {
			for line := range strings.SplitSeq(stderr, "\n") {
				lower := strings.ToLower(line)
				if strings.Contains(lower, "error") || strings.Contains(lower, "failed") || strings.Contains(lower, "invalid") {
					detail = logredact.String(line)
					break
				}
			}
		}
		if detail == "" {
			s.relayOpeningError = fmt.Errorf("%s before first segment (%s)", reason, status)
		} else {
			s.relayOpeningError = fmt.Errorf("%s before first segment (%s): %s", reason, status, detail)
		}
	}
	return argumentError
}
