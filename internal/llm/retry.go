package llm

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (c *Client) completionContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// Keep the original HTTP timeout as a ceiling across all attempts.
	if c.http.Timeout > 0 {
		return context.WithTimeout(ctx, c.http.Timeout)
	}
	return context.WithCancel(ctx)
}

func transientCompletionStatus(status int) bool {
	switch status {
	case 0, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return true
	}
	return false
}

func completionRetryDelay(attempt int) time.Duration {
	delay := 500 * time.Millisecond << attempt
	return delay + rand.N(delay/4)
}

func retryAfter(header string, now time.Time) (time.Duration, bool) {
	const capDelay = 5 * time.Second
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseUint(header, 10, 64); err == nil {
		return time.Duration(min(seconds, uint64(capDelay/time.Second))) * time.Second, true
	}
	if when, err := http.ParseTime(header); err == nil {
		return min(max(0, when.Sub(now)), capDelay), true
	}
	return 0, false
}
