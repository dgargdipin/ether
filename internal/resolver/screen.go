package resolver

import (
	"cmp"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

func screenCeiling(req core.ResolveRequest) int {
	if !core.IsAutoVersionSelector(req.Prefer) || req.Client.Download || req.Client.BroadcastBitrateKbps > 0 ||
		req.PreferVideoCodec != "" || req.Client.PreferredSourceHeight > 0 {
		return 0
	}
	return req.Client.Screen.ReleaseCeiling()
}

func fitsScreen(c candidate, ceiling int) bool {
	return ceiling > 0 && c.keys.height > 0 && c.keys.height <= ceiling &&
		!c.identityWeak && !c.identityConflict && !c.audioUnverified && !c.audioKnownWrong &&
		!c.starved && !c.belowScore && !c.fallback && c.langOK
}

// preferScreenFit keeps every release in the slate. A fitting source can
// move ahead only within the same explicit release policy and playback tier.
func preferScreenFit(cands []candidate, req core.ResolveRequest) {
	ceiling := screenCeiling(req)
	if ceiling == 0 {
		return
	}
	for start := 0; start < len(cands); {
		lead := cands[start]
		end := start + 1
		for end < len(cands) && sameScreenTier(lead, cands[end]) {
			end++
		}
		slices.SortStableFunc(cands[start:end], func(a, b candidate) int {
			// Keep unknown sizes in normal rank with oversized releases.
			return cmp.Compare(screenRank(a, ceiling), screenRank(b, ceiling))
		})
		start = end
	}
}

func screenRank(c candidate, ceiling int) int {
	if fitsScreen(c, ceiling) {
		return 0
	}
	return 1
}

func sameScreenTier(a, b candidate) bool {
	return a.localFirst == b.localFirst && a.preferredStereo == b.preferredStereo &&
		a.fallback == b.fallback && a.trackPreference == b.trackPreference &&
		a.sourcePreferred == b.sourcePreferred && releasepolicy.Equivalent(a.policy, b.policy)
}
