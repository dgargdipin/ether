package frontend

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// PrewarmOptions tune a speculative warm-up of a title before the viewer
// presses Play. The options stay owned by core.
type PrewarmOptions = core.PrewarmOptions

// PrewarmDetail is the warm-up reason for an opened detail page.
const PrewarmDetail = core.PrewarmDetail

// Prewarmer is implemented by playback managers that can resolve, open,
// probe and pre-buffer a title ahead of Play. It reports whether a
// warm-up was scheduled.
type Prewarmer interface {
	Prewarm(ctx context.Context, user *User, key RatingKey, caps ClientCaps, opts PrewarmOptions) bool
}

// WarmProber returns the probed media info a completed warm-up already
// produced for this user, client and title.
type WarmProber interface {
	WarmProbeInfo(user *User, caps ClientCaps, key RatingKey) (MediaInfo, bool)
}

// PageWarmProber can reuse title policy already loaded for a page when
// returning a completed warm probe.
type PageWarmProber interface {
	WarmProbeInfoForPage(context.Context, *User, ClientCaps, RatingKey) (MediaInfo, bool)
}

// WarmReleaseProber can pair a warmed probe with the release it describes.
type WarmReleaseProber interface {
	WarmProbeRelease(*User, ClientCaps, RatingKey) (MediaInfo, string, bool)
}

// WarmSourceTrackReader pairs a complete warm probe with the exact copy and
// the time its source became available to the play path.
type WarmSourceTrackReader interface {
	WarmSourceTrackFacts(ctx context.Context, user *User, caps ClientCaps, item RatingKey) (Release, time.Time, bool)
}

// PlayPickReader tells the file a pressed Play picks from the stored or
// prepared ones a title page shows.
type PlayPickReader interface {
	PlayPick(ctx context.Context, user *User, caps ClientCaps, item RatingKey) (info MediaInfo, pending, ok bool)
	PlayReweighs(ctx context.Context, user *User, item RatingKey) bool
}

// WarmProbeWaiter waits up to a bounded budget for an already-scheduled
// warm probe to finish.
type WarmProbeWaiter interface {
	WaitWarmProbe(ctx context.Context, user *User, caps ClientCaps, key RatingKey, budget time.Duration) (MediaInfo, bool)
}

// DetailProbeObserver claims the completion of an existing detail warm-up once.
// The returned wait reports whether that preparation published usable facts.
// A nil wait means there is no unclaimed preparation. This starts no source I/O.
type DetailProbeObserver interface {
	ObserveDetailProbe(*User, ClientCaps, RatingKey) func(context.Context) bool
}

// MetadataProber obtains exact pre-play source facts without admitting a
// live session. An error means facts are not ready.
type MetadataProber interface {
	ProbeMetadata(context.Context, *User, RatingKey, ClientCaps) error
}

// PlayMetadataProber joins or starts the shared resolve+probe flight for a
// client's play-time metadata re-ask and waits bounded by ctx.
type PlayMetadataProber interface {
	ProbePlayMetadata(context.Context, *User, RatingKey, ClientCaps) error
}

// SelectedSourcePreparationTimeout bounds the queue and track menu waits
// for the selected file's preparation.
const SelectedSourcePreparationTimeout = core.SelectedSourcePreparationTimeout

// WithQueuePlayProbe marks a probe bounded by a shared queue-item deadline.
func WithQueuePlayProbe(ctx context.Context) context.Context {
	return core.WithQueuePlayProbe(ctx)
}

// VersionHeaderProber runs bounded header probes on unprobed free-source
// offered versions (cached debrid / vaulted Usenet) ahead of play.
type VersionHeaderProber interface {
	ProbeVersionHeaders(context.Context, *User, RatingKey, ClientCaps) error
}

// WithVersionProbeSearchWait attaches a concurrent Auto-probe completion signal
// to ctx for ProbeVersionHeaders.
func WithVersionProbeSearchWait(ctx context.Context, done <-chan struct{}) context.Context {
	return core.WithVersionProbeSearchWait(ctx, done)
}

// DetailRevealer schedules a background season-drop check when a viewer opens
// a show, season, or episode detail page, subject to detail-burst gating.
type DetailRevealer interface {
	RevealDetail(user *User, clientID string, key RatingKey)
}

// WithNextEpisodePreparation identifies a pre-play metadata request for the
// immediate next episode of the queue. Playback checks the preceding session.
func WithNextEpisodePreparation(ctx context.Context, previous RatingKey) context.Context {
	return core.WithNextEpisodePreparation(ctx, previous, nil)
}
