package usenet

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/telemetry"
)

const usenetSaturatedCooldown = 30 * time.Second

func (p *pool) wireEvents() {
	if p == nil {
		return
	}
	provID := p.key
	provName := providerLabel(p.cfg)
	p.brk.onThrottleRecovered = func(at time.Time) {
		if p.o != nil && p.o.Events != nil {
			_ = p.o.Events.PublishTyped(events.EventSourceThrottleRecovered, events.SourceThrottlePayload{
				SourceID: provID, SourceName: provName, SourceKind: "provider",
			}, events.WithCorrelation(events.Correlation{SourceID: provID}), events.WithOccurredAt(at))
		}
	}

	p.brk.onTransition = func(prevState, curState string, backoff, outageDur time.Duration, err error) {
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		if telemetry.Enabled() {
			recordBreakerTransition(telemetryProvider(p), curState)
		}
		connectFailures := p.brk.connectFailCount()
		if curState == StateOK {
			p.log.Info("usenet: provider breaker state changed",
				"state", curState,
				"last_error", errText,
				"connect_failures", connectFailures,
			)
		} else {
			p.log.Warn("usenet: provider breaker state changed",
				"state", curState,
				"last_error", errText,
				"connect_failures", connectFailures,
			)
		}
		if p.o == nil || p.o.Events == nil {
			return
		}
		bus := p.o.Events
		corr := events.WithCorrelation(events.Correlation{SourceID: provID})
		switch curState {
		case StateBackoff:
			_ = bus.PublishTyped(events.EventProviderServiceOutage, events.ProviderServiceOutagePayload{
				ProviderID:   provID,
				ProviderName: provName,
				Kind:         "usenet",
				Error:        errText,
				BackoffSec:   max(1, int(backoff.Round(time.Second)/time.Second)),
			}, corr)
		case StateAuthFail:
			code := 0
			var pe *ProtocolError
			if errors.As(err, &pe) {
				code = pe.Code
			}
			_ = bus.PublishTyped(events.EventProviderAuthRejected, events.ProviderAuthRejectedPayload{
				ProviderID:   provID,
				ProviderName: provName,
				Kind:         "usenet",
				StatusCode:   code,
				Error:        errText,
			}, corr)
		case StateOK:
			if prevState == StateBackoff || prevState == StateAuthFail {
				_ = bus.PublishTyped(events.EventProviderServiceRecovered, events.ProviderServiceRecoveredPayload{
					ProviderID:       provID,
					ProviderName:     provName,
					Kind:             "usenet",
					OutageDurationMS: outageDur.Milliseconds(),
				}, corr)
			}
		}
	}

	if p.o == nil || p.o.Events == nil {
		return
	}
	bus := p.o.Events
	corr := events.WithCorrelation(events.Correlation{SourceID: provID})

	var lastSatNs atomic.Int64
	p.sem.onSaturated = func(active, maxConns, waiting int) {
		nowNs := time.Now().UnixNano()
		prev := lastSatNs.Load()
		if prev > 0 && time.Duration(nowNs-prev) < usenetSaturatedCooldown {
			return
		}
		if !lastSatNs.CompareAndSwap(prev, nowNs) {
			return
		}
		_ = bus.PublishTyped(events.EventProviderConnectionsSaturated, events.ProviderConnectionsSaturatedPayload{
			ProviderID:        provID,
			ProviderName:      provName,
			ActiveConnections: active,
			MaxConnections:    maxConns,
			WaitingReaders:    waiting,
		}, corr)
	}
	p.sem.onPlaybackWait = func(read core.PlaybackRead, waited time.Duration, active, maxConns, waiting int) {
		_ = bus.PublishTyped(events.EventProviderConnectionsSaturated, events.ProviderConnectionsSaturatedPayload{
			ProviderID: provID, ProviderName: provName, ActiveConnections: active, MaxConnections: maxConns,
			WaitingReaders: waiting, PlaybackWaitMS: waited.Milliseconds(),
			TitleName: read.TitleName, ViewerName: read.ViewerName, DeviceName: read.DeviceName,
		}, events.WithCorrelation(events.Correlation{SourceID: provID, PlayID: read.PlayID, SessionID: read.PlayID,
			ViewerID: read.ViewerID, DeviceID: read.DeviceID, TitleID: read.TitleKey}))
	}
}

// Report a playback timeout even if another connection or provider recovers
// the read. Successful sibling commands can keep the breaker closed.
func (p *pool) reportPlaybackTimeout(ctx context.Context, err error) {
	if p.o.Events == nil || ctx.Err() != nil || !isTimeoutError(err) {
		return
	}
	read := core.PlaybackReadFrom(ctx)
	if read.PlayID == "" {
		return
	}
	now := time.Now().UnixNano()
	last := p.lastPlaybackTimeout.Load()
	if now-last < int64(30*time.Second) || !p.lastPlaybackTimeout.CompareAndSwap(last, now) {
		return
	}
	_ = p.o.Events.PublishTyped(events.EventProviderPlaybackTimeout, events.ProviderPlaybackTimeoutPayload{
		ProviderID: p.key, ProviderName: providerLabel(p.cfg), TitleName: read.TitleName,
	}, events.WithCorrelation(events.Correlation{
		SourceID: p.key, PlayID: read.PlayID, SessionID: read.PlayID, TitleID: read.TitleKey,
		ViewerID: read.ViewerID, DeviceID: read.DeviceID,
	}))
}
