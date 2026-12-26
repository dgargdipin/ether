package sessions

import (
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// CheckVersionDelivery negotiates from existing media facts. It never opens
// the source or reserves capacity. A false result without an error means
// delivery could not yet be verified.
func (b *Broker) CheckVersionDelivery(req frontend.PlanRequest, variant core.ReleaseVariant) (bool, *core.VersionIneligibleError) {
	return b.checkVersionDelivery(req, variant, clientCapPolicy{})
}

func (b *Broker) checkVersionDelivery(req frontend.PlanRequest, variant core.ReleaseVariant, cap clientCapPolicy) (bool, *core.VersionIneligibleError) {
	return b.checkReplacementVersionDelivery(req, variant, cap, "")
}

func (b *Broker) checkReplacementVersionDelivery(req frontend.PlanRequest, variant core.ReleaseVariant, cap clientCapPolicy, replacing string) (bool, *core.VersionIneligibleError) {
	info := variant.Info
	if info.Estimated || info.ExternalProbe || !info.HasPlayableMedia() || variant.DiscFormat != "" {
		return false, nil
	}
	b.stampViewerTranscoding(req.Viewer, &req.Caps)
	// Decide exactly as Plan will: bind the client's requested audio/subtitle
	// ordinals against this inventory first. Deciding unbound fell back to
	// the file's default track (e.g. TrueHD) and rejected as
	// video-transcoding-disabled a release that direct-plays on the pinned
	// decodable track (Cycle 5 Item 1). An ordinal this inventory cannot
	// bind stays unverified here; Plan validates it against the opened
	// source and names any real refusal.
	intent := req.Intent
	if err := bindSourceTracks(&intent, info); err != nil {
		return false, nil
	}
	req.Intent = intent
	source := &core.PlaySession{
		Info: info,
		Resolution: &core.Resolution{
			Release:        variant.Release,
			HealthVerified: variant.Availability == core.VersionInstant || variant.Availability == core.VersionCached,
		},
	}
	_, _, err := b.admitWithClientCap(source, &req, cap, func(source *core.PlaySession, request *frontend.PlanRequest) (core.Decision, error) {
		return b.admitPlanReplacement(source, request, replacing)
	})
	return err == nil, versionIneligibility(err)
}

func versionDeliveryFacts(chosen *core.ReleaseVariant, offered core.ReleaseVariant) core.ReleaseVariant {
	if chosen != nil && (offered.Release.ID == "" ||
		(chosen.Release.ID == offered.Release.ID && !chosen.Info.Estimated && !chosen.Info.ExternalProbe && chosen.Info.HasPlayableMedia())) {
		return *chosen
	}
	return offered
}

func versionIneligibility(err error) *core.VersionIneligibleError {
	var graph *transcode.GraphError
	var path *frontend.NoCompatiblePathError
	switch {
	case errors.Is(err, core.ErrVideoTranscodingDisabled):
		return &core.VersionIneligibleError{Code: core.VersionVideoTranscodingDisabled, Cause: err}
	case errors.As(err, &graph):
		if graph.Code == transcode.ReasonEncoderToneMapCapacity {
			return &core.VersionIneligibleError{Code: core.VersionToneMapCapacity, Cause: err}
		}
		return &core.VersionIneligibleError{Code: core.VersionEncoderUnavailable, Cause: err}
	case errors.As(err, &path):
		return &core.VersionIneligibleError{Code: core.VersionNoCompatiblePath, Cause: err}
	default:
		return nil
	}
}
