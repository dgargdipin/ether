package frontend

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// ErrNotFound identifies an absent or inaccessible frontend resource.
// It shares identity with the domain error for errors.Is checks.
var ErrNotFound = core.ErrNotFound

// ErrDetailPending marks a cold catalogue page awaiting hydration.
var ErrDetailPending = core.ErrDetailPending

// ErrUnauthorized identifies a viewer who cannot see or change the resource.
// It shares identity with the domain error for errors.Is checks.
var ErrUnauthorized = core.ErrUnauthorized

var ErrPlexSignInRejected = core.ErrPlexSignInRejected

// ErrNotAvailable means the host has no service for this browse feature.
// It shares identity with the domain error for errors.Is checks.
var ErrNotAvailable = core.ErrNotAvailable

var ErrPlaybackAlreadyStopped = core.ErrPlaybackAlreadyStopped

var ErrUnsupported = core.ErrUnsupported

// ErrWatchlistTraktPending means the watchlist changed in Ether and Trakt
// will be retried. Adapters can acknowledge the local change.
var ErrWatchlistTraktPending = errors.New("Trakt watchlist update pending")

// ErrSeekPreviewFailed lets the client handler use artwork for a failed sheet.
var ErrSeekPreviewFailed = errors.New("Seek preview unavailable")

// Viewer report errors let frontends map expected report failures to their wire protocol.
var (
	ErrInvalidViewerReport   = errors.New("Choose a recent play and a reason.")
	ErrDuplicateViewerReport = errors.New("You already reported this copy.")
	ErrViewerReportLimit     = errors.New("You've sent ten reports today. Try again tomorrow.")
)

// ErrPlexNotShared identifies a valid plex.tv account without access to this server.
var ErrPlexNotShared = auth.ErrPlexNotShared

// ErrPlexUnreachable indicates plex.tv token validation is unavailable.
var ErrPlexUnreachable = auth.ErrPlexUnreachable

// ErrRowViewStale asks the client to refresh its visit-scoped row views.
var ErrRowViewStale = errors.New("frontend: row view snapshot expired or changed")

// ErrLiveGuideStale asks the caller to restart a changed guide snapshot.
var ErrLiveGuideStale = errors.New("frontend: live guide snapshot changed")

// ErrStreamLimit identifies exhausted playback admission.
var ErrStreamLimit = core.ErrStreamLimit

// ServerStreamLimitError identifies the server-wide concurrency policy.
type ServerStreamLimitError = core.ServerStreamLimitError

// ProviderConnectionCapError reports that a live media provider's concurrent
// connection limit has been reached.
type ProviderConnectionCapError = core.ProviderConnectionCapError

// ErrDownloadBudget identifies an exceeded temporary download disk budget.
// It shares identity with the domain error for errors.Is checks.
var ErrDownloadBudget = core.ErrDownloadBudget

// ErrDownloadNeedsTranscode identifies a download source that cannot be
// copied to MP4. It shares identity with the domain error for errors.Is.
var ErrDownloadNeedsTranscode = core.ErrDownloadNeedsTranscode

// ErrVideoTranscodingDisabled identifies a playback or conversion request that
// requires re-encoding video while transcode.videoTranscoding is set to "off".
var ErrVideoTranscodingDisabled = core.ErrVideoTranscodingDisabled

// RequiredAudioLanguageError reports that no release matched the quality
// profile's required Audio language.
type RequiredAudioLanguageError = core.RequiredAudioLanguageError

// The two wordings a viewer can be shown when a title would need its video
// re-encoded: the server-wide switch, or the owner's switch for their account.
const (
	MsgVideoTranscodingOff       = "No playable version for this device. This title needs a video transcode, and video transcoding is turned off."
	MsgViewerVideoTranscodingOff = "This title would need converting to play on this device, and converting video is turned off for your account. Try another version or device, or ask the server owner."
)

// Wordings for download conversion and download limits.
const (
	MsgDownloadTranscodingOff       = "This title would need converting to download at this quality, and converting downloads is turned off on this server. Try another quality, or ask the server owner."
	MsgViewerDownloadTranscodingOff = "This title would need converting to download at this quality, and converting downloads is turned off for your account. Try another quality, or ask the server owner."
	MsgViewerDownloadLimit          = "You've reached your download limit for today. It resets tomorrow at 00:00 UTC."
	MsgViewerDownloadDataLimit      = "You've reached your download data limit for today. It resets tomorrow at 00:00 UTC."
)

// DownloadLimitMessage formats a viewer-facing explanation when a download
// hits the server or per-viewer download limit, including when it resets.
func DownloadLimitMessage(d core.DownloadLimitDecision) string {
	period := d.Period
	if period != "month" {
		period = "day"
	}
	var head string
	if d.Unit == "gb" {
		if period == "month" {
			head = "You've reached your download data limit for this month."
		} else {
			head = "You've reached your download data limit for today."
		}
	} else {
		if period == "month" {
			head = "You've reached your download limit for this month."
		} else {
			head = "You've reached your download limit for today."
		}
	}
	if period == "month" {
		if !d.ResetAt.IsZero() {
			return head + " It resets on " + d.ResetAt.UTC().Format("Jan 2 at 15:04 UTC") + "."
		}
		return head + " It resets next month."
	}
	if !d.ResetAt.IsZero() {
		return head + " It resets tomorrow at " + d.ResetAt.UTC().Format("15:04 UTC") + "."
	}
	return head + " It resets tomorrow at 00:00 UTC."
}

// VideoTranscodingOffMessage picks the wording for viewer. policy is the
// host's viewer policy; one that cannot answer gets the server-wide wording.
func VideoTranscodingOffMessage(policy any, viewer *core.User) string {
	if p, ok := policy.(interface {
		VideoTranscodingDisabled(*core.User) bool
	}); ok && viewer != nil && p.VideoTranscodingDisabled(viewer) {
		return MsgViewerVideoTranscodingOff
	}
	return MsgVideoTranscodingOff
}

type requestConversionError struct{ error }

func (e *requestConversionError) Unwrap() error { return e.error }
func (e *requestConversionError) Is(target error) bool {
	return target == core.ErrClientConversionRefused
}

// WithoutPlaybackConversion keeps the planning error for diagnostics while
// marking it for the viewer message specific to a copy-only request.
func WithoutPlaybackConversion(err error) error {
	if errors.Is(err, core.ErrClientConversionRefused) {
		return err
	}
	var incompatible *NoCompatiblePathError
	var requiredAudio *RequiredAudioLanguageError
	if errors.Is(err, ErrVideoTranscodingDisabled) ||
		(errors.As(err, &incompatible) && !errors.As(err, &requiredAudio)) {
		return &requestConversionError{err}
	}
	return err
}

// ReportClientConversionRefusal preserves the server-off reason when server
// policy also forbids the required encode.
func ReportClientConversionRefusal(err error, serverVideoOff bool) error {
	if serverVideoOff && errors.Is(err, ErrVideoTranscodingDisabled) {
		return err
	}
	return WithoutPlaybackConversion(err)
}

func PlaybackWithoutConversionMessage(err error, languages ...string) string {
	var refused *requestConversionError
	if !errors.As(err, &refused) {
		return ""
	}
	message := extend.T("No version can play on this device without being converted.").Source
	return rowtext.Template(message).Render(rowtext.Locale(languages...), message)
}

// PlaybackPausedLimitMessage explains why a long-paused playback was ended, in
// the viewer's language.
func PlaybackPausedLimitMessage(limit time.Duration, languages ...string) string {
	minutes := strconv.Itoa(max(1, int(limit/time.Minute)))
	format := extend.T("Playback was paused for more than {minutes} minutes, so it was stopped.").Source
	fallback := strings.ReplaceAll(format, "{minutes}", minutes)
	return rowtext.Template(format, "minutes", minutes).Render(rowtext.Locale(languages...), fallback)
}

// ErrInteractionReceipt is an invalid, stale or out-of-scope interaction handle.
var ErrInteractionReceipt = errors.New("experience: invalid interaction receipt")

// IdentityRateLimitError preserves the identity denial and its fixed-window
// retry delay without exposing the peer, username or bucket identifiers.
type IdentityRateLimitError struct{ RetryAfter time.Duration }

func (*IdentityRateLimitError) Error() string { return ErrRateLimited.Error() }
func (*IdentityRateLimitError) Unwrap() error { return ErrRateLimited }

// RejectedPlaybackPath records why a delivery candidate could not be used.
type RejectedPlaybackPath struct {
	Path    string   `json:"path"`
	Reasons []string `json:"reasons"`
}

// NoCompatiblePathError is a terminal capability/policy decision, rather than
// a temporary source failure. It preserves the candidates evaluated by planning.
type NoCompatiblePathError struct {
	RejectedPaths []RejectedPlaybackPath `json:"rejectedPaths"`
	Cause         error                  `json:"-"`
}

func (e *NoCompatiblePathError) Error() string {
	var reasons []string
	for _, path := range e.RejectedPaths {
		reasons = append(reasons, path.Path+": "+strings.Join(path.Reasons, ", "))
	}
	return "no compatible playback path: " + strings.Join(reasons, "; ")
}
func (e *NoCompatiblePathError) Unwrap() error {
	if e != nil && e.Cause != nil {
		return e.Cause
	}
	return ErrNotAvailable
}

// Direct delivery reasons are bounded codes a client can translate. They never
// carry a URL, host, account or token.
const (
	DirectDeliveryOwnerRequired       = "owner_required"
	DirectDeliveryOriginalRequired    = "original_file_required"
	DirectDeliveryUnsupportedRequest  = "unsupported_request"
	DirectDeliveryNotNegotiated       = "not_negotiated"
	DirectDeliveryDisabled            = "direct_delivery_disabled"
	DirectDeliveryProviderUnavailable = "provider_unavailable"
)

// DirectDeliveryUnavailableError is an authorized request that cannot be
// delivered as a provider redirect. The stable client-facing code is
// direct_delivery_unavailable; Reason narrows it.
type DirectDeliveryUnavailableError struct{ Reason string }

func (e *DirectDeliveryUnavailableError) Error() string {
	return "direct delivery unavailable: " + e.Reason
}

var ErrContentRating = core.ErrContentRating
var ErrPlaybackContentPolicy = core.ErrPlaybackContentPolicy
