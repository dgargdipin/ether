package frontend

import (
	"context"
	"time"
)

// Frozen direct-play grant v1 revision, feature and kind.
const (
	DirectPlayGrantRevision      = 1
	DirectPlayGrantKind          = "direct_original"
	DirectPlayGrantFeature       = "ether_direct_play_grants_v1"
	DirectPlayGrantSelectionAuto = "auto"
	DirectPlayGrantSelectionExpl = "explicit"
	DirectPlayContentEncoding    = "identity"
)

// Frozen direct-play v1 failure reasons.
const (
	DirectPlayReasonInvalidRequest            = "INVALID_REQUEST"
	DirectPlayReasonUnsupportedRevision       = "UNSUPPORTED_REVISION"
	DirectPlayReasonInvalidSelection          = "INVALID_SELECTION"
	DirectPlayReasonAuthRequired              = "AUTH_REQUIRED"
	DirectPlayReasonAuthRevoked               = "AUTH_REVOKED"
	DirectPlayReasonForbidden                 = "DIRECT_PLAY_FORBIDDEN"
	DirectPlayReasonScopeMismatch             = "SCOPE_MISMATCH"
	DirectPlayReasonItemNotFound              = "ITEM_NOT_FOUND"
	DirectPlayReasonOfferNotFound             = "OFFER_NOT_FOUND"
	DirectPlayReasonGrantNotFound             = "GRANT_NOT_FOUND"
	DirectPlayReasonInstallationChanged       = "INSTALLATION_CHANGED"
	DirectPlayReasonEditionUnavailable        = "EDITION_UNAVAILABLE"
	DirectPlayReasonEditionChanged            = "EDITION_CHANGED"
	DirectPlayReasonRepresentationChanged     = "REPRESENTATION_CHANGED"
	DirectPlayReasonGrantSuperseded           = "GRANT_SUPERSEDED"
	DirectPlayReasonOfferExpired              = "OFFER_EXPIRED"
	DirectPlayReasonRenewalExpired            = "RENEWAL_EXPIRED"
	DirectPlayReasonGrantRevoked              = "GRANT_REVOKED"
	DirectPlayReasonValidatorChanged          = "VALIDATOR_CHANGED"
	DirectPlayReasonLengthChanged             = "LENGTH_CHANGED"
	DirectPlayReasonDirectOriginalUnavailable = "DIRECT_ORIGINAL_UNAVAILABLE"
	DirectPlayReasonImmutableBinding          = "IMMUTABLE_BINDING_UNAVAILABLE"
	DirectPlayReasonStrongETagRequired        = "STRONG_ETAG_REQUIRED"
	DirectPlayReasonLengthRequired            = "LENGTH_REQUIRED"
	DirectPlayReasonIdentityEncodingRequired  = "IDENTITY_ENCODING_REQUIRED"
	DirectPlayReasonRangeUnsupported          = "RANGE_UNSUPPORTED"
	DirectPlayReasonUntrustedOrigin           = "UNTRUSTED_ORIGIN"
	DirectPlayReasonRateLimited               = "RATE_LIMITED"
	DirectPlayReasonOriginInvalidResponse     = "ORIGIN_INVALID_RESPONSE"
	DirectPlayReasonProviderUnavailable       = "PROVIDER_UNAVAILABLE"
	DirectPlayReasonDirectPlayUnavailable     = "DIRECT_PLAY_UNAVAILABLE"
	DirectPlayReasonResolutionTimeout         = "RESOLUTION_TIMEOUT"
)

// DirectPlayReasonStatus maps every frozen reason to its HTTP status.
func DirectPlayReasonStatus(reason string) int {
	switch reason {
	case DirectPlayReasonInvalidRequest, DirectPlayReasonUnsupportedRevision, DirectPlayReasonInvalidSelection:
		return 400
	case DirectPlayReasonAuthRequired, DirectPlayReasonAuthRevoked:
		return 401
	case DirectPlayReasonForbidden, DirectPlayReasonScopeMismatch:
		return 403
	case DirectPlayReasonItemNotFound, DirectPlayReasonOfferNotFound, DirectPlayReasonGrantNotFound:
		return 404
	case DirectPlayReasonInstallationChanged, DirectPlayReasonEditionUnavailable, DirectPlayReasonEditionChanged,
		DirectPlayReasonRepresentationChanged, DirectPlayReasonGrantSuperseded:
		return 409
	case DirectPlayReasonOfferExpired, DirectPlayReasonRenewalExpired, DirectPlayReasonGrantRevoked:
		return 410
	case DirectPlayReasonValidatorChanged, DirectPlayReasonLengthChanged:
		return 412
	case DirectPlayReasonDirectOriginalUnavailable, DirectPlayReasonImmutableBinding, DirectPlayReasonStrongETagRequired,
		DirectPlayReasonLengthRequired, DirectPlayReasonIdentityEncodingRequired, DirectPlayReasonRangeUnsupported,
		DirectPlayReasonUntrustedOrigin:
		return 422
	case DirectPlayReasonRateLimited:
		return 429
	case DirectPlayReasonOriginInvalidResponse:
		return 502
	case DirectPlayReasonProviderUnavailable, DirectPlayReasonDirectPlayUnavailable:
		return 503
	case DirectPlayReasonResolutionTimeout:
		return 504
	default:
		return 500
	}
}

// DirectPlayError is a bounded, stable grant failure reason.
type DirectPlayError struct {
	Reason     string
	Retryable  bool
	RetryAfter time.Duration
}

func (e *DirectPlayError) Error() string {
	if e == nil {
		return "direct play unavailable"
	}
	return "direct play unavailable: " + e.Reason
}

// DirectPlayReasonRetryable reports the frozen retryable set.
func DirectPlayReasonRetryable(reason string) bool {
	switch reason {
	case DirectPlayReasonRateLimited, DirectPlayReasonProviderUnavailable,
		DirectPlayReasonDirectPlayUnavailable, DirectPlayReasonResolutionTimeout:
		return true
	default:
		return false
	}
}

// NewDirectPlayError builds a terminal or retryable frozen failure.
func NewDirectPlayError(reason string) *DirectPlayError {
	return &DirectPlayError{Reason: reason, Retryable: DirectPlayReasonRetryable(reason)}
}

// DirectPlayPin is the client-echoed immutable binding. Every field is
// revalidated against server-owned canonical records.
type DirectPlayPin struct {
	ItemID           string
	EditionID        string
	RepresentationID string
	ByteLength       int64
	StrongETag       string
	ContentEncoding  string
}

// DirectPlayGrantRequest is the authorized input for grant issuance,
// including Exact Retry/Resume via Pinned.
type DirectPlayGrantRequest struct {
	Viewer *Viewer
	Device Device
	// Protocol is the authenticated frontend surface, always silo here.
	Protocol Protocol
	Caps     ClientCaps
	// Selection preserves the client's original intent: auto or explicit.
	Selection string
	Item      RatingKey
	ItemID    string
	// FileID is the explicit source-offer selector when present.
	FileID        string
	VersionHandle string
	ListedRelease string
	// AutoSelector marks an offer that was issued for the logical Auto slot;
	// an explicit direct-play pick rejects it.
	AutoSelector bool
	DetailSource string
	SourceETag   string
	// Pinned is the Exact Retry/Resume binding when selection is explicit
	// without a file_id.
	Pinned *DirectPlayPin
}

// DirectPlayRenewRequest is an authorized renewal request naming the existing
// grant and every pinned field the client observed.
type DirectPlayRenewRequest struct {
	Viewer        *Viewer
	Device        Device
	Protocol      Protocol
	Caps          ClientCaps
	Item          RatingKey
	GrantID       string
	RenewalHandle string
	Pin           DirectPlayPin
}

// DirectPlayGrant is the complete frozen v1 grant response.
type DirectPlayGrant struct {
	Revision         int
	GrantID          string
	Kind             string
	Selection        string
	ItemID           string
	EditionID        string
	RepresentationID string
	ByteLength       int64
	StrongETag       string
	ContentEncoding  string
	MediaURL         string
	ExpiresAt        time.Time
	ServerTime       time.Time
	RenewalHandle    string
}

// DirectPlayGrantService is implemented by the session host's standalone
// grant service. It never uses managed playback session admission.
type DirectPlayGrantService interface {
	IssueDirectPlayGrant(context.Context, DirectPlayGrantRequest) (DirectPlayGrant, error)
	RenewDirectPlayGrant(context.Context, DirectPlayRenewRequest) (DirectPlayGrant, error)
}

// DirectPlayGrantAvailability lets a grant service report whether it is
// actually wired to a source layer that can enforce the immutable binding.
type DirectPlayGrantAvailability interface {
	DirectPlayGrantsAvailable() bool
}
