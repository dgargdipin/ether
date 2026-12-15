package hoststat

import (
	"cmp"
	"slices"
	"time"
)

// BucketIndex finds the matching bucket or its insertion point in a series
// sorted by Unix second. New events usually belong at the end.
func BucketIndex[T any](buckets []T, at int64, timestamp func(T) int64) (int, bool) {
	if n := len(buckets); n > 0 {
		last := timestamp(buckets[n-1])
		if at >= last {
			if at == last {
				return n - 1, true
			}
			return n, false
		}
	}
	return slices.BinarySearchFunc(buckets, at, func(bucket T, at int64) int {
		return cmp.Compare(timestamp(bucket), at)
	})
}

// RetainSecondBuckets drops buckets older than the last hour. Keep the
// cutoff second itself because it can contain events inside the window.
func RetainSecondBuckets[T any](buckets []T, now time.Time, timestamp func(T) int64) []T {
	cutoff := now.Add(-time.Hour).Unix()
	if len(buckets) == 0 || timestamp(buckets[0]) >= cutoff {
		return buckets
	}
	first, _ := BucketIndex(buckets, cutoff, timestamp)
	clear(buckets[:first])
	return buckets[first:]
}
