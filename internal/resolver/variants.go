package resolver

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/transcode"
)

var _ core.VariantResolver = (*Service)(nil)

// maxVariants caps the Play Version picker (core.MaxVariants): Auto, up to
// maxAlternativesLimit same-quality alternatives, and up to maxTierVariants
// distinct tiers and cuts.
const (
	maxVariants          = core.MaxVariants
	maxAlternativesLimit = core.MaxSameQualityAlternatives
	maxTierVariants      = 4 // Auto plus three tiers, the picker before alternatives
)

// Variants implements core.VariantResolver. It reads only the cached
// search results — rendering a detail page never spends indexer budget.
// When nothing is cached it returns (nil, nil) and the caller renders the
// single Auto media; the detail page's PreResolve populates the cache, so
// a later load shows versions.
func (s *Service) Variants(ctx context.Context, req core.ResolveRequest, max int) ([]core.ReleaseVariant, error) {
	ctx = catalog.WithEpisodeTitleReads(ctx)
	if core.LocalResponse(ctx) || s.resolverCfg().OneVersionPerResolution {
		// Detail responses expose stable logical choices immediately. Only
		// the background snapshot may attach policy-checked concrete sources;
		// a cold snapshot must never make the client's version menu disappear.
		versions, err := s.VersionSlots(ctx, req, max, true)
		return limitVersions(versions, max), err
	}
	versions, err := s.variants(ctx, req, max)
	if err == nil && len(versions) == 0 && req.StepAside {
		versions, err := s.VersionSlots(core.WithLocalResponse(ctx), req, max, false)
		return limitVersions(versions, max), err
	}
	if err == nil {
		versions = s.cacheDetailVariants(req, max, false, versions)
		if req.ResumePlayback {
			s.presentResumeAuto(ctx, req, versions)
		}
	}
	if err == nil {
		versions = s.withMoreVersions(ctx, req, versions)
		versions = s.presentResolvedAuto(ctx, req, versions)
		versions = limitVersions(labelEditionAuto(versions, positionalMenu(req)), max)
	}
	return versions, err
}

func (s *Service) variants(ctx context.Context, req core.ResolveRequest, max int) ([]core.ReleaseVariant, error) {
	ctx = withAlternateTVDBLookupBudget(ctx)
	if req.Title == nil {
		return nil, fmt.Errorf("resolver: nil title")
	}
	limit := max
	if max <= 0 || max > maxVariants {
		max = maxVariants
	}
	q := s.qualityCfg()
	dec := decideProfile(q, req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = dec.caps
	profile := dec.profile
	sreq := s.cachedSearchRequest(req.Title)
	results, ok := s.peekSearchCache(searchCacheKey(sreq))
	titleVC := s.viewerTitleChoiceForResolve(ctx, req, nil)
	showVC := s.viewerShowChoiceForResolve(req)
	ownerPin, hasOwnerPin := s.PinFor(req.Title.Key)
	if req.Client.Download {
		hasOwnerPin = false
	}
	// An owner pin that applies to this client is kept in the candidate pool,
	// while an active viewer remembered choice takes precedence in Auto.
	pinID := ""
	if hasOwnerPin {
		pinID = ownerPin.Release.ID
		results = withRelease(results, ownerPin.Release)
	}
	if titleVC != nil {
		results = withRelease(results, titleVC.Release)
	}
	if playedRel, hasPlayed := s.playedReleaseForSlots(req); hasPlayed {
		results = withRelease(results, playedRel)
	}
	results = s.menuLocalFiles(ctx, req, results)
	// Auto uses the same preferences and hard rules as normal resolution.
	strict, _, err := s.rankCandidatesLocal(forVersionMenu(ctx), req, sreq, profile, results, nil, pinID, true)
	if err != nil {
		return nil, err
	}
	if len(strict) == 0 {
		return nil, nil
	}
	strict = pinFirst(strict, pinID)
	pool := strict
	// Taller tiers (a 4K copy on a 1080p profile) are listed only when the
	// owner opts in. Owner rules, HDR policy and size limits still apply.
	// Without the opt-in, Resolve also refuses a Play Version pick above
	// that ceiling (resolver.go).
	allowTaller := s.resolverCfg().OfferHigherVersions
	if allowTaller {
		if relaxed, ok := relaxedVariantProfile(profile, req.Client); ok {
			pool, _, err = s.rankCandidatesLocal(forVersionMenu(ctx), req, sreq, relaxed, results, nil, pinID, false)
			if err != nil {
				return nil, err
			}
		}
	}
	langVersions := s.languageVersionLanguages(profile, req.User)
	strict = s.menuAudioCandidates(ctx, clearIdentityVariants(strict), langVersions, req.Title)
	pool = s.menuAudioCandidates(ctx, clearIdentityVariants(pool), langVersions, req.Title)
	stereo, pool := splitStereoCandidates(pool)
	autoStrict := s.autoVersionCandidates(req.Client, profile, strict)
	_, strict = splitStereoCandidates(strict)
	wanted := wantedAudio(profile, req.User, s.catalogLanguage())
	if len(strict) == 0 && len(autoStrict) == 0 {
		if len(stereo) == 0 {
			return nil, nil
		}
		slot := versionSlot{Kind: "auto"}
		placeholder := core.Release{ID: slot.id(), Name: slotLabel(slot)}
		auto := core.ReleaseVariant{ID: placeholder.ID, Label: placeholder.Name, Auto: true, Release: placeholder, Availability: core.VersionUnavailable}
		return s.appendStereoVersions(ctx, req, []core.ReleaseVariant{auto}, stereo, wanted, ok), nil
	}
	effectiveThreeD := releaseparse.EffectiveThreeDMode(profile.ThreeDMode, req.Client)
	var autoRel core.Release
	if len(autoStrict) > 0 {
		autoRel = autoStrict[0].rel
	} else if len(strict) > 0 && effectiveThreeD != core.ThreeDRequire {
		autoRel = strict[0].rel
	}
	autoRemembered := false
	if titleVC != nil || showVC != nil {
		if picked, remembered := s.slotAutoWithSource(ctx, req, autoStrict, titleVC, showVC); remembered && picked.ID != "" {
			autoRel, autoRemembered = picked, true
		}
	}

	var vs []core.ReleaseVariant
	pickLangs := map[string]string{}
	rcfg := s.resolverCfg()
	_, perSource := rcfg.SourceVersionPlan()
	configured := perSource || rcfg.AlternativesPerResolution
	if configured {
		vs = s.slotPlanVariants(ctx, req, profile, max, langVersions, pool, autoRel, titleVC, wanted, pickLangs)
	} else {
		vs = pickVariants(req.Title, req.Client, profile, autoRel, pool, strict, s.sameQualityAlternatives(), max, allowTaller, wanted)
	}
	// A historical play must not put a now-rejected namesake back into Auto,
	// and an explicit non-Auto version pick stays on its own entry rather than
	// relabelling Auto.
	played := req.PlayedRelease
	if autoRemembered || req.Client.Protocol == "vela" && deviceHDRSourcePreference(req.Client, profile) || !core.IsAutoVersionSelector(req.PlayedSelector) {
		played = ""
	}
	if hasOwnerPin && len(vs) > 0 && vs[0].Release.ID == ownerPin.Release.ID {
		played = "" // an eligible preference won Auto; a past play does not relabel it
	}
	var lead candidate
	if len(autoStrict) > 0 {
		lead = autoStrict[0]
	}
	if effectiveThreeD != core.ThreeDOff && !slotCandidate(autoStrict, nil, played) {
		played = ""
	}
	if played != "" && lead.preferredStereo && !slices.ContainsFunc(autoStrict, func(c candidate) bool {
		return c.rel.ID == played && !weakerPlaybackPreference(c, lead)
	}) {
		played = ""
	}
	if played != "" && lead.trackPreference > 0 && !slices.ContainsFunc(pool, func(c candidate) bool {
		return c.rel.ID == played && !weakerPlaybackPreference(c, lead)
	}) {
		played = ""
	}
	if played != "" && lead.hybridDV && slices.ContainsFunc(pool, func(c candidate) bool {
		return c.rel.ID == played && hybridRangeDecides(lead, c)
	}) {
		played = ""
	}
	if played != "" {
		r, found := s.LookupRelease(played)
		for _, result := range results {
			if result.ID == played {
				r, found = result, true
				break
			}
		}
		if found {
			identity := s.localEpisodeIdentity(ctx, req.Title, sreq, results)
			info, _ := s.probedMediaIn(ctx, r)
			layout := releaseparse.StereoLayout(r, "", info)
			if (releaseparse.IsStereo(layout) && !releaseparse.AutoStereo(layout, profile.ThreeDMode, req.Client)) || identity.reject(r, req.Title, s.withBroadcastEpisodes(ctx, sreq, []core.Release{r})) != "" || (identity.ambiguous(r, req.Title, sreq) && (len(strict) == 0 || !strict[0].identityWeak)) {
				played = ""
			}
		}
	}
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	if !videoOff || slotCandidate(autoStrict, nil, played) {
		labelPlayedAuto(req.Title, vs, played, results, s.LookupRelease, wanted)
	}
	// Every client version picker gets the same honest preference shortfall.
	if !configured {
		vs = s.insertLanguageVersions(ctx, req, vs, pool, langVersions, profile, allowTaller, wanted, max, pickLangs)
	}
	for i := range vs {
		if info, ok := s.probedMediaIn(ctx, vs[i].Release); ok {
			if lang, isPick := pickLangs[vs[i].Release.ID]; isPick {
				info = releasepolicy.MarkDefaultAudioLanguage(info, lang)
			}
			vs[i].Info = info
		}
		vs[i].Remembered = i == 0 && autoRemembered
		// A preferred pin is marked only as the eligible Auto winner.
		vs[i].Pinned = hasOwnerPin && vs[i].Release.ID == ownerPin.Release.ID && (!ownerPin.Fallback || (i == 0 && vs[i].Auto))
		vs[i].Availability, vs[i].AvailabilityNote = s.classifyVariantAvailability(ctx, req.Title.Key, vs[i].Release, false, ok)
		for _, c := range pool {
			if c.rel.ID != vs[i].Release.ID {
				continue
			}
			if c.belowScore {
				vs[i].Label += fmt.Sprintf(" — below profile minimum (score %d of %d)", c.counted, *profile.MinCustomFormatScore)
			} else if c.fallback {
				vs[i].Label += " — below preferred quality"
			}
			break
		}
	}
	vs = s.includeVideoCopyVersion(ctx, req, pool, vs, wanted, max)
	vs = s.withEditionVersions(ctx, req, vs, strict, pool, profile, wanted, ok, limit)
	return s.appendStereoVersions(ctx, req, vs, stereo, wanted, ok), nil
}

// acceptableVariantAudio keeps unwanted single-language dubs as a last resort,
// matching ranking's accepted-audio rules without spending any indexer budget.
func acceptableVariantAudio(ranked []candidate) []candidate {
	for _, c := range ranked {
		if c.langOK {
			out := make([]candidate, 0, len(ranked))
			for _, candidate := range ranked {
				if candidate.langOK || candidate.localFirst {
					out = append(out, candidate)
				}
			}
			return out
		}
	}
	return ranked
}

// labelPlayedAuto aligns Auto with the release this viewer actually played
// when Auto resolved past its first candidate (including onto a same-quality
// alternative row in Auto's own tier) or an earlier Auto pick ranks
// differently now. Explicit versions in another quality tier or cut keep
// Auto's own label and attributes.
func labelPlayedAuto(t *core.Title, vs []core.ReleaseVariant, played string, results []core.Release, lookup func(string) (core.Release, bool), wanted []string) {
	if played == "" || len(vs) == 0 || !vs[0].Auto || vs[0].Release.ID == played {
		return
	}
	for _, v := range vs[1:] {
		if v.Release.ID == played {
			if variantKey(v.Release.Info) != variantKey(vs[0].Release.Info) {
				return // an explicit tier or cut version the client marks as played
			}
			vs[0] = core.ReleaseVariant{
				ID:      v.Release.ID,
				Label:   autoLabel(v.Release),
				Edition: v.Release.Info.Edition,
				Auto:    true,
				Release: v.Release,
				Info:    v.Info,
			}
			return
		}
	}
	apply := func(r core.Release) {
		info := estimateVariantInfo(t, sizedForEpisode(r), wanted)
		for _, v := range vs[1:] {
			if strings.EqualFold(strings.TrimSpace(v.Release.Name), strings.TrimSpace(r.Name)) && v.Release.Name != "" {
				info = v.Info
				break
			}
		}
		vs[0] = core.ReleaseVariant{
			ID:      r.ID,
			Label:   autoLabel(r),
			Edition: r.Info.Edition,
			Auto:    true,
			Release: r,
			Info:    info,
		}
	}
	for _, r := range results {
		if r.ID == played {
			apply(r)
			return
		}
	}
	if lookup != nil {
		if r, ok := lookup(played); ok {
			apply(r)
		}
	}
}

// relaxedVariantProfile opens taller tiers for explicit Play Version picks
// when the owner opted in. Owner rules and offline admission keep their limits.
func relaxedVariantProfile(profile core.QualityProfile, caps core.ClientCaps) (core.QualityProfile, bool) {
	if caps.Download {
		return profile, false
	}
	ceiling := caps.QualityRuleMaxHeight
	if ceiling <= 0 {
		ceiling = 2160
	}
	if profile.MaxHeight <= 0 || profile.MaxHeight >= ceiling {
		return profile, false
	}
	p := profile
	p.MaxHeight = ceiling
	return p, true
}

// sameQualityAlternatives is the owner's setting, clamped to the supported range.
func (s *Service) sameQualityAlternatives() int {
	n := s.resolverCfg().SameQualityAlternatives
	if n < 0 {
		return 0
	}
	if n > maxAlternativesLimit {
		return maxAlternativesLimit
	}
	return n
}

func (s *Service) peekSearchCache(key string) ([]core.Release, bool) {
	return s.peekSmallSearchCache(key, 0)
}

func (s *Service) peekSmallSearchCache(key string, maxResults int) ([]core.Release, bool) {
	entry, ok := s.searchEntry(key)
	if !ok || (maxResults > 0 && len(entry.results) > maxResults) {
		return nil, false
	}
	return slices.Clone(entry.results), true
}

func (s *Service) searchEntry(key string) (searchCacheEntry, bool) {
	s.mu.RLock()
	e, ok := s.searchCache[key]
	s.mu.RUnlock()
	if !ok || e.forgotten || !s.now().Before(e.expires) {
		return searchCacheEntry{}, false
	}
	return e, true
}

// peekSearchCacheFor is peekSearchCache for an entry that answers req.
func (s *Service) peekSearchCacheFor(req core.SearchRequest) ([]core.Release, bool) {
	entry, ok := s.searchEntryFor(req)
	if !ok {
		return nil, false
	}
	return slices.Clone(entry.results), true
}

func (s *Service) searchEntryFor(req core.SearchRequest) (searchCacheEntry, bool) {
	e, ok := s.searchEntry(searchCacheKey(req))
	if !ok || !e.serves(req) {
		return searchCacheEntry{}, false
	}
	return e, true
}

// qualityTier buckets a release for deduplication: height plus HDR kind.
func qualityTier(info core.ReleaseInfo) string {
	kind := "sdr"
	switch {
	case info.DolbyVision:
		kind = "dv"
	case info.HDR10:
		kind = "hdr"
	}
	return strconv.Itoa(info.ResolutionTier()) + "-" + kind
}

func variantKey(info core.ReleaseInfo) string {
	key := info.Edition + "|" + qualityTier(info)
	if releaseparse.IsStereo(info.Stereo3D) {
		key += "|" + info.Stereo3D
	}
	return key
}

// pickVariants assembles up to max distinct versions: Auto first, then up to
// the configured number of other releases of Auto's own cut, resolution and HDR type,
// then a 4K HDR/DV tier, a high-compatibility 1080p tier, one entry per
// distinct cut, and any remaining distinct tiers. Tiers are best-scored
// first within each slot and deduplicated by (edition, quality tier); the
// alternatives come from the strict profile pool, in rank order.
func pickVariants(t *core.Title, caps core.ClientCaps, profile core.QualityProfile, auto core.Release, pool, strict []candidate, alternatives, max int, allowTaller bool, wanted []string) []core.ReleaseVariant {
	usedRel := map[string]bool{}
	usedKey := map[string]bool{}
	var out []core.ReleaseVariant
	tierMax := max
	if tierMax > maxTierVariants {
		tierMax = maxTierVariants
	}
	variant := func(rel core.Release, label string, isAuto bool) core.ReleaseVariant {
		return core.ReleaseVariant{
			ID:      rel.ID,
			Label:   label,
			Edition: rel.Info.Edition,
			Auto:    isAuto,
			Release: rel,
			Info:    estimateVariantInfo(t, sizedForEpisode(rel), wanted),
		}
	}
	add := func(rel core.Release, kind string, isAuto bool) bool {
		if !isAuto && releaseAboveProfile(rel, t, profile, allowTaller) {
			return false
		}
		if len(out) >= tierMax || usedRel[rel.ID] || usedKey[variantKey(rel.Info)] {
			return false
		}
		usedRel[rel.ID] = true
		usedKey[variantKey(rel.Info)] = true
		out = append(out, variant(rel, variantLabel(rel, kind), isAuto))
		return true
	}
	if auto.ID != "" {
		add(auto, "auto", true)
	} else {
		slot := versionSlot{Kind: "auto"}
		out = append(out, core.ReleaseVariant{ID: slot.id(), Label: slotLabel(slot), Auto: true, Availability: core.VersionUnavailable})
	}

	// 4K HDR / Dolby Vision, only when this client can direct-play it.
	if canOffer4KHDR(caps, profile) {
		for _, c := range pool {
			if c.rel.Info.ResolutionTier() >= 2160 && (c.rel.Info.HDR10 || c.rel.Info.DolbyVision) && add(c.rel, "4k", false) {
				break
			}
		}
	}
	// High-compatibility tier (most-compatible codec/audio, SDR).
	if rel, ok := bestCompat(pool, caps, usedRel); ok {
		add(rel, "compat", false)
	}
	// One entry per distinct cut, best first.
	seenEdition := map[string]bool{auto.Info.Edition: true}
	for _, c := range pool {
		ed := c.rel.Info.Edition
		if ed == "" || seenEdition[ed] || usedRel[c.rel.ID] {
			continue
		}
		seenEdition[ed] = true
		add(c.rel, "edition", false)
	}
	// Preferred distinct tiers fill open slots first. Newly eligible soft
	// tiers use only space left after Auto's same-quality alternatives.
	for _, c := range pool {
		if !c.belowScore && !c.fallback {
			add(c.rel, "tier", false)
		}
	}

	// Same-quality alternatives sit right after Auto, so plain Play and the
	// first menu entry stay on Auto. They share Auto's variantKey, so none
	// of them can be a tier above.
	alts := pickAlternatives(auto, strict, alternatives, max-len(out))
	if len(alts) > 0 {
		kept := alts[:0]
		for _, rel := range alts {
			if releaseAboveProfile(rel, t, profile, false) {
				continue
			}
			kept = append(kept, rel)
		}
		alts = kept
	}
	tierMax = min(tierMax, max-len(alts))
	for _, c := range pool {
		add(c.rel, "tier", false)
	}
	if len(alts) == 0 {
		return out
	}
	withAlts := make([]core.ReleaseVariant, 0, len(out)+len(alts))
	withAlts = append(withAlts, out[:1]...)
	for _, rel := range alts {
		withAlts = append(withAlts, variant(rel, variantLabel(rel, "alt"), false))
	}
	return append(withAlts, out[1:]...)
}

// pickAlternatives returns up to limit releases from the ranked pool
// that share Auto's cut, resolution and HDR type, skipping Auto itself and
// any release whose name and size repeat one already chosen (the same file
// on another indexer or source).
func pickAlternatives(auto core.Release, ranked []candidate, limit, room int) []core.Release {
	if room < limit {
		limit = room
	}
	if limit <= 0 {
		return nil
	}
	key := variantKey(auto.Info)
	var out []core.Release
	for _, c := range ranked {
		if len(out) >= limit {
			break
		}
		if variantKey(c.rel.Info) != key || sameReleaseFile(c.rel, auto) || containsReleaseFile(out, c.rel) {
			continue
		}
		out = append(out, c.rel)
	}
	return out
}

// sameReleaseFile identifies the same listed file or a corroborated repost.
func sameReleaseFile(a, b core.Release) bool {
	if a.ID != "" && a.ID == b.ID {
		return true
	}
	if a.Size <= 0 || a.Size != b.Size || !core.SameReleaseCut(a.Info, b.Info) ||
		variantKey(a.Info) != variantKey(b.Info) || sourceClass(a.Info.Source) != sourceClass(b.Info.Source) {
		return false
	}
	name := strings.TrimSpace(a.Name)
	return name != "" && strings.EqualFold(name, strings.TrimSpace(b.Name))
}

func containsReleaseFile(releases []core.Release, rel core.Release) bool {
	return slices.ContainsFunc(releases, func(other core.Release) bool {
		return sameReleaseFile(other, rel)
	})
}

// releaseAboveProfile reports a release Play Version must not list.
// Height is waived only when the owner opted in. HDR policy and the
// size ceiling always stand, including for that opt-in. Auto is never
// passed here.
func releaseAboveProfile(rel core.Release, t *core.Title, profile core.QualityProfile, allowTaller bool) bool {
	info := rel.Info
	if !allowTaller && profile.MaxHeight > 0 && info.Height > profile.MaxHeight {
		return true
	}
	if releaseRangeRejection(info, profile.AllowHDR, profile.AllowDolbyVision) != "" {
		return true
	}
	size := sizedForEpisode(rel).Size
	if size > 0 && t != nil && t.Runtime > 0 {
		mbPerMin := float64(size) / (1 << 20) / t.Runtime.Minutes()
		_, cfgMax := profile.SizeBoundsFor(t)
		if maxMBPerMin := effectiveMaxSizeMBPerMin(cfgMax, info); maxMBPerMin > 0 && mbPerMin > maxMBPerMin {
			return true
		}
	}
	return false
}

func canOffer4KHDR(caps core.ClientCaps, profile core.QualityProfile) bool {
	if caps.MaxHeight > 0 && caps.MaxHeight < 2160 {
		return false
	}
	return profile.AllowHDR && caps.HDR10 || profile.AllowDolbyVision && caps.DolbyVision
}

// bestCompat picks the most compatible release at (or below) the client's
// comfort height. Within SDR, prefer video the device can copy, then audio
// it can copy, then widely playable formats.
func bestCompat(pool []candidate, caps core.ClientCaps, used map[string]bool) (core.Release, bool) {
	caps = caps.SourceCompatibilityCaps()
	target := 1080
	if caps.MaxHeight > 0 && caps.MaxHeight < target {
		target = caps.MaxHeight
	}
	var best core.Release
	var bestVideo, bestAudio, bestScore int
	found := false
	for _, c := range pool {
		rel := c.rel
		tier := rel.Info.ResolutionTier()
		if used[rel.ID] || tier > target || tier < 720 {
			continue
		}
		if rel.Info.HDR10 || rel.Info.DolbyVision {
			continue
		}
		video := 2
		switch {
		case c.videoPenalty > 0 || (!c.videoProbed && releaseNeedsVideoTranscode(rel, nil, caps, 0)):
			video = 0
		case !c.videoProbed && rel.Info.VideoCodec == "" && len(caps.VideoCodecs) > 0:
			video = 1
		}
		audio := c.audio
		if codec := rel.Info.AudioCodec; audio == audioUnknown && codec != "" {
			switch {
			case transcode.AudioNeedsConversion(core.StreamInfo{Codec: codec}, caps):
				audio = audioConverts
			case caps.SupportsAudio(codec):
				audio = audioCopies
			}
		}
		audioScore := 0
		switch audio {
		case audioCopies:
			audioScore = 1
		case audioConverts:
			audioScore = -1
		}
		sc := 0 // ties keep the pool's rank order
		if tier == target {
			sc += 100
		} else if tier == 720 {
			sc += 60
		}
		switch rel.Info.VideoCodec {
		case "h264":
			sc += 50
		case "":
			sc += 5
		default:
			sc += 20
		}
		switch rel.Info.AudioCodec {
		case "aac", "ac3", "eac3":
			sc += 30
		case "truehd", "dtshd", "dts", "flac":
			sc -= 20
		}
		switch rel.Info.Source {
		case core.SourceWEBDL:
			sc += 20
		case core.SourceWEBRip:
			sc += 10
		case core.SourceBluRay:
			sc += 5
		}
		if !found || cmp.Or(cmp.Compare(video, bestVideo), cmp.Compare(audioScore, bestAudio), cmp.Compare(sc, bestScore)) > 0 {
			best, bestVideo, bestAudio, bestScore, found = rel, video, audioScore, sc, true
		}
	}
	return best, found
}

// variantLabel describes the edition and playback facts for a viewer.
func variantLabel(rel core.Release, kind string) string {
	quality := releaseparse.VersionQualityLabel(rel, core.MediaInfo{})
	edition := releaseparse.VersionEditionLabel(rel.Info.Edition)
	languages := ""
	if codes := releaseparse.LanguageCodesLabel(rel.Info.Languages); codes != "" {
		languages = " · " + codes
	}
	switch kind {
	case "auto":
		return autoLabel(rel)
	case "compat":
		return quality + " (High Compatibility)" + languages
	case "edition":
		if edition != "" {
			return edition + " — " + quality + languages
		}
	case "alt":
		return releaseparse.VersionLabel(rel, rel.Size)
	}
	if edition != "" {
		return quality + " · " + edition + languages
	}
	return quality + languages
}

func autoLabel(rel core.Release) string {
	return "Auto · " + releaseparse.VersionLabel(rel, 0)
}

// EstimateReleaseMedia returns the resolver's playback estimate for a ranked release.
func (s *Service) EstimateReleaseMedia(t *core.Title, rel core.Release, wanted []string) core.MediaInfo {
	info := &rel.Info
	if rel.Name != "" && !strings.HasPrefix(rel.ID, core.VersionSelectorPrefix) &&
		(info.Height == 0 || info.VideoCodec == "" || info.AudioCodec == "" ||
			info.Channels == "" || info.Container == "" || len(info.Languages) == 0) {
		// Older cached release records may have only part of the parsed name.
		parsed := releaseparse.Parse(rel.Name)
		info.Height = cmp.Or(info.Height, parsed.Height)
		info.VideoCodec = cmp.Or(info.VideoCodec, parsed.VideoCodec)
		info.AudioCodec = cmp.Or(info.AudioCodec, parsed.AudioCodec)
		info.Channels = cmp.Or(info.Channels, parsed.Channels)
		info.Container = cmp.Or(info.Container, parsed.Container)
		info.Dubbed = info.Dubbed || parsed.Dubbed
		if len(info.Languages) == 0 {
			info.Languages = parsed.Languages
		}
	}
	return estimateVariantInfo(t, sizedForEpisode(rel), wanted)
}

// estimateVariantInfo derives the expected MediaInfo from a parsed release
// name: resolution, codecs, HDR/DV, channels, and a bitrate from the
// release size over the title runtime (typical bitrates when unknown).
func estimateVariantInfo(t *core.Title, rel core.Release, wanted []string) core.MediaInfo {
	info := rel.Info
	if len(info.Languages) == 0 && !strings.HasPrefix(rel.ID, core.VersionSelectorPrefix) {
		parsed := releaseparse.Parse(rel.Name)
		info.Languages = parsed.Languages
		info.Dubbed = info.Dubbed || parsed.Dubbed
	}
	// Bitrate guesses need a height. The picture shown on a detail page must
	// not: an unparsed name is not 1080p, and inventing E-AC-3 5.1 is how a
	// detail promised 1080p EAC3 for a file that played as SD.
	claimedH := info.Height
	height := claimedH
	if height <= 0 {
		height = 1080
	}
	codec := info.VideoCodec
	if codec == "" && claimedH >= 2160 {
		codec = "hevc"
	} else if codec == "" && claimedH > 0 {
		codec = "h264"
	}
	video := core.StreamInfo{
		Index: 0, Type: "video", Codec: codec,
		Width: variantWidth(claimedH), Height: claimedH,
		FrameRate: 23.976, BitDepth: 8, Default: true,
	}
	if codec == "h264" {
		video.Profile = "high"
	} else {
		video.Profile = "main"
	}
	if info.HDR10 || info.DolbyVision {
		video.BitDepth = 10
		video.ColorTransfer = "smpte2084"
		if codec == "hevc" {
			video.Profile = "main 10"
		}
	}
	if info.DolbyVision {
		video.DolbyVision = true
		// Unprobed Dolby Vision variants still need a realistic DOVIProfile so
		// Plex MDE clients with DOVIProfile limitations evaluate estimated
		// siblings on the same footing as probed variants instead of mistaking
		// an omitted DOVIProfile for plain HDR10.
		switch {
		case info.Source == core.SourceRemux || info.Source == core.SourceBluRay:
			video.DolbyVisionProfile = 7
			if info.HDR10 {
				video.DolbyVisionCompatibilityID = 6
			}
		case !info.HDR10:
			video.DolbyVisionProfile = 5
		default:
			video.DolbyVisionProfile = 8
			video.DolbyVisionCompatibilityID = 1
		}
	}

	audioCodec := info.AudioCodec
	channels := channelInfo{}
	if info.Channels != "" {
		channels = channelsFromString(info.Channels)
	}
	original := ""
	if t != nil {
		original = t.Language
	}
	var audioStreams []core.StreamInfo
	if audioCodec != "" || len(info.Languages) > 0 || rel.SourceLanguage != "" || info.Dubbed {
		audioStreams = estimateAudioStreams(info, original, rel.SourceLanguage, wanted)
		for i := range audioStreams {
			if channels.count > 0 {
				audioStreams[i].Channels = channels.count
				audioStreams[i].ChannelLayout = channels.layout
			}
			if audioCodec != "" {
				audioStreams[i].Codec = audioCodec
				audioStreams[i].SampleRate = 48000
				audioStreams[i].BitrateKbps = audioKbpsGuess(audioCodec, channels.count)
			}
		}
	}

	var dur time.Duration
	if t != nil {
		dur = t.Runtime
	}
	bitrate := 0
	switch {
	case rel.Size > 0 && dur > 0:
		bitrate = max(1, int(float64(rel.Size)*8/dur.Seconds()/1000))
	case rel.Size > 0:
		bitrate = typicalVariantKbps(height, codec)
	default:
		bitrate = typicalVariantKbps(height, codec)
	}
	size := rel.Size
	if size <= 0 && dur > 0 && bitrate > 0 {
		size = int64(float64(bitrate) * 1000 / 8 * dur.Seconds())
	}
	audioRate := audioKbpsGuess(audioCodec, channels.count)
	if len(audioStreams) > 0 {
		audioRate = audioStreams[0].BitrateKbps
	}
	if bitrate > audioRate {
		video.BitrateKbps = bitrate - audioRate
	}

	container := info.Container
	if container == "" {
		container = "mkv"
	}
	var streams []core.StreamInfo
	if claimedH > 0 || codec != "" {
		streams = append(streams, video)
	}
	streams = append(streams, audioStreams...)
	fileSize := int64(0)
	if len(rel.TorrentFiles) == 1 && !rel.TorrentFiles[0].SizeApproximate {
		fileSize = rel.TorrentFiles[0].Size
	} else if rel.Target != nil && rel.Target.FileIndex != nil && rel.Target.Member == "" && rel.Target.MemberIndex == nil {
		for _, file := range rel.TorrentFiles {
			if file.Index == *rel.Target.FileIndex && !file.SizeApproximate {
				fileSize = file.Size
				break
			}
		}
	} else if rel.Protocol == core.ProtocolTorrent && rel.KnownFileCount() == 1 && len(rel.TorrentFiles) == 0 {
		fileSize = rel.Size
	}

	return core.MediaInfo{
		Container:           container,
		Duration:            dur,
		Size:                size,
		FileSize:            fileSize,
		BitrateKbps:         bitrate,
		SyntheticBitrate:    true,
		SyntheticVideoCodec: info.VideoCodec == "" || strings.HasPrefix(rel.ID, core.VersionSelectorPrefix),
		Streams:             streams,
		Estimated:           true,
	}
}

// refreshCachedAudio fills legacy unknown estimates from current release
// evidence. Cached probe facts can still supersede these estimates.
func refreshCachedAudio(title *core.Title, versions []core.ReleaseVariant) {
	isUnknownAudio := func(st core.StreamInfo) bool {
		return st.Type == "audio" && (st.Language == "" || strings.EqualFold(st.Language, "und"))
	}
	for i := range versions {
		v := &versions[i]
		first := slices.IndexFunc(v.Info.Streams, isUnknownAudio)
		if !v.Info.Estimated || v.Release.ID == "" || strings.HasPrefix(v.Release.ID, core.VersionSelectorPrefix) || first < 0 {
			continue
		}
		info := v.Release.Info
		parsed := releaseparse.Parse(v.Release.Name)
		info.Languages = append(slices.Clone(info.Languages), parsed.Languages...)
		info.Dubbed = info.Dubbed || parsed.Dubbed
		langs := estimateAudioLanguages(info, titleOriginalLanguage(title), v.Release.SourceLanguage)
		if len(langs) == 0 {
			continue
		}
		streams := slices.Clone(v.Info.Streams)
		maxIndex := 0
		for _, st := range streams {
			maxIndex = max(maxIndex, st.Index)
		}
		for _, lang := range langs {
			if lang == "" || slices.ContainsFunc(streams, func(st core.StreamInfo) bool {
				return st.Type == "audio" && releaseparse.LanguageMatch(st.Language, lang) != releaseparse.LanguageNoMatch
			}) {
				continue
			}
			if pos := slices.IndexFunc(streams, isUnknownAudio); pos >= 0 {
				streams[pos].Language = lang
			} else {
				maxIndex++
				st := v.Info.Streams[first]
				st.Index, st.Language, st.Default = maxIndex, lang, false
				streams = append(streams, st)
			}
		}
		v.Info.Streams = streams
		if lang := core.VersionSlotLanguage(v.ID); lang != "" {
			v.Info = releasepolicy.MarkDefaultAudioLanguage(v.Info, lang)
		}
	}
}

// estimateAudioStreams builds the audio streams an unprobed release will
// expose on a detail page: one per declared language, with the title's
// original language included when the release is DUAL or MULTI. A DUAL or
// MULTI tag says there is more than one track without naming the dub, so
// that track is listed unlabelled — unless the indexer the release came
// from declares a source language (sourceLang), in which case that
// language fills the slot rather than being guessed from the viewer. Ether
// never claims a language the release name does not state. Probing at play
// replaces the estimate. The stream the viewer would actually hear (their
// wanted language when the name states it, otherwise the original) is
// flagged Default. One unlabelled stream is kept when nothing is known.
func estimateAudioStreams(info core.ReleaseInfo, original, sourceLang string, wanted []string) []core.StreamInfo {
	langs := estimateAudioLanguages(info, original, sourceLang)
	if len(langs) == 0 {
		// Nothing is known about the language; keep one unlabelled stream so
		// the detail page still shows the audio codec, as before.
		return []core.StreamInfo{{Index: 1, Type: "audio", Default: true}}
	}
	def := 0
	if pick := estimatedDefaultAudio(langs, wanted, original); pick >= 0 {
		def = pick
	}
	out := make([]core.StreamInfo, 0, len(langs))
	for i, lang := range langs {
		out = append(out, core.StreamInfo{
			Index: i + 1, Type: "audio", Language: lang, Default: i == def,
		})
	}
	return out
}

// estimateAudioLanguages lists the audio languages a release declares, in
// display order: concrete declared languages first, then the original when
// the release is DUAL or MULTI, plus a dub entry when such a release names
// none. That dub is the indexer's source language (sourceLang) when it is
// set and differs from the title's original language, otherwise unlabelled:
// a bare DUAL from a pt-BR tracker, on an English film, shows the dub as
// pt-BR rather than guessed from the viewer. An untagged release uses the
// declared source language when available, then the catalogue original.
// A dub with no declared audio language stays unlabelled.
func estimateAudioLanguages(info core.ReleaseInfo, original, sourceLang string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(v string) bool {
		name := releaseparse.LanguageName(v)
		if name == "" || name == releaseparse.LanguageMulti || name == releaseparse.LanguageDual {
			return false
		}
		// Display value: the canonical BCP 47 tag ("pt-BR", "en"), which
		// frontends render, falling back to the parser's name when the tag
		// is unknown to the tag vocabulary.
		code := langtag.CanonicalBCP47(name)
		if code == "" {
			code = name
		}
		key := strings.ToLower(name)
		if seen[key] {
			return false
		}
		seen[key] = true
		out = append(out, code)
		return true
	}
	wide := false
	hasNonOriginal := false
	for _, l := range info.Languages {
		if l == releaseparse.LanguageMulti || l == releaseparse.LanguageDual {
			wide = true
			continue
		}
		if add(l) {
			if original == "" || releaseparse.LanguageMatch(l, original) == releaseparse.LanguageNoMatch {
				hasNonOriginal = true
			}
		}
	}
	if wide {
		add(original)
		if !hasNonOriginal {
			// DUAL/MULTI with no named dub beyond the title's original language:
			// the source language is the evidence we have for the other track,
			// but only when it says something new — a source matching the
			// original adds nothing, and an unset source stays unlabelled rather
			// than collapsing a multi-track release to only the original language.
			src := langtag.CanonicalBCP47(sourceLang)
			if src == "" {
				src = strings.TrimSpace(sourceLang)
			}
			if src != "" && releaseparse.LanguageMatch(src, original) == releaseparse.LanguageNoMatch {
				add(src)
			} else {
				out = append(out, "")
			}
		}
	}
	if len(out) == 0 && !info.Dubbed && !add(sourceLang) {
		add(original)
	}
	return out
}

// estimatedDefaultAudio is the position in langs that playback would pick:
// the first wanted language that matches a stream, otherwise the original
// language, otherwise the first. An exact region beats a regional fallback
// for the same preference. Returns -1 when langs is empty.
func estimatedDefaultAudio(langs, wanted []string, original string) int {
	pick := func(want string) int {
		fallback := -1
		for i, l := range langs {
			switch releaseparse.LanguageMatch(l, want) {
			case releaseparse.LanguageExactMatch:
				return i
			case releaseparse.LanguageBaseMatch:
				if fallback < 0 {
					fallback = i
				}
			}
		}
		return fallback
	}
	for _, w := range wanted {
		if i := pick(w); i >= 0 {
			return i
		}
	}
	if i := pick(original); i >= 0 {
		return i
	}
	if len(langs) > 0 {
		return 0
	}
	return -1
}

func variantWidth(h int) int {
	switch h {
	case 2160:
		return 3840
	case 1080:
		return 1920
	case 720:
		return 1280
	case 576:
		return 1024
	case 480:
		return 854
	default:
		return h * 16 / 9
	}
}

type channelInfo struct {
	count  int
	layout string
}

// channelsFromString parses "5.1"-style channel strings (a+b channels).
func channelsFromString(s string) channelInfo {
	switch s {
	case "7.1":
		return channelInfo{8, "7.1"}
	case "6.1":
		return channelInfo{7, "6.1"}
	case "5.1":
		return channelInfo{6, "5.1(side)"}
	case "2.1":
		return channelInfo{3, "2.1"}
	case "2.0", "1.0":
		return channelInfo{2, "stereo"}
	}
	if a, b, ok := strings.Cut(s, "."); ok {
		ai, err1 := strconv.Atoi(a)
		bi, err2 := strconv.Atoi(b)
		if err1 == nil && err2 == nil && ai > 0 {
			return channelInfo{ai + bi, s}
		}
	}
	return channelInfo{6, "5.1(side)"}
}

func audioKbpsGuess(codec string, channels int) int {
	switch codec {
	case "truehd", "dtshd", "flac":
		return 1500
	case "dts":
		return 768
	case "eac3", "ac3":
		if channels > 2 {
			return 640
		}
		return 192
	default: // aac, opus, mp3
		if channels > 2 {
			return 384
		}
		return 192
	}
}

// typicalVariantKbps mirrors playback's representative bitrates; kept local
// to avoid a resolver→playback dependency.
func typicalVariantKbps(height int, codec string) int {
	var kbps int
	switch height {
	case 2160:
		kbps = 20000
	case 1080:
		kbps = 8000
	case 720:
		kbps = 4000
	case 576:
		kbps = 2500
	default:
		kbps = 1500
	}
	if codec == "hevc" && height < 2160 || codec == "av1" {
		kbps = kbps * 6 / 10
	}
	return kbps
}
