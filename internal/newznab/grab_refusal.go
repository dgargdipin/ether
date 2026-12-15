package newznab

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

// GrabRefusal is a temporary refusal to download a particular release.
type GrabRefusal struct {
	RetryAt      time.Time
	HTTPStatus   int
	DocumentCode int
}

func (e *GrabRefusal) Error() string { return "indexer temporarily refused this NZB grab" }
func (e *GrabRefusal) Unwrap() error { return core.ErrNotAvailable }

var grabWindow = regexp.MustCompile(`(?i)\b(?:within|in|after)\s+(?:(?:the\s+)?(?:last|past)\s+)?(?:(\d+|an?)\s*[- ]?\s*)?(seconds?|secs?|minutes?|mins?|hours?|hrs?|days?)\b`)

// ClassifyGrabRefusal recognizes duplicate-grab responses and release grab
// limits. Account-wide quota errors and unrelated conflicts remain distinct.
func ClassifyGrabRefusal(err error, now time.Time) *GrabRefusal {
	var refusal *GrabRefusal
	if errors.As(err, &refusal) {
		return refusal
	}
	var api *APIError
	if !errors.As(err, &api) {
		return nil
	}
	desc := strings.ToLower(api.Description)
	// Scope comes from the document. An independent account directive
	// takes precedence over release wording in the same response.
	if strings.Contains(desc, "api limit") || strings.Contains(desc, "indexer grab limit") ||
		strings.Contains(desc, "account-wide") || strings.Contains(desc, "account grab limit") {
		return nil
	}
	limitedRelease := strings.Contains(desc, "grab limit") &&
		(strings.Contains(desc, "this nzb") || strings.Contains(desc, "this release") ||
			(api.Code == http.StatusConflict && !strings.Contains(desc, "indexer grab limit") && !strings.Contains(desc, "daily")))
	if !strings.Contains(desc, "already grabbed") && !limitedRelease {
		return nil
	}

	pause := windowDuration(grabWindow.FindStringSubmatch(desc))
	if pause == 0 {
		pause = defaultRateLimitPause
	}
	return &GrabRefusal{RetryAt: now.Add(pause)}
}

// windowDuration converts a matched count and unit up to the account pause cap.
func windowDuration(parts []string) time.Duration {
	if parts == nil {
		return 0
	}
	unit := time.Second
	switch strings.ToLower(parts[2])[0] {
	case 'm':
		unit = time.Minute
	case 'h':
		unit = time.Hour
	case 'd':
		unit = 24 * time.Hour
	}
	count := parts[1]
	if count == "" || strings.EqualFold(count, "a") || strings.EqualFold(count, "an") {
		count = "1"
	}
	d, _ := retryafter.Parse(count, time.Time{}, maxRateLimitPause/unit*time.Second)
	return d / time.Second * unit
}

func (e *GrabRefusal) setRetryAfter(header string, now time.Time) {
	if d, ok := retryafter.Parse(header, now, maxRateLimitPause); ok {
		e.RetryAt = retryDeadline(now, d)
	}
}
