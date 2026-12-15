package app

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/plex"
)

// frontendHostPolicies wires the policies that differ from the generic host.
var frontendHostPolicies = map[core.Protocol]core.FrontendHostPolicy{
	"plex":     plex.HostPolicy(),
	"jellyfin": mediabrowser.HostPolicy(),
	"emby":     mediabrowser.HostPolicy(),
	"vela":     {PublicURL: true, PlaybackTelemetry: true, NativePlaybackCapabilities: true},
	"silo":     {PublicURL: true, InferBuffering: true, PlaybackTelemetry: true, BestEffortLiveStart: true},
}

func frontendHostPolicy(id core.Protocol) core.FrontendHostPolicy {
	if policy, ok := frontendHostPolicies[id]; ok {
		return policy
	}
	return core.FrontendHostPolicy{PublicURL: true}
}
