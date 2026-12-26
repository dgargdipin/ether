package clusterplayback

import "github.com/braedonsaunders/ether/internal/core"

// fullServerSupportsRequest enforces the static request-kind gate for full
// servers: only video transcodes are offloaded; remux, video-copy, and
// audio-only transcodes remain local. Specialist deployments
// (FullServerOffload == false) are unaffected.
func (r *Runtime) fullServerSupportsRequest(q core.HLSRequest) bool {
	if !r.o.FullServerOffload {
		return true
	}
	return q.Decision.Kind == core.DecisionTranscode && q.Decision.EncodesVideo(q.Info)
}

// fullServerAllowsOffload reports whether a full-server node should offload q
// to a remote peer. An accepting full-server node with free local hardware
// capacity serves its own viewers locally without a network hop, overflowing
// to another accepting peer only when local capacity is busy.
func (r *Runtime) fullServerAllowsOffload(q core.HLSRequest) bool {
	if !r.o.FullServerOffload {
		return true
	}
	if !r.fullServerSupportsRequest(q) {
		return false
	}
	if r.o.LocalAccepting != nil && r.o.LocalAccepting() && (r.o.LocalBusy == nil || !r.o.LocalBusy()) {
		return false
	}
	return true
}
