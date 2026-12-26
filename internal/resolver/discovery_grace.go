package resolver

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const (
	discoveryHistoryTTL     = 24 * time.Hour
	maxDiscoveryHistories   = 1024
	preferredDiscoveryGrace = 3 * time.Second
	coldSlateGrace          = time.Second
)

// Comparable searches share evidence across titles without mixing movies,
// ordinary episodes, anime, pack searches, or different quality rules.
type discoveryQueryKind struct {
	media                                       core.MediaType
	profile                                     string
	category, categoryKey                       string
	anime, daily, pack, aliasesOnly, usenetOnly bool
}

type discoveryHistoryKey struct {
	query  discoveryQueryKind
	source string
}

type discoveryQuality struct {
	rank   qualityRank
	height int
}

func discoveryQualityOf(c candidate) discoveryQuality {
	return discoveryQuality{rank: qualityRankOf(c), height: c.keys.height}
}

func (q discoveryQuality) compare(other discoveryQuality, heightBreaksTies bool) int {
	if order := compareQualityRank(q.rank, other.rank); order != 0 {
		return -order
	}
	if q.rank.position == 0 || heightBreaksTies {
		return cmp.Compare(q.height, other.height)
	}
	return 0
}

type discoveryAnswer struct {
	at             time.Time
	results        int
	best           discoveryQuality
	hasCandidate   bool
	partial        bool
	nonTorrentOnly bool
	lag            time.Duration // time after the first source with a ranked release
}

func (s *Service) recordDiscoveryAnswers(query discoveryQueryKind, answers map[string]discoveryAnswer) {
	s.sourceWaitMu.Lock()
	defer s.sourceWaitMu.Unlock()
	if s.discoveryHistory == nil {
		s.discoveryHistory = make(map[discoveryHistoryKey][]discoveryAnswer)
	}
	for id, answer := range answers {
		key := discoveryHistoryKey{query, id}
		recent := s.discoveryHistory[key]
		if recent == nil && len(s.discoveryHistory) >= maxDiscoveryHistories {
			var oldest discoveryHistoryKey
			var oldestAt time.Time
			for k, history := range s.discoveryHistory {
				at := history[len(history)-1].at
				if oldestAt.IsZero() || at.Before(oldestAt) {
					oldest, oldestAt = k, at
				}
			}
			delete(s.discoveryHistory, oldest)
		}
		// Detached searches can finish out of order. Keep the newest actual
		// source answers even when an older fleet only just finished.
		i := len(recent)
		for i > 0 && answer.at.Before(recent[i-1].at) {
			i--
		}
		recent = append(recent, discoveryAnswer{})
		copy(recent[i+1:], recent[i:])
		recent[i] = answer
		if len(recent) > sourceWaitSkipAfter {
			copy(recent, recent[1:])
			recent = recent[:sourceWaitSkipAfter]
		}
		s.discoveryHistory[key] = recent
	}
}

func (s *Service) discoverySourceMayImprove(query discoveryQueryKind, id string, lead candidate, now time.Time) bool {
	s.sourceWaitMu.Lock()
	defer s.sourceWaitMu.Unlock()
	quality := discoveryQualityOf(lead)
	var samples, late int
	for _, answer := range s.discoveryHistory[discoveryHistoryKey{query, id}] {
		if now.Sub(answer.at) > discoveryHistoryTTL {
			continue
		}
		if answer.results > 0 && answer.hasCandidate && answer.best.compare(quality, lead.audioWithinQuality) > 0 {
			return true
		}
		if answer.partial {
			continue
		}
		samples++
		if answer.lag > sourceLateMargin {
			late++
		}
	}
	// Three consistently late answers can establish a laggard sooner.
	// Any recent better band takes precedence over the latency evidence.
	return samples < sourceWaitSkipAfter && late < 3
}

// addonMayReturnTorrent uses the latest complete, nonempty answer for a
// comparable search. With no such evidence, keep the source kind's default.
func (s *Service) addonMayReturnTorrent(query discoveryQueryKind, id string, now time.Time) bool {
	s.sourceWaitMu.Lock()
	defer s.sourceWaitMu.Unlock()
	history := s.discoveryHistory[discoveryHistoryKey{query, id}]
	for _, answer := range slices.Backward(history) {
		if now.Sub(answer.at) <= discoveryHistoryTTL && !answer.partial && answer.results > 0 {
			return !answer.nonTorrentOnly
		}
	}
	return true
}

// atDiscoveryQualityCeiling uses the owner's quality order, including grouped
// qualities and the effective profile ceiling. Without an order, the maximum
// resolution is the ceiling.
func (p *searchPreparation) atDiscoveryQualityCeiling(lead candidate) bool {
	if releaseparse.EffectiveThreeDMode(p.profile.ThreeDMode, p.req.Client) == core.ThreeDPrefer && !lead.preferredStereo {
		return false
	}
	ceiling := p.profile.MaxHeight
	if len(p.profile.QualityOrder) == 0 {
		return ceiling > 0 && lead.keys.height >= ceiling
	}
	for i, item := range p.profile.QualityOrder {
		var highest int
		for _, quality := range item.Qualities {
			h, err := strconv.Atoi(quality[strings.LastIndexByte(quality, '-')+1:])
			if err != nil || h <= 0 {
				return false
			}
			if ceiling == 0 || h <= ceiling {
				highest = max(highest, h)
			}
		}
		if highest > 0 {
			return lead.keys.position == len(p.profile.QualityOrder)-i &&
				(!lead.audioWithinQuality || lead.keys.height >= highest)
		}
	}
	return false
}

// discoveryHandoffReady is called with p.mu held. It only relaxes the
// discovery delay for an eligible lead; validation and fallback gates
// still apply at their normal handoff sites.
func (p *searchPreparation) discoveryHandoffReady(round *sourceRound, lead candidate, elapsed, window time.Duration) bool {
	if round != nil && !round.query.usenetOnly && window == rankedSourceGrace && elapsed < preferredDiscoveryGrace &&
		!lead.rel.IsIPTVVOD() && !core.IsSpeculative(p.ctx) && !core.SpeculativeIndexerWork(p.ctx) && !core.IsBackgroundCheck(p.ctx) &&
		preferredSource(p.svc.resolverCfg().SourcePreference) == PreferIPTV &&
		round.preferredSourceNeedsWindow(PreferIPTV, time.Now(), p.all) {
		return false
	}
	if elapsed >= window {
		if round != nil && !round.query.usenetOnly && window == rankedSourceGrace && elapsed < preferredDiscoveryGrace &&
			lead.rel.Protocol == core.ProtocolUsenet && !core.IsSpeculative(p.ctx) &&
			!core.SpeculativeIndexerWork(p.ctx) && !core.IsBackgroundCheck(p.ctx) &&
			p.svc.resolverCfg().SourcePreference == PreferDebrid {
			now := time.Now()
			if now.Sub(p.first) < preferredDiscoveryGrace && round.preferredSourceNeedsWindow(PreferDebrid, now, p.all) {
				p.waitedForPreferredDebrid = true
				return false
			}
		}
		return true
	}
	if elapsed < discoveryWindow || window != rankedSourceGrace || lead.identityWeak || lead.audioUnverified ||
		lead.bandwidth < 0 || lead.keys.sourceBand != 0 || lead.keys.addonOrder != 0 ||
		core.IsSpeculative(p.ctx) || core.SpeculativeIndexerWork(p.ctx) || core.IsBackgroundCheck(p.ctx) ||
		!p.foregroundLeadReady(lead, core.PlaybackAudioSearch(p.ctx)) {
		return false
	}
	if p.atDiscoveryQualityCeiling(lead) {
		return p.svc.knownCached(lead.rel) || round == nil || !round.otherClassNeedsWindow(lead.rel, time.Now())
	}
	return round != nil && !round.pendingMayImprove(lead, time.Now())
}

func (r *sourceRound) preferredSourceNeedsWindow(preference string, now time.Time, arrived []core.Release) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, src := range r.sources {
		if preference == PreferIPTV && id != core.XtreamVODIndexerID ||
			preference == PreferDebrid && (!src.torrent || src.nonTorrentOnly && !src.partial) {
			continue
		}
		// A positive status can arrive just before the source publishes its batch.
		if src.status == "" || (src.results > 0 && now.Sub(src.at) < sourceWaitSettle &&
			!slices.ContainsFunc(arrived, func(rel core.Release) bool { return rel.IndexerID == id })) {
			return true
		}
	}
	return false
}

// A class's short window starts when its first rows are published, since
// sources that return a whole batch cannot compete with streaming feed rows
// before then. The caller still hands off at the overall ranked-source grace.
func (r *sourceRound) otherClassNeedsWindow(lead core.Release, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	leadKind := r.sources[lead.IndexerID].kind
	for id, src := range r.sources {
		if r.notWaited[id] || src.kind == "" || src.kind == leadKind {
			continue
		}
		first := r.firstRows[src.kind]
		if src.status == "" && (first.IsZero() || now.Sub(first) < discoveryWindow) {
			return true
		}
		// Some sources publish their status just before their batch.
		if src.results > 0 && now.Sub(src.at) < sourceWaitSettle {
			return true
		}
	}
	return false
}

func (r *sourceRound) pendingMayImprove(lead candidate, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, src := range r.sources {
		switch {
		case src.status == "":
			if !r.notWaited[id] && r.svc.discoverySourceMayImprove(r.query, id, lead, now) {
				return true
			}
		case src.results > 0 && now.Sub(src.at) < sourceWaitSettle:
			// Some sources announce their status just before publishing rows.
			return true
		}
	}
	return false
}
