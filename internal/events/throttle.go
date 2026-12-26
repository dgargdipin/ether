package events

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Internal signals for the Problems lifecycle.
const (
	EventSourceThrottleRecovered    = "source.throttle.recovered"
	EventSourceThrottlePlayAffected = "source.throttle.play_affected"
)

// SourceThrottlePayload identifies the account whose cooldown cleared or affected a Play.
type SourceThrottlePayload struct {
	SourceID   string     `json:"sourceId"`
	SourceName string     `json:"sourceName"`
	SourceKind string     `json:"sourceKind"`
	RetryAt    *time.Time `json:"retryAt,omitempty"`
	TitleName  string     `json:"titleName,omitempty"`
	ViewerName string     `json:"viewerName,omitempty"`
	DeviceName string     `json:"deviceName,omitempty"`
}

type throttleImpactKey struct{}

// DeferThrottleImpact records account refusals during source selection. The
// caller reports them only if a real Play could not start due to a cooldown.
func DeferThrottleImpact(ctx context.Context) (context.Context, func(bool)) {
	var mu sync.Mutex
	pending := make(map[[2]string]func())
	record := func(source SourceThrottlePayload, publish func()) {
		mu.Lock()
		defer mu.Unlock()
		if pending != nil {
			pending[[2]string{source.SourceKind, source.SourceID}] = publish
		}
	}
	return context.WithValue(ctx, throttleImpactKey{}, record), func(affected bool) {
		mu.Lock()
		publishes := pending
		pending = nil
		mu.Unlock()
		if affected {
			for _, publish := range publishes {
				publish()
			}
		}
	}
}

// PublishThrottleImpact links a cooldown to the foreground Play it interrupted.
func (b *Bus) PublishThrottleImpact(ctx context.Context, source SourceThrottlePayload, until time.Time) {
	if b == nil || until.IsZero() || core.IsPlaybackProbe(ctx) || core.IsSpeculative(ctx) || core.IsBackgroundCheck(ctx) {
		return
	}
	read := core.PlaybackReadFrom(ctx)
	if read.PlayID == "" {
		return
	}
	source.RetryAt = &until
	source.TitleName, source.ViewerName, source.DeviceName = read.TitleName, read.ViewerName, read.DeviceName
	publish := func() {
		_ = b.PublishTyped(EventSourceThrottlePlayAffected, source, WithCorrelation(Correlation{
			SourceID: source.SourceID, PlayID: read.PlayID, TitleID: read.TitleKey, ViewerID: read.ViewerID, DeviceID: read.DeviceID,
		}))
	}
	if record, ok := ctx.Value(throttleImpactKey{}).(func(SourceThrottlePayload, func())); ok {
		record(source, publish)
		return
	}
	publish()
}
