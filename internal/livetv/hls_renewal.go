package livetv

import (
	"context"
	"crypto/sha256"
	"time"
)

// sourcePosition describes the last piece of the source carried across a
// credential change. Its sequence is the provider's, never Ether's.
type sourcePosition struct {
	segment playlistSegment
	valid   bool
	hasMSN  bool
	digest  [sha256.Size]byte
}

type renewalMatch struct {
	from    int // first segment safe to play, possibly one beyond the window
	gap     bool
	matched bool // enough evidence to compare to this window on later polls
}

const renewalClockSlop = 50 * time.Millisecond

// matchRenewal identifies the first unaired segment. A sequence number inside
// a different playlist is only useful if the overlapping segment agrees.
// With no usable identity, wait immediately beyond the current live edge:
// even the newest listed segment might already be in the old output.
func matchRenewal(ctx context.Context, last sourcePosition, next mediaPlaylist, fingerprint func(context.Context, playlistSegment) [sha256.Size]byte) renewalMatch {
	segs := next.segments
	if len(segs) == 0 {
		return renewalMatch{}
	}
	if !last.valid {
		return renewalMatch{from: len(segs), gap: true}
	}
	old := last.segment
	if last.hasMSN && next.hasSequence {
		i := old.msn - segs[0].msn
		if i >= 0 && i < int64(len(segs)) {
			s := segs[i]
			if sameSourceURI(old, s) || !old.pdt.IsZero() && !s.pdt.IsZero() && absDuration(s.pdt.Sub(old.pdt)) <= renewalClockSlop {
				return renewalMatch{from: int(i) + 1, matched: true}
			}
		}
	}
	if !old.pdt.IsZero() {
		end := old.pdt.Add(old.dur)
		for i, s := range segs {
			if !s.pdt.IsZero() && !s.pdt.Before(end.Add(-renewalClockSlop)) {
				return renewalMatch{from: i, gap: s.pdt.After(end.Add(renewalClockSlop)), matched: true}
			}
		}
		if tail := segs[len(segs)-1]; !tail.pdt.IsZero() {
			return renewalMatch{from: len(segs), matched: true}
		}
	}
	for i := len(segs) - 1; i >= 0; i-- {
		if sameSourceURI(old, segs[i]) {
			return renewalMatch{from: i + 1, matched: true}
		}
	}
	if fingerprint != nil && last.digest != ([sha256.Size]byte{}) {
		// Look near the live edge first and bound the work on large playlists.
		for i := len(segs) - 1; i >= max(0, len(segs)-16) && ctx.Err() == nil; i-- {
			if s := segs[i]; !s.gap && absDuration(s.dur-old.dur) <= renewalClockSlop && fingerprint(ctx, s) == last.digest {
				return renewalMatch{from: i + 1, matched: true}
			}
		}
	}
	if last.hasMSN && next.hasSequence && segs[0].msn == old.msn+1 {
		return renewalMatch{matched: true}
	}
	return renewalMatch{from: len(segs), gap: true}
}

func sameSourceURI(a, b playlistSegment) bool {
	return a.uri != "" && a.uri == b.uri && a.rangeOff == b.rangeOff && a.rangeLen == b.rangeLen &&
		absDuration(a.dur-b.dur) <= renewalClockSlop &&
		(a.pdt.IsZero() || b.pdt.IsZero() || absDuration(a.pdt.Sub(b.pdt)) <= renewalClockSlop)
}
