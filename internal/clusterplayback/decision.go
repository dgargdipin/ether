package clusterplayback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// DecisionTranscoder supplies server-only broker decisions without constructing
// providers, FFmpeg or a local encoder. DistributedHLS owns actual starts.
func (r *Runtime) DecisionTranscoder() (core.Transcoder, error) {
	if r.o.Decide == nil {
		return nil, ErrDenied
	}
	return decisionTranscoder{r: r}, nil
}

type decisionTranscoder struct{ r *Runtime }

func (d decisionTranscoder) Probe(context.Context, string) (*core.MediaInfo, error) {
	return nil, core.ErrNotAvailable
}
func (d decisionTranscoder) Decide(i core.MediaInfo, c core.ClientCaps, o core.DecideOptions) core.Decision {
	decision := d.r.o.Decide(i, c, o)
	if !o.DirectPlay && decision.Kind == core.DecisionDirectPlay {
		// A file-only decision provider cannot choose a stream target.
		// Plan the requested output without assuming encoder capabilities
		// on this delivery node. Worker admission checks the actual encoder.
		return transcode.Decide(i, c, o, transcode.Policy{})
	}
	return decision
}
func (r *Runtime) hardware() core.HWAccel {
	if r.o.HardwareFunc != nil {
		return r.o.HardwareFunc()
	}
	return r.o.Hardware
}

func (d decisionTranscoder) HWAccel() core.HWAccel { return d.r.hardware() }
func (d decisionTranscoder) StartHLS(context.Context, core.HLSRequest) (core.HLSSession, error) {
	return nil, core.ErrNotAvailable
}
func (d decisionTranscoder) Session(id string) (core.HLSSession, bool) { return d.r.Session(id) }
func (d decisionTranscoder) Stop(id string)                            { d.r.Stop(id) }
func (decisionTranscoder) CanTranscodeLocally() bool                   { return false }
