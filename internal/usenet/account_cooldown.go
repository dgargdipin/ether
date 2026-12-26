package usenet

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

const maxAccountCooldown = 24 * time.Hour

var retryDelayPattern = regexp.MustCompile(`(?i)\bretry(?:-after\s*:\s*|\s+(?:after|in)\s+)([0-9]+)(?:\s*(seconds?|secs?|minutes?|mins?|hours?|hrs?))?\b`)

func (p *pool) recordAccountCooldown(err error) error {
	var reply *ProtocolError
	if !errors.As(err, &reply) {
		return nil
	}
	switch reply.Code {
	case http.StatusTooManyRequests:
	case 400, 481, 482, 502:
		msg := strings.ToLower(reply.Msg)
		// Maintenance replies can give a retry time for the service outage.
		if errors.Is(reply, ErrConnectionLimit) || strings.Contains(msg, "maintenance") || !isRateLimitReply(msg) {
			return nil
		}
	default:
		return nil
	}
	now := p.brk.now()
	var delay time.Duration
	if match := retryDelayPattern.FindStringSubmatch(reply.Msg); len(match) != 0 {
		if parsed, ok := retryafter.Parse(match[1], now, maxAccountCooldown); ok {
			switch unit := strings.ToLower(match[2]); {
			case strings.HasPrefix(unit, "m"):
				parsed = min(parsed*60, maxAccountCooldown)
			case strings.HasPrefix(unit, "h"):
				parsed = min(parsed*3600, maxAccountCooldown)
			}
			delay = max(time.Second, parsed)
		}
	}
	name := providerLabel(p.cfg)
	cooldown, started := p.brk.pauseAccount(name, delay)
	if started {
		p.log.Warn("Usenet account asked Ether to slow down", "retry_at", cooldown.Until)
		if p.o != nil && p.o.Events != nil {
			_ = p.o.Events.PublishTyped(events.EventProviderQuotaExhausted, events.ProviderQuotaExhaustedPayload{
				ProviderID: p.key, ProviderName: name, Kind: "usenet",
				Metric: "rate_limit", ResetsAt: &cooldown.Until,
			}, events.WithCorrelation(events.Correlation{SourceID: p.key}), events.WithOccurredAt(now))
		}
	}
	return cooldown
}

func (b *breaker) pauseAccount(name string, delay time.Duration) (*core.SourceCooldownError, bool) {
	b.mu.Lock()
	now := b.now()
	started := !now.Before(b.rateUntil)
	stated := delay > 0
	// Concurrent refusals during one cooldown share the same backoff step.
	if started {
		b.rateBackoff = cappedDouble(b.rateBackoff, b.minBackoff, b.maxBackoff)
		if delay == 0 {
			delay = b.rateBackoff
		}
	}
	// A server deadline supersedes the local estimate. If multiple replies
	// specify a delay, keep the latest server deadline.
	if until := now.Add(delay); delay > 0 && (until.After(b.rateUntil) || stated && !b.rateDelayStated) {
		b.rateUntil = until
		b.rateName = name
		b.rateDelayStated = stated
		b.signalLocked()
	}
	cooldown := b.accountCooldownLocked()
	b.mu.Unlock()
	if started && b.onChange != nil {
		b.onChange()
	}
	return cooldown, started
}

func (b *breaker) accountCooldown() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.now().Before(b.rateUntil) {
		return b.accountCooldownLocked()
	}
	return nil
}

func (b *breaker) accountCooldownLocked() *core.SourceCooldownError {
	return &core.SourceCooldownError{Account: b.rateName, Until: b.rateUntil, Cause: ErrProviderBackoff}
}

func (p *pool) reportThrottleImpact(ctx context.Context, err error) {
	var cooldown *core.SourceCooldownError
	if p.o != nil && p.o.Events != nil && errors.As(err, &cooldown) {
		p.o.Events.PublishThrottleImpact(ctx, events.SourceThrottlePayload{
			SourceID: p.key, SourceName: providerLabel(p.cfg), SourceKind: "provider",
		}, cooldown.Until)
	}
}
