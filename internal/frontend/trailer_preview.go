package frontend

import (
	"context"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// PreviewEndGrace keeps ended preview URLs recognizable for late range retries.
const PreviewEndGrace = 2 * time.Minute

// TrailerPreviewAvailability reports current owner/resolver/cache readiness without work.
type TrailerPreviewAvailability interface{ TrailerPreviewAvailable() bool }

// TrailerPreviews is optional. Call only after viewer focus/open, never while
// projecting homes or rows. Client capabilities must be authenticated/bounded
// by the protocol adapter before filling Device and Caps.
type TrailerPreviews interface {
	TrailerPreview(context.Context, TrailerPreviewRequest) (TrailerPreviewResult, error)
}

// TrailerPreviewStatuses polls an existing intent without starting preparation.
type TrailerPreviewStatuses interface {
	TrailerPreviewStatus(context.Context, TrailerPreviewRequest) (TrailerPreviewResult, error)
}

type TrailerPreviewRequest struct {
	Viewer   *core.Viewer
	Device   core.Device
	Protocol Protocol
	Item     core.RatingKey
	// Extra is broker-internal selection after authorizing its parent.
	Extra          core.RatingKey
	IdempotencyKey string
	Language       string
	Caps           core.ClientCaps
}
type TrailerPreviewResult struct {
	State             string               `json:"state"`
	Grant             *TrailerPreviewGrant `json:"grant,omitempty"`
	RetryAfterSeconds int                  `json:"retryAfterSeconds,omitempty"`
	Reason            string               `json:"reason,omitempty"`
}

// ActivePicture is the visible rectangle in the displayed video frame as
// fractions of its width and height, with a top-left origin.
type ActivePicture struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type TrailerPreviewGrant struct {
	ActivePicture    *ActivePicture `json:"activePicture,omitempty"`
	SessionID        string         `json:"sessionId"`
	URL              string         `json:"url"`
	MIMEType         string         `json:"mimeType"`
	ExpiresAt        time.Time      `json:"expiresAt"`
	Purpose          string         `json:"purpose"`
	SourceGeneration int64          `json:"sourceGeneration"`
	SeekGeneration   int64          `json:"seekGeneration"`
}

// CachedExtraStreams serves the same durable bytes to authenticated local
// trailer endpoints. The caller must authorize the parent before opening.
type CachedExtraStreams interface {
	OpenCachedExtra(context.Context, core.RatingKey) (*os.File, string, error)
}

// ProgressiveExtraStreams supplies either the complete cached MP4 or a live
// fragmented MP4 reader. The caller must authorize the parent first.
type ProgressiveExtraStreams interface {
	CanStreamExtra(ExtraClip) bool
	OpenExtraStream(context.Context, core.RatingKey, bool) (*os.File, io.ReadCloser, error)
}

// TrailerStreams serves an authorized trailer using the cache or a fresh relay.
type TrailerStreams interface {
	ServeTrailer(http.ResponseWriter, *http.Request, core.RatingKey, string, func(string) bool) bool
}

// ExtraPlaybacks opens an explicitly selected trailer using the same durable
// cache as previews. Item is the extra key, not its parent's library key.
// Preparing has no session; a ready grant is an isolated full playback session.
type ExtraPlaybacks interface {
	ExtraPlayback(context.Context, TrailerPreviewRequest) (TrailerPreviewResult, error)
	ExtraPlaybackAvailable() bool
}
