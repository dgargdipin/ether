package resolver

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// The owner-preferred source gets a head start, but an already validated
// equivalent must not sit behind a provider's entire eight-second deadline.
const rankedSourceGrace = 2 * time.Second

// RankedSourceGrace is how long a lead source may stay in flight before an
// equivalent ready backup overtakes it or a stalled lead yields an extra slot.
const RankedSourceGrace = rankedSourceGrace

// A health check that downloads an NZB (or a torrent file) spends one of the
// indexer's daily grabs. A second such check starts only as a hedge: when
// the one in flight fails, or has run longer than a healthy check usually
// takes. A healthy title then costs one grab, and a slow one still gets its
// backup well inside the grace a backup must wait anyway.
const (
	defaultHealthHedgeDelay = 1500 * time.Millisecond
	minHealthHedgeDelay     = 750 * time.Millisecond

	DefaultHealthHedgeDelay = defaultHealthHedgeDelay
	MinHealthHedgeDelay     = minHealthHedgeDelay
)

// SpendsGrab reports whether opening rel downloads from its indexer (a Usenet
// NZB, or a torrent known only by its download link). Torrents with an info
// hash or magnet and direct HTTP sources do not spend an indexer grab.
func SpendsGrab(rel core.Release) bool {
	return spendsGrab(rel)
}

// spendsGrab reports whether checking rel downloads from its indexer: a
// Usenet NZB, or a torrent known only by its download link. Torrents with
// an info hash or magnet are checked at the debrid provider alone.
func spendsGrab(rel core.Release) bool {
	switch rel.Protocol {
	case core.ProtocolTorrent:
		return rel.InfoHash == "" && rel.MagnetURL == ""
	case core.ProtocolHTTP:
		return false
	}
	return true
}

// HealthHedgeDelay returns how long a grab-spending open should wait behind a
// single healthy-so-far in-flight open before joining as a hedge.
func (s *Service) HealthHedgeDelay(rel core.Release) time.Duration {
	return s.healthHedgeDelay(rel)
}

// healthHedgeDelay is how long a grab-spending check runs alone before a
// hedge starts: a quarter more than this protocol's usual startup once known,
// within [minHealthHedgeDelay, rankedSourceGrace].
func (s *Service) healthHedgeDelay(rel core.Release) time.Duration {
	if avg, ok := s.startupOf(protocolOf(rel)); ok {
		return min(rankedSourceGrace, max(minHealthHedgeDelay, avg+avg/4))
	}
	return defaultHealthHedgeDelay
}

func (s *Service) immediateCachedHedge(lead, backup candidate, margin float64) bool {
	return equivalentHedge(lead, backup, margin) && lead.keys.addonOrder == 0 &&
		protocolOf(lead.rel) == core.ProtocolTorrent && !s.knownCached(lead.rel) && s.knownCached(backup.rel)
}

func equivalentHedge(lead, backup candidate, margin float64) bool {
	return releaseparse.IsStereo(lead.rel.Info.Stereo3D) == releaseparse.IsStereo(backup.rel.Info.Stereo3D) &&
		samePreferenceTier(lead, backup) && releasepolicy.Equivalent(lead.policy, backup.policy) && pluginKeysEqual(lead, backup) &&
		!lead.verified && !cachedUsenetPrecedes(lead, backup) && backup.bandwidth >= lead.bandwidth &&
		lead.identityWeak == backup.identityWeak && lead.identityConflict == backup.identityConflict &&
		sameTier(backup, lead) &&
		backup.rel.Info.Edition == lead.rel.Info.Edition &&
		backup.rel.Score >= lead.rel.Score-margin
}

// equivalentGraceKey marks a viewer's Auto Play (set by Resolve). On it an
// already healthy equivalent backup that is no worse in audio or HDR
// (earlyEquivalent) waits less for a better-ranked lead still checking:
// the lead's grace counts from when source discovery began, not from its
// own late start, and once the backup is healthy the lead keeps at most
// its health hedge delay of what is left. Picked versions, pins and
// remembered choices never carry it, and the grace itself is unchanged.
type equivalentGraceKey struct{}

type equivalentGrace struct {
	origin time.Time // when source discovery began; zero when unknown
}

func withEquivalentGrace(ctx context.Context, origin time.Time) context.Context {
	return context.WithValue(ctx, equivalentGraceKey{}, equivalentGrace{origin: origin})
}

// equivalentGraceFrom reports whether ctx is an Auto Play with the shorter
// equivalent wait, and when its source discovery began (zero if unknown).
func equivalentGraceFrom(ctx context.Context) (time.Time, bool) {
	g, ok := ctx.Value(equivalentGraceKey{}).(equivalentGrace)
	return g.origin, ok
}

// earlyEquivalent reports whether backup, already equivalent to lead
// (equivalentHedge: same tier, i.e. resolution and HDR class, same edition,
// policy and preference tier, bandwidth and score margin), may also win
// sooner: it is no worse in HDR class, Atmos, audio codec class or channel
// count. The score margin alone could let a plain-audio copy pass a
// TrueHD Atmos lead, so an early win checks these directly. Unknown lead
// values ask nothing; an unknown backup value never passes a known lead.
func earlyEquivalent(lead, backup candidate) bool {
	l, b := lead.rel.Info, backup.rel.Info
	if hdrClass(b) < hdrClass(l) || l.Atmos && !b.Atmos {
		return false
	}
	if audioClass(b.AudioCodec) < audioClass(l.AudioCodec) {
		return false
	}
	return channelCount(b.Channels) >= channelCount(l.Channels)
}

func hdrClass(info core.ReleaseInfo) int {
	switch {
	case info.DolbyVision:
		return 2
	case info.HDR10:
		return 1
	}
	return 0
}

// audioClass ranks an audio codec: lossless, lossy surround, other, unknown.
func audioClass(codec string) int {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "":
		return -1
	case "truehd", "dtshd", "flac", "pcm", "lpcm":
		return 3
	case "eac3", "dts", "ac3":
		return 2
	}
	return 1
}

// channelCount is the channel count of a "5.1"-style string, or zero when
// it is unknown.
func channelCount(s string) int {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	return channelsFromString(s).count
}
