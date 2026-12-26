package identity

import (
	"context"
	"errors"
	"net/netip"
	"time"
)

type readPollBucket struct {
	until    time.Time
	attempts int
}

// AllowReadPoll applies the configured IP and secret/IP polling budgets in
// memory. GETs leave the shared database alone. Token redemption and other
// mutations continue to use the persistent limiter shared across nodes.
func (l *LoginLimiter) AllowReadPoll(_ context.Context, secret string, ip netip.Addr) (bool, time.Duration, error) {
	if !ip.IsValid() || len(secret) > 1024 {
		return false, 0, errors.New("identity: invalid limiter key")
	}
	addr := rateAddress(ip)
	ipKey := rateKey(l.namespace, "ip", addr)
	secretKey := rateKey(l.namespace, "identity-ip", secret, addr)

	l.readMu.Lock()
	defer l.readMu.Unlock()
	now := l.now()
	if l.readPolls == nil {
		l.readPolls = make(map[string]readPollBucket)
	}
	if !now.Before(l.readPrune) {
		l.readPrune = now.Add(l.window)
		for key, bucket := range l.readPolls {
			if !now.Before(bucket.until) {
				delete(l.readPolls, key)
				continue
			}
			if bucket.until.Before(l.readPrune) {
				l.readPrune = bucket.until
			}
		}
	}

	retry := l.takeReadPoll(ipKey, l.perIP, now)
	if retry == 0 {
		retry = l.takeReadPoll(secretKey, l.perIdentityIP, now)
	}
	return retry == 0, retry, nil
}

func (l *LoginLimiter) takeReadPoll(key string, limit int, now time.Time) time.Duration {
	const maxBuckets = 16_384
	bucket, exists := l.readPolls[key]
	if !now.Before(bucket.until) {
		if !exists && len(l.readPolls) >= maxBuckets {
			return l.readPrune.Sub(now)
		}
		bucket = readPollBucket{until: now.Add(l.window)}
	}
	if bucket.attempts >= limit {
		return bucket.until.Sub(now)
	}
	bucket.attempts++
	l.readPolls[key] = bucket
	return 0
}
