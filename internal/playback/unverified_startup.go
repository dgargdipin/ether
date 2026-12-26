package playback

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const unverifiedLeadOpenBudget = 8 * time.Second

// playDownloadsUsedUp reports that this press fetched so many NZBs that the
// next copies have to wait for each other.
func playDownloadsUsedUp(ctx context.Context) bool {
	n := core.PlayDownloads(ctx)
	return n != nil && n.Load() >= core.SharedPlayDownloads
}

func orderInitialAlternates(s *session, alternates []core.Release, videoCopy map[string]bool, verified map[string][]byte, auto bool) []core.Release {
	order := func(a, b core.Release) int { return initialAlternateOrder(s, videoCopy, a, b) }
	if videoCopy == nil {
		alternates = s.orderFallbackQuality(alternates)
	} else if !slices.IsSortedFunc(alternates, order) {
		alternates = slices.Clone(alternates)
		slices.SortStableFunc(alternates, order)
	}
	if len(verified) > 0 && auto {
		alternates = slices.Clone(alternates)
		slices.SortStableFunc(alternates, func(a, b core.Release) int {
			switch {
			case videoCopy[a.ID] != videoCopy[b.ID]:
				return order(a, b)
			case len(verified[a.ID]) > 0 && len(verified[b.ID]) == 0:
				return -1
			case len(verified[a.ID]) == 0 && len(verified[b.ID]) > 0:
				return 1
			default:
				return 0
			}
		})
	}
	return alternates
}

func (m *Manager) unverifiedLeadContext(ctx context.Context, s *session, res *core.Resolution, tried []string, audioRejected []core.Release, videoCopy map[string]bool, verified map[string][]byte, checkedOnly bool, wanted []string, missing, original string) (context.Context, context.CancelFunc) {
	audioSearch := core.PlaybackAudioSearch(ctx)
	if m.deps.FetchNZB == nil || len(res.Alternates) == 0 || audioSearch.Exhausted() {
		return ctx, func() {}
	}
	exclude := append(slices.Clone(tried), res.Release.ID)
	pref, _ := m.preferredRelease(s)
	if ownerReleaseSwitch(ctx) {
		pref = ""
	}
	if s.offer.SameTier {
		exclude = append(exclude, s.offer.Release.ID)
	}
	for _, id := range s.caps.BroadcastExclude {
		if !m.ownerChoiceCovers(s, id) {
			exclude = append(exclude, id)
		}
	}
	req, _, _ := m.sourceSelectionExclusions(ctx, core.ResolveRequest{
		Prefer: s.prefer, PreferredOnly: s.exact, Exclude: exclude, ExcludeReleases: audioRejected,
	}, s.ident.key, pref)
	exclusions := req.ReleaseExclusions()
	gate := m.failoverPreferenceGate(ctx, s, req.Exclude)
	cfg := m.config().Resolver
	knownOnly := checkedOnly || s.caps.Protocol == "plex" && len(audioRejected) > 0
	usenetFirst := strings.EqualFold(strings.TrimSpace(cfg.SourcePreference), "usenet") && (cfg.SourceAlwaysFirst || !knownOnly)
	ordered := orderInitialAlternates(s, res.Alternates, videoCopy, verified, true)
	if s.caps.Protocol == "plex" {
		ordered = m.plexAudioAlternates(ctx, audioSearch, ordered)
	} else if len(audioRejected) > 0 {
		ordered = m.audioSearchAlternates(audioSearch, wanted, missing, original, ordered)
	}
	for _, alt := range ordered {
		payload := verified[alt.ID]
		if checkedOnly && len(payload) == 0 || usenetFirst && alt.Protocol != core.ProtocolUsenet {
			continue
		}
		if alt.ID == "" || excludedResolution(exclusions, &core.Resolution{Release: alt, NZB: payload}) ||
			gate.blocks(alt.ID) || !m.ownerPinAllows(s, alt.ID) || m.alternateUnreachable(alt) ||
			!m.channelSourceAllowed(ctx, s, alt) || m.titleReleaseRejected(ctx, s.ident.key, alt) ||
			m.releaseNamesakeRejected(ctx, s, alt) || !m.releaseMatchesTitle(ctx, alt, s.title) {
			continue
		}
		if !sameStartupTier(s, res.Release, alt, videoCopy) {
			break
		}
		budget := unverifiedLeadOpenBudget
		if deadline, ok := ctx.Deadline(); ok {
			// Leave at least half of the remaining selection time for
			// sequential fallback when resolution used most of it.
			budget = min(budget, time.Until(deadline)/2)
		}
		bounded, cancel := context.WithTimeout(ctx, budget)
		// A previously verified warm-up can end the wait for the lead
		// only if normal sequential failover would choose it next.
		if len(payload) > 0 {
			if warm := earlyWarmsFrom(ctx).lookup(alt.ID); warm != nil && warm.payloadHash == sha256.Sum256(payload) {
				select {
				case <-warm.opened:
					cancel()
				default:
					done := make(chan struct{})
					go func() {
						defer close(done)
						select {
						case <-warm.opened:
							cancel()
						case <-bounded.Done():
						}
					}()
					return bounded, func() { cancel(); <-done }
				}
			}
		}
		return bounded, cancel
	}
	return ctx, func() {}
}

func sameStartupTier(s *session, lead, alt core.Release, videoCopy map[string]bool) bool {
	if alt.Protocol != lead.Protocol || alt.GrantedLocalFile() || alt.OpensOnDemand() ||
		s.compareFallbackQuality(lead, alt) != 0 || lead.Score != alt.Score {
		return false
	}
	if videoCopy != nil {
		leadCopy, leadRanked := videoCopy[lead.ID]
		altCopy, altRanked := videoCopy[alt.ID]
		if !leadRanked || !altRanked || leadCopy != altCopy {
			return false
		}
	}
	a, b := lead.Info, alt.Info
	return a.Height == b.Height && a.Source == b.Source && a.Edition == b.Edition &&
		a.HDR10 == b.HDR10 && a.DolbyVision == b.DolbyVision && a.Stereo3D == b.Stereo3D &&
		a.VideoCodec == b.VideoCodec && a.AudioCodec == b.AudioCodec && a.Atmos == b.Atmos && a.Channels == b.Channels &&
		slices.Equal(a.Languages, b.Languages) && a.Dubbed == b.Dubbed && a.Subbed == b.Subbed && a.HardSubbed == b.HardSubbed
}
