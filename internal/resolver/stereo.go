package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func (s *Service) stereoRelease(ctx context.Context, r core.Release) bool {
	info, _ := s.probedMediaIn(ctx, r)
	return releaseparse.IsStereo(releaseparse.StereoLayout(r, "", info))
}

func preferredStereo(c candidate, profile core.QualityProfile, caps core.ClientCaps) bool {
	return c.preferredStereo || (c.videoPenalty == 0 && releaseparse.AutoStereo(c.rel.Info.Stereo3D, profile.ThreeDMode, caps))
}

func splitStereoCandidates(candidates []candidate) (stereo, regular []candidate) {
	regular = slices.DeleteFunc(slices.Clone(candidates), func(c candidate) bool {
		if releaseparse.IsStereo(c.rel.Info.Stereo3D) {
			stereo = append(stereo, c)
			return true
		}
		return false
	})
	return stereo, regular
}

func (s *Service) appendStereoVersions(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant, stereo []candidate, wanted []string, searchWarm bool) []core.ReleaseVariant {
	for _, c := range stereo {
		r := c.rel
		if slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return v.Release.ID == r.ID && !v.Auto }) {
			continue
		}
		info, ok := s.probedMediaIn(ctx, r)
		if !ok {
			info = estimateVariantInfo(req.Title, r, wanted)
		}
		availability, note := s.classifyVariantAvailability(ctx, req.Title.Key, r, false, searchWarm)
		versions = append(versions, core.ReleaseVariant{
			ID: r.ID, Label: releaseparse.WithStereoLabel(variantLabel(r, "alt"), releaseparse.StereoLayout(r, "", info)), Release: r, Info: info, Edition: r.Info.Edition,
			Availability: availability, AvailabilityNote: note, DisplayFacts: displayFactsFromRelease(r),
		})
		// The explicit slot is available even when there is no Auto pick.
		break
	}
	return versions
}
