package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
)

// DigestCandidateIDs hashes the ids as a set: a release appearing or
// disappearing changes it, the order they arrived in does not.
func DigestCandidateIDs(ids []string) string {
	s := slices.Clone(ids)
	slices.Sort(s)
	s = slices.Compact(s)
	h := sha256.New()
	for _, id := range s {
		h.Write([]byte(id))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

type rankedCandidatePoolKey struct{}

// RankedCandidatePool identifies the ranked releases. Reusable is false when
// an auxiliary discovery cache still needs to be refreshed.
type RankedCandidatePool struct {
	Revision string
	Reusable bool
}

// WithRankedCandidatePool observes the revision ranked by this resolve.
// The resolver reports it synchronously before returning.
func WithRankedCandidatePool(ctx context.Context, report func(RankedCandidatePool)) context.Context {
	return context.WithValue(ctx, rankedCandidatePoolKey{}, report)
}

func ReportRankedCandidatePool(ctx context.Context, pool RankedCandidatePool) {
	if report, ok := ctx.Value(rankedCandidatePoolKey{}).(func(RankedCandidatePool)); ok && pool.Revision != "" {
		report(pool)
	}
}
