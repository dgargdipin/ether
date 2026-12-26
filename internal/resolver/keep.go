package resolver

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SearchForKeep returns ranked torrents under the stored profile.
// An incomplete result can prove a match, never a definitive miss. Run only
// the primary search, without Play's live search, rescue or health checks.
// Private torrents are ranked as Play ranks them: privacy is recorded
// through Play's own marking and governs acquisition, not ranking.
func (s *Service) SearchForKeep(ctx context.Context, t *core.Title, profile string) ([]core.Release, error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return nil, core.ErrNotFound
	}
	p, ok := core.FindProfile(s.qualityCfg().Profiles, profile)
	if !ok {
		return nil, ErrUnknownProfile
	}
	ctx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	ctx = core.WithIndexerPurpose(core.WithKeptBackground(core.WithoutOnDemandStreams(ctx)), core.IndexerPurposeKeep)
	ctx = core.WithTorrentOnlySearch(ctx)
	ctx, coverage := core.WithSearchCoverage(ctx)
	ctx, gather, _ := core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	req := core.ResolveRequest{Title: t}
	search := s.numberedRequest(ctx, s.searchRequest(ctx, t), true)
	// Unknown numbering withholds the ranking whatever the sources answer,
	// so it spends none of their allowance.
	if coverage.MissingEvidence() {
		return nil, core.ErrSourceUnavailable
	}
	// A strict pin is the only candidate, so the sources are not asked.
	pin, hasPin := s.PinFor(t.Key)
	strict := hasPin && !pin.Fallback
	var rows []core.Release
	var incomplete error
	if s.indexer != nil && !strict {
		rows, incomplete = s.indexer.Search(ctx, search)
		core.NotePrivate(ctx, rows)
		rows = s.normalizeSearchResults(search, s.stripNativeLocalFiles(rows))
		if incomplete == nil && !coverage.Incomplete() {
			s.finishSearch(ctx, search, rows, gather)
		}
	}
	if !strict {
		library, _, _, err := s.libraryCandidates(ctx, req, search, p, "", nil, true)
		if err != nil {
			return nil, err
		}
		for _, r := range library {
			rows = withRelease(rows, r)
		}
	}
	// The sources' verdict, before ranking notes refusals of its own.
	switch {
	case gather.Incomplete() || s.indexer == nil:
		incomplete = errors.Join(incomplete, core.ErrSourceUnavailable)
	case coverage.KeepPolicyOnly():
		// Sources that refuse Keep by a rule that never ends for Keep
		// leave the pass complete; the matcher records their kinds. Every
		// answer missed was such a refusal, so a fleet error is only that.
		incomplete = nil
	case coverage.Incomplete():
		incomplete = errors.Join(incomplete, core.ErrSourceUnavailable)
		if until, gapOnly := coverage.KeepGapUntil(); gapOnly {
			// Every missing answer can be asked again at a known time.
			incomplete = &core.KeepGapError{Until: until, Share: coverage.KeepShareOnly(), Err: incomplete}
		}
	}
	if hasPin {
		core.NotePrivate(ctx, []core.Release{pin.Release}) // a stored pin's privacy counts after a restart
	}
	if strict {
		rows = []core.Release{pin.Release}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Mixed sources, the local library and a strict pin can still supply
	// other protocols. Do not let them change the ranking or the snapshot.
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool { return r.Protocol != core.ProtocolTorrent })
	ranked, _, err := s.rankCandidatesWith(ctx, req, search, p, rows, nil, "", rankEnv{})
	if err != nil {
		return nil, err
	}
	// Unknown ranking inputs can change the relative order of the whole set.
	if coverage.MissingEvidence() {
		return nil, core.ErrSourceUnavailable
	}
	var out []core.Release
	for _, c := range ranked {
		r := c.rel
		if c.identityWeak || c.identityConflict || c.fallback || c.belowScore || c.audioUnverified || !c.langOK || r.GrantedLocalFile() || r.ID == "" || s.isBadRelease(r) || s.titleReleaseBlocked(t.Key, r.ID) {
			continue
		}
		if r.Target != nil && r.Target.PackID != "" && s.titleReleaseBlocked(t.Key, r.Target.PackID) {
			continue
		}
		r.InfoHash = r.TorrentInfoHash()
		// Keep never fetches a .torrent from a tracker, so a hashless row
		// cannot be matched against account inventory.
		if r.InfoHash == "" {
			continue
		}
		out = append(out, r)
	}
	if strict && len(out) == 0 {
		return nil, core.ErrSourceUnavailable
	}
	return out, incomplete
}
