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
	"github.com/braedonsaunders/ether/internal/releaseparse"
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

func skipLibrarySearch(ctx context.Context, req core.ResolveRequest) bool {
	copyRetry := core.PlaybackVersionOfferDetails(ctx, req.Prefer).SameTier
	return channelAvailabilityCheck(ctx) || core.SpeculativeIndexerWork(ctx) || core.IsSpeculative(ctx) ||
		(!copyRetry && len(req.Exclude)+len(req.ExcludeReleases)+len(req.SetAsideSlow) > 0)
}

func (s *Service) libraryCandidates(ctx context.Context, req core.ResolveRequest, search core.SearchRequest, p core.QualityProfile, fp string, tr *Trace, bypass bool) ([]core.Release, *core.Resolution, bool, error) {
	if s.vault == nil || skipLibrarySearch(ctx, req) {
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
			// A dead private copy still marks its hash after a restart, so
			// Keep cannot bind a public twin of it as public.
			if e.Private && core.KeepWork(ctx) {
				core.NotePrivate(ctx, []core.Release{vaultSearchRelease(e)})
			}
			continue
		}
		releases = append(releases, vaultSearchRelease(e))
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
	// Search live if a vault entry is missing a subtitle score it could earn.
	preferSubtitles := p.CustomFormatScores[core.FormatViewerSubtitles] > 0 && len(wantedSubtitles(req.User)) > 0
	cutoff := func(c candidate) bool {
		return reachesVaultCutoff(c, p) &&
			(!preferOriginal || c.trackPreference >= confirmedOriginalPreference) &&
			(!preferSubtitles || c.hasViewerSubtitles)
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
		preferStereo := releaseparse.EffectiveThreeDMode(p.ThreeDMode, req.Client) == core.ThreeDPrefer
		if best.videoPenalty != 0 || best.autoVideo > autoVideoCopy || best.audio == audioConverts || (preferStereo && !best.preferredStereo) || !cutoff(best) || fingerprints[vault.KeyOf(best.rel)] != fp {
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
		s.persistWrite(ctx, func(ctx context.Context) error { return counter.SearchAvoided(ctx, key) })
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

func vaultSearchRelease(e vault.Entry) core.Release {
	r := vault.ReleaseFor(e)
	if e.OwnerMatch {
		r.OwnerMatch = true
		r.TitleIDs = e.Binding.IDs
	}
	r.Private = e.Private
	r.PubDate = time.Time{}
	return r
}

type vaultVersionPageKey struct{}

type vaultVersionPage struct {
	service *Service
	lookup  vault.VersionSourcePage
}

// WithOnDeckReleasePage prepares local release reads for the admitted Plex
// cards. Ranking, viewer policy and source availability still run per card.
func (s *Service) WithOnDeckReleasePage(ctx context.Context, titles []core.Title) context.Context {
	if len(titles) < 2 || ctx.Err() != nil {
		return ctx
	}
	keys := make([]core.RatingKey, 0, len(titles))
	requests := make([]core.SearchRequest, 0, len(titles))
	for i := range titles {
		title := &titles[i]
		switch title.Key.Kind() {
		case core.KindMovie, core.KindEpisode:
			keys = append(keys, title.Key)
			requests = append(requests, s.cachedSearchRequest(title))
		}
	}
	if len(keys) < 2 {
		return ctx
	}
	ctx = s.withReleaseSetPage(ctx, keys)
	if reader, ok := s.vault.(vault.VersionSourcePageReader); ok {
		if lookup, err := reader.ReadVersionSourcePage(ctx, requests); err == nil && lookup != nil {
			ctx = context.WithValue(ctx, vaultVersionPageKey{}, vaultVersionPage{service: s, lookup: lookup})
		}
	}
	return ctx
}

func (s *Service) versionSourceEntries(ctx context.Context, search core.SearchRequest) ([]vault.Entry, error) {
	if page, ok := ctx.Value(vaultVersionPageKey{}).(vaultVersionPage); ok && page.service == s {
		if entries, covered := page.lookup(search); covered {
			return entries, nil
		}
	}
	return s.vault.Search(ctx, search)
}

// withVaultVersionSources reads stored descriptors' metadata only. Torrent
// vault entries need provider cache evidence before they can fill this gap.
func (s *Service) withVaultVersionSources(ctx context.Context, title *core.Title, results []core.Release) []core.Release {
	if s.vault == nil {
		return results
	}
	search := s.cachedSearchRequest(title)
	entries, err := s.versionSourceEntries(ctx, search)
	if err != nil {
		return results
	}
	var stored []core.Release
	for _, e := range entries {
		if e.Kind == vault.KindUsenet && e.Health == vault.HealthOK {
			stored = append(stored, vaultSearchRelease(e))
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
	before, locked := s.checkScope() // the provider set this check speaks for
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
	health := vault.HealthOK
	if !healthy {
		health = vault.HealthDead
	}
	scope, current := s.landedScope(before, locked)
	// Playback can queue this write. Keep an older result from replacing a
	// verdict stored while verification or bookkeeping was in flight.
	s.persistWrite(ctx, func(ctx context.Context) error {
		if writer, ok := s.vault.(vault.HealthScope); ok {
			if !current {
				return nil // the providers changed during the check
			}
			_, err := writer.MarkCheckedHealthIfUnchanged(ctx, e, health, scope)
			return err
		}
		if writer, ok := s.vault.(vault.ObservedHealthWriter); ok {
			_, err := writer.MarkHealthIfUnchanged(ctx, e, health)
			return err
		}
		return s.vault.MarkHealth(ctx, key, health)
	})
	if !healthy {
		return core.ErrReleaseRejected
	}
	return nil
}

func (s *Service) recordChoice(ctx context.Context, r core.Release, fp string, payload []byte) error {
	key := vault.KeyOf(r)
	if key != "" {
		if r.Protocol == core.ProtocolTorrent {
			if err := s.vault.Touch(ctx, key, true); err != nil {
				return err
			}
		} // Newznab counts Usenet reads at fetch.
	} else if r.Protocol == core.ProtocolTorrent {
		var files []vault.TorrentFile
		if p, err := debrid.DecodePayload(payload); err == nil {
			r.InfoHash = cmp.Or(p.InfoHash, r.InfoHash)
			r.Private = r.Private || p.Private
			if r.Private {
				r.SetTorrentSource("", nil)
			} else {
				r.MagnetURL = cmp.Or(p.Magnet, r.MagnetURL)
			}
			if p.Path != "" {
				files = []vault.TorrentFile{{Path: p.Path, Size: p.Size}}
			}
		}
		put := vault.TorrentRecord(r, files, nil)
		if put.Torrent == nil || put.Torrent.InfoHash == "" {
			return nil
		}
		put.ProfileFP = fp
		_, err := s.vault.Put(ctx, put)
		return err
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
			return nil
		}
	}
	if fp != "" {
		if writer, ok := s.vault.(vault.Chooser); ok {
			return writer.MarkChosen(ctx, key, fp)
		}
	}
	return nil
}

func (s *Service) markKept(ctx context.Context, page []HistoryRecord) {
	membership, ok := s.vault.(vault.Membership)
	if !ok || len(page) == 0 {
		return
	}
	releases := make([]core.Release, 0, len(page))
	positions := make([]int, 0, len(page))
	for i, h := range page {
		if !h.Played || h.ReleaseID == "" {
			continue
		}
		r := core.Release{ID: h.ReleaseID, IndexerID: h.indexerID}
		if h.packID != "" {
			r.Target = &core.ReleaseTarget{PackID: h.packID}
		}
		releases = append(releases, r)
		positions = append(positions, i)
	}
	if len(releases) == 0 {
		return
	}
	kept, err := membership.Kept(ctx, releases)
	if err != nil {
		return
	}
	for i, pos := range positions {
		page[pos].Kept = kept[i]
	}
}

// checkScope snapshots the provider set before an article check.
func (s *Service) checkScope() (string, bool) {
	if s.providerScope == nil {
		return "", false
	}
	return s.providerScope()
}

// landedScope is the scope a check's result is stored with. current is
// false, and nothing may be stored, when the set changed meanwhile or a
// provider was locked out before or after the check: it proves nothing
// about the set.
func (s *Service) landedScope(before string, lockedBefore bool) (scope string, current bool) {
	after, lockedAfter := s.checkScope()
	if after != before || lockedBefore || lockedAfter {
		return "", false
	}
	return before, true
}
