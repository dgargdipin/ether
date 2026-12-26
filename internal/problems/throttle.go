package problems

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	throttleRecoveredText = "The account is answering again"
	throttlePlayText      = "This play was affected by the account pause"
	throttleWindow        = time.Hour
	throttleThreshold     = 3
	throttleSamples       = "throttleSamples"
	throttleRetryAt       = "throttleRetryAt"
)

func isThrottle(kind string) bool {
	return kind == TypeProviderThrottled || kind == TypeIndexerRateLimited
}

// Keep the three most recent cooldown starts with the history row so a good
// response between pauses or a restart does not erase a repeat.
func throttleTransition(r *record, o Occurrence) signalTransition {
	d := signalTransition{newest: o, credit: 1, create: r == nil}
	if r != nil && o.At.Before(r.ResolvedAt) {
		return signalTransition{}
	}
	var samples []int64
	if r != nil {
		if r.Occurrences == 1 && r.Facts[throttleSamples] == "" && r.Affected.Plays == 0 {
			samples = append(samples, r.LastSeen.UnixMilli())
		}
		for _, value := range strings.Fields(r.Facts[throttleSamples]) {
			if at, err := strconv.ParseInt(value, 10, 64); err == nil {
				samples = append(samples, at)
			}
		}
	}
	if !o.Play {
		samples = append(samples, o.At.UnixMilli())
	}
	slices.Sort(samples)
	samples = slices.DeleteFunc(samples, func(at int64) bool {
		return at <= o.At.Add(-throttleWindow).UnixMilli()
	})
	if len(samples) > throttleThreshold {
		samples = samples[len(samples)-throttleThreshold:]
	}
	var timestamps []string
	for _, at := range samples {
		timestamps = append(timestamps, strconv.FormatInt(at, 10))
	}
	// Always overwrite the stored window, even if it just expired.
	o.Facts[throttleSamples] = strings.Join(timestamps, " ") + " "
	d.newest = o
	open := r != nil && r.Status == StatusOpen
	d.history = !open && !o.Play && len(samples) < throttleThreshold
	d.reopen = r != nil && !open && !d.history
	return d
}

func throttleRetryTime(until time.Time) string {
	return until.UTC().Format("15:04 MST")
}
