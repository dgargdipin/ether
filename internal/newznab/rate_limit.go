package newznab

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/retryafter"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("newznab", 2, `
CREATE TABLE newznab_rate_limit (
  indexer_id TEXT PRIMARY KEY,
  retry_at INTEGER NOT NULL
);`)
	// Older pauses have no endpoint identity and cannot be attributed safely.
	store.Register("newznab_cooldowns", 1, `
CREATE TABLE newznab_account_cooldowns (
  indexer_id TEXT NOT NULL,
  endpoint TEXT NOT NULL,
  retry_at_ns BIGINT NOT NULL,
  PRIMARY KEY(indexer_id, endpoint)
);`)
}

type rateLimitState struct {
	mu        sync.Mutex
	account   cooldownAccount
	keepUntil time.Time
	until     time.Time // confirmed quota refusal
	hintUntil time.Time // advisory header on a successful HTTP response
	recovered time.Time
}

// There is no universal Newznab account-quota discovery endpoint. Let the
// service enforce its actual allowance; after a refusal, honor Retry-After.
// When no reset time is supplied, make one new attempt after a modest pause,
// rather than assuming a daily reset time in the server's timezone.
const defaultRateLimitPause = 15 * time.Minute

// maxRateLimitPause bounds a service-requested pause: daily allowances
// reset within a day, and a bogus Retry-After (a proxy, a misconfigured
// service) must not silently disable an indexer for months.
const maxRateLimitPause = 24 * time.Hour

func retryTime(header string, now time.Time) time.Time {
	if d, ok := retryafter.Parse(header, now, maxRateLimitPause); ok {
		return retryDeadline(now, d)
	}
	return now.Add(defaultRateLimitPause)
}

func retryDeadline(now time.Time, delay time.Duration) time.Time {
	if delay == 0 {
		delay = time.Second
	}
	return now.Add(delay)
}

func deadlineSeconds(deadline time.Time) int64 {
	seconds := deadline.Unix()
	if deadline.Nanosecond() != 0 {
		seconds++
	}
	return seconds
}

type cooldownAccount struct {
	id, endpoint string
}

type cooldownAccountKey struct{}

func (c *Client) cooldownAccount() cooldownAccount {
	cfg := c.Config()
	id := cfg.ID
	if id == "" {
		id = indexerName(cfg)
	}
	return cooldownAccount{id: id, endpoint: capsEndpointFor(cfg)}
}

func (c *Client) withCooldownAccount(ctx context.Context) context.Context {
	if _, ok := ctx.Value(cooldownAccountKey{}).(cooldownAccount); ok {
		return ctx
	}
	return context.WithValue(ctx, cooldownAccountKey{}, c.cooldownAccount())
}

func (c *Client) requestCooldownAccount(ctx context.Context) cooldownAccount {
	if account, ok := ctx.Value(cooldownAccountKey{}).(cooldownAccount); ok {
		return account
	}
	return c.cooldownAccount()
}

// selectCooldownAccount is called with rate.mu held.
func (c *Client) selectCooldownAccount() cooldownAccount {
	account := c.cooldownAccount()
	if c.rate.account != account {
		c.rate.account = account
		c.rate.keepUntil = time.Time{}
		c.rate.until, c.rate.hintUntil, c.rate.recovered = time.Time{}, time.Time{}, time.Time{}
	}
	return account
}

func (c *Client) rateLimitUntil(ctx context.Context) (time.Time, error) {
	c.rate.mu.Lock()
	defer c.rate.mu.Unlock()
	account := c.selectCooldownAccount()
	now := c.now()
	// A peer may have recorded a pause since our last request.
	if c.db != nil && !now.Before(c.rate.until) {
		var at int64
		err := c.db.QueryRowContext(ctx, `SELECT retry_at_ns FROM newznab_account_cooldowns WHERE indexer_id=? AND endpoint=?`, account.id, account.endpoint).Scan(&at)
		if err != nil && err != sql.ErrNoRows {
			return time.Time{}, err
		}
		if err == nil {
			stored := time.Unix(0, at)
			if limit := now.Add(maxRateLimitPause); stored.After(limit) {
				stored = limit
				c.queueUsageJob(func(ctx context.Context) error {
					_, err := c.db.ExecContext(ctx, `UPDATE newznab_account_cooldowns SET retry_at_ns=? WHERE indexer_id=? AND endpoint=? AND retry_at_ns=?`, limit.UnixNano(), account.id, account.endpoint, at)
					return err
				})
			}
			c.rate.until = later(c.rate.until, stored)
		}
	}
	until := later(c.rate.until, c.rate.hintUntil)
	if keepFlight(ctx) {
		until = later(until, c.rate.keepUntil)
	}
	return until, nil
}

func (c *Client) recordRateLimit(ctx context.Context, retryAfter string, cause error) error {
	now := c.now()
	until := retryTime(retryAfter, now)
	if _, ok := retryafter.Parse(retryAfter, now, maxRateLimitPause); !ok {
		var ae *APIError
		prowlarr := strings.HasPrefix(c.indexerID(), "prowlarr-") ||
			strings.Contains(c.Config().URL, "/api/v1/indexer/") ||
			strings.HasPrefix(strings.ToLower(c.Name()), "prowlarr / ")
		if errors.As(cause, &ae) && quotaDescription(ae.Description) {
			// Prowlarr limits use a sliding hour or day. Without its
			// Retry-After the age of the oldest charged request is unknown.
			if window := windowDuration(quotaWindow.FindStringSubmatch(ae.Description)); window > 0 {
				until = now.Add(window)
			} else if prowlarr {
				until = now.Add(24 * time.Hour)
			}
		} else if prowlarr && errors.As(cause, &ae) && (ae.HTTPStatus == http.StatusTooManyRequests || ae.Code == http.StatusTooManyRequests) {
			until = now.Add(24 * time.Hour)
		}
	}
	if keepFlight(ctx) && c.Config().IsAddon() {
		account := c.requestCooldownAccount(ctx)
		c.rate.mu.Lock()
		if c.selectCooldownAccount() == account {
			until = later(until, c.rate.keepUntil)
			c.rate.keepUntil = until
		}
		c.rate.mu.Unlock()
		return &core.SourceCooldownError{Account: c.Name(), Until: until, Cause: errors.Join(core.ErrBudgetExhausted, cause)}
	}
	if key := c.requestPaceKey(ctx); key != "" {
		c.hosts.pacer(key).noteThrottle()
	}
	account := c.requestCooldownAccount(ctx)
	c.rate.mu.Lock()
	current := c.selectCooldownAccount() == account
	started, changed := false, true
	if current {
		started = !now.Before(c.rate.until)
		changed = until.After(c.rate.until)
		until = later(until, c.rate.until)
		c.rate.until = until
	}
	c.rate.mu.Unlock()
	if changed && c.db != nil {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, err := c.db.ExecContext(writeCtx, `INSERT INTO newznab_account_cooldowns(indexer_id, endpoint, retry_at_ns) VALUES (?,?,?)
ON CONFLICT(indexer_id, endpoint) DO UPDATE SET retry_at_ns=excluded.retry_at_ns
WHERE excluded.retry_at_ns > newznab_account_cooldowns.retry_at_ns`, account.id, account.endpoint, until.UnixNano())
		if err != nil {
			c.log.Warn("could not persist indexer pause", "outcome", logredact.ErrorKind(err))
		}
	}
	if started {
		c.log.Warn("indexer asked Ether to slow down",
			"indexer", c.Config().Name, "indexer_id", c.indexerID(), "retry_at", until)
		c.emitRateLimited(until, cause)
	}
	if current {
		c.reportThrottleImpact(ctx, until)
	}
	return &core.SourceCooldownError{Account: c.Name(), Until: until, Cause: errors.Join(core.ErrBudgetExhausted, cause)}
}

func (c *Client) accountCooldown(ctx context.Context) error {
	if until, err := c.rateLimitUntil(ctx); err == nil {
		err := c.cooldownError(until)
		c.reportThrottleImpact(ctx, core.SourceRetryAt(err))
		return err
	}
	return nil
}

// activeCooldown is the fast gate before pacing. The final budget
// reservation also checks persistent cooldowns shared with cluster peers.
func (c *Client) activeCooldown() error {
	c.rate.mu.Lock()
	c.selectCooldownAccount()
	until := later(c.rate.until, c.rate.hintUntil)
	c.rate.mu.Unlock()
	return c.cooldownError(until)
}

func (c *Client) cooldownError(until time.Time) error {
	if !c.now().Before(until) {
		return nil
	}
	return &core.IndexerBudgetError{Names: []string{c.Config().Name}, Waiting: true,
		Cause: &core.SourceCooldownError{Account: c.Name(), Until: until, Cause: errors.Join(errLocalBudget, core.ErrBudgetExhausted)}}
}

func (c *Client) requestPaceKey(ctx context.Context) string {
	if held, _ := ctx.Value(heldHostKey{}).(*heldHost); held != nil && held.paceKey != "" {
		return held.paceKey
	}
	return c.paceKey(c.Config().URL)
}

func rateLimitedHTTP(resp *http.Response, now time.Time) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	_, hasRetry := retryafter.Parse(resp.Header.Get("Retry-After"), now, maxRateLimitPause)
	return resp.StatusCode == http.StatusServiceUnavailable && hasRetry
}

// observeRateHeaders learns a ceiling from a declared limit and window, or
// spreads the remaining allowance over the time left in the current window.
func (c *Client) observeRateHeaders(ctx context.Context, resp *http.Response) string {
	retry, applyHint := c.responseRateHeaders(ctx, resp)
	applyHint()
	return retry
}

// responseRateHeaders records pacing immediately. The caller applies any
// account pause from a successful HTTP response after classifying its body.
func (c *Client) responseRateHeaders(ctx context.Context, resp *http.Response) (string, func()) {
	headers := resp.Header
	retry := headers.Get("Retry-After")
	key := c.requestPaceKey(ctx)
	if key == "" {
		return retry, func() {}
	}
	now := c.now()
	reset := rateHeaderReset(headers.Get("X-RateLimit-Reset"), now)
	limit, params, _ := strings.Cut(headers.Get("X-RateLimit-Limit"), ";")
	count, _ := strconv.Atoi(strings.TrimSpace(limit))
	window, _ := retryafter.Parse(headers.Get("X-RateLimit-Window"), now, maxRateLimitPause)
	if window == 0 {
		for param := range strings.SplitSeq(params, ";") {
			if value, ok := strings.CutPrefix(strings.TrimSpace(param), "w="); ok {
				window, _ = retryafter.Parse(value, now, maxRateLimitPause)
			}
		}
	}
	remaining, remainingErr := strconv.Atoi(strings.TrimSpace(headers.Get("X-RateLimit-Remaining")))
	const maxShortWindow = 10 * time.Minute
	// A declared window takes precedence over time left before reset.
	validFor := max(window, paceQuietPeriod)
	if window == 0 {
		window, validFor = reset, reset
		if remainingErr == nil {
			count = remaining
		}
	}
	throttled := rateLimitedHTTP(resp, now)
	if window > 0 && count > 0 {
		p := c.hosts.pacer(key)
		if window <= maxShortWindow {
			p.noteHeader(window/time.Duration(count)*20/19, validFor)
		} else {
			p.noteQuotaHeader(window, count)
		}
	}
	if _, valid := retryafter.Parse(retry, now, maxRateLimitPause); !valid && reset > 0 && (throttled || (remainingErr == nil && remaining == 0)) {
		retry = time.Unix(deadlineSeconds(now.Add(reset)), 0).UTC().Format(http.TimeFormat)
	}
	pause, valid := retryafter.Parse(retry, now, maxRateLimitPause)
	return retry, func() {
		if !valid || throttled || resp.StatusCode >= 400 {
			return
		}
		if window <= maxShortWindow {
			c.hosts.pacer(key).noteThrottle()
		}
		c.rate.mu.Lock()
		if c.selectCooldownAccount() == c.requestCooldownAccount(ctx) {
			c.rate.hintUntil = later(c.rate.hintUntil, now.Add(pause))
		}
		c.rate.mu.Unlock()
	}
}

func rateHeaderReset(raw string, now time.Time) time.Duration {
	// Some servers send Unix seconds, others send seconds until reset.
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err == nil && n >= 1_000_000_000 {
		d := time.Unix(n, 0).Sub(now)
		return min(max(0, d), maxRateLimitPause)
	}
	d, _ := retryafter.Parse(raw, now, maxRateLimitPause)
	return d
}

var quotaWindow = regexp.MustCompile(`(?i)\b(?:last|past)\s+(?:(\d+|an?)\s+)?(seconds?|secs?|minutes?|mins?|hours?|hrs?|days?)\b`)

func nextBudgetDay(now time.Time) time.Time {
	return now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
}

func (c *Client) reportThrottleImpact(ctx context.Context, until time.Time) {
	if c.events == nil || core.PlaybackReadFrom(ctx).PlayID == "" || c.requestCooldownAccount(ctx) != c.cooldownAccount() {
		return
	}
	c.rate.mu.Lock()
	confirmed := c.rate.until
	c.rate.mu.Unlock()
	// Advisory quota headers can defer requests without a throttle.
	if confirmed.IsZero() || !c.now().Before(confirmed) {
		return
	}
	c.events.PublishThrottleImpact(ctx, c.throttleSource(), until)
}

func (c *Client) throttleSource() events.SourceThrottlePayload {
	return events.SourceThrottlePayload{SourceID: c.indexerID(), SourceName: c.Name(), SourceKind: "indexer"}
}

func (c *Client) throttleRecovered(ctx context.Context, began time.Time) {
	if c.events == nil {
		return
	}
	c.rate.mu.Lock()
	account := c.selectCooldownAccount()
	now := c.now()
	report := c.requestCooldownAccount(ctx) == account && !began.Before(c.rate.until) &&
		(c.rate.recovered.IsZero() || c.rate.until.After(c.rate.recovered))
	if report {
		c.rate.recovered = now
	}
	c.rate.mu.Unlock()
	if report {
		_ = c.events.PublishTyped(events.EventSourceThrottleRecovered, events.SourceThrottlePayload{
			SourceID: account.id, SourceName: c.Name(), SourceKind: "indexer",
		}, events.WithCorrelation(events.Correlation{SourceID: account.id}), events.WithOccurredAt(now))
	}
}
