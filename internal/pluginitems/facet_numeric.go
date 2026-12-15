package pluginitems

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type facetNumber interface {
	int64 | float64
}

func numericFacetLabel[T facetNumber](value T) string {
	switch n := any(value).(type) {
	case int64:
		return strconv.FormatInt(n, 10)
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	default:
		panic("unsupported facet number")
	}
}

func intFacetRanges(minValue, maxValue int64) []FacetBucket {
	step := niceIntBucketStep(minValue, maxValue, 10)
	// Align to the step where representable, clipping the first and last
	// ranges at the limits of the integer domain.
	rem := minValue % step
	if rem < 0 {
		rem += step
	}
	lo := minValue
	width := step
	if minValue >= math.MinInt64+rem {
		lo -= rem
	} else {
		width -= rem
	}
	var ranges []FacetBucket
	for {
		hi := int64(math.MaxInt64)
		if lo <= math.MaxInt64-(width-1) {
			hi = lo + (width - 1)
		}
		label := numericRangeLabel(numericFacetLabel(lo), numericFacetLabel(hi))
		if lo == hi {
			label = numericFacetLabel(lo)
		}
		ranges = append(ranges, FacetBucket{ID: fmt.Sprintf("%d..%d", lo, hi), Label: label})
		if hi >= maxValue {
			return ranges
		}
		lo, width = hi+1, step
	}
}

func floatFacetRanges(minValue, maxValue float64) []FacetBucket {
	var ranges []FacetBucket
	add := func(lo, hi float64, inclusive bool) {
		start, end := numericFacetLabel(lo), numericFacetLabel(hi)
		separator := "..<"
		if inclusive {
			separator = ".."
		}
		ranges = append(ranges, FacetBucket{ID: start + separator + end, Label: numericRangeLabel(start, end)})
	}
	// Keep the usual rounded boundaries for ordinary scores. Interpolate
	// outside the exact integer range of float64 to avoid lossy or overflowing
	// integer conversions for unusually large custom values.
	const exactIntegerLimit = 1 << 52
	if minValue >= -exactIntegerLimit && maxValue <= exactIntegerLimit {
		step := float64(niceIntBucketStep(int64(math.Floor(minValue)), int64(math.Ceil(maxValue)), 10))
		for lo := math.Floor(minValue/step) * step; lo <= maxValue; lo += step {
			add(lo, lo+step, false)
		}
		return ranges
	}
	lo := minValue
	for i := 1; i < 10; i++ {
		p := float64(i) / 10
		hi := (1-p)*minValue + p*maxValue
		if hi > lo && hi < maxValue {
			add(lo, hi, false)
			lo = hi
		}
	}
	add(lo, maxValue, true)
	return ranges
}

func numericRangeLabel(lo, hi string) string {
	if strings.HasPrefix(lo, "-") {
		return lo + " to " + hi
	}
	return lo + "-" + hi
}
