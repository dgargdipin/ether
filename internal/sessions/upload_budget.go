package sessions

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/uploadbudget"
)

func (b *Broker) planUploadCap(ctx context.Context, sessionID string, caps core.ClientCaps, allowTC bool, existing, demand int, reserve bool) (int, bool, *uploadbudget.Reservation) {
	if reserve && b.deps.ReserveUploadCap != nil {
		return b.deps.ReserveUploadCap(ctx, sessionID, caps, allowTC, existing, demand, planLifetime)
	}
	if b.deps.RemoteUploadCap != nil {
		cap, limited := b.deps.RemoteUploadCap(ctx, sessionID, caps, allowTC, existing, demand)
		return cap, limited, nil
	}
	return existing, false, nil
}

func plannedUploadDemand(info core.MediaInfo, decision core.Decision) int {
	if decision.EncodesVideo(info) && decision.BitrateKbps > 0 {
		return decision.BitrateKbps
	}
	if info.BitrateKbps > 0 {
		return info.BitrateKbps
	}
	if ms := info.Duration.Milliseconds(); info.Size > 0 && ms > 0 {
		return int(info.Size * 8 / ms)
	}
	return 0
}
