package usenet

import (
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
		message := strings.ToLower(reply.Msg)
		if !strings.Contains(message, "too many") && !strings.Contains(message, "rate limit") && !strings.Contains(message, "throttl") {
			return nil
		}
	default:
		return nil
	}
	now := p.brk.now()
	delay := 30 * time.Second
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
	} else if reply.Code != http.StatusTooManyRequests {
		return nil
	}
	name := providerLabel(p.cfg)
	cooldown, started := p.brk.pauseAccount(name, now.Add(delay))
	if started {
		p.log.Warn("Usenet account asked Ether to slow down", "provider", name, "retry_at", cooldown.Until)
		if p.o != nil && p.o.Events != nil {
			_ = p.o.Events.PublishTyped(events.EventProviderQuotaExhausted, events.ProviderQuotaExhaustedPayload{
				ProviderID: p.key, ProviderName: name, Kind: "usenet",
				Metric: "rate_limit", ResetsAt: &cooldown.Until,
			}, events.WithCorrelation(events.Correlation{SourceID: p.key}))
		}
	}
	return cooldown
}

func (b *breaker) pauseAccount(name string, until time.Time) (*core.SourceCooldownError, bool) {
	b.mu.Lock()
	started := !b.now().Before(b.rateUntil)
	if until.After(b.rateUntil) {
		b.rateUntil = until
		b.rateName = name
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
