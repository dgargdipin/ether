package core

import (
	"context"
	"errors"
	"time"
)

// Direct-play grant resolution errors. These are internal typed failures the
// grant service maps to frozen wire reasons.
var (
	ErrDirectPlayImmutableBindingUnavailable = errors.New("direct play: immutable binding unavailable")
	ErrDirectPlayDirectOriginalUnavailable   = errors.New("direct play: original file unavailable")
	ErrDirectPlayProviderUnavailable         = errors.New("direct play: provider unavailable")
	ErrDirectPlayResolutionTimeout           = errors.New("direct play: resolution timeout")
	ErrDirectPlayEditionUnavailable          = errors.New("direct play: edition unavailable")
	ErrDirectPlayEditionChanged              = errors.New("direct play: edition changed")
	ErrDirectPlayRepresentationChanged       = errors.New("direct play: representation changed")
	ErrDirectPlayIdentityEncodingRequired    = errors.New("direct play: identity encoding required")
	ErrDirectPlayGrantRevoked                = errors.New("direct play: grant revoked")
)

// DirectPlaySourceRequest asks the playback source layer to resolve one
// concrete source without creating a managed playback session. Auto resolves
// once; a non-empty ReleaseID requires exactly that release.
type DirectPlaySourceRequest struct {
	Title     *Title
	Viewer    *Viewer
	Caps      ClientCaps
	ReleaseID string
	Auto      bool
	// Release optionally carries exact release metadata already resolved for
	// the requested ReleaseID (for explicit / pinned selection).
	Release *Release
}

// DirectPlaySourceResult is one resolved direct-file source and its canonical
// binding records. The records are internal canonical strings; the grant
// service derives the opaque edition_id/representation_id from them with a
// server-keyed HMAC.
type DirectPlaySourceResult struct {
	ReleaseID            string
	Release              *Release
	EditionRecord        string
	RepresentationRecord string
	ByteLength           int64
	ContentEncoding      string
	MediaURL             string
	MediaExpiresAt       time.Time
	AlternateURLs        []string
}

// DirectPlaySourceResolver resolves a direct-file grant source without
// session admission or playback start.
type DirectPlaySourceResolver interface {
	ResolveDirectPlaySource(context.Context, DirectPlaySourceRequest) (DirectPlaySourceResult, error)
}

// DirectPlaySourceBinding is the immutable provider object binding reported
// by a media source.
type DirectPlaySourceBinding struct {
	RepresentationRecord string
	ByteLength           int64
	ContentEncoding      string
}

// DirectPlayBindingProvider is implemented by a MediaSource that can prove a
// canonical immutable object/member binding for direct play.
type DirectPlayBindingProvider interface {
	DirectPlayBinding() (DirectPlaySourceBinding, bool)
}

// DirectPlayURLSource is implemented by a MediaSource that can supply a direct
// HTTPS link strictly for an owner-only sessionless direct-play grant. Unlike
// DirectURLSource, implementations may restore a verified provider credential
// in memory solely for the authenticated owner response without persisting it
// or exposing it to relays, logs, redirects, or delegated viewers.
type DirectPlayURLSource interface {
	DirectPlayURL() (DirectSourceLink, bool)
}

// DirectPlayAlternateURLsProvider optionally supplies additional trusted
// CDN edge URLs for the same immutable object/file (in memory only) so grant
// qualification can fall back when the primary edge strips strong ETags.
type DirectPlayAlternateURLsProvider interface {
	DirectPlayAlternateURLs(ctx context.Context, excludeHost string, limit int) []string
}
