package frontend

import (
	"context"
	"time"
)

// WatchOrigin identifies the authenticated surface and client responsible for
// a watch update. HistoryTitle retains display identity after catalogue removal.
type WatchOrigin struct {
	// PlaybackProbe excludes HEAD reports from restart recovery.
	PlaybackProbe bool
	// SuppressMetadataRefresh marks explicit writes that already update client state.
	SuppressMetadataRefresh bool
	// TimelinePositionOmitted means the client sent a state without a playhead.
	TimelinePositionOmitted bool
	// StartOver identifies progress from an explicit start at the beginning.
	StartOver           bool
	HistoryTitle        *Title
	AudioSource         AudioSource
	Surface             Protocol
	SessionID, ClientID string
	DeviceID            int64
}
type watchOriginKey struct{}

func WithWatchOrigin(ctx context.Context, origin WatchOrigin) context.Context {
	return context.WithValue(ctx, watchOriginKey{}, origin)
}
func WatchOriginFrom(ctx context.Context) WatchOrigin {
	origin, _ := ctx.Value(watchOriginKey{}).(WatchOrigin)
	return origin
}
func WithHistoryTitle(ctx context.Context, title *Title) context.Context {
	if title == nil {
		return ctx
	}
	snapshot := *title
	origin := WatchOriginFrom(ctx)
	origin.HistoryTitle = &snapshot
	return WithWatchOrigin(ctx, origin)
}

// TimelinePersistenceResult describes committed state, rather than echoing a
// client's playhead.
type TimelinePersistenceResult struct {
	PlaybackState      string
	ViewOffset         time.Duration
	ViewCount          int
	Changed, Completed bool
}
type TimelineWriter interface {
	StoreTimeline(context.Context, int64, RatingKey, time.Duration, time.Duration, string, string, *int) (TimelinePersistenceResult, error)
}

// ParentToucher updates parent season/show timestamps and completion counters
// when an episode timeline commit changes state.
type ParentToucher interface {
	TouchParents(context.Context, int64, RatingKey, time.Time, bool) error
}

// ContinueRestorer clears a continue-watching dismissal when playback resumes.
type ContinueRestorer interface {
	RestoreContinue(context.Context, int64, RatingKey) error
}

// TreeScrobbler marks a title and its descendants watched or unwatched while
// keeping parent counters independent of leaf totals.
type TreeScrobbler interface {
	ScrobbleTree(context.Context, int64, RatingKey, []RatingKey, bool) error
}

// ExactRater persists a rating while distinguishing clearing (-1) from zero.
type ExactRater interface {
	RateExact(context.Context, int64, RatingKey, float64) error
}

// LegacyProgressWriter persists a standalone playhead progress write without
// full timeline session semantics.
type LegacyProgressWriter interface {
	LegacyProgress(context.Context, int64, RatingKey, time.Duration) error
}

// ContinueHider dismisses a title or show from continue-watching.
type ContinueHider interface {
	HideContinue(context.Context, int64, RatingKey) error
}

// CompletedShowsState reports which shows have had an episode completed in playback.
type CompletedShowsState interface {
	PlaybackCompletedShows(context.Context, int64, []RatingKey) (map[RatingKey]bool, error)
}

// PendingWatchState reports whether a viewer has uncommitted watch updates in flight.
type PendingWatchState interface {
	HasPendingWatch(int64) bool
}

// PendingWatchKeys lists titles with uncommitted watch updates.
type PendingWatchKeys interface {
	PendingKeys(int64) []RatingKey
}

// RecentlyViewedSettingsState reads history filtered by recently-viewed settings.
type RecentlyViewedSettingsState interface {
	RecentlyViewedSettings(context.Context, int64, time.Time, int) ([]HistoryEntry, error)
}

type timelineStoredKey struct{}

func WithTimelineStored(ctx context.Context) context.Context {
	return context.WithValue(ctx, timelineStoredKey{}, true)
}
func TimelineStored(ctx context.Context) bool {
	stored, _ := ctx.Value(timelineStoredKey{}).(bool)
	return stored
}

type timelineStatusKey struct{}

// WithTimelineStatus carries the reported status alongside an explicit watch mutation.
func WithTimelineStatus(ctx context.Context, status string) context.Context {
	return context.WithValue(ctx, timelineStatusKey{}, status)
}
func TimelineStatus(ctx context.Context) string {
	status, _ := ctx.Value(timelineStatusKey{}).(string)
	return status
}

// WatchMutation is a frontend's explicit persistence decision. Shared state
// applies it without reinterpreting the client's timeline policy.
type WatchMutation struct {
	Kind             string
	Offset, Duration time.Duration
	ReportedState    string
	// Rejected optionally reports that a pending action took precedence.
	Rejected *bool
}
type WatchMutationWriter interface {
	ApplyWatchMutation(context.Context, int64, RatingKey, WatchMutation) error
}

// PlaybackObserver receives live reports that did not change saved watch state.
type PlaybackObserver interface {
	ObservePlayback(context.Context, int64, RatingKey, time.Duration, time.Duration, string)
}

// OfflineProgress is a sessionless playback observation. The caller supplies
// the request receive time so the device's clock cannot advance server state.
type OfflineProgress struct {
	// ExplicitCompletion keeps a partial chapter position out of the
	// video completion heuristic. Only Played can finish the book.
	ExplicitCompletion     bool
	Position, Duration     time.Duration
	ObservedAt, ReceivedAt time.Time
	Played                 bool
}

type OfflineProgressState interface {
	ApplyOfflineProgress(context.Context, int64, RatingKey, OfflineProgress) (TimelinePersistenceResult, error)
}

type OfflineProgressWriter interface {
	SetOfflineProgress(context.Context, *Viewer, RatingKey, OfflineProgress) error
}

// ItemPlaybackPatch carries the fields of a sessionless user data update.
type ItemPlaybackPatch struct {
	Position     *time.Duration
	Played       *bool
	PlayCount    *int
	LastPlayedAt *time.Time
}

func (p ItemPlaybackPatch) Empty() bool {
	return p.Position == nil && p.Played == nil && p.PlayCount == nil && p.LastPlayedAt == nil
}

type ItemPlaybackWriter interface {
	PatchItemPlayback(context.Context, *Viewer, RatingKey, ItemPlaybackPatch) error
}
