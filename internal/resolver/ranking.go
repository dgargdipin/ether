package resolver

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// The ranking is Radarr's and Sonarr's DownloadDecisionComparer with Ether's
// streaming context in front of it and a few tie-breaks after it
// (docs/quality-ranking.md):
//
//	gates       Only-play fallback tier, accepted audio language, fits the connection
//	standard    quality position, revision, custom format score, preferred
//	            protocol, audio-language rank, source-delivery hint, indexer priority
//	tie-breaks  identity, single episode over season pack, source class,
//	            seeders/peers or age, size, recent playback, indexer reliability
//
// Sonarr's season-pack, episode-count and first-episode keys are left out:
// Sonarr prefers packs because it downloads whole seasons, while Ether
// streams one episode. A pack competes with single-episode releases like
// any release, and its total size, which is not the episode's, never
// compares. Source routing (routing.go) then puts the fastest-starting
// source first among releases this order leaves equivalent, packs
// included.

// rankKeys are a candidate's standard comparer keys.
type rankKeys struct {
	sourceBand  int     // priority band when any Stremio add-on keeps its own order: lower first
	addonOrder  int     // 1-based position in the add-on's response when UseAddonOrder is on; 0 otherwise
	position    int     // place in the quality order: higher is better, 0 unlisted
	height      int     // graded height (a starved or upscaled release one step down)
	revision    int     // Proper/Repack, when the profile prefers revisions
	protocol    bool    // the owner's preferred source protocol
	pack        bool    // a season pack streamed for one episode
	priority    int     // indexer priority: lower is better
	torrent     bool    // a torrent (seeders and peers compare)
	usenet      bool    // a Usenet post (age compares)
	seeders     float64 // round(log10(seeders))
	peers       float64 // round(log10(peers))
	age         float64 // CompareAgeIfUsenet's bucket
	hasAge      bool
	size        float64 // size in 200 MB steps
	reliability float64 // learned indexer grab success
	chapters    int
}

// Plex compares positive audio evidence only after picture quality.
// An established language mismatch can still move a release into fallback.
func (c candidate) audioEvidenceRank() core.AudioEvidence {
	if c.audioWithinQuality {
		return min(core.AudioUnknown, c.audioEvidence)
	}
	return c.audioEvidence
}

// compareCandidates reports whether a ranks before b.
func compareCandidates(a, b candidate) bool {
	return compareCandidateRanks(a, b, false)
}

func compareCandidatesWithChapters(a, b candidate) bool {
	return compareCandidateRanks(a, b, true)
}

func compareCandidateRanks(a, b candidate, chapterTiebreak bool) bool {
	// Shared names never outrank evidence identifying the requested show.
	if a.identityWeak != b.identityWeak {
		return !a.identityWeak
	}
	// A file the owner already has plays before any release Ether would
	// fetch, whatever their qualities.
	if a.localFirst != b.localFirst {
		return a.localFirst
	}
	// Releases with confirmed required audio languages always precede releases
	// whose audio tracks still require media-probe verification.
	if a.audioUnverified != b.audioUnverified {
		return !a.audioUnverified
	}
	if ae, be := a.audioEvidenceRank(), b.audioEvidenceRank(); ae != be {
		return ae > be
	}
	if a.trackPreference != b.trackPreference {
		return a.trackPreference > b.trackPreference
	}
	if order := compareFallbackRanks(a, b); order != 0 {
		return order < 0
	}
	if a.langOK != b.langOK {
		return a.langOK
	}
	if a.playbackSlowness != b.playbackSlowness {
		return a.playbackSlowness < b.playbackSlowness
	}
	if a.bandwidth != b.bandwidth {
		return a.bandwidth > b.bandwidth
	}
	// Source bands and add-on order (when any Stremio add-on keeps its own
	// result order, each such add-on forms its own priority band and keeps its
	// response order inside that band).
	x, y := a.keys, b.keys
	if x.sourceBand != y.sourceBand {
		return x.sourceBand < y.sourceBand
	}
	if x.addonOrder > 0 || y.addonOrder > 0 {
		if (x.addonOrder > 0) != (y.addonOrder > 0) {
			return x.addonOrder > 0
		}
		if x.addonOrder != y.addonOrder {
			return x.addonOrder < y.addonOrder
		}
		return !x.pack && y.pack
	}
	if a.seasonEvidence != b.seasonEvidence {
		return a.seasonEvidence
	}
	if order := compareQualityRanks(a, b); order != 0 {
		return order < 0
	}
	if order := compareAudioQualityHeight(a, b); order != 0 {
		return order < 0
	}
	if a.rangeFit != b.rangeFit {
		return a.rangeFit > b.rangeFit
	}
	if a.hybridDV != b.hybridDV {
		return a.hybridDV
	}
	if a.audioEvidence != b.audioEvidence {
		return a.audioEvidence > b.audioEvidence
	}
	if x.protocol != y.protocol {
		return x.protocol
	}
	if a.langRank != b.langRank {
		if (a.langRank > 0) != (b.langRank > 0) {
			return a.langRank > 0
		}
		return a.langRank < b.langRank
	}
	if a.delivery != b.delivery {
		return a.delivery > b.delivery
	}
	// Within the same quality, format, and delivery tier, prefer torrent
	// season packs over single-episode releases so bingeing consecutive
	// episodes reuses one cached container with identical tracks.
	if x.torrent && y.torrent && x.pack != y.pack {
		return x.pack
	}
	if x.priority != y.priority {
		return x.priority < y.priority
	}
	if a.identityConflict != b.identityConflict {
		return !a.identityConflict
	}
	// Fix the source and shape before comparing their measurements.
	// Switching keys based on the other candidate creates cycles.
	if x.pack != y.pack {
		return !x.pack
	}
	// Use reported swarm activity to break an otherwise equal source
	// match. Group the remaining entries by source before comparing
	// measurements specific to that source.
	activeTorrent := func(c candidate) bool {
		return c.keys.torrent && (c.rel.Seeders > 0 || c.rel.Peers > 0)
	}
	if aa, ba := activeTorrent(a), activeTorrent(b); aa != ba {
		return aa
	}
	if x.usenet != y.usenet {
		return x.usenet
	}
	if x.torrent != y.torrent {
		return x.torrent
	}
	if x.torrent {
		if x.seeders != y.seeders {
			return x.seeders > y.seeders
		}
		if x.peers != y.peers {
			return x.peers > y.peers
		}
	}
	if x.usenet {
		if x.hasAge != y.hasAge {
			return x.hasAge
		}
		if x.age != y.age {
			return x.age > y.age
		}
	}
	// Sizes compare only within the same source and release shape.
	if x.size != y.size {
		return x.size > y.size
	}
	// Remembered playback only breaks a tie among candidates with the
	// same rank. A higher-ranked source still gets its first attempt.
	if a.verified != b.verified {
		return a.verified
	}
	if x.reliability != y.reliability {
		return x.reliability > y.reliability
	}
	// With nothing else to tell them apart, prefer a season pack for
	// episode continuity across a season.
	if x.pack != y.pack {
		return x.pack
	}
	if chapterTiebreak && x.chapters != y.chapters {
		return x.chapters > y.chapters
	}
	return false
}

// compareFallbackRanks orders the profile gates shared by playback and plugin scoring.
func compareFallbackRanks(a, b candidate) int {
	if order := comparePreferred(!a.belowScore, !b.belowScore); order != 0 {
		return order
	}
	if a.belowScore && a.counted != b.counted {
		return cmp.Compare(b.counted, a.counted)
	}
	if order := comparePreferred(!a.fallback, !b.fallback); order != 0 {
		return order
	}
	// Unlisted lower qualities still prefer the closest resolution.
	if a.fallback && a.keys.height != b.keys.height {
		return cmp.Compare(b.keys.height, a.keys.height)
	}
	return cmp.Compare(a.policy.Fallback, b.policy.Fallback)
}

// qualityRank holds the quality keys compared within startup bands.
type qualityRank struct {
	preferredStereo, stereo bool
	position, revision      int
	formats                 int
}

func qualityRankOf(c candidate) qualityRank {
	return qualityRank{
		preferredStereo: c.preferredStereo,
		stereo:          releaseparse.IsStereo(c.rel.Info.Stereo3D),
		position:        c.keys.position,
		revision:        c.keys.revision,
		formats:         c.cf,
	}
}

func compareQualityRanks(a, b candidate) int {
	return compareQualityRank(qualityRankOf(a), qualityRankOf(b))
}

func compareQualityRank(a, b qualityRank) int {
	// Preferred 3D leads. Otherwise 2D wins within a quality tier.
	if order := comparePreferred(a.preferredStereo, b.preferredStereo); order != 0 {
		return order
	}
	if a.position != b.position {
		return cmp.Compare(b.position, a.position)
	}
	if order := comparePreferred(!a.stereo, !b.stereo); order != 0 {
		return order
	}
	if a.revision != b.revision {
		return cmp.Compare(b.revision, a.revision)
	}
	return cmp.Compare(b.formats, a.formats)
}

// Profiles can group several heights together, and unlisted qualities all
// have position zero. Keep those different heights out of the same audio tie.
func compareAudioQualityHeight(a, b candidate) int {
	height := func(c candidate) int {
		if c.audioWithinQuality {
			return c.rel.Info.ResolutionTier()
		}
		return 0
	}
	return cmp.Compare(height(b), height(a))
}

func comparePreferred(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	default:
		return 1
	}
}

// rankContext is what the keys read besides the release.
type rankContext struct {
	profile           core.QualityProfile
	title             *core.Title
	now               time.Time
	preferSource      string // the owner's explicit source preference
	preferRevision    bool
	priority          map[string]int  // indexer id → priority
	addonOrder        map[string]bool // indexer id → keep add-on result order
	sourceBand        map[string]int  // indexer id → priority band (nil when no source uses add-on order)
	defaultSourceBand int             // band for sources outside cfg.Indexers
	chapterGroups     map[string]bool
	reliability       func(indexer string) float64
}

// computeSourceBands partitions enabled indexers into priority bands whenever
// at least one enabled Stremio add-on keeps its own result order.
//
// Walking enabled indexers in ascending Priority order (ties keep config slice
// order): each Stremio add-on with UseAddonOrder gets its own band, while
// contiguous profile-ranked sources share a band so they still compete by
// quality profile. When no enabled Stremio add-on uses UseAddonOrder, every
// band is 0 and ranking is unchanged.
func computeSourceBands(indexers []config.Indexer) (addonOrder map[string]bool, bands map[string]int, defaultBand int) {
	type entry struct {
		id         string
		priority   int
		idx        int
		addonOrder bool
	}
	var enabled []entry
	anyAddonOrder := false
	for i, ix := range indexers {
		if !ix.Enabled || ix.ID == "" {
			continue
		}
		ao := ix.IsStremio() && ix.UseAddonOrder
		if ao {
			anyAddonOrder = true
		}
		enabled = append(enabled, entry{
			id:         ix.ID,
			priority:   ix.Priority,
			idx:        i,
			addonOrder: ao,
		})
	}
	if !anyAddonOrder {
		return nil, nil, 0
	}
	slices.SortFunc(enabled, func(a, b entry) int {
		if c := cmp.Compare(a.priority, b.priority); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})
	addonOrder = make(map[string]bool)
	bands = make(map[string]int, len(enabled))
	band := -1
	lastWasProfile := false
	for _, e := range enabled {
		if e.addonOrder {
			band++
			addonOrder[e.id] = true
			bands[e.id] = band
			lastWasProfile = false
		} else {
			if !lastWasProfile {
				band++
				lastWasProfile = true
			}
			bands[e.id] = band
		}
	}
	// Sources not in cfg.Indexers (plugin source rows arrive in it, in the
	// one search order, but a release can still name a source the list
	// does not: a plugin installed since the last config push) join the
	// trailing profile band, or sit in a band after the last add-on-ordered
	// source.
	if lastWasProfile {
		defaultBand = band
	} else {
		defaultBand = band + 1
	}
	return addonOrder, bands, defaultBand
}

// keysFor computes a candidate's comparer keys.
func keysFor(rel core.Release, starved bool, rc rankContext) rankKeys {
	info := rel.Info
	k := rankKeys{height: gradedHeight(info.Height, starved)}
	if rc.sourceBand != nil {
		if b, ok := rc.sourceBand[rel.IndexerID]; ok {
			k.sourceBand = b
		} else {
			k.sourceBand = rc.defaultSourceBand
		}
	}
	if rc.addonOrder[rel.IndexerID] {
		k.addonOrder = rel.SourceOrder
	}
	if score := rc.profile.CustomFormatScores[core.FormatChapters]; score != 0 &&
		k.addonOrder == 0 &&
		((info.Source == core.SourceWEBDL && releaseparse.HasStreamingServiceTag(rel.Name, info.Group)) ||
			(len(rc.chapterGroups) > 0 && rc.chapterGroups[chapterGroup(rel)])) {
		k.chapters = score
	}
	k.position = core.QualityPosition(rc.profile.QualityOrder, info, k.height)
	if rc.preferRevision {
		k.revision = revisionRank(info)
	}
	// IPTV is applied by routeSources after comparing the full quality band.
	if rc.preferSource != "" && rc.preferSource != PreferIPTV {
		k.protocol = sourceName(protocolOf(rel)) == rc.preferSource
	}
	if rc.title != nil && (rc.title.Type == core.TypeEpisode || rc.title.Key.Kind() == core.KindEpisode) {
		k.pack = info.FullSeason
	}
	if p, ok := rc.priority[rel.IndexerID]; ok {
		k.priority = p
	}
	switch rel.Protocol {
	case core.ProtocolTorrent:
		k.torrent = true
		k.seeders = log10Rounded(rel.Seeders)
		k.peers = log10Rounded(rel.Peers)
	case core.ProtocolUsenet:
		k.usenet = true
		if !rel.PubDate.IsZero() {
			k.hasAge = true
			k.age = usenetAgeScore(rel.PubDate, rc.now)
		}
	}
	const step = 200 << 20
	k.size = math.Round(float64(rel.Size) / step)
	if rc.reliability != nil {
		k.reliability = rc.reliability(rel.Indexer)
	}
	return k
}

// gradedHeight is the height a release ranks at: one resolution step down
// for a release below its bitrate floor or a presumed upscale.
func gradedHeight(h int, starved bool) int {
	if !starved {
		return h
	}
	switch core.ResolutionTier(0, h) {
	case 2160:
		return 1080
	case 1080:
		return 720
	case 720:
		return 480
	}
	return h
}

// revisionRank is Quality.Revision for ordering: a Proper or Repack outranks
// the original release of the same quality.
func revisionRank(info core.ReleaseInfo) int {
	if info.Proper || info.Repack {
		return 1
	}
	return 0
}

// usenetAgeScore is CompareAgeIfUsenet's bucket: newer is higher.
func usenetAgeScore(pub, now time.Time) float64 {
	hours := now.Sub(pub).Hours()
	days := math.Floor(hours / 24)
	switch {
	case hours < 1:
		return 1000
	case hours <= 24:
		return 100
	case days <= 7:
		return 10
	}
	return -math.Round(math.Log10(days))
}

func log10Rounded(n int) float64 {
	if n <= 0 {
		return 0
	}
	return math.Round(math.Log10(float64(n)))
}

// preferredSource is the owner's explicit source preference, which stands
// in for a Radarr/Sonarr delay profile's preferred protocol: PreferUsenet,
// PreferDebrid, PreferIPTV, or "" for automatic.
func preferredSource(mode string) string {
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case PreferUsenet, PreferDebrid, PreferIPTV:
		return m
	}
	return ""
}

// prioritizeOwnerTracks restores audio preference after soft quality and
// delivery promotions, keeping identity and required-audio checks first.
func prioritizeOwnerTracks(cands []candidate) { prioritizeOwnerTracksAt(cands, 0) }

// keepAudioFallbacksLast restores audio and measured playback demotions
// after quality, device and provider promotions.
func keepAudioFallbacksLast(cands []candidate) {
	tier := func(c candidate) core.AudioEvidence { return min(core.AudioUnknown, c.audioEvidence) }
	hasSlowness := slices.ContainsFunc(cands, func(c candidate) bool { return c.playbackSlowness > 0 })
	if len(cands) < 2 || !hasSlowness && !slices.ContainsFunc(cands, func(c candidate) bool { return tier(c) < core.AudioUnknown }) {
		return
	}
	slices.SortStableFunc(cands, func(a, b candidate) int {
		if a.identityWeak != b.identityWeak {
			if a.identityWeak {
				return 1
			}
			return -1
		}
		if order := cmp.Compare(tier(b), tier(a)); order != 0 {
			return order
		}
		if !hasSlowness {
			return 0
		}
		// Keep existing title, track and policy gates ahead of delivery.
		if order := comparePreferred(a.localFirst, b.localFirst); order != 0 {
			return order
		}
		if order := comparePreferred(!a.audioUnverified, !b.audioUnverified); order != 0 {
			return order
		}
		if order := cmp.Compare(b.audioEvidenceRank(), a.audioEvidenceRank()); order != 0 {
			return order
		}
		if order := cmp.Compare(b.trackPreference, a.trackPreference); order != 0 {
			return order
		}
		if order := compareFallbackRanks(a, b); order != 0 {
			return order
		}
		if order := comparePreferred(a.langOK, b.langOK); order != 0 {
			return order
		}
		return cmp.Compare(a.playbackSlowness, b.playbackSlowness)
	})
}

// prioritizeOwnerTracksAt is prioritizeOwnerTracks for a request that declared
// an explicitly declared height cap (preferred >= 720, see declaredHeight): a
// copy at that height keeps its place ahead of taller copies, whatever their
// track preference, unless it is known to lack the wanted audio.
func prioritizeOwnerTracksAt(cands []candidate, preferred int) {
	if len(cands) < 2 || !slices.ContainsFunc(cands[1:], func(c candidate) bool {
		return c.localFirst != cands[0].localFirst || c.trackPreference != cands[0].trackPreference
	}) {
		return
	}
	atPreferred := func(c candidate) bool {
		return preferred >= 720 && !c.audioKnownWrong && !c.identityConflict && !c.starved && !c.belowScore && c.langOK && c.rel.Info.Height >= 720 && c.rel.Info.Height <= preferred
	}
	slices.SortStableFunc(cands, func(a, b candidate) int {
		if a.identityWeak != b.identityWeak {
			if a.identityWeak {
				return 1
			}
			return -1
		}
		if a.localFirst != b.localFirst {
			if a.localFirst {
				return -1
			}
			return 1
		}
		if a.audioUnverified != b.audioUnverified {
			if a.audioUnverified {
				return 1
			}
			return -1
		}
		if atPreferred(a) != atPreferred(b) {
			if atPreferred(a) {
				return -1
			}
			return 1
		}
		// A copy below the profile's floor never outranks one that meets it.
		if a.fallback != b.fallback {
			if a.fallback {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.trackPreference, a.trackPreference)
	})
}

// weakerPlaybackPreference reports when playback history would undo a local
// file, picture range or audio track preference.
func weakerPlaybackPreference(played, lead candidate) bool {
	if lead.localFirst && !played.localFirst {
		return true
	}
	if lead.preferredStereo && !played.preferredStereo {
		return true
	}
	if cachedUsenetPrecedes(lead, played) {
		return true
	}
	return played.trackPreference < lead.trackPreference || hybridRangeDecides(lead, played)
}

func samePreferenceTier(a, b candidate) bool {
	return a.rangeFit == b.rangeFit && a.hybridDV == b.hybridDV && sameHealthRacePreferenceTier(a, b)
}

// A health-check wave can sample different picture ranges. The startup rank
// band still uses the full preference tier to decide which result can win.
func sameHealthRacePreferenceTier(a, b candidate) bool {
	return a.sizeFit == b.sizeFit && a.playbackSlowness == b.playbackSlowness && a.autoVideo == b.autoVideo && a.preferredStereo == b.preferredStereo && a.audioEvidence == b.audioEvidence && a.seasonEvidence == b.seasonEvidence && a.videoPenalty == b.videoPenalty && a.audioPenalty == b.audioPenalty && a.trackPreference == b.trackPreference && a.audioUnverified == b.audioUnverified && a.localFirst == b.localFirst && a.belowScore == b.belowScore && a.fallback == b.fallback &&
		(!a.belowScore || a.counted == b.counted) && (!a.fallback || a.keys.height == b.keys.height)
}

// hybridRangeDecides reports whether the candidates reach the hybrid comparison.
func hybridRangeDecides(lead, peer candidate) bool {
	if !lead.hybridDV || peer.hybridDV || lead.videoPenalty != peer.videoPenalty || !compareCandidates(lead, peer) {
		return false
	}
	lead.hybridDV, peer.hybridDV = false, true
	return compareCandidates(peer, lead)
}

// declaredHeight is the height cap the client explicitly declared, 0 when the
// preferred source height is only a default.
func declaredHeight(caps core.ClientCaps) int {
	if caps.ExplicitMaxHeight && caps.PreferredSourceHeight >= 720 {
		return caps.PreferredSourceHeight
	}
	return 0
}
