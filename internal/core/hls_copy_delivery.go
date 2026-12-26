package core

import (
	"context"
	"time"
)

// HLSCopyDelivery reports sustained pressure on a copied HLS rendition.
// Pull includes the request cadence; goodput measures the response write.
type HLSCopyDelivery struct {
	GoodputKbps int
	PullKbps    int
	MediaKbps   int
	Segment     int
	At          time.Time
	Switched    bool
}

type hlsCopyDeliveryKey struct{}

func WithHLSCopyDelivery(ctx context.Context, playback any, playID string) context.Context {
	if adapter, ok := playback.(interface{ UnwrapPlayback() Playback }); ok {
		playback = adapter.UnwrapPlayback()
	}
	if observer, ok := playback.(interface{ ObserveHLSCopyDelivery(string, HLSCopyDelivery) }); ok {
		return context.WithValue(ctx, hlsCopyDeliveryKey{}, func(event HLSCopyDelivery) {
			observer.ObserveHLSCopyDelivery(playID, event)
		})
	}
	return ctx
}

func HLSCopyDeliveryObserver(ctx context.Context) func(HLSCopyDelivery) {
	report, _ := ctx.Value(hlsCopyDeliveryKey{}).(func(HLSCopyDelivery))
	return report
}
