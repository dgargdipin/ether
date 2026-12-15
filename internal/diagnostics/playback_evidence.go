package diagnostics

import (
	"slices"
	"strings"
)

func hypotheses(events []Event, confirmed bool) []Hypothesis {
	var hasPlay, hasPoll, hasEncoderFail bool
	receipts := make(map[string]Event)
	var playback []Event
	for _, e := range events {
		switch e.Kind {
		case KindPoll:
			hasPoll = true
		case KindRequestStarted:
			route := playbackRouteFor(strings.ToLower(e.Route))
			if route != otherRoute {
				hasPlay = true
			}
			if attempt := requestAttempt(e); route == manifestStartRoute && attempt != "" && !e.Uncorrelated {
				receipts[attempt] = e
			}
		case KindPlaybackRequested, KindMediaRequest, KindPlaybackReported, KindSourceChosen,
			KindSourceRejected, KindTranscodeDecision, KindPlaybackDecision, KindEncoderStarted:
			hasPlay = true
		case KindEncoderFailed:
			hasPlay = true
			hasEncoderFail = hasEncoderFail || !e.Uncorrelated
		case KindMediaBytes:
			if e.Bytes > 0 {
				hasPlay = true
				playback = append(playback, e)
			}
		case KindStreamRequested:
			hasPlay = true
			if e.Route == "" || playbackRouteFor(strings.ToLower(e.Route)) == manifestStartRoute {
				playback = append(playback, e)
			}
		}
	}
	var out []Hypothesis
	if !confirmed {
		out = append(out, Hypothesis{Code: "device_unconfirmed", Text: unknownDeviceText})
	}
	if hasPoll && !hasPlay {
		out = append(out, Hypothesis{Code: "companion_poll_only", Text: pollOnlyText})
	}
	if hasEncoderFail {
		out = append(out, Hypothesis{Code: "encoder_failed", Text: encoderFailedText})
	}

	// Put starts at receipt time so delivery recorded before completion can
	// match. Each payload belongs to at most one start. Different requests
	// for segments fall back to the most recent start in their own session.
	for i, e := range playback {
		if e.Kind == KindStreamRequested {
			if receipt, ok := receipts[requestAttempt(e)]; ok && !e.Uncorrelated {
				playback[i].Time = receipt.Time
			}
		}
	}
	slices.SortStableFunc(playback, func(a, b Event) int { return a.Time.Compare(b.Time) })
	byAttempt := make(map[string]int)
	bySession := make(map[string]int)
	delivered := make([]bool, len(playback))
	for i, e := range playback {
		if e.Uncorrelated {
			continue
		}
		if e.Kind == KindStreamRequested {
			if e.AttemptKey != "" {
				byAttempt[e.AttemptKey] = i
			}
			if e.SessionKey != "" {
				bySession[e.SessionKey] = i
			}
			continue
		}
		if start, ok := byAttempt[e.AttemptKey]; ok {
			delivered[start] = true
		} else if start, ok := bySession[e.SessionKey]; ok {
			delivered[start] = true
		}
	}
	for i, e := range playback {
		if e.Kind == KindStreamRequested && !delivered[i] {
			out = append(out, Hypothesis{
				Code: "playlist_without_delivery",
				Text: playlistWithoutDeliveryText,
				At:   &e.Time,
			})
		}
	}
	return out
}
