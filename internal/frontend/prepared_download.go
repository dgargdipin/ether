package frontend

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	ErrPreparedDownloadPolicy = errors.New("download policy changed")
	ErrPreparedDownloadLimit  = errors.New("download quota reached")
)

// PreparedDownloads owns prepared download jobs for one mounted frontend.
// The host handles persistence, admission, encoding, and artifact placement.
type PreparedDownloads interface {
	Available() bool
	Variants(MediaInfo, ClientCaps, *OriginalPlaybackCapabilities) []PreparedDownloadVariant
	ByID(ctx context.Context, id string, viewer int64, device string) (PreparedDownloadJob, error)
	// ByKey returns ErrNotFound when the viewer and device have no matching job.
	ByKey(ctx context.Context, key string, viewer int64, device string) (PreparedDownloadJob, error)
	// Create returns a nil job and nil error when the queue is full.
	Create(context.Context, *Viewer, PreparedDownloadRequest) (PreparedDownloadJob, error)
	Close()
}

type PreparedDownloadVariant = core.QualityVariant

type PreparedDownloadRequest struct {
	ID, Device, Key, Digest string
	Title                   Title
	Version, Release        string
	Recipe                  PreparedDownloadVariant
	Estimate                int64
	Caps                    ClientCaps
	OriginalPlayback        *OriginalPlaybackCapabilities

	// Authorize rechecks the frontend's item and device policy for a current
	// viewer before the worker claims a job or publishes its result.
	Authorize func(context.Context, *Viewer, PreparedDownloadInfo) (*Viewer, error)
	// Describe projects the frontend's sidecars and markers for the output.
	Describe func(context.Context, *Viewer, *OfflineDownloadSource) PreparedDownloadMetadata
}

// PreparedDownloadMetadata keeps the frontend's serialized sidecar and marker
// projections alongside the output so the same grant can be issued later.
type PreparedDownloadMetadata struct {
	Sidecars      map[string]string
	SidecarTracks []map[string]any
	Markers       []map[string]any
}

// PreparedDownloadJob is a viewer- and device-scoped snapshot. Check and Cancel
// update the snapshot; a new lookup observes changes made by other requests.
type PreparedDownloadJob interface {
	Info() PreparedDownloadInfo
	Check(context.Context)
	Cancel(context.Context) error
	CanReach(context.Context) bool
	NeedsForwarding() bool
	Forward(http.ResponseWriter, *http.Request) bool
	Open() (PreparedDownloadFile, error)
	RecordReadFailure()
}

type PreparedDownloadInfo struct {
	ID, Device, Digest, State             string
	Viewer                                int64
	Title                                 RatingKey
	Expires                               int64 // Unix milliseconds.
	Version, Release, Name, ETag, Problem string
	Remote                                bool
	Rung                                  HLSRung
	Progress                              *float64
	Size                                  int64
	Media                                 *MediaInfo
	PreparedDownloadMetadata
}

type PreparedDownloadFile interface {
	io.ReaderAt
	io.Closer
}
