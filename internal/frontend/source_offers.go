package frontend

import (
	"context"
	"strings"
	"time"
)

// SourceOfferTarget contains one exact scoped selector, never an upstream ID.
// A resolved detail selector also carries its immutable source revision.
type SourceOfferTarget struct {
	Item          RatingKey
	VersionHandle string
	// ListedRelease binds a version slot to the release shown when issued.
	ListedRelease string
	// LogicalAuto marks a Silo offer issued for the logical Auto slot. An
	// explicit direct-play pick must reject it rather than treat it as an
	// explicit edition.
	LogicalAuto  bool
	DetailSource string
	ETag         string
	// EstimatedAudio lists the audio languages shown for an unprobed version,
	// comma-separated in the order shown (EstimatedAudioLanguages). A client's
	// audio position on this offer indexes this list, never the file's tracks.
	// It is a string so targets stay comparable.
	EstimatedAudio string `json:",omitempty"`
}

// AudioLanguageAt returns the language shown at a zero-based position of an
// unprobed version's audio list, or "" when the position names none.
func (t SourceOfferTarget) AudioLanguageAt(position int) string {
	if languages := strings.Split(t.EstimatedAudio, ","); position >= 0 && position < len(languages) {
		return languages[position]
	}
	return ""
}

type SourceOffer struct {
	ID        string
	ExpiresAt time.Time
	Target    SourceOfferTarget
}

// SourceOffers maps scoped selectors to opaque, expiring protocol IDs.
// IDs are never credentials and must be resolved under current viewer policy.
type SourceOffers interface {
	Issue(context.Context, VersionScope, SourceOfferTarget) (SourceOffer, error)
	IssueBatch(context.Context, VersionScope, []SourceOfferTarget) ([]SourceOffer, error)
	Resolve(context.Context, VersionScope, string) (SourceOffer, error)
	Revoke(context.Context, VersionScope, string) error
}

// ListedSourceOffers filters one published version menu and issues offers
// using the same authorization result for both operations.
type ListedSourceOffers interface {
	IssueListedSourceOffers(context.Context, VersionScope, RatingKey, []Version) ([]Version, []SourceOffer, error)
}

type legacySourceOffersKey struct{}

// WithLegacySourceOffers preserves numeric IDs for clients that cannot send
// an opaque file ID back when starting playback.
func WithLegacySourceOffers(ctx context.Context) context.Context {
	return context.WithValue(ctx, legacySourceOffersKey{}, true)
}

func LegacySourceOffers(ctx context.Context) bool {
	legacy, _ := ctx.Value(legacySourceOffersKey{}).(bool)
	return legacy
}
