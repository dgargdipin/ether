package core

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// ProviderMissDemote is how many more "no such article" answers than
// deliveries a Usenet provider may give for one posted file before it is
// asked after its tier peers for that file's articles. A server with shorter
// retention then stops costing a round trip on every segment of an old post.
// It is still asked whenever its peers miss too, so nothing is proved
// missing that it could have served.
const (
	ProviderMissDemote = 3
	maxHintProviders   = 32
	maxHintScore       = 2 * ProviderMissDemote
)

// ProviderMissHint remembers, for one posted file, which Usenet providers
// keep missing its articles. Keys identify provider pool generations. Safe for
// concurrent use; the zero value is ready.
type ProviderMissHint struct {
	mu     sync.Mutex
	misses map[string]uint8
	// hits marks providers that delivered at least one of this file's
	// articles; reported marks providers whose whole-file miss was already
	// returned by WholeFileMiss.
	hits     map[string]bool
	reported map[string]bool
	postedAt time.Time

	// Retention routing (usenet): requests where a provider was asked after
	// the others because the post is older than its learned retention, and
	// how many of those providers were then never asked.
	retentionRouted  atomic.Int64
	retentionAvoided atomic.Int64
}

// SetPostedAt records when the file was posted (the NZB date).
func (h *ProviderMissHint) SetPostedAt(t time.Time) {
	h.mu.Lock()
	h.postedAt = t
	h.mu.Unlock()
}

// PostedAt returns the date set by SetPostedAt, or zero.
func (h *ProviderMissHint) PostedAt() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.postedAt
}

// WholeFileMiss reports, once per provider, that provider is demoted for
// this file without ever having delivered one of its articles: it seems to
// lack the whole post, not a few articles of it.
func (h *ProviderMissHint) WholeFileMiss(provider string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.lacksWholeFileLocked(provider) || h.reported[provider] {
		return false
	}
	if h.reported == nil {
		h.reported = make(map[string]bool)
	}
	if len(h.reported) >= maxHintProviders {
		return false
	}
	h.reported[provider] = true
	return true
}

// LacksWholeFile reports the current whole-file miss evidence without
// consuming the one-time notification used for retention learning.
func (h *ProviderMissHint) LacksWholeFile(provider string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lacksWholeFileLocked(provider)
}

func (h *ProviderMissHint) lacksWholeFileLocked(provider string) bool {
	return h.misses[provider] >= ProviderMissDemote && !h.hits[provider]
}

// NoteRetentionRouting records one request routed by post age, and how many
// providers it then did not have to ask.
func (h *ProviderMissHint) NoteRetentionRouting(avoided int) {
	h.retentionRouted.Add(1)
	h.retentionAvoided.Add(int64(avoided))
}

// RetentionRouting returns the totals recorded by NoteRetentionRouting.
func (h *ProviderMissHint) RetentionRouting() (routed, avoided int64) {
	return h.retentionRouted.Load(), h.retentionAvoided.Load()
}

// Miss records a "no such article" answer from provider.
func (h *ProviderMissHint) Miss(provider string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	score := h.misses[provider]
	if score == maxHintScore || (score == 0 && len(h.misses) == maxHintProviders) {
		return
	}
	if h.misses == nil {
		h.misses = make(map[string]uint8)
	}
	h.misses[provider] = score + 1
}

// Hit records a delivery from provider, letting it work its way back up.
func (h *ProviderMissHint) Hit(provider string) {
	h.mu.Lock()
	if !h.hits[provider] && len(h.hits) < maxHintProviders {
		if h.hits == nil {
			h.hits = make(map[string]bool)
		}
		h.hits[provider] = true
	}
	switch score := h.misses[provider]; score {
	case 0:
	case 1:
		delete(h.misses, provider)
	default:
		h.misses[provider] = score - 1
	}
	h.mu.Unlock()
}

// Demoted reports whether provider should be asked after its tier peers.
func (h *ProviderMissHint) Demoted(provider string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.misses[provider] >= ProviderMissDemote
}

type providerMissHintKey struct{}

// WithProviderMissHint attaches a file's hint to the article requests made
// with ctx. A nil hint returns ctx unchanged.
func WithProviderMissHint(ctx context.Context, h *ProviderMissHint) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, providerMissHintKey{}, h)
}

// ProviderMissHintFrom returns the hint attached by WithProviderMissHint, or
// nil.
func ProviderMissHintFrom(ctx context.Context) *ProviderMissHint {
	h, _ := ctx.Value(providerMissHintKey{}).(*ProviderMissHint)
	return h
}
