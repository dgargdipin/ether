package frontend

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ViewerPolicy evaluates and mutates household policy with host-side authorization.
type ViewerPolicy interface {
	AccessPolicy
	SetMaxRating(context.Context, *Viewer, string) error
}

// ReleaseChoicePolicy controls access to the uncurated release menu.
type ReleaseChoicePolicy interface {
	CanChooseRelease(*User) bool
}

// PlaybackAccessPolicy is the optional playback admission check an access
// policy may expose. Absence means the caller applies no extra restriction.
type PlaybackAccessPolicy interface {
	CanPlay(*User, bool, time.Time) bool
}

// PlaybackAccessError uses the policy's diagnostic when it provides one.
func PlaybackAccessError(policy PlaybackAccessPolicy, viewer *User, remote bool, now time.Time) error {
	if detailed, ok := policy.(interface {
		PlaybackAccessError(*User, bool, time.Time) error
	}); ok {
		return detailed.PlaybackAccessError(viewer, remote, now)
	}
	if policy.CanPlay(viewer, remote, now) {
		return nil
	}
	return core.PlaybackPolicyDenied
}

// PlaybackConfirmationPolicy is the optional live-policy confirmation check an
// access policy may expose.
type PlaybackConfirmationPolicy interface {
	ConfirmPlayback(context.Context, *User, bool, time.Time) (*User, error)
}

// UserPolicySource is the optional per-viewer policy view an access policy
// may expose. It returns the user as policy currently sees them.
type UserPolicySource interface{ UserPolicy(*User) *User }

// ActiveUserSource checks current server membership for delegated stream
// access.
type ActiveUserSource interface {
	ActiveUser(context.Context, int64) (*User, error)
}

// ArtworkAccessPolicy is the optional restricted-viewer check an access
// policy may expose for artwork decisions.
type ArtworkAccessPolicy interface{ Restricted(*User) bool }

// UserListSource is the optional household account list an identity surface
// may expose to owner-level endpoints.
type UserListSource interface {
	Users(context.Context) ([]User, error)
}

// UserLookupSource is the optional per-viewer lookup an identity surface may
// expose so historical endpoints resolve deactivated viewers by local ID.
type UserLookupSource interface {
	User(context.Context, int64) (*User, error)
}

// KnownUsersSource is the optional full household account list (active and
// deactivated) an identity surface may expose so owner-scoped endpoints can
// resolve historical account references.
type KnownUsersSource interface {
	KnownUsers(context.Context) ([]User, error)
}

// BrowseBlocksPolicy is the optional genre and keyword block list an access
// policy may expose for browse queries.
type BrowseBlocksPolicy interface {
	BrowseBlocks(*User) ([]string, []string)
}

// BrowseShareFilterPolicy is the optional share filter an access policy may
// expose for child visibility in browse queries.
type BrowseShareFilterPolicy interface {
	BrowseShareFilter(*User, MediaType) Filter
}

// ListingPolicy declares the viewer restrictions a frontend's catalogue listing
// passes down. The host's catalogue adds published availability, Step Aside and
// stored season policy to the same page and count predicates.
type ListingPolicy interface {
	BrowseBlocksPolicy
	BrowseShareFilterPolicy
	BrowseExcludedKeys(context.Context, *User) ([]RatingKey, error)
}
