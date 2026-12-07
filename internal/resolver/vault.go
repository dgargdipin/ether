package resolver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/vault"
)

// ProfileFingerprint identifies the quality definition and effective ordered audio preferences.
func ProfileFingerprint(profile core.QualityProfile, audio []string) string {
	data, _ := json.Marshal([]any{profile.SelectionKey, profile.ComputeSelectionKey(), audio})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// The cutoff is the highest configured quality group, or the effective maximum
// resolution without a ladder. Soft minimum format scores still apply.
func reachesVaultCutoff(c candidate, p core.QualityProfile) bool {
	if c.belowScore || c.fallback || c.audioUnverified || c.identityWeak || c.policy.Fallback != 0 || !c.langOK || c.bandwidth < 0 {
		return false
	}
	if len(p.QualityOrder) > 0 {
		return c.keys.position == len(p.QualityOrder)
	}
	return p.MaxHeight > 0 && c.keys.height >= p.MaxHeight
}

func (s *Service) libraryCandidates(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, p core.QualityProfile, fp string, tr *Trace, bypass bool) ([]core.Release, *core.Resolution, bool, error) {
	if s.vault == nil || channelAvailabilityCheck(ctx) || core.SpeculativeIndexerWork(ctx) || core.IsSpeculative(ctx) || len(req.Exclude) > 0 || len(req.ExcludeReleases) > 0 {
		return nil, nil, false, nil
	}
	entries, err := s.vault.Search(ctx, search)
	if err != nil {
		core.NoteSearchIncomplete(ctx)
		return nil, nil, false, nil
	}
	var releases []core.Release
	fingerprints := map[vault.Key]string{}
	for _, e := range entries {
		if e.Health == vault.HealthDead {
			continue
		}
		releases = append(releases, vaultSearchRelease(e, search))
		fingerprints[e.Key] = e.ProfileFP
	}
	core.NotePrivate(ctx, releases) // the library's private copies count after a restart
	releases = s.normalizeSearchResults(search, releases)
	if bypass || core.IndexerPurpose(ctx) == core.IndexerPurposeConsole || len(releases) == 0 {
		return releases, nil, false, nil
	}
	if _, slot := parseVersionSlot(req.Prefer); slot {
		return releases, nil, false, nil
	}
	local := Trace{}
	ranked, _, err := s.rankCandidatesLocal(ctx, req, search, p, releases, &local, "", false)
	if err != nil || len(ranked) == 0 {
		return releases, nil, false, nil
	}
	preferOriginal := titleOriginalLanguage(req.Title) != "" && releasepolicy.PrefersOriginalAudio(p, req.User)
	preferSubtitles := prefersViewerSubtitles(p, req.User)
	cutoff := func(c candidate) bool {
		return reachesVaultCutoff(c, p) &&
			(!preferOriginal || c.trackPreference >= confirmedOriginalPreference) &&
			(!preferSubtitles || c.preferredSubtitles)
	}
	pickIdx := 0
	if req.Prefer != "" {
		pickIdx = -1
		for i, c := range ranked {
			if c.rel.ID == req.Prefer {
				pickIdx = i
				break
			}
		}
		if pickIdx < 0 {
			return releases, nil, false, nil
		}
	} else if req.PreferredOnly {
		return releases, nil, false, nil
	} else {
		best := ranked[0]
		if best.videoPenalty != 0 || best.audio == audioConverts || !cutoff(best) || fingerprints[vault.KeyOf(best.rel)] != fp {
			return releases, nil, false, nil
		}
	}
	play, cancel := context.WithTimeout(ctx, playStartDeadline)
	defer cancel()
	i, payload, err := s.validateCandidates(play, ranked[pickIdx:pickIdx+1], &local, 1)
	if i < 0 || err != nil {
		if ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		// An exact version pick that matched a vault entry does not need a
		// forced live search when it is dead or transiently unreachable,
		// unless its payload is missing on disk and the ID can still be
		// re-grabbed from an indexer.
		missing := errors.Is(err, vault.ErrPayloadMissing) || errors.Is(err, vault.ErrNotFound)
		if req.PreferredOnly && req.Prefer != "" && !(missing && !strings.HasPrefix(req.Prefer, "vault-")) {
			tr.Candidates = local.Candidates
			tr.Discovery = append(tr.Discovery, DiscoveryTrace{Path: "vault", Count: len(releases)})
			if err != nil && !missing {
				return nil, nil, false, err
			}
			return nil, nil, false, core.ErrNotAvailable
		}
		pick := ranked[pickIdx].rel
		pickKey := vault.KeyOf(pick)
		remaining := slices.DeleteFunc(releases, func(r core.Release) bool {
			return (pickKey != "" && vault.KeyOf(r) == pickKey) || r.ID == pick.ID
		})
		return remaining, nil, true, nil
	}
	tr.Candidates = local.Candidates
	tr.Winner = ranked[pickIdx].rel.ID
	if counter, ok := s.vault.(vault.SearchCounter); ok {
		key := vault.KeyOf(ranked[pickIdx].rel)
		s.persistBookkeeping(ctx, func(ctx context.Context) { _ = counter.SearchAvoided(ctx, key) })
	}
	tr.Discovery = append(tr.Discovery, DiscoveryTrace{Path: "vault", Count: len(releases)})
	// Keep only current-profile, cutoff-reaching vault entries as failover
	// alternates so failover never settles for a stale or sub-cutoff vault
	// entry ahead of live search. Exact picks return no alternates.
	qualifying := []candidate{ranked[pickIdx]}
	if !req.PreferredOnly {
		for j, c := range ranked {
			if j == pickIdx {
				continue
			}
			if cutoff(c) && fingerprints[vault.KeyOf(c.rel)] == fp {
				qualifying = append(qualifying, c)
			}
		}
	}
	return nil, s.resolution(req.Title.Key, qualifying, 0, payload, tr), false, nil
}

func vaultSearchRelease(e vault.Entry, search core.SearchRequest) core.Release {
	r := vault.ReleaseFor(e)
	if e.OwnerMatch {
		r.OwnerMatch = true
		if search.IDs != (core.IDs{}) {
			r.TitleIDs = search.IDs
		} else if e.TMDB != 0 {
			r.TitleIDs = core.IDs{TMDB: int64(e.TMDB)}
		}
	}
	r.Private = e.Private
	r.PubDate = time.Time{}
	return r
}

// withVaultVersionSources reads stored descriptors' metadata only. Torrent
// vault entries need provider cache evidence before they can fill this gap.
func (s *Service) withVaultVersionSources(ctx context.Context, title *core.Title, results []core.Release) []core.Release {
	if s.vault == nil {
		return results
	}
	search := s.cachedSearchRequest(title)
	entries, err := s.vault.Search(ctx, search)
	if err != nil {
		return results
	}
	var stored []core.Release
	for _, e := range entries {
		if e.Kind == vault.KindUsenet && e.Health == vault.HealthOK {
			stored = append(stored, vaultSearchRelease(e, search))
		}
	}
	if len(stored) == 0 {
		return results
	}
	results = slices.Clone(results)
	for _, r := range s.normalizeSearchResults(search, stored) {
		if !s.VersionSourceUnavailable(title.Key, r) {
			results = withRelease(results, r)
		}
	}
	return results
}

func (s *Service) verifyVault(ctx context.Context, key vault.Key) error {
	e, err := s.vault.Entry(ctx, key)
	if err != nil {
		return err
	}
	if e.Health == vault.HealthDead {
		return core.ErrReleaseRejected
	}
	if e.Kind == vault.KindTorrent || e.Health == vault.HealthOK && s.now().Sub(e.HealthAt) < time.Hour {
		return nil
	}
	if s.verifier == nil {
		return core.ErrNotAvailable
	}
	ctx, cancel := context.WithTimeout(ctx, playStartDeadline)
	defer cancel()
	r, err := s.vault.Get(ctx, key)
	if err != nil {
		return err
	}
	healthy, err := vault.VerifyRecord(ctx, r, s.verifier)
	if err != nil {
		return err
	}
	if !healthy {
		s.vault.MarkHealth(ctx, key, vault.HealthDead)
		return core.ErrReleaseRejected
	}
	s.vault.MarkHealth(ctx, key, vault.HealthOK)
	return nil
}

func (s *Service) recordChoice(ctx context.Context, r core.Release, fp string, payload []byte) {
	key := vault.KeyOf(r)
	if key != "" {
		if r.Protocol == core.ProtocolTorrent {
			s.vault.Touch(ctx, key, true)
		} // Newznab counts Usenet reads at fetch.
	} else if r.Protocol == core.ProtocolTorrent {
		var files []vault.TorrentFile
		if p, err := debrid.DecodePayload(payload); err == nil {
			r.InfoHash = cmp.Or(p.InfoHash, r.InfoHash)
			r.MagnetURL = cmp.Or(p.Magnet, r.MagnetURL)
			r.Private = r.Private || p.Private
			if p.Path != "" {
				files = []vault.TorrentFile{{Path: p.Path, Size: p.Size}}
			}
		}
		put := vault.TorrentRecord(r, files, nil)
		if put.Torrent == nil || put.Torrent.InfoHash == "" {
			return
		}
		put.ProfileFP = fp
		s.vault.Put(ctx, put)
		return
	} else {
		var found bool
		id := r.ID
		if r.Target != nil && r.Target.PackID != "" {
			id = r.Target.PackID
		}
		key, found, _ = s.vault.ByAlias(ctx, r.IndexerID, r.ID)
		if !found && id != r.ID {
			key, found, _ = s.vault.ByAlias(ctx, r.IndexerID, id)
		}
		if !found {
			key, found, _ = s.vault.ByAlias(ctx, vault.LegacyAliasIndexer, id)
		}
		if !found {
			return
		}
	}
	if fp != "" {
		if writer, ok := s.vault.(vault.Chooser); ok {
			writer.MarkChosen(ctx, key, fp)
		}
	}
}

func (s *Service) markKept(ctx context.Context, page []HistoryRecord) {
	membership, ok := s.vault.(vault.Membership)
	if !ok || len(page) == 0 {
		return
	}
	releases := make([]core.Release, 0, len(page))
	for _, h := range page {
		if !h.Played || h.ReleaseID == "" {
			continue
		}
		r := core.Release{ID: h.ReleaseID, IndexerID: h.indexerID}
		if h.packID != "" {
			r.Target = &core.ReleaseTarget{PackID: h.packID}
		}
		releases = append(releases, r)
	}
	if len(releases) == 0 {
		return
	}
	kept, err := membership.Kept(ctx, releases)
	if err != nil {
		return
	}
	for i := range page {
		page[i].Kept = page[i].Played && kept[page[i].ReleaseID]
	}
}
