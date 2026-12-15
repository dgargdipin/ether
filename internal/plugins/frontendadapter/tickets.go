package frontendadapter

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
)

// Stream tickets (spec §6.5). A plugin's adapter response points media at
// Ether, which serves /<mount>/.ether-media/{ticket} and the original
// /ether/v1/kind-media/{ticket} route. The ticket is a short-lived grant
// bound to (viewer, item, adapter) and an optional zero-based part index
// and/or resolver source id. Ether mints and validates it; bytes then come
// from KindMedia, off the plugin path even for remote plugins.
//
// The grant is scoped: a ticket for one viewer and one item (or one part
// and/or source of that item) is rejected for any other viewer, item, part,
// source or adapter, and it expires.

// DefaultStreamTicketTTL is the lifetime of a ticket before playback.
const DefaultStreamTicketTTL = 2 * time.Minute

// ErrTicketInvalid means the ticket is unknown, expired or out of scope.
var ErrTicketInvalid = errors.New("frontendadapter: stream ticket invalid")

// StreamGrant is the scope a stream ticket authorizes.
type StreamGrant struct {
	ViewerID   int64
	ItemID     string
	Adapter    string
	AdapterKey string // Issuing adapter within the plugin named by Adapter.
	PartIndex  *int
	Source     string
	Fallback   bool
	Wait       time.Duration
}

// TicketIssuer mints and validates scoped, short-lived stream tickets.
// It is safe for concurrent use.
type TicketIssuer struct {
	mu        sync.Mutex
	tickets   map[string]ticket
	ttl       time.Duration
	now       func() time.Time
	nextSweep time.Time
	waits     mediaWaitSlots
}

type ticket struct {
	grant         StreamGrant
	issuedExpires time.Time
	expires       time.Time
	playLive      func() bool
}

// NewTicketIssuer builds an issuer with the default TTL.
func NewTicketIssuer() *TicketIssuer {
	return NewTicketIssuerWithClock(time.Now)
}

// NewTicketIssuerWithClock builds an issuer using the supplied clock.
func NewTicketIssuerWithClock(now func() time.Time) *TicketIssuer {
	return &TicketIssuer{
		tickets: make(map[string]ticket),
		ttl:     DefaultStreamTicketTTL,
		now:     now,
	}
}

// SetTTL overrides the ticket lifetime (tests use a short TTL).
func (t *TicketIssuer) SetTTL(ttl time.Duration) {
	t.mu.Lock()
	t.ttl = ttl
	t.mu.Unlock()
}

func cloneGrant(g StreamGrant) StreamGrant {
	if g.PartIndex != nil {
		v := *g.PartIndex
		g.PartIndex = &v
	}
	return g
}

func samePartIndex(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// ValidateSource checks an optional resolver source id scope: empty, or a
// non-blank id without control characters.
func ValidateSource(source string) error {
	if source == "" {
		return nil
	}
	if strings.TrimSpace(source) == "" {
		return errors.New("frontendadapter: blank stream grant source")
	}
	for _, r := range source {
		if r < 0x20 || r == 0x7f {
			return errors.New("frontendadapter: invalid stream grant source")
		}
	}
	return nil
}

const ticketClientPrefix = "adapter-ticket/"

// TicketPlaybackClientPrefix groups a ticket's play variants without putting
// the bearer credential in playback IDs.
func TicketPlaybackClientPrefix(token string) string {
	return ticketClientPrefix + ticketKey(token) + "/"
}

func ticketKey(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

// Issue mints a ticket for the given grant and returns its opaque token.
func (t *TicketIssuer) Issue(grant StreamGrant) (string, error) {
	if grant.ViewerID == 0 || grant.ItemID == "" || grant.Adapter == "" {
		return "", errors.New("frontendadapter: incomplete stream grant")
	}
	if grant.PartIndex != nil && *grant.PartIndex < 0 {
		return "", errors.New("frontendadapter: negative stream grant part index")
	}
	if grant.Fallback && grant.Source == "" {
		return "", ErrTicketInvalid
	}
	if err := ValidateSource(grant.Source); err != nil {
		return "", err
	}
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	t.mu.Lock()
	now := t.now()
	if !now.Before(t.nextSweep) {
		t.sweepLocked(now)
	}
	expires := now.Add(t.ttl)
	t.tickets[ticketKey(token)] = ticket{grant: cloneGrant(grant), issuedExpires: expires, expires: expires}
	t.mu.Unlock()
	return token, nil
}

// Validate checks that token is live and matches the presented item scope. It
// does not consume the ticket: a media URL may be ranged many times within
// its short lifetime. An expired or out-of-scope ticket returns
// ErrTicketInvalid and is forgotten.
func (t *TicketIssuer) Validate(token string, viewerID int64, itemID, adapter string) (StreamGrant, error) {
	return t.ValidateScope(token, viewerID, itemID, adapter, nil, "")
}

// ValidatePart checks that token is live and matches the presented viewer,
// item, adapter and optional part scope.
func (t *TicketIssuer) ValidatePart(token string, viewerID int64, itemID, adapter string, partIndex *int) (StreamGrant, error) {
	return t.ValidateScope(token, viewerID, itemID, adapter, partIndex, "")
}

// ValidateScope checks that token is live and matches the presented viewer,
// item, adapter, optional part index, and optional resolver source scope.
func (t *TicketIssuer) ValidateScope(token string, viewerID int64, itemID, adapter string, partIndex *int, source string) (StreamGrant, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tk, ok := t.liveTicketLocked(ticketKey(token), t.now())
	if !ok {
		return StreamGrant{}, ErrTicketInvalid
	}
	if tk.grant.ViewerID != viewerID || tk.grant.ItemID != itemID || tk.grant.Adapter != adapter || !samePartIndex(tk.grant.PartIndex, partIndex) || tk.grant.Source != source {
		return StreamGrant{}, ErrTicketInvalid
	}
	return cloneGrant(tk.grant), nil
}

// StreamURL mints a ticket for grant and returns the Ether stream URL the
// plugin should embed in its adapter response. The URL is served by Ether
// from KindMedia, so bytes stay off the plugin path even for remote
// plugins.
func (t *TicketIssuer) StreamURL(grant StreamGrant) (string, error) {
	token, err := t.Issue(grant)
	if err != nil {
		return "", err
	}
	return KindMediaPath + token, nil
}

// Redeem returns the grant a live ticket authorizes, or ErrTicketInvalid if
// it is unknown or expired. The kind-media endpoint uses it: the ticket
// itself is the proof (short-lived and unguessable), so the request carries
// no separate credential. The grant's viewer, item and optional partIndex
// scope what may be opened.
func (t *TicketIssuer) Redeem(token string) (StreamGrant, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tk, ok := t.liveTicketLocked(ticketKey(token), t.now())
	if !ok {
		return StreamGrant{}, ErrTicketInvalid
	}
	return cloneGrant(tk.grant), nil
}

// renew records the rolling expiry when a prepared play serves the ticket.
func (t *TicketIssuer) renew(token string, playLive func() bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := ticketKey(token)
	tk, ok := t.tickets[key]
	if !ok || playLive == nil || !playLive() {
		return
	}
	tk.expires = t.now().Add(t.ttl)
	tk.playLive = playLive
	t.tickets[key] = tk
}

func (t *TicketIssuer) liveTicketLocked(key string, now time.Time) (ticket, bool) {
	tk, ok := t.tickets[key]
	if !ok {
		return ticket{}, false
	}
	if now.Before(tk.issuedExpires) {
		return tk, true
	}
	if tk.playLive != nil && tk.playLive() {
		// A live play covers a seek even after the rolling TTL, for example
		// while the previous range is still streaming.
		return tk, true
	}
	delete(t.tickets, key)
	return ticket{}, false
}

// PlaybackStopped drops an extension when its final play variant ends.
func (t *TicketIssuer) PlaybackStopped(clientID string) {
	suffix, ok := strings.CutPrefix(clientID, ticketClientPrefix)
	if !ok {
		return
	}
	key, _, _ := strings.Cut(suffix, "/")
	t.mu.Lock()
	defer t.mu.Unlock()
	if tk, ok := t.tickets[key]; ok {
		t.pruneLocked(key, tk, t.now())
	}
}

// Sweep drops expired tickets and clears extensions from ended plays.
func (t *TicketIssuer) Sweep() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked(t.now())
}

func (t *TicketIssuer) sweepLocked(now time.Time) {
	t.nextSweep = now.Add(DefaultStreamTicketTTL)
	for key, tk := range t.tickets {
		t.pruneLocked(key, tk, now)
	}
}

func (t *TicketIssuer) pruneLocked(key string, tk ticket, now time.Time) {
	if tk.playLive != nil {
		if tk.playLive() {
			return
		}
		tk.playLive = nil
		tk.expires = tk.issuedExpires
	}
	if !now.Before(tk.expires) {
		delete(t.tickets, key)
		return
	}
	t.tickets[key] = tk
}
