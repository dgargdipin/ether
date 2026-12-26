package resolver

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const lateSourceReason = "A ready copy arrived while the first copy was being checked. Ether switched when the first copy could not be confirmed."

// replaceWithLateCached takes a snapshot of rows collected during validation.
// It never waits for another indexer or starts a new cache lookup for discovery.
// The already cached candidate gets one short open and check before fallback.
func (s *Service) replaceWithLateCached(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, live *liveSearch, seen []core.Release, tried []candidate, trace *Trace) (*core.Resolution, bool) {
	failed := slices.IndexFunc(tried, func(c candidate) bool {
		ct := trace.Candidates[c.trace]
		return protocolOf(c.rel) == core.ProtocolUsenet && ct.Attempted && !ct.Healthy &&
			(ct.HealthChecked || ct.err != nil)
	})
	if failed < 0 {
		return nil, false
	}
	lead := tried[failed]
	rows, _, _, _ := live.snapshot()
	extra := slices.DeleteFunc(novelReleases(seen, rows), func(rel core.Release) bool {
		return !s.lateSourceKnownCached(ctx, rel) || s.isBadRelease(rel) || s.recentlyFailedRelease(rel)
	})
	if len(extra) == 0 {
		return nil, false
	}
	checkCtx, cancel := context.WithTimeout(ctx, readySourceBudget)
	defer cancel()
	core.NotePrivate(ctx, extra)
	traceBase, routing := len(trace.Candidates), trace.Routing
	ranked, _, err := s.rankCandidatesLocal(checkCtx, req, search, profile, extra, trace, "", false)
	if err != nil || checkCtx.Err() != nil {
		trace.Candidates, trace.Routing = trace.Candidates[:traceBase], routing
		return nil, false
	}
	if autoVersion(req.Prefer) {
		ranked = acceptableVariantAudio(clearIdentityVariants(ranked))
	}
	audio := core.PlaybackAudioSearch(ctx)
	favorRequestedSource(ranked, req.Client)
	prioritizeOwnerTracksAt(ranked, declaredHeight(req.Client))
	for i, c := range ranked {
		if !lateSourceComparable(req, lead, c) || !s.lateSourceKnownCached(ctx, c.rel) {
			continue
		}
		if audio != nil && (!c.langOK || c.audioEvidence < core.AudioUnknown ||
			audio.PrefersVerifiedAudio() && c.audioEvidence != core.AudioConfirmed ||
			audio.RejectsProbedAudio(c.rel)) {
			continue
		}
		check := c
		if audio != nil {
			// Only validate the copy that passed the audio gates.
			check.fallbacks = nil
		}
		v := s.runValidation(checkCtx, check, 0, true)
		if v.rel.ID != "" {
			c.rel = v.rel
		}
		_ = s.applyFallbackValidations(ctx, trace, []fallbackValidation{{rel: c.rel, trace: c.trace, val: v}})
		if checkCtx.Err() != nil || !v.healthy || v.err != nil || audio.RejectsProbedAudio(c.rel) {
			return nil, true
		}
		if v.healthChecked && !v.healthCached && v.stagedHealth == nil {
			s.markVerifiedKeys(ctx, s.allVerificationKeys(c.rel, v.extraContentKeys...))
			s.noteStartup(c.rel, max(v.fetchDuration+v.healthDuration, time.Microsecond))
		}
		s.recordReputation(ctx, c.rel.Indexer, true)
		s.rememberReleases(req.Title, extra)
		ranked[i] = c
		trace.Err = ""
		res := s.acceptResolution(ctx, req.Title.Key, concat(ranked, tried), i, v.nzb, trace)
		res.SelectionDetail = lateSourceReason
		trace.PlaybackReason = lateSourceReason
		return res, true
	}
	trace.Candidates, trace.Routing = trace.Candidates[:traceBase], routing
	return nil, false
}

func (s *Service) lateSourceKnownCached(ctx context.Context, rel core.Release) bool {
	if rel.OpensOnDemand() {
		return core.OnDemandCached(rel) && core.OnDemandStreamsAllowed(ctx)
	}
	return s.knownCached(rel)
}

func lateSourceComparable(req core.ResolveRequest, lead, late candidate) bool {
	if late.identityWeak || late.identityConflict || late.audioUnverified || late.audioKnownWrong ||
		late.autoVideo > lead.autoVideo || late.sizeFit < lead.sizeFit ||
		(req.PreferVideoCodec != "" && !strings.EqualFold(late.rel.Info.VideoCodec, req.PreferVideoCodec) &&
			strings.EqualFold(lead.rel.Info.VideoCodec, req.PreferVideoCodec)) {
		return false
	}
	return !compareCandidates(lead, late) ||
		(sameStartupRankBand(lead, late) && sameQuality(lead, late) && earlyEquivalent(lead, late) &&
			late.rel.Score >= lead.rel.Score)
}
