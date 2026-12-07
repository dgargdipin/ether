package frontend

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

// ClientLaunch opens a declared client runtime for an authenticated item.
type ClientLaunch interface {
	http.Handler
	Scoped(path string) bool
	Launch(ctx context.Context, viewer *Viewer, key RatingKey, titleID string, origin clientnet.RequestOrigin, request ClientLaunchRequest) (descriptor json.RawMessage, status int, code, message string)
}

// ClientLaunchRequest contains the caller's device scope and optional retry.
type ClientLaunchRequest struct {
	ParentOrigin string             `json:"parentOrigin,omitempty"`
	Intent       ClientLaunchIntent `json:"intent,omitempty"`
	Retry        *ClientLaunchRetry `json:"retry,omitempty"`
	DeviceID     string             `json:"-"`
}

type ClientLaunchRetry struct {
	Ticket string `json:"ticket"`
	Reason string `json:"reason"`
}

const ImageResume = "resume"

// ClientResume is the authenticated display projection of a committed checkpoint.
type ClientResume struct {
	SavedAt    time.Time
	DeviceName string
	Thumbnail  Image
}

type ClientResumeReader interface {
	ResumeDetails(ctx context.Context, viewer *Viewer, key RatingKey) (ClientResume, bool)
	RecentResumeTitles(ctx context.Context, viewer *Viewer, device Device, limit int) []Title
	ResumeRevision() uint64
}

// ClientResumeArtwork rechecks viewer and item authorization for signed images.
type ClientResumeArtwork interface {
	AuthorizeResumeArtwork(ctx context.Context, viewer *Viewer, item RatingKey, image Image) error
	ReadResumeArtwork(ctx context.Context, viewer *Viewer, item RatingKey, image Image) ([]byte, error)
}

type ClientLaunchIntent string

const (
	LaunchPlay     ClientLaunchIntent = "play"
	LaunchPrefetch ClientLaunchIntent = "prefetch"
)
