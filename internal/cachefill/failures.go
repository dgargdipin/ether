package cachefill

import (
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const maxFillAttempts = 3
const retryCooldown = 24 * time.Hour

type sourceFailure struct {
	reason string
	error
}

func (f sourceFailure) Unwrap() error { return f.error }

func classifyFailure(err error) (reason string, need int64) {
	var room roomError
	var profile *core.NoProfileReleaseError
	var language *core.RequiredAudioLanguageError
	switch {
	case errors.As(err, &room):
		return "space", room.need
	case errors.Is(err, core.ErrNoUsableFile), errors.Is(err, core.ErrNoMatchingReleaseFile),
		errors.Is(err, core.ErrWrongContent), errors.Is(err, core.ErrNotMediaFile):
		return "unplayable", 0
	case errors.As(err, &profile), errors.As(err, &language):
		return "quality", 0
	case errors.Is(err, core.ErrSourceUnavailable):
		return "source", 0
	case errors.Is(err, core.ErrNotAvailable), errors.Is(err, core.ErrNotFound):
		return "unavailable", 0
	default:
		var source sourceFailure
		if errors.As(err, &source) {
			return source.reason, 0
		}
		return "service", 0
	}
}

func (f failure) retryAfter() time.Duration {
	if f.need > 0 {
		return failureBackoff(f.count)
	}
	switch f.reason {
	case "unavailable", "unplayable", "quality", "source":
		// A later search can find a different source. Stop retrying this
		// failure cycle, then let the title become eligible again.
		return retryCooldown
	}
	if f.count >= maxFillAttempts {
		return retryCooldown
	}
	return failureBackoff(f.count)
}

func (f failure) keepFor() time.Duration {
	if f.need > 0 {
		return 48 * time.Hour
	}
	if f.retryAfter() == retryCooldown {
		return retryCooldown
	}
	return 48 * time.Hour
}

func summarizeFailures(full, prefixes map[core.RatingKey]retryState) map[string]int {
	type failureKey struct {
		key    core.RatingKey
		reason string
	}
	seen := make(map[failureKey]bool)
	summary := make(map[string]int)
	for _, failures := range []map[core.RatingKey]retryState{full, prefixes} {
		for key, state := range failures {
			reason := state.Reason
			if reason == "" && state.Need > 0 {
				reason = "space" // Older manifests recorded the size but no reason code.
			}
			k := failureKey{key, reason}
			if reason != "" && !seen[k] {
				seen[k] = true
				summary[reason]++
			}
		}
	}
	return summary
}
