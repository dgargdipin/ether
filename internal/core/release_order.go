package core

import "cmp"

// ReleaseDateOrderSQL orders a timestamp expression, treating stored zero as
// missing. A nonzero timestamp, including the year-one sentinel, is dated.
func ReleaseDateOrderSQL(column string, desc bool) string {
	direction := " ASC"
	if desc {
		direction = " DESC"
	}
	return ReleaseDateSQL(column) + direction + " NULLS LAST"
}

func ReleaseDateSQL(column string) string {
	return "NULLIF(" + column + ",0)"
}

// ReleaseDateRanges walks the existing timestamp index in release order.
// Splitting the dated range at zero lets a seek jump past an undated block.
func ReleaseDateRanges(desc bool) [ReleaseDateRangeCount]string {
	if desc {
		return [ReleaseDateRangeCount]string{">0", "<0", "=0"}
	}
	return [ReleaseDateRangeCount]string{"<0", ">0", "=0"}
}

// ReleaseDateRangeCount is the number of ranges ReleaseDateRanges returns.
const ReleaseDateRangeCount = 3

// CompareReleaseDates compares stored Unix seconds with undated values last.
func CompareReleaseDates(a, b int64, desc bool) int {
	switch {
	case a == b:
		return 0
	case a == 0:
		return 1
	case b == 0:
		return -1
	case desc:
		return cmp.Compare(b, a)
	default:
		return cmp.Compare(a, b)
	}
}

// CompareTitleRelease matches the indexed catalogue and plugin release orders.
// Catalogue items use numeric keys. Plugin items use their stored item refs.
func CompareTitleRelease(a, b Title, desc bool) int {
	stamp := func(t Title) int64 {
		if !t.Released.IsZero() {
			return t.Released.Unix()
		}
		return t.StoredReleaseTimestamp
	}
	if order := CompareReleaseDates(stamp(a), stamp(b), desc); order != 0 {
		return order
	}
	ref := func(t Title) string {
		// Plugin collections store a part under its own key as text.
		if t.Key.IsPluginPartKey() {
			return t.Key.String()
		}
		return string(t.ItemRef)
	}
	aPlugin, bPlugin := a.Key.IsPluginKey(), b.Key.IsPluginKey()
	if aPlugin != bPlugin {
		if aPlugin {
			return 1
		}
		return -1
	}
	if aPlugin {
		if order := cmp.Compare(ref(a), ref(b)); order != 0 {
			return order
		}
		return cmp.Compare(a.Key, b.Key)
	}
	return CompareReleaseKeys(a.Key, b.Key, desc)
}

// CompareReleaseKeys matches a forward (newest) or backward (oldest)
// scan of the catalogue release index, including the undated segment.
func CompareReleaseKeys(a, b RatingKey, desc bool) int {
	if desc {
		return cmp.Compare(a, b)
	}
	return cmp.Compare(b, a)
}
