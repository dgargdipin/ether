package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/core"
)

type appLocalRecovery struct {
	a *App
}

// newLocalRecovery returns a LocalRecovery callback for full-server nodes that
// own a local transcoder, or nil on specialist nodes without a local transcoder.
func (a *App) newLocalRecovery() clusterplayback.LocalRecovery {
	if a == nil || a.transcoder == nil {
		return nil
	}
	return &appLocalRecovery{a: a}
}

func (l *appLocalRecovery) StartLocalRecovery(ctx context.Context, playID string, q core.HLSRequest) (core.HLSSession, error) {
	if l == nil || l.a == nil || l.a.transcoder == nil || playID == "" {
		return nil, core.ErrNotAvailable
	}
	// Preserve the replaced remote execution's segment contract. A zero Ramp
	// ran remotely on the steady no-ramp grid (remotetranscode.backendRamp);
	// marking Version=1 with Segments=0 keeps the local transcoder from
	// authoring a fresh FastStart ramp that shifts every segment backward.
	if q.Ramp.Version == 0 {
		q.Ramp = core.HLSRamp{Version: 1}
	}
	var lease core.EncoderInputLease
	if l.a.frontends != nil && l.a.frontends.broker != nil {
		var err error
		lease, err = l.a.frontends.broker.MintEncoderInput(ctx, playID)
		if err != nil {
			return nil, err
		}
	} else if l.a.playback != nil {
		source, ok := l.a.playback.SourceRetirement(playID)
		if !ok {
			return nil, core.ErrNotAvailable
		}
		var err error
		lease, err = l.a.playback.ReserveEncoderInput(ctx, playID, source)
		if err != nil {
			return nil, err
		}
	} else {
		return nil, core.ErrNotAvailable
	}
	if l.a.playback != nil {
		if localURL := l.a.playback.InputURL(playID); localURL != "" {
			q.InputURL = localURL
		}
	}
	if q.ReplaySource == "" && l.a.playback != nil {
		if ps, ok := l.a.playback.Session(playID); ok && ps != nil {
			q.ReplaySource = core.SourceRevision(ps)
		}
	}
	q.InputLease = lease
	q.WaitForEncoder = true
	hs, _, err := l.a.transcoder.StartHLSOwned(ctx, q)
	if (err != nil || hs == nil) && lease != nil {
		lease.SealInput()
	}
	if err != nil {
		return nil, err
	}
	if hs == nil {
		return nil, core.ErrNotAvailable
	}
	return hs, nil
}
