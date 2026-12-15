package resolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Snapshots let detail views reuse release labels without ranking large pools
// on the request goroutine. They use no persistent writes and share the
// resolver's cancellable background lifetime. Admission still revalidates
// every selected source through the normal resolver.
type detailVariantSnapshot struct {
	searchKey     string
	variants      []core.ReleaseVariant
	until         time.Time
	pending       bool
	searchExpires time.Time
}

type detailVariantTitleKey struct {
	Key       core.RatingKey
	ShowKey   core.RatingKey
	Runtime   time.Duration
	Language  string
	Countries []string
	Search    core.SearchRequest
}

type detailVariantUserKey struct {
	ID                int64
	Username          string
	IsOwner           bool
	AllowedLibraries  []core.LibraryID
	AudioLanguages    []string
	PreferOriginal    bool
	SubtitleLanguages []string
}

type detailVariantCacheKey struct {
	Title                   detailVariantTitleKey
	User                    *detailVariantUserKey
	Client                  core.ClientCaps
	PlayedRelease           string
	PlayedSelector          string
	PresentedAudioLanguages []string
	Prefer                  string
	Exclude                 []string
	Limit                   int
	Slots                   bool

	ClientDeliveryBudgetKbps int
}

func (s *Service) detailVariantKey(req core.ResolveRequest, limit int, slots bool) ([32]byte, error) {
	ck := detailVariantCacheKey{
		ClientDeliveryBudgetKbps: req.ClientDeliveryBudgetKbps,
		Title: detailVariantTitleKey{
			Key:       req.Title.Key,
			ShowKey:   req.Title.ShowKey,
			Runtime:   req.Title.Runtime,
			Language:  req.Title.Language,
			Countries: req.Title.Countries,
			Search:    s.titleSearchRequest(req.Title),
		},
		Client:                  req.Client,
		PlayedRelease:           req.PlayedRelease,
		PlayedSelector:          req.PlayedSelector,
		PresentedAudioLanguages: req.PresentedAudioLanguages,
		Prefer:                  req.Prefer,
		Exclude:                 req.Exclude,
		Limit:                   limit,
		Slots:                   slots,
	}
	if req.User != nil {
		var allowed []core.LibraryID
		if !req.User.IsOwner && len(req.User.AllowedLibraries) > 0 {
			allowed = slices.Clone(req.User.AllowedLibraries)
			slices.Sort(allowed)
		}
		ck.User = &detailVariantUserKey{
			ID:                req.User.ID,
			Username:          req.User.Username,
			IsOwner:           req.User.IsOwner,
			AllowedLibraries:  allowed,
			AudioLanguages:    req.User.AudioLanguages,
			PreferOriginal:    req.User.PreferOriginal,
			SubtitleLanguages: req.User.SubtitleLanguages,
		}
	}
	// Gob preserves server-only caps, but walks maps in random order.
	// Put the decoder maps in the deterministic JSON portion of the key.
	decoderMaps := []any{ck.Client.VideoProfiles, ck.Client.VideoLevels, ck.Client.VideoMaxHeights}
	ck.Client.VideoProfiles, ck.Client.VideoLevels, ck.Client.VideoMaxHeights = nil, nil, nil
	var keyBuf bytes.Buffer
	if err := gob.NewEncoder(&keyBuf).Encode(ck); err != nil {
		return [32]byte{}, err
	}
	if ck.Title.Search.AnimeEpisode() {
		_, generation := s.cachedAnimeEntries(ck.Title.Search)
		// Bind the menu to the entry decisions used by a current Play request.
		if err := json.NewEncoder(&keyBuf).Encode(generation); err != nil {
			return [32]byte{}, err
		}
	}
	videoOff, remoteCap := s.transcodeSettingsFor(req.Client)
	encoded, err := json.Marshal([]any{keyBuf.Bytes(), decoderMaps, s.qualityCfg(), s.resolverCfg(), videoOff, remoteCap})
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

// Playback can hand its strict ranking to the menu when both read the same
// pool and policy. Admission and the relaxed higher-version pool stay separate.
type versionRanking struct {
	results []core.Release
	ranked  []candidate
	until   time.Time
}

func (s *Service) versionRankingKey(req core.ResolveRequest, search core.SearchRequest, profile core.QualityProfile, pinID string) ([32]byte, bool) {
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	if videoOff || req.Client.Protocol != "vela" || req.Client.Download || !core.IsAutoVersionSelector(req.Prefer) ||
		req.PreferredOnly || pinID != "" || len(req.Exclude)+len(req.ExcludeReleases) != 0 {
		return [32]byte{}, false
	}
	req.Prefer, req.PlayedRelease, req.PlayedSelector, req.PresentedAudioLanguages = "", "", "", nil
	detail, err := s.detailVariantKey(req, 0, true)
	if err != nil {
		return [32]byte{}, false
	}
	// Normalize transient request flags. Search results themselves are
	// checked separately, including their targets and metadata.
	search.Fresh = false
	fields := []any{detail, search, search.EffectiveEpisodeOrder(), profile}
	if search.AnimeEpisode() && search.AnimeNames() != nil {
		fields = append(fields, search.AnimeNames().Generation)
	}
	raw, err := json.Marshal(fields)
	return sha256.Sum256(raw), err == nil
}

func (s *Service) readVersionRanking(key [32]byte, results []core.Release) ([]candidate, bool) {
	s.bgMu.Lock()
	rank, ok := s.versionRankings[key]
	s.bgMu.Unlock()
	if !ok || !s.now().Before(rank.until) || !reflect.DeepEqual(rank.results, results) {
		return nil, false
	}
	return slices.Clone(rank.ranked), true
}

func (s *Service) storeVersionRanking(key [32]byte, results []core.Release, ranked []candidate) {
	now := s.now()
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgClosed {
		return
	}
	if s.versionRankings == nil {
		s.versionRankings = make(map[[32]byte]versionRanking)
	}
	for k, rank := range s.versionRankings {
		if !now.Before(rank.until) {
			delete(s.versionRankings, k)
		}
	}
	if len(s.versionRankings) < 16 {
		s.versionRankings[key] = versionRanking{slices.Clone(results), slices.Clone(ranked), now.Add(15 * time.Second)}
	}
}

func (s *Service) detailVariantTTL(versions []core.ReleaseVariant) time.Duration {
	hasConcrete := false
	for _, v := range versions {
		if v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix) {
			hasConcrete = true
			break
		}
	}
	if !hasConcrete {
		return 15 * time.Second
	}
	ttl := 5 * time.Minute
	if sttl := s.searchTTL(); sttl > 0 && sttl < ttl {
		ttl = sttl
	}
	if ttl < 15*time.Second {
		ttl = 15 * time.Second
	}
	return ttl
}

// retainDetailAuto keeps the already shown source while search returns
// tentative replacements. A new ranked winner can take over once its
// release is known playable and its streams have been probed.
func (s *Service) retainDetailAuto(req core.ResolveRequest, previous, next []core.ReleaseVariant) []core.ReleaseVariant {
	if len(previous) == 0 || !previous[0].Auto {
		return next
	}
	prior := previous[0]
	if prior.Release.ID == "" || core.IsAutoVersionSelector(prior.Release.ID) ||
		s.VersionSourceUnavailable(req.Title.Key, prior.Release) {
		return next
	}
	if len(next) == 0 {
		return cloneDetailVariants(previous)
	}
	auto := next[0]
	if !auto.Auto || auto.Pinned || auto.Remembered {
		return next
	}
	if auto.Release.ID == prior.Release.ID {
		if auto.Info.Estimated && !prior.Info.Estimated && prior.Info.HasPlayableMedia() {
			next[0].Info = core.CloneMediaInfo(prior.Info)
		}
		return next
	}
	if (auto.Availability == core.VersionInstant || auto.Availability == core.VersionCached) &&
		!auto.Info.Estimated && auto.Info.HasPlayableMedia() {
		return next
	}
	prior.Info = core.CloneMediaInfo(prior.Info)
	next[0] = prior
	return next
}

// retainDetailMenu keeps a transiently smaller ranking from taking away
// choices that were already published for this viewer and device.
func (s *Service) retainDetailMenu(req core.ResolveRequest, previous, next []core.ReleaseVariant) []core.ReleaseVariant {
	if len(next) < len(previous) && slices.ContainsFunc(previous, func(v core.ReleaseVariant) bool {
		return v.Release.ID != "" && !strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix)
	}) {
		// Keep the prior menu only while its concrete sources remain eligible.
		available := slices.DeleteFunc(cloneDetailVariants(previous), func(v core.ReleaseVariant) bool {
			return v.Release.ID != v.ID && s.VersionSourceUnavailable(req.Title.Key, v.Release)
		})
		if len(available) > len(next) && available[0].Auto {
			return available
		}
	}
	return s.retainDetailAuto(req, previous, next)
}

func (s *Service) detailSearchExpiry(req core.ResolveRequest) time.Time {
	if entry, ok := s.searchEntry(searchCacheKey(s.titleSearchRequest(req.Title))); ok && entry.completeForVersionSlots() {
		return entry.expires
	}
	return time.Time{}
}

// cacheDetailVariants stabilizes ranked menus from foreground reads too.
func (s *Service) cacheDetailVariants(req core.ResolveRequest, limit int, slots bool, versions []core.ReleaseVariant) []core.ReleaseVariant {
	if s == nil || req.Title == nil {
		return versions
	}
	key, err := s.detailVariantKey(req, limit, slots)
	if err != nil {
		return versions
	}
	return s.cacheDetailVariantsAt(key, req, versions, s.detailSearchExpiry(req))
}

func (s *Service) cacheDetailVariantsAt(key [32]byte, req core.ResolveRequest, versions []core.ReleaseVariant, searchExpires time.Time) []core.ReleaseVariant {
	s.bgMu.Lock()
	entry := s.detailVariants[key]
	var previous []core.ReleaseVariant
	var until time.Time
	if entry != nil {
		previous, until = entry.variants, entry.until // stored variants are immutable
	}
	s.bgMu.Unlock()
	versions = s.retainDetailMenu(req, previous, versions)
	if len(versions) == 0 {
		return versions
	}
	now := s.now()
	ttl := s.detailVariantTTL(versions)
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	// A worker still owns its flight. Publish the synchronous result into
	// its entry so other readers can use it while that flight finishes.
	if current := s.detailVariants[key]; current != nil && (current != entry || current.until != until) {
		if len(current.variants) >= len(versions) {
			return cloneDetailVariants(current.variants)
		}
	}
	if s.bgClosed || s.detailVariants[key] != entry || (entry != nil && entry.until != until) {
		return versions
	}
	if s.detailVariants == nil {
		s.detailVariants = make(map[[32]byte]*detailVariantSnapshot)
	}
	if entry == nil && len(s.detailVariants) >= 128 {
		for k, v := range s.detailVariants {
			if !v.pending && !now.Before(v.until) {
				delete(s.detailVariants, k)
			}
		}
		if len(s.detailVariants) >= 128 {
			return versions
		}
	}
	if entry == nil {
		entry = &detailVariantSnapshot{searchKey: searchCacheKey(s.titleSearchRequest(req.Title))}
		s.detailVariants[key] = entry
	}
	entry.variants = cloneDetailVariants(versions)
	entry.until = now.Add(ttl)
	entry.searchExpires = searchExpires
	return versions
}

// cachedSlotMenu reuses a ranked menu on cheap list reads without running
// ranking or scheduling one worker per listed title.
func (s *Service) cachedSlotMenu(req core.ResolveRequest, limit int) []core.ReleaseVariant {
	if req.Title == nil {
		return nil
	}
	s.bgMu.Lock()
	cached := len(s.detailVariants) != 0
	s.bgMu.Unlock()
	if !cached {
		return nil
	}
	key, err := s.detailVariantKey(req, limit, true)
	if err != nil {
		return nil
	}
	now := s.now()
	searchExpires := s.detailSearchExpiry(req)
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if entry := s.detailVariants[key]; entry != nil && now.Before(entry.until) && entry.searchExpires.Equal(searchExpires) {
		return cloneDetailVariants(entry.variants)
	}
	return nil
}

func (s *Service) detailVariantRead(req core.ResolveRequest, limit int, key [32]byte, searchExpires time.Time) ([]core.ReleaseVariant, bool, error) {
	now := s.now()
	s.bgMu.Lock()
	entry := s.detailVariants[key]
	if entry != nil && now.Before(entry.until) && entry.searchExpires.Equal(searchExpires) {
		result := cloneDetailVariants(entry.variants)
		s.bgMu.Unlock()
		return result, true, nil
	}
	var stale []core.ReleaseVariant
	if entry != nil && len(entry.variants) > 0 {
		stale = cloneDetailVariants(entry.variants)
	}
	if s.bgClosed || (entry != nil && entry.pending) || s.detailVariantWorkers >= 2 {
		s.bgMu.Unlock()
		return stale, false, nil
	}
	// Gob retains runtime-only identity facts (including alternative titles)
	// that JSON intentionally omits. Serialize once to own the request's slices
	// before starting a worker.
	var request bytes.Buffer
	if err := gob.NewEncoder(&request).Encode(req); err != nil {
		s.bgMu.Unlock()
		return stale, false, err
	}
	if s.detailVariants == nil {
		s.detailVariants = make(map[[32]byte]*detailVariantSnapshot)
	}
	if entry == nil && len(s.detailVariants) >= 128 {
		for k, v := range s.detailVariants {
			if !v.pending && !now.Before(v.until) {
				delete(s.detailVariants, k)
			}
		}
		if len(s.detailVariants) >= 128 {
			s.bgMu.Unlock()
			return stale, false, nil
		}
	}
	if entry == nil {
		entry = &detailVariantSnapshot{searchKey: searchCacheKey(s.titleSearchRequest(req.Title)), pending: true}
		s.detailVariants[key] = entry
	} else {
		entry.pending = true
	}
	s.detailVariantWorkers++
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	var owned core.ResolveRequest
	if err := gob.NewDecoder(bytes.NewReader(request.Bytes())).Decode(&owned); err != nil {
		s.bgMu.Lock()
		entry.pending = false
		if len(entry.variants) == 0 && s.detailVariants[key] == entry {
			delete(s.detailVariants, key)
		}
		s.detailVariantWorkers--
		s.bgMu.Unlock()
		s.bgWG.Done()
		return stale, false, err
	}
	go func() {
		defer s.bgWG.Done()
		ctx, cancel := context.WithTimeout(s.bgCtx, 5*time.Second)
		defer cancel()
		versions, err := s.versionSlots(ctx, owned, limit, true)
		s.bgMu.Lock()
		previous, until := entry.variants, entry.until
		s.bgMu.Unlock()
		versions = s.retainDetailMenu(owned, previous, versions)
		ttl := s.detailVariantTTL(versions)
		currentExpiry := s.detailSearchExpiry(owned)
		s.bgMu.Lock()
		entry.pending = false
		s.detailVariantWorkers--
		// The request may have published a fresher result during this flight.
		if err == nil && s.detailVariants[key] == entry && searchExpires.Equal(currentExpiry) && entry.until == until {
			entry.variants = cloneDetailVariants(versions)
			entry.until = s.now().Add(ttl)
			entry.searchExpires = searchExpires
		} else if len(entry.variants) == 0 && s.detailVariants[key] == entry {
			delete(s.detailVariants, key)
		}
		s.bgMu.Unlock()
	}()
	return stale, false, nil
}

func cloneDetailVariants(in []core.ReleaseVariant) []core.ReleaseVariant {
	if in == nil {
		return nil
	}
	out := append([]core.ReleaseVariant(nil), in...)
	for i := range out {
		out[i].Info = core.CloneMediaInfo(in[i].Info)
		// Release records are immutable cache entries; only presentation media
		// facts are modified by callers when overlaying a persisted probe.
	}
	return out
}

// RefreshDetailVariants marks completed detail-variant snapshots stale so the
// next read keeps concrete releases immediately (allowing callers to overlay
// freshly stored probes) while scheduling a background refresh.
func (s *Service) RefreshDetailVariants() {
	if s == nil {
		return
	}
	s.bgMu.Lock()
	clear(s.versionRankings)
	for _, v := range s.detailVariants {
		if !v.pending {
			v.until = time.Time{}
		}
	}
	s.bgMu.Unlock()
}

// InvalidateDetailVariants drops completed cached detail-variant snapshots so
// policy, pin, or viewer-choice updates appear on the next read.
func (s *Service) InvalidateDetailVariants() {
	if s == nil {
		return
	}
	s.bgMu.Lock()
	clear(s.versionRankings)
	for k, v := range s.detailVariants {
		if !v.pending {
			delete(s.detailVariants, k)
		}
	}
	s.bgMu.Unlock()
}

// A search refresh only changes the release pool for its own detail labels.
func (s *Service) invalidateDetailVariantsForSearch(key string) {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	for k, v := range s.detailVariants {
		if v.searchKey == key {
			delete(s.detailVariants, k)
		}
	}
}
